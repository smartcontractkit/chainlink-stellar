package adapters

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math/big"
	"strings"

	"github.com/smartcontractkit/chainlink-ccip/deployment/finality"
	"github.com/smartcontractkit/chainlink-ccip/deployment/lanes"
	datastore_utils "github.com/smartcontractkit/chainlink-ccip/deployment/utils/datastore"
	seq_core "github.com/smartcontractkit/chainlink-ccip/deployment/utils/sequences"
	ccvadapters "github.com/smartcontractkit/chainlink-ccip/deployment/v2_0_0/adapters"
	cldf_chain "github.com/smartcontractkit/chainlink-deployments-framework/chain"
	"github.com/smartcontractkit/chainlink-deployments-framework/datastore"
	cldf_ops "github.com/smartcontractkit/chainlink-deployments-framework/operations"

	stellarccip "github.com/smartcontractkit/chainlink-stellar/deployment/ccip"
	"github.com/smartcontractkit/chainlink-stellar/deployment/operations/stellardeps"
	"github.com/smartcontractkit/chainlink-stellar/deployment/sequences"

	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
)

// StellarChainFamilyAdapter implements ccvadapters.ChainFamily for CCIP 2.0.
// Stellar does not register deployment/lanes.LaneAdapter: lane wiring is done
// via DeployContractsForSelector / ConfigureChainsForLanesFromTopology; the
// ConfigureChainForLanes hook applies committee verifier signature quorums
// (sequences.StellarConfigureChainForLanes). Legacy lanes.ConnectChains is
// unsupported for Stellar unless a LaneAdapter is reintroduced.
type StellarChainFamilyAdapter struct {
	// readOwner is a seam over the ownership read used by
	// SetOffRampSourceOnRamps, so tests can fake the owner without an RPC; nil
	// uses ownership.ContractOwner. The globally registered instance is the
	// zero value, which uses the real read.
	readOwner func(ctx context.Context, deps stellardeps.StellarDeps, ref datastore.AddressRef) (string, error)
}

var _ ccvadapters.ChainFamily = (*StellarChainFamilyAdapter)(nil)

// StellarFamilySelector is bytes4(keccak256("CCIP ChainFamilySelector Stellar")).
// Proper-case family name per the Canton precedent (chainlink-canton
// CantonFamilySelector; acronyms are all-caps: EVM/SVM/SUI). Remote FeeQuoter
// family allowlists (e.g. chainlink-ccip-solana) must register it in lockstep.
var StellarFamilySelector = [4]byte{0xd0, 0xa8, 0xe8, 0x22}

func toStellarAddressBytes(ref datastore.AddressRef) ([]byte, error) {
	addr := strings.TrimPrefix(ref.Address, "0x")
	b, err := hex.DecodeString(addr)
	if err != nil {
		return nil, fmt.Errorf("decode stellar hex address %q: %w", ref.Address, err)
	}
	return b, nil
}

// toStellarStrkeyWireBytes returns the ref's address as its ASCII strkey string
// bytes — the destination-side lane-config form (Option B,
// docs/token-receiver-encoding-options.md): receivers, token receivers, dest
// tokens, and the OffRamp bytes stored by a remote OnRamp's DestChainConfig
// (whose length must equal that chain's `addressBytesLength`).
func toStellarStrkeyWireBytes(ref datastore.AddressRef) ([]byte, error) {
	strkey, err := scval.HexToContractStrkey(ref.Address)
	if err != nil {
		return nil, fmt.Errorf("convert %s to contract strkey: %w", ref.Address, err)
	}
	return []byte(strkey), nil
}

// GetOnRampAddress returns the OnRamp address the way the Stellar OnRamp puts
// it on the wire: a full 40-byte Address::to_xdr envelope (onramp lib.rs
// `forward_from_router` populates the message's onramp_address with it). A
// destination OffRamp whitelists the onramp by hashing those exact message
// bytes, so the raw 32-byte contract ID would never match. Callers that need
// to invoke the contract decode it out via scval.ContractIDFromWireBytes.
func (a *StellarChainFamilyAdapter) GetOnRampAddress(ds datastore.DataStore, chainSelector uint64) ([]byte, error) {
	return datastore_utils.FindAndFormatRef(ds, stellarccip.OnRampDatastoreRef().PartialAddressRef(), chainSelector, toStellarOnRampWireBytes)
}

func toStellarOnRampWireBytes(ref datastore.AddressRef) ([]byte, error) {
	raw, err := toStellarAddressBytes(ref)
	if err != nil {
		return nil, err
	}
	return scval.ContractAddressWireBytes(raw)
}

