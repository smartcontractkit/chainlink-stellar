package ccip

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"

	chainsel "github.com/smartcontractkit/chain-selectors"
	ccvadapters "github.com/smartcontractkit/chainlink-ccip/deployment/v2_0_0/adapters"
	"github.com/smartcontractkit/chainlink-deployments-framework/datastore"
	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
	"github.com/smartcontractkit/chainlink-stellar/deployment/ccip/stellarutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAddressBytesLength_stellar(t *testing.T) {
	t.Parallel()
	l, err := AddressBytesLength(chainsel.STELLAR_LOCALNET.Selector)
	require.NoError(t, err)
	assert.Equal(t, uint32(StellarAddressByteLen), l)
}

func TestAddressBytesLength_unknownSelector(t *testing.T) {
	t.Parallel()
	_, err := AddressBytesLength(uint64(0))
	require.Error(t, err)
}

// stubSolanaFamily pins the Solana family's 32-byte length without
// implementing the whole ChainFamily surface; only GetAddressBytesLength is
// called on it. Nothing else in this package resolves solana.
type stubSolanaFamily struct {
	ccvadapters.ChainFamily
}

func (stubSolanaFamily) GetAddressBytesLength() uint8 { return 32 }

func TestAddressBytesLength_nonEVMFamilies(t *testing.T) {
	t.Parallel()
	ccvadapters.GetChainFamilyRegistry().RegisterChainFamily(chainsel.FamilySolana, stubSolanaFamily{})

	l, err := AddressBytesLength(chainsel.SOLANA_DEVNET.Selector)
	require.NoError(t, err)
	assert.Equal(t, uint32(32), l, "solana resolves its native length through the family registry")

	// EVM resolves without its adapter package linked in.
	l, err = AddressBytesLength(chainsel.ETHEREUM_TESTNET_SEPOLIA.Selector)
	require.NoError(t, err)
	assert.Equal(t, uint32(20), l)

	// An unregistered non-EVM family errors instead of silently using 20.
	_, err = AddressBytesLength(chainsel.APTOS_TESTNET.Selector)
	require.ErrorContains(t, err, "no chain-family adapter registered")
}

func TestAddressBytesHex_wrongLengthForStellar(t *testing.T) {
	t.Parallel()
	ref := datastore.AddressRef{Address: "0x00"}
	_, err := AddressBytesHex(ref, chainsel.STELLAR_LOCALNET.Selector)
	require.Error(t, err)
}

func TestCanonicalSourceOnRampBytes_stellarWireForm(t *testing.T) {
	t.Parallel()
	sid := stellarutil.MustGenerateMockContractID("lane-canon", "onr")
	hexAddr, err := stellarutil.StrkeyToHex(sid)
	require.NoError(t, err)
	wire, err := CanonicalSourceOnRampBytes(datastore.AddressRef{Address: hexAddr}, chainsel.STELLAR_LOCALNET.Selector)
	require.NoError(t, err)
	// Stellar OnRamps write their own address into messages as a full
	// 40-byte Address::to_xdr envelope; OffRamps whitelist by hashing those
	// bytes, so the canonical form must match them, not the raw contract ID.
	require.Len(t, wire, 40)
	decoded, err := scval.ContractIDFromWireBytes(wire)
	require.NoError(t, err)
	assert.Equal(t, hexAddr, "0x"+hex.EncodeToString(decoded))
}

func TestCanonicalSourceOnRampBytes_evmPadsLeft(t *testing.T) {
	t.Parallel()
	sel := chainsel.ETHEREUM_MAINNET.Selector
	// 20-byte EVM address as hex
	hexAddr := "0x" + strings.Repeat("ab", 20)
	raw, err := CanonicalSourceOnRampBytes(datastore.AddressRef{Address: hexAddr}, sel)
	require.NoError(t, err)
	assert.Len(t, raw, 32)
	assert.Equal(t, byte(0), raw[0])
	assert.Equal(t, byte(0xab), raw[31])
}

func TestAddressBytesLength_evm(t *testing.T) {
	t.Parallel()
	l, err := AddressBytesLength(chainsel.ETHEREUM_MAINNET.Selector)
	require.NoError(t, err)
	assert.Equal(t, uint32(20), l)
}

// stubChainFamily pins one remote family's address handling without
// implementing the whole ChainFamily surface; only GetAddressBytesLength,
// AddressRefToBytes, and GetOnRampAddress are called on it.
type stubChainFamily struct {
	ccvadapters.ChainFamily
	length uint8
	raw    []byte // AddressRefToBytes result
	onRamp []byte // GetOnRampAddress result
}

