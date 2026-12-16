package contracttransmitter

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/rs/zerolog"
	protocolrpc "github.com/stellar/go-stellar-sdk/protocols/rpc"
	"github.com/stellar/go-stellar-sdk/xdr"

	"github.com/smartcontractkit/chainlink-ccv/executor"
	"github.com/smartcontractkit/chainlink-ccv/pkg/chainaccess"
	"github.com/smartcontractkit/chainlink-ccv/protocol"
	"github.com/smartcontractkit/chainlink-stellar/bindings"
	offrampbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/offramp"
	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
	"github.com/smartcontractkit/chainlink-stellar/deployment"
)

var (
	secp256k1N     = new(big.Int).Set(secp256k1.Params().N)
	secp256k1HalfN = new(big.Int).Rsh(new(big.Int).Set(secp256k1N), 1)
)

// DefaultGasLimitOverride is passed to every offramp execute call.
// Zero means "use the gas limit from the message itself".
const DefaultGasLimitOverride uint32 = 0

var _ chainaccess.ContractTransmitter = (*ContractTransmitter)(nil)

// DefaultMaxResourceFee caps one executor transaction's Soroban resource fee at
// 200 XLM. A message whose execute would exceed the cap (including on retries
// that scale the fee) is rejected with executor.ErrMessageRejectedByTransmitter.
const DefaultMaxResourceFee int64 = 2_000_000_000

// includedFailureLimit bounds included-and-failed attempts per message. One
// transient failure gets retries, a deterministic one does not drain fees.
const includedFailureLimit = 3

// ContractTransmitterConfig is the configuration required to create a Stellar contract transmitter.
type ContractTransmitterConfig struct {
	// NetworkPassphrase is the Stellar network passphrase (e.g., "Standalone Network ; February 2017").
	NetworkPassphrase string `toml:"network_passphrase"`
	// OffRampContractID is the contract ID of the Stellar OffRamp contract.
	OffRampContractID string `toml:"offramp_contract_id"`
	// CCIPOfframpAddress is the address of the CCIP OffRamp contract.
	CCIPOfframpAddress string `toml:"ccip_offramp_address"`
	// CCIPStateChangedTopic is the topic of the CCIP StateChanged event.
	CCIPStateChangedTopic string `toml:"ccip_state_changed_topic"`
	// RMNRemoteAddress is the address of the RMN Remote contract.
	RMNRemoteAddress string `toml:"rmn_remote_address"`
	// MaxResourceFee caps one transaction's Soroban resource fee, in stroops.
	// Zero uses DefaultMaxResourceFee.
	MaxResourceFee int64 `toml:"max_resource_fee"`
	// TrustedRestoreContracts lists extra contracts (strkey C...) whose
	// archived entries the transmitter restores at its own expense, on top of
	// the CCIP contracts it derives from the OffRamp (e.g. token pools and
	// tokens). Archived entries of any other contract get the message rejected.
	TrustedRestoreContracts []string `toml:"trusted_restore_contracts"`
}

// ContractTransmitter transmits aggregated reports to the Stellar OffRamp
// contract by calling its `execute` entry point via a Soroban invoker.
type ContractTransmitter struct {
	lggr                  *zerolog.Logger
	invoker               bindings.Invoker
	ccipOfframpAddress    string
	ccipStateChangedTopic string
	rmnRemoteAddress      string
	offrampClient         *offrampbindings.OffRampClient
	trust                 *restoreTrust

	mu               sync.Mutex
	includedFailures map[protocol.Bytes32]int
}

