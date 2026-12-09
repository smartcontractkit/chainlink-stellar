package destinationreader

import (
	"context"
	"fmt"
	"time"

	"github.com/rs/zerolog"
	"github.com/stellar/go-stellar-sdk/clients/rpcclient"
	"github.com/stellar/go-stellar-sdk/xdr"

	"github.com/smartcontractkit/chainlink-ccv/pkg/chainaccess"
	"github.com/smartcontractkit/chainlink-ccv/protocol"
	"github.com/smartcontractkit/chainlink-stellar/bindings"
	offrampbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/offramp"
	rmnremotebindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/rmn_remote"
	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
)

var _ chainaccess.DestinationReader = (*DestinationReader)(nil)

// Config is the configuration required to create a Stellar destination reader.
type Config struct {
	// OffRampContractID is the Stellar contract address of the OffRamp.
	OffRampContractID string `toml:"offramp_contract_id"`
	// RMNRemoteContractID is the Stellar contract address of the RMN Remote.
	RMNRemoteContractID string `toml:"rmn_remote_contract_id"`
}

// DestinationReader reads execution state and CCV data from the Stellar OffRamp contract.
type DestinationReader struct {
	lggr                   *zerolog.Logger
	invoker                bindings.Invoker
	offrampClient          *offrampbindings.OffRampClient
	rmnRemoteAddress       string
	executionAttemptPoller *StellarExecutionAttemptPoller
}

// New creates a new Stellar DestinationReader.
func New(
	invoker bindings.Invoker,
	rpcClient *rpcclient.Client,
	offRampContractID string,
	rmnRemoteContractID string,
	lggr *zerolog.Logger,
	attemptCacheExpiration time.Duration,
) (*DestinationReader, error) {
	if invoker == nil {
		return nil, fmt.Errorf("invoker is required")
	}
	if rpcClient == nil {
		return nil, fmt.Errorf("rpc client is required")
	}
	if offRampContractID == "" {
		return nil, fmt.Errorf("offramp contract ID is required")
	}
	if rmnRemoteContractID == "" {
		return nil, fmt.Errorf("rmn remote contract ID is required")
	}
	if lggr == nil {
		return nil, fmt.Errorf("logger is required")
	}

	poller, err := NewStellarExecutionAttemptPoller(rpcClient, offRampContractID, lggr, attemptCacheExpiration)
	if err != nil {
		return nil, fmt.Errorf("failed to create execution attempt poller: %w", err)
	}

	return &DestinationReader{
		lggr:                   lggr,
		invoker:                invoker,
		offrampClient:          offrampbindings.NewOffRampClient(invoker, offRampContractID),
		rmnRemoteAddress:       rmnRemoteContractID,
		executionAttemptPoller: poller,
	}, nil
}

// Start implements services.Service.
func (d *DestinationReader) Start(ctx context.Context) error {
	if err := d.executionAttemptPoller.Start(ctx); err != nil {
		return fmt.Errorf("failed to start execution attempt poller: %w", err)
	}
	d.lggr.Info().Msg("Stellar DestinationReader started")
	return nil
}

// Close implements services.Service.
func (d *DestinationReader) Close() error {
	if err := d.executionAttemptPoller.Close(); err != nil {
		d.lggr.Error().Err(err).Msg("Failed to stop execution attempt poller")
	}
	d.lggr.Info().Msg("Stellar DestinationReader stopped")
	return nil
}

// Ready implements services.Service. The reader is ready once its execution
// attempt poller has started and completed the initial backfill of the
// lookback window; until then an empty GetExecutionAttempts result does not
// mean no attempts were made.
func (d *DestinationReader) Ready() error {
	return d.executionAttemptPoller.Ready()
}

// HealthReport implements services.Service.
func (d *DestinationReader) HealthReport() map[string]error {
	report := map[string]error{"StellarDestinationReader": nil}
	for k, v := range d.executionAttemptPoller.HealthReport() {
		report[k] = v
	}
	return report
}

// Name implements services.Service.
func (d *DestinationReader) Name() string {
	return "StellarDestinationReader"
}

// GetMessageSuccess queries the OffRamp contract for the execution state of a message
// and returns true if the message has been successfully executed.
func (d *DestinationReader) GetMessageSuccess(ctx context.Context, message protocol.Message) (bool, error) {
	msgID, err := message.MessageID()
	if err != nil {
		return false, fmt.Errorf("failed to compute message ID: %w", err)
	}
	state, err := d.offrampClient.GetExecutionState(ctx, msgID)
	if err != nil {
		return false, fmt.Errorf("failed to get execution state for message %x: %w", msgID, err)
	}
	return state == offrampbindings.MessageExecutionStateSuccess, nil
}