func (s stubChainFamily) GetAddressBytesLength() uint8 { return s.length }

func (s stubChainFamily) AddressRefToBytes(datastore.AddressRef) ([]byte, error) { return s.raw, nil }

func (s stubChainFamily) GetOnRampAddress(datastore.DataStore, uint64) ([]byte, error) {
	return s.onRamp, nil
}

// The registry keeps the first registration, so every test registers the same
// fixed stub values; a base58-shaped address stands in for the Solana form.
var (
	solanaStub    = stubChainFamily{length: 32, raw: bytes.Repeat([]byte{0x5a}, 32), onRamp: bytes.Repeat([]byte{0x77}, 32)}
	solanaRefAddr = "8sDRAkBJQhF6e5bKuFi3iweCcSoqoGwSFWd2p6yQw2by"
	// aptosStub decodes 32 bytes while declaring 20, to exercise the length check.
	aptosStub = stubChainFamily{length: 20, raw: bytes.Repeat([]byte{0x5a}, 32)}
)

func registerStub(family string, stub stubChainFamily) {
	ccvadapters.GetChainFamilyRegistry().RegisterChainFamily(family, stub)
}

func TestAddressBytesLength_registeredNonEVMFamily(t *testing.T) {
	t.Parallel()
	// A non-EVM family resolves its own length through its chain-family
	// adapter, not the old blanket 20-byte assumption that rejected the
	// 32-byte Solana OnRamp.
	registerStub(chainsel.FamilySolana, solanaStub)
	l, err := AddressBytesLength(chainsel.SOLANA_DEVNET.Selector)
	require.NoError(t, err)
	assert.Equal(t, uint32(32), l)
}

func TestAddressBytesLength_unregisteredNonEVMFamily(t *testing.T) {
	t.Parallel()
	// Assumes no package linked into this test binary registers the sui
	// family; an unregistered family errors instead of falling back to 20.
	_, err := AddressBytesLength(chainsel.SUI_TESTNET.Selector)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no chain-family adapter registered")
}

func TestAddressBytesHex_registeredNonEVMFamily(t *testing.T) {
	t.Parallel()
	registerStub(chainsel.FamilySolana, solanaStub)
	// The registered family owns the decode (base58 for Solana); only the
	// length contract is enforced locally.
	decoded, err := AddressBytesHex(datastore.AddressRef{Address: solanaRefAddr}, chainsel.SOLANA_DEVNET.Selector)
	require.NoError(t, err)
	assert.Equal(t, solanaStub.raw, decoded)
}

func TestAddressBytesHex_adapterLengthMismatch(t *testing.T) {
	t.Parallel()
	registerStub(chainsel.FamilyAptos, aptosStub)
	_, err := AddressBytesHex(datastore.AddressRef{Address: "0x00"}, chainsel.APTOS_TESTNET.Selector)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "expected 20")
}

func TestAddressBytesHex_unregisteredNonEVMFamily(t *testing.T) {
	t.Parallel()
	_, err := AddressBytesHex(datastore.AddressRef{Address: "0x00"}, chainsel.SUI_TESTNET.Selector)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no chain-family adapter registered")
}

func TestCanonicalSourceOnRampBytes_solanaRawPassthrough(t *testing.T) {
	t.Parallel()
	registerStub(chainsel.FamilySolana, solanaStub)
	// The default arm passes the family adapter's decoded raw bytes through;
	// real remote-onramp resolution goes via GetOnRampAddress instead —
	// see TestBuildOffRampSourceConfigs_familyAdapterOnRamp.
	wire, err := CanonicalSourceOnRampBytes(datastore.AddressRef{Address: solanaRefAddr}, chainsel.SOLANA_DEVNET.Selector)
	require.NoError(t, err)
	assert.Equal(t, solanaStub.raw, wire)
}

func TestBuildOffRampSourceConfigs_familyAdapterOnRamp(t *testing.T) {
	t.Parallel()
	registerStub(chainsel.FamilySolana, solanaStub)
	// A non-EVM/non-Stellar remote's onramp wire bytes come from its family
	// adapter's GetOnRampAddress (e.g. Solana's router-derived form), not the
	// datastore ref's raw bytes.
	configs, err := BuildOffRampSourceConfigs(datastore.NewMemoryDataStore().Seal(), []uint64{chainsel.SOLANA_DEVNET.Selector}, "VVR", "ROUTER")
	require.NoError(t, err)
	require.Len(t, configs, 1)
	assert.Equal(t, chainsel.SOLANA_DEVNET.Selector, configs[0].SourceChainSelector)
	assert.Equal(t, [][]byte{solanaStub.onRamp}, configs[0].OnRamps)
}