// NewContractTransmitter creates a Stellar ContractTransmitter.
func NewContractTransmitterWithClient(
	invoker bindings.Invoker,
	ccipOfframpAddress string,
	ccipStateChangedTopic string,
	rmnRemoteAddress string,
	lggr *zerolog.Logger,
	opts ...Option,
) (*ContractTransmitter, error) {
	if invoker == nil {
		return nil, fmt.Errorf("invoker is required")
	}
	if ccipOfframpAddress == "" {
		return nil, fmt.Errorf("ccip offramp address is required")
	}
	if ccipStateChangedTopic == "" {
		return nil, fmt.Errorf("ccip state changed topic is required")
	}
	if lggr == nil {
		return nil, fmt.Errorf("logger is required")
	}

	offrampClient := offrampbindings.NewOffRampClient(invoker, ccipOfframpAddress)

	ct := &ContractTransmitter{
		invoker:               invoker,
		ccipOfframpAddress:    ccipOfframpAddress,
		ccipStateChangedTopic: ccipStateChangedTopic,
		rmnRemoteAddress:      rmnRemoteAddress,
		lggr:                  lggr,
		offrampClient:         offrampClient,
		trust: &restoreTrust{
			invoker: invoker,
			offramp: offrampClient,
			base:    []string{ccipOfframpAddress, rmnRemoteAddress},
			now:     time.Now,
		},
		includedFailures: make(map[protocol.Bytes32]int),
	}
	for _, opt := range opts {
		if err := opt(ct); err != nil {
			return nil, err
		}
	}
	return ct, nil
}

// ConvertVerifierBlobToEIP2098 converts a single verifier result blob from the
// CCV aggregator's v=27-normalized R||S format to EIP-2098 compact format.
//
// Blob layout: [4B version_tag][2B BE sig_len][N × 64B R||S pairs]
//
// For each 64-byte signature, if the v=27-normalized S > n/2, the original
// recovery ID was 1 and S was flipped (S_norm = n − S_orig). We undo the flip
// and encode the recovery ID in bit 255 of the S word per EIP-2098.
func ConvertVerifierBlobToEIP2098(blob []byte) ([]byte, error) {
	const headerLen = 6 // 4 version + 2 sigLen
	const sigSize = 64

	if len(blob) < headerLen {
		return blob, nil
	}

	sigPayloadLen := int(binary.BigEndian.Uint16(blob[4:6]))
	if sigPayloadLen == 0 || len(blob) < headerLen+sigPayloadLen {
		return blob, nil
	}
	if sigPayloadLen%sigSize != 0 {
		return nil, fmt.Errorf("signature payload length %d is not a multiple of %d", sigPayloadLen, sigSize)
	}

	out := make([]byte, len(blob))
	copy(out, blob)

	sigCount := sigPayloadLen / sigSize
	for i := range sigCount {
		sOff := headerLen + i*sigSize + 32
		sBytes := out[sOff : sOff+32]

		s := new(big.Int).SetBytes(sBytes)

		if s.Cmp(secp256k1HalfN) > 0 {
			// Original recovery_id was 1; undo the v=27 flip: S_orig = n − S_norm
			s.Sub(secp256k1N, s)
			padded := s.Bytes()
			clear(sBytes)
			copy(sBytes[32-len(padded):], padded)
			sBytes[0] |= 0x80 // set bit 255 (recovery_id = 1)
		}
		// If S <= n/2 the original recovery_id was 0 and the high bit is naturally clear.
	}

	return out, nil
}