// GetOffRampAddress returns the OffRamp address in the destination-side
// lane-config form: its ASCII strkey string bytes (Option B). A remote OnRamp's
// DestChainConfig stores these bytes as `offRamp` and enforces
// `len(offRamp) == addressBytesLength` (EVM OnRamp applyDestChainConfigUpdates),
// so this must match GetAddressBytesLength. Local callers that need the raw
// 32-byte id (e.g. to build a strkey for invocation) use GetOffRampRawAddress.
func (a *StellarChainFamilyAdapter) GetOffRampAddress(ds datastore.DataStore, chainSelector uint64) ([]byte, error) {
	return datastore_utils.FindAndFormatRef(ds, stellarccip.OffRampDatastoreRef().PartialAddressRef(), chainSelector, toStellarStrkeyWireBytes)
}

// GetOffRampRawAddress returns the OffRamp's raw 32-byte contract id — the
// source-side/datastore form, for local callers that convert to a strkey
// themselves (e.g. sequences that invoke the contract).
func (a *StellarChainFamilyAdapter) GetOffRampRawAddress(ds datastore.DataStore, chainSelector uint64) ([]byte, error) {
	return datastore_utils.FindAndFormatRef(ds, stellarccip.OffRampDatastoreRef().PartialAddressRef(), chainSelector, toStellarAddressBytes)
}

func (a *StellarChainFamilyAdapter) GetRouterAddress(ds datastore.DataStore, chainSelector uint64) ([]byte, error) {
	return datastore_utils.FindAndFormatRef(ds, stellarccip.RouterDatastoreRef().PartialAddressRef(), chainSelector, toStellarAddressBytes)
}

func (a *StellarChainFamilyAdapter) GetFQAddress(ds datastore.DataStore, chainSelector uint64) ([]byte, error) {
	return datastore_utils.FindAndFormatRef(ds, stellarccip.FeeQuoterDatastoreRef().PartialAddressRef(), chainSelector, toStellarAddressBytes)
}

// GetFeeQuoterDestChainConfig returns defaults for the legacy lanes package (e.g. connection profile helpers).
func (a *StellarChainFamilyAdapter) GetFeeQuoterDestChainConfig() lanes.FeeQuoterDestChainConfig {
	return lanes.FeeQuoterDestChainConfig{
		IsEnabled:                   true,
		MaxDataBytes:                12_451, // instruction-capped: calibration found 13,613 the largest executing payload under the localnet 100M cap (24,801 fails max-declared)
		MaxPerMsgGasLimit:           4_000_000,
		DestGasOverhead:             350_000,
		DestGasPerPayloadByteBase:   16,
		ChainFamilySelector:         binary.BigEndian.Uint32(StellarFamilySelector[:]),
		DefaultTokenFeeUSDCents:     50,
		DefaultTokenDestGasOverhead: 50_000,
		DefaultTxGasLimit:           200_000,
		NetworkFeeUSDCents:          100,
		V1Params: &lanes.FeeQuoterV1Params{
			MaxNumberOfTokensPerMsg:           10,
			DestGasPerPayloadByteHigh:         40,
			DestGasPerPayloadByteThreshold:    3000,
			DestDataAvailabilityOverheadGas:   100,
			DestGasPerDataAvailabilityByte:    16,
			DestDataAvailabilityMultiplierBps: 1,
			GasMultiplierWeiPerEth:            11e17,
		},
		V2Params: &lanes.FeeQuoterV2Params{
			LinkFeeMultiplierPercent: 90,
			USDPerUnitGas:            big.NewInt(1e6),
		},
	}
}

func (a *StellarChainFamilyAdapter) GetDefaultGasPrice() *big.Int {
	return big.NewInt(1e9)
}

func (a *StellarChainFamilyAdapter) ConfigureChainForLanes() *cldf_ops.Sequence[ccvadapters.ConfigureChainForLanesInput, seq_core.OnChainOutput, cldf_chain.BlockChains] {
	return sequences.StellarConfigureChainForLanes
}

func (a *StellarChainFamilyAdapter) AddressRefToBytes(ref datastore.AddressRef) ([]byte, error) {
	return toStellarAddressBytes(ref)
}

func (a *StellarChainFamilyAdapter) GetTestRouter(ds datastore.DataStore, chainSelector uint64) ([]byte, error) {
	return a.GetRouterAddress(ds, chainSelector)
}

