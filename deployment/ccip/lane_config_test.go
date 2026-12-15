package ccip

import (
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

// stubChainFamily pins one remote family's address length without
// implementing the whole ChainFamily surface; only GetAddressBytesLength is
// called on it.
type stubChainFamily struct {
	ccvadapters.ChainFamily
	length uint8
}

func (s stubChainFamily) GetAddressBytesLength() uint8 { return s.length }

func TestAddressBytesLength_registeredNonEVMFamily(t *testing.T) {
	t.Parallel()
	// A non-EVM family resolves its own length through its chain-family
	// adapter, not the old blanket 20-byte assumption that rejected the
	// 32-byte Solana OnRamp.
	ccvadapters.GetChainFamilyRegistry().RegisterChainFamily(chainsel.FamilySolana, stubChainFamily{length: 32})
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

func TestCanonicalSourceOnRampBytes_solanaRawPassthrough(t *testing.T) {
	t.Parallel()
	ccvadapters.GetChainFamilyRegistry().RegisterChainFamily(chainsel.FamilySolana, stubChainFamily{length: 32})
	// 32-byte Solana pubkey as hex: the wire form Solana OnRamps write into
	// messages is the raw key, so the canonical form passes it through.
	pubkey := make([]byte, 32)
	for i := range pubkey {
		pubkey[i] = byte(i + 1)
	}
	wire, err := CanonicalSourceOnRampBytes(datastore.AddressRef{Address: "0x" + hex.EncodeToString(pubkey)}, chainsel.SOLANA_DEVNET.Selector)
	require.NoError(t, err)
	assert.Equal(t, pubkey, wire)
}