// ConvertAndWriteMessageToChain encodes the report into ScVal arguments and
// invokes OffRamp.execute on Stellar.
//
// Stellar OffRamp.execute signature (Rust):
//
//	execute(env, encoded_message: Bytes, ccvs: Vec<Address>,
//	        verifier_results: Vec<Bytes>, gas_limit_override: u32)
func (ct *ContractTransmitter) ConvertAndWriteMessageToChain(ctx context.Context, report protocol.AbstractAggregatedReport) error {
	messageID := report.Message.MustMessageID()

	encodedMsg, err := report.Message.Encode()
	if err != nil {
		ct.lggr.Error().Err(err).
			Str("messageID", messageID.String()).
			Msg("Unable to submit txn: invalid message encoding")
		return errors.Join(executor.ErrMessageEncoding,
			fmt.Errorf("unable to submit txn: invalid message encoding: %w", err))
	}

	ccvScVals := make([]string, len(report.CCVS))
	for i, ccv := range report.CCVS {
		// CCV addresses from EVM are 32-byte hex values. The OffRamp expects Stellar Address (Vec<Address>),
		// which requires Stellar strkey format (C...). ParseAddress only accepts C... or G... strings;
		// passing raw bytes as string causes ParseAddress to return nil, leading to nil pointer panic during XDR encoding.
		ccvStrkey, convErr := scval.HexToContractStrkey("0x" + hex.EncodeToString(ccv.Bytes()))
		if convErr != nil {
			ct.lggr.Error().Err(convErr).
				Str("messageID", messageID.String()).
				Msg("Unable to submit txn: invalid CCV address encoding")
			return errors.Join(executor.ErrMessageEncoding,
				fmt.Errorf("unable to submit txn: invalid CCV address at index %d: %w", i, convErr))
		}
		ccvScVals[i] = ccvStrkey
	}

	// TODO: is this actually necessary for other chains or is this something specifically for EVM?
	convertedCCVData := make([][]byte, len(report.CCVData))
	for i, blob := range report.CCVData {
		converted, convErr := ConvertVerifierBlobToEIP2098(blob)
		if convErr != nil {
			ct.lggr.Error().Err(convErr).
				Str("messageID", messageID.String()).
				Int("blobIndex", i).
				Msg("Unable to submit txn: EIP-2098 signature conversion failed")
			return errors.Join(executor.ErrMessageEncoding,
				fmt.Errorf("unable to convert verifier blob %d to EIP-2098: %w", i, convErr))
		}
		convertedCCVData[i] = converted
	}

	// Restoration is charged to the transmitter whichever contract owns the
	// archived entries; only CCIP contracts' entries are restored (up front,
	// in their own transaction). Failing to resolve them is transient.
	trusted, err := ct.trust.contracts(ctx, uint64(report.Message.SourceChainSelector))
	if err != nil {
		ct.lggr.Error().Err(err).
			Str("messageID", messageID.String()).
			Msg("Unable to submit txn: resolving trusted restore contracts failed")
		return fmt.Errorf("resolve trusted restore contracts: %w", err)
	}
	execCtx := deployment.ContextWithRestorePolicy(ctx, deployment.RestorePolicy{
		TrustedContracts:        trusted,
		MaxUntrustedResourceFee: MaxUntrustedRestoreFee,
	})

	err = ct.offrampClient.Execute(execCtx, encodedMsg, ccvScVals, convertedCCVData, DefaultGasLimitOverride)
	if err != nil {
		mayHavePaid := errors.Is(err, deployment.ErrTransactionFailed) ||
			errors.Is(err, deployment.ErrTransactionResultUnreadable)
		terminal := mayHavePaid && ct.recordIncludedFailure(messageID) >= includedFailureLimit
		ct.lggr.Error().
			Err(err).
			Str("messageID", messageID.String()).
			Bool("terminal", terminal).
			Msg("Unable to submit txn: offramp client execute failed")
		// Both refusals happen before signing and are decided by what the
		// receiver does, so retrying would only repeat them until the message
		// expires: reject it and leave it for manual execution instead.
		switch {
		case errors.Is(err, bindings.ErrExternalArchivedBlocked):
			return fmt.Errorf("message %s needs archived non-CCIP storage restored, which the transmitter will not pay for: %w: %w",
				messageID.String(), err, executor.ErrMessageRejectedByTransmitter)
		case errors.Is(err, deployment.ErrResourceFeeCapExceeded):
			return fmt.Errorf("message %s execution exceeds the transmitter's resource fee cap: %w: %w",
				messageID.String(), err, executor.ErrMessageRejectedByTransmitter)
		}
		if terminal {
			ct.forgetIncludedFailure(messageID)
			return errors.Join(executor.ErrMessageRejectedByTransmitter, err)
		}
		return err
	}

	ct.forgetIncludedFailure(messageID)
	return nil
}