func (a *StellarChainFamilyAdapter) ResolveExecutor(ds datastore.DataStore, chainSelector uint64, qualifier string) (string, error) {
	// ResolveExecutor feeds ConfigureChainForLanesInput's DefaultExecutor and CCV
	// lists, which the stellar sequence consumes as strkey contract IDs; convert
	// the datastore's 0x-hex address so callers get a usable C… form. The
	// sequence's localContractStrkey still tolerates 0x-hex for other callers.
	toAddress := func(ref datastore.AddressRef) (string, error) { return scval.HexToContractStrkey(ref.Address) }
	return datastore_utils.FindAndFormatRef(ds, stellarccip.ExecutorProxyDatastoreRef(qualifier).PartialAddressRef(), chainSelector, toAddress)
}

func (a *StellarChainFamilyAdapter) GetAddressBytesLength() uint8 {
	// Destination-side Stellar addresses are ASCII strkeys (Option B); see
	// StellarStrkeyAddressByteLen. The raw 32-byte id remains the source-side
	// and datastore form.
	return stellarccip.StellarStrkeyAddressByteLen
}

func (a *StellarChainFamilyAdapter) GetChainFamilySelector() [4]byte {
	return StellarFamilySelector
}

func (a *StellarChainFamilyAdapter) GetDefaultFeeQuoterDestChainConfig(
	_, _ uint64, chainFamilySelector [4]byte,
) ccvadapters.FeeQuoterDestChainConfigOverrides {
	// FeeQuoterDestChainConfigOverrides uses pointer fields so a nil means "leave the
	// existing on-chain value alone". These are Stellar's defaults, so every field is set.
	// The caller passes the destination's family selector; fall back to Stellar's own when
	// it is unset so a zero-value call still produces a usable config.
	if chainFamilySelector == ([4]byte{}) {
		chainFamilySelector = StellarFamilySelector
	}
	return ccvadapters.FeeQuoterDestChainConfigOverrides{
		IsEnabled:                   ptr(true),
		MaxDataBytes:                ptr(uint32(12_451)), // instruction-capped: calibration found 13,613 the largest executing payload under the localnet 100M cap (24,801 fails max-declared)
		MaxPerMsgGasLimit:           ptr(uint32(4_000_000)),
		DestGasOverhead:             ptr(uint32(350_000)),
		DestGasPerPayloadByteBase:   ptr(uint8(16)),
		ChainFamilySelector:         chainFamilySelector,
		DefaultTokenFeeUSDCents:     ptr(uint16(50)),
		DefaultTokenDestGasOverhead: ptr(uint32(50_000)),
		DefaultTxGasLimit:           ptr(uint32(200_000)),
		NetworkFeeUSDCents:          ptr(uint16(100)),
		LinkFeeMultiplierPercent:    ptr(uint8(90)),
		USDPerUnitGas:               big.NewInt(1e6),
	}
}

func (a *StellarChainFamilyAdapter) GetDefaultRemoteChainConfig(_, _ uint64) ccvadapters.RemoteChainDefaults {
	return ccvadapters.RemoteChainDefaults{
		AllowTrafficFrom:          true,
		ExecutorDestChainConfig:   ccvadapters.ExecutorDestChainConfig{USDCentsFee: 0, Enabled: true},
		BaseExecutionGasCost:      175_000,
		TokenReceiverAllowed:      false,
		MessageNetworkFeeUSDCents: 10,
		TokenNetworkFeeUSDCents:   25,
	}
}

func (a *StellarChainFamilyAdapter) GetDefaultCommitteeVerifierRemoteChainConfig() ccvadapters.CommitteeVerifierRemoteChainDefaults {
	return ccvadapters.CommitteeVerifierRemoteChainDefaults{
		AllowlistEnabled:   false,
		FeeUSDCents:        0,
		GasForVerification: 60_000,
		PayloadSizeBytes:   390,
	}
}

func (a *StellarChainFamilyAdapter) GetDefaultFinalityConfig() finality.Config {
	return finality.Config{
		WaitForFinality: true,
		WaitForSafe:     true,
		BlockDepth:      1,
	}
}

// ValidateNOPsTopology accepts any NOP count for Stellar.
//
// The EVM adapter enforces a production floor (minProductionChainNOPs). Stellar has no such
// requirement agreed yet, and the devenv runs far fewer NOPs than EVM's floor, so copying that
// constant would fail every local and CI environment. Revisit when Stellar has a production
// committee-size policy.
func (a *StellarChainFamilyAdapter) ValidateNOPsTopology(_ string, _ int) error {
	return nil
}

// ptr returns a pointer to v, for the pointer-valued override fields above.
func ptr[T any](v T) *T { return &v }