// GetCCVSForMessage returns the cross-chain verification addresses for the message.
//
// It calls the OffRamp's on-chain `get_ccvs_for_message(encodedMessage)` view (EVM
// `OffRamp.getCCVsForMessage` analogue) rather than reading the source-chain config directly, so
// the off-chain aggregator gathers attestations for exactly the CCVs that on-chain `execute`
// enforces and the two cannot drift. For non-token-only messages the view resolves the receiver's
// `get_ccvs_and_finality_config` + pool-required + lane-mandated + lane-default CCVs (the C-1
// receiver consult); for token-only messages it returns lane-mandated required + lane-default
// optional (threshold 1 when defaults exist). The threshold returned by the view is the exact
// optional-threshold the OffRamp's `ensure_quorum_present` will apply.
func (d *DestinationReader) GetCCVSForMessage(ctx context.Context, message protocol.Message) (protocol.CCVAddressInfo, error) {
	sourceSelector := uint64(message.SourceChainSelector)

	encoded, err := message.Encode()
	if err != nil {
		return protocol.CCVAddressInfo{}, fmt.Errorf("failed to encode message for selector %d: %w", sourceSelector, err)
	}

	requiredStr, optionalStr, optionalThresholdU32, err := d.offrampClient.GetCcvsForMessage(ctx, encoded)
	if err != nil {
		return protocol.CCVAddressInfo{}, fmt.Errorf("failed to get CCVs for message for selector %d: %w", sourceSelector, err)
	}

	requiredCCVs := make([]protocol.UnknownAddress, len(requiredStr))
	for i, addr := range requiredStr {
		contractID, err := contractIDFromCCVAddress(addr)
		if err != nil {
			return protocol.CCVAddressInfo{}, fmt.Errorf("invalid required CCV address at index %d: %w", i, err)
		}
		requiredCCVs[i] = protocol.UnknownAddress(contractID)
	}

	optionalCCVs := make([]protocol.UnknownAddress, len(optionalStr))
	for i, addr := range optionalStr {
		contractID, err := contractIDFromCCVAddress(addr)
		if err != nil {
			return protocol.CCVAddressInfo{}, fmt.Errorf("invalid optional CCV address at index %d: %w", i, err)
		}
		optionalCCVs[i] = protocol.UnknownAddress(contractID)
	}

	if optionalThresholdU32 > 255 {
		return protocol.CCVAddressInfo{}, fmt.Errorf("optional_threshold %d exceeds supported max 255 (optional CCVs: %d) for selector %d", optionalThresholdU32, len(optionalCCVs), sourceSelector)
	}

	ccvInfo := protocol.CCVAddressInfo{
		RequiredCCVs:      requiredCCVs,
		OptionalCCVs:      optionalCCVs,
		OptionalThreshold: uint8(optionalThresholdU32),
	}

	d.lggr.Info().
		Uint64("sourceChainSelector", sourceSelector).
		Int("requiredCCVs", len(requiredCCVs)).
		Int("optionalCCVs", len(optionalCCVs)).
		Uint8("optionalThreshold", ccvInfo.OptionalThreshold).
		Msg("Resolved CCV info for message")

	return ccvInfo, nil
}

// GetExecutionAttempts retrieves execution attempts for the given message from the poller cache.
func (d *DestinationReader) GetExecutionAttempts(ctx context.Context, message protocol.Message) ([]protocol.ExecutionAttempt, error) {
	return d.executionAttemptPoller.GetExecutionAttempts(ctx, message)
}

// GetRMNCursedSubjects queries the RMN Remote contract for cursed subjects.
func (d *DestinationReader) GetRMNCursedSubjects(ctx context.Context) ([]protocol.Bytes16, error) {
	rmnRemoteClient := rmnremotebindings.NewRmnRemoteClient(d.invoker, d.rmnRemoteAddress)
	cursedSubjects, err := rmnRemoteClient.GetCursedSubjects(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get cursed subjects: %w", err)
	}

	result := make([]protocol.Bytes16, len(cursedSubjects))
	for i, s := range cursedSubjects {
		result[i] = protocol.Bytes16(s)
	}
	return result, nil
}

// CheckHealth implements chainaccess.DestinationReader. Currently always returns nil.
// TODO: Implement this.
func (d *DestinationReader) CheckHealth(chain protocol.ChainSelector) error {
	return nil
}

// HasHonestAttempt implements chainaccess.DestinationReader. Currently always returns the zero
// check: no honest attempt observed, so the offchain will attempt to submit an execution
// attempt for this message.
// TODO: Implement this.
func (d *DestinationReader) HasHonestAttempt(ctx context.Context, message protocol.Message, verifierResults []protocol.VerifierResult, ccvAddressInfo protocol.CCVAddressInfo) (chainaccess.HonestAttemptCheck, error) {
	return chainaccess.HonestAttemptCheck{}, nil
}

// IsReady implements chainaccess.DestinationReader. It reports whether the
// execution attempt poller has completed its initial backfill; see Ready.
func (d *DestinationReader) IsReady(protocol.ChainSelector) bool {
	return d.Ready() == nil
}

// contractIDFromCCVAddress parses a Stellar strkey CCV address and returns its
// raw 32-byte contract ID. Only contract (C...) addresses are valid CCVs: an
// account (G...) address parses to a non-nil ScAddress whose ContractId is nil,
// so the discriminant must be checked before dereferencing — otherwise an
// untrusted receiver configuration (e.g. a Wasm receiver whose
// get_ccvs_and_finality_config returns an account CCV) would panic the reader.
func contractIDFromCCVAddress(addr string) ([]byte, error) {
	parsedAddr := scval.ParseAddress(addr)
	if parsedAddr == nil {
		return nil, fmt.Errorf("failed to parse CCV address: %s", addr)
	}
	if parsedAddr.Type != xdr.ScAddressTypeScAddressTypeContract || parsedAddr.ContractId == nil {
		return nil, fmt.Errorf("CCV address %s is an account (G...) address; only contract (C...) addresses are supported", addr)
	}
	return (*parsedAddr.ContractId)[:], nil
}