// recordIncludedFailure counts an attempt that failed, or whose result is
// unreadable, after submission and returns the running count for the message.
func (ct *ContractTransmitter) recordIncludedFailure(messageID protocol.Bytes32) int {
	ct.mu.Lock()
	defer ct.mu.Unlock()
	ct.includedFailures[messageID]++
	return ct.includedFailures[messageID]
}

// forgetIncludedFailure drops the count once the message succeeds or turns
// terminal, so the map only holds messages that are mid-retry.
func (ct *ContractTransmitter) forgetIncludedFailure(messageID protocol.Bytes32) {
	ct.mu.Lock()
	defer ct.mu.Unlock()
	delete(ct.includedFailures, messageID)
}

// LogRestorePreambleFootprint decodes simulateTransaction.restorePreamble.transactionData
// (SorobanTransactionData XDR) and logs each footprint LedgerKey (read-only vs read-write),
// plus fee fields from the preamble and decoded Soroban data. Intended for debugging which
// archived ledger entries a RestoreFootprint tx would touch.
//
// No-op if lggr is nil, preamble is nil, or transaction data is empty. Decode errors are logged
// at warn level.
func LogRestorePreambleFootprint(lggr *zerolog.Logger, preamble *protocolrpc.RestorePreamble) {
	if lggr == nil || preamble == nil || preamble.TransactionDataXDR == "" {
		return
	}

	var sorobanData xdr.SorobanTransactionData
	if err := xdr.SafeUnmarshalBase64(preamble.TransactionDataXDR, &sorobanData); err != nil {
		lggr.Warn().Err(err).Msg("restore preamble: failed to decode SorobanTransactionData XDR")
		return
	}

	fp := sorobanData.Resources.Footprint
	event := lggr.Info().
		Int64("restore_preamble_min_resource_fee_stroops", preamble.MinResourceFee).
		Int64("decoded_soroban_resource_fee_stroops", int64(sorobanData.ResourceFee)).
		Int("footprint_read_only_keys", len(fp.ReadOnly)).
		Int("footprint_read_write_keys", len(fp.ReadWrite))

	event.Msg("restore preamble: Soroban footprint (ledger keys to restore / touch)")

	for i, key := range fp.ReadOnly {
		lggr.Info().
			Int("index", i).
			Str("set", "read_only").
			Str("ledger_key", ledgerKeySummary(key)).
			Msg("restore preamble footprint key")
	}
	for i, key := range fp.ReadWrite {
		lggr.Info().
			Int("index", i).
			Str("set", "read_write").
			Str("ledger_key", ledgerKeySummary(key)).
			Msg("restore preamble footprint key")
	}
}

func ledgerKeySummary(k xdr.LedgerKey) string {
	switch k.Type {
	case xdr.LedgerEntryTypeContractCode:
		cc := k.MustContractCode()
		return fmt.Sprintf("contract_code wasm_hash=%x", cc.Hash)
	case xdr.LedgerEntryTypeContractData:
		cd := k.MustContractData()
		contractStr, err := cd.Contract.String()
		if err != nil {
			contractStr = fmt.Sprintf("(contract_err:%v)", err)
		}
		keyB64 := scValToBase64(cd.Key)
		return fmt.Sprintf("contract_data contract=%s durability=%s storage_key_scval_b64=%s",
			contractStr, cd.Durability.String(), keyB64)
	case xdr.LedgerEntryTypeTtl:
		t := k.MustTtl()
		return fmt.Sprintf("ttl key_hash=%x", t.KeyHash)
	default:
		b64, err := k.MarshalBinaryBase64()
		if err != nil {
			return fmt.Sprintf("%s marshal_err=%v", k.Type.String(), err)
		}
		return fmt.Sprintf("%s ledger_key_xdr_b64=%s", k.Type.String(), b64)
	}
}

func scValToBase64(v xdr.ScVal) string {
	b, err := v.MarshalBinary()
	if err != nil {
		return fmt.Sprintf("(scval_marshal_err:%v)", err)
	}
	return base64.StdEncoding.EncodeToString(b)
}
