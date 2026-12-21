package accessors

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/smartcontractkit/chainlink-ccv/protocol"
	"github.com/stellar/go-stellar-sdk/strkey"
	"github.com/stellar/go-stellar-sdk/xdr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	fqbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/fee_quoter"
	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
	"github.com/smartcontractkit/chainlink-stellar/ccv/common"
	"github.com/smartcontractkit/chainlink-stellar/deployment/operations/operationstest"
)

func testStrkey(t *testing.T, vb strkey.VersionByte, seed byte) string {
	t.Helper()
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = byte(i) + seed
	}
	out, err := strkey.Encode(vb, raw)
	require.NoError(t, err)
	return out
}

func tsPrice(t *testing.T, ts uint64, usd *big.Int) fqbindings.TimestampedPrice {
	t.Helper()
	v, err := scval.U128FromBigInt(usd)
	require.NoError(t, err)
	return fqbindings.TimestampedPrice{Timestamp: ts, Value: v}
}

// stubFQState wires per-(contract, fn) simulate results for one GetFQState
// fixture. get_dest_chain_gas_price is stubbed once for all destinations
// (RecordingInvoker cannot match on args).
func stubFQState(
	t *testing.T, inv *operationstest.RecordingInvoker, fqID string,
	tokens, callers []string, sels []uint64,
	prices []fqbindings.TimestampedPrice, gas fqbindings.TimestampedPrice,
	symbols map[string]string, decimals map[string]uint8,
) {
	t.Helper()
	feeTokens := scval.AddressSliceToScVal(tokens)
	inv.WithSimulateResultForContract(fqID, "get_fee_tokens", &feeTokens)

	selVals := make([]xdr.ScVal, len(sels))
	for i, s := range sels {
		selVals[i] = scval.Uint64ToScVal(s)
	}
	// The reader consumes only the selectors of get_all_dest_configs' tuple.
	allCfgs := scval.VecToScVal([]xdr.ScVal{scval.VecToScVal(selVals), scval.VecToScVal([]xdr.ScVal{})})
	inv.WithSimulateResultForContract(fqID, "get_all_dest_configs", &allCfgs)

	authorized := scval.AddressSliceToScVal(callers)
	inv.WithSimulateResultForContract(fqID, "get_authorized_callers", &authorized)

	priceVals := make([]xdr.ScVal, len(prices))
	for i, p := range prices {
		v, err := p.ToScVal()
		require.NoError(t, err)
		priceVals[i] = v
	}
	pricesVal := scval.VecToScVal(priceVals)
	inv.WithSimulateResultForContract(fqID, "get_token_prices", &pricesVal)

	gasVal, err := gas.ToScVal()
	require.NoError(t, err)
	inv.WithSimulateResultForContract(fqID, "get_dest_chain_gas_price", &gasVal)

	for token, symbol := range symbols {
		v := scval.StringToScVal(symbol)
		inv.WithSimulateResultForContract(token, "symbol", &v)
	}
	for token, d := range decimals {
		v := scval.Uint32ToScVal(uint32(d))
		inv.WithSimulateResultForContract(token, "decimals", &v)
	}
}

// fqFixture is the shared two-token, two-destination setup: LINK (7 decimals,
// $15 → on-chain 15e29) and USDC (6 decimals, $1 → on-chain 1e30), gas at
// $0.01/gas-unit, owner as the sole authorized caller.
type fqFixture struct {
	r        *feeQuoterReader
	inv      *operationstest.RecordingInvoker
	fqID     string
	link     string
	usdc     string
	owner    string
	linkAddr protocol.UnknownAddress
	usdcAddr protocol.UnknownAddress
}

func newFQFixture(t *testing.T, self ...string) *fqFixture {
	t.Helper()
	f := &fqFixture{
		fqID:  testStrkey(t, strkey.VersionByteContract, 1),
		link:  testStrkey(t, strkey.VersionByteContract, 2),
		usdc:  testStrkey(t, strkey.VersionByteContract, 3),
		owner: testStrkey(t, strkey.VersionByteAccountID, 4),
	}
	var err error
	f.linkAddr, err = common.DecodeContractID(f.link)
	require.NoError(t, err)
	f.usdcAddr, err = common.DecodeContractID(f.usdc)
	require.NoError(t, err)

	f.inv = operationstest.NewRecordingInvoker()
	linkOnChain := new(big.Int).Mul(big.NewInt(15), new(big.Int).Exp(big.NewInt(10), big.NewInt(29), nil))
	usdcOnChain := new(big.Int).Exp(big.NewInt(10), big.NewInt(30), nil)
	stubFQState(t, f.inv, f.fqID,
		[]string{f.link, f.usdc},
		[]string{f.owner},
		[]uint64{1001, 1002},
		[]fqbindings.TimestampedPrice{tsPrice(t, 1000, linkOnChain), tsPrice(t, 1000, usdcOnChain)},
		tsPrice(t, 2000, big.NewInt(1e16)),
		map[string]string{f.link: "LINK", f.usdc: "USDC"},
		map[string]uint8{f.link: 7, f.usdc: 6},
	)

	f.r, err = newFeeQuoterReader(f.inv, f.fqID, NewTokenMetadataCache())
	require.NoError(t, err)
	f.r.SetServiceAddresses(self)
	return f
}

func TestGetFQState(t *testing.T) {
	f := newFQFixture(t, testStrkey(t, strkey.VersionByteAccountID, 4))
	state, err := f.r.GetFQState(context.Background())
	require.NoError(t, err)

	require.ElementsMatch(t, []protocol.FeeToken{
		{Address: f.linkAddr, Symbol: "LINK", Decimals: 7},
		{Address: f.usdcAddr, Symbol: "USDC", Decimals: 6},
	}, state.FeeTokens)

	linkPrice := state.FeeTokenPrices[f.linkAddr.String()]
	require.NotNil(t, linkPrice)
	assert.Equal(t, new(big.Int).Mul(big.NewInt(15), big.NewInt(1e18)), linkPrice.Price.ToInt())
	assert.Equal(t, time.Unix(1000, 0), linkPrice.UpdatedAt)
	usdcPrice := state.FeeTokenPrices[f.usdcAddr.String()]
	require.NotNil(t, usdcPrice)
	assert.Equal(t, big.NewInt(1e18), usdcPrice.Price.ToInt())

	assert.Equal(t, []protocol.ChainSelector{1001, 1002}, state.DestinationChains)
	for _, sel := range []protocol.ChainSelector{1001, 1002} {
		gas, ok := state.GasPrices[sel]
		require.True(t, ok, "dest %d", sel)
		assert.Equal(t, big.NewInt(1e16), gas.USDGasPrice.ExecutionFee.ToInt())
		assert.Nil(t, gas.USDGasPrice.DAFee)
		assert.Equal(t, time.Unix(2000, 0), gas.UpdatedAt)
	}

	assert.True(t, state.ServiceIsAuthorized)
}

func TestGetFQStateServiceIsAuthorized(t *testing.T) {
	owner := testStrkey(t, strkey.VersionByteAccountID, 4)
	other := testStrkey(t, strkey.VersionByteAccountID, 5)

	tests := []struct {
		name string
		self []string
		want bool
	}{
		{name: "owner", self: []string{owner}, want: true},
		{name: "one of many keys", self: []string{other, owner}, want: true},
		{name: "other address", self: []string{other}, want: false},
		{name: "no address", self: nil, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFQFixture(t, tt.self...)
			state, err := f.r.GetFQState(context.Background())
			require.NoError(t, err)
			assert.Equal(t, tt.want, state.ServiceIsAuthorized)
		})
	}

	t.Run("address set later", func(t *testing.T) {
		f := newFQFixture(t)
		f.r.SetServiceAddresses([]string{owner})
		state, err := f.r.GetFQState(context.Background())
		require.NoError(t, err)
		assert.True(t, state.ServiceIsAuthorized)
	})
}

func TestGetFQStateCallOrderAndCachesTokenMetadata(t *testing.T) {
	f := newFQFixture(t, testStrkey(t, strkey.VersionByteAccountID, 4))

	_, err := f.r.GetFQState(context.Background())
	require.NoError(t, err)
	fns := recordFns(f.inv.Records())
	// Structure, prices, then metadata of the two uncached tokens.
	require.Equal(t, []string{
		"get_fee_tokens", "get_all_dest_configs", "get_authorized_callers",
		"get_token_prices", "get_dest_chain_gas_price", "get_dest_chain_gas_price",
		"decimals", "symbol", "decimals", "symbol",
	}, fns)
	for _, rec := range f.inv.Records()[6:10] {
		assert.Contains(t, []string{f.link, f.usdc}, rec.ContractID)
	}

	_, err = f.r.GetFQState(context.Background())
	require.NoError(t, err)
	fns = recordFns(f.inv.Records()[10:])
	// Metadata is cached: the second read makes no symbol/decimals calls.
	require.Equal(t, []string{
		"get_fee_tokens", "get_all_dest_configs", "get_authorized_callers",
		"get_token_prices", "get_dest_chain_gas_price", "get_dest_chain_gas_price",
	}, fns)
}

func recordFns(records []operationstest.InvokeRecord) []string {
	out := make([]string, len(records))
	for i, r := range records {
		out[i] = r.Fn
	}
	return out
}

func TestGetFQStateZeroTimestampIsListedButUnpriced(t *testing.T) {
	fqID := testStrkey(t, strkey.VersionByteContract, 1)
	token := testStrkey(t, strkey.VersionByteContract, 2)
	inv := operationstest.NewRecordingInvoker()
	stubFQState(t, inv, fqID,
		[]string{token}, nil, []uint64{1001},
		[]fqbindings.TimestampedPrice{tsPrice(t, 0, new(big.Int).Exp(big.NewInt(10), big.NewInt(29), nil))},
		tsPrice(t, 0, big.NewInt(1e16)),
		map[string]string{token: "LINK"},
		map[string]uint8{token: 7},
	)
	r, err := newFeeQuoterReader(inv, fqID, NewTokenMetadataCache())
	require.NoError(t, err)

	state, err := r.GetFQState(context.Background())
	require.NoError(t, err)
	require.Len(t, state.FeeTokens, 1)
	assert.Empty(t, state.FeeTokenPrices, "unpriced token has no price entry")
	assert.Equal(t, []protocol.ChainSelector{1001}, state.DestinationChains)
	assert.Empty(t, state.GasPrices, "unpriced destination has no gas entry")
}

func TestGetFQStateMetadataFailureFailsTheRead(t *testing.T) {
	f := newFQFixture(t, testStrkey(t, strkey.VersionByteAccountID, 4))
	f.inv.WithSimulateErrorForContract(f.link, "decimals", errors.New("boom"))

	_, err := f.r.GetFQState(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read decimals of fee token")
	assert.Contains(t, err.Error(), "boom")
}

func TestGetFQStateRejectsAccountStrkeyFeeToken(t *testing.T) {
	fqID := testStrkey(t, strkey.VersionByteContract, 1)
	account := testStrkey(t, strkey.VersionByteAccountID, 2)
	inv := operationstest.NewRecordingInvoker()
	stubFQState(t, inv, fqID,
		[]string{account}, nil, nil, nil, tsPrice(t, 0, big.NewInt(1)),
		map[string]string{}, map[string]uint8{},
	)
	r, err := newFeeQuoterReader(inv, fqID, NewTokenMetadataCache())
	require.NoError(t, err)

	_, err = r.GetFQState(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported stellar contract id")
}

func TestGetFQStateErrorPropagation(t *testing.T) {
	t.Run("token prices error", func(t *testing.T) {
		f := newFQFixture(t)
		f.inv.WithSimulateErrorForContract(f.fqID, "get_token_prices", errors.New("boom"))
		_, err := f.r.GetFQState(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "read token prices")
	})

	t.Run("gas price error names the destination", func(t *testing.T) {
		f := newFQFixture(t)
		f.inv.WithSimulateErrorForContract(f.fqID, "get_dest_chain_gas_price", errors.New("boom"))
		_, err := f.r.GetFQState(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "read gas price for dest chain 1001")
	})

	t.Run("price count mismatch", func(t *testing.T) {
		fqID := testStrkey(t, strkey.VersionByteContract, 1)
		tokenA := testStrkey(t, strkey.VersionByteContract, 2)
		tokenB := testStrkey(t, strkey.VersionByteContract, 3)
		inv := operationstest.NewRecordingInvoker()
		stubFQState(t, inv, fqID,
			[]string{tokenA, tokenB}, nil, nil,
			[]fqbindings.TimestampedPrice{tsPrice(t, 1000, new(big.Int).Exp(big.NewInt(10), big.NewInt(29), nil))}, // 1 price for 2 tokens
			tsPrice(t, 0, big.NewInt(1)),
			map[string]string{tokenA: "A", tokenB: "B"},
			map[string]uint8{tokenA: 7, tokenB: 7},
		)
		r, err := newFeeQuoterReader(inv, fqID, NewTokenMetadataCache())
		require.NoError(t, err)
		_, err = r.GetFQState(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "returned 1 token prices for 2 tokens")
	})

	t.Run("authorized callers error", func(t *testing.T) {
		f := newFQFixture(t)
		f.inv.WithSimulateErrorForContract(f.fqID, "get_authorized_callers", errors.New("boom"))
		_, err := f.r.GetFQState(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "read authorized callers")
	})
}

func TestNewFeeQuoterReaderRejectsInvalidArguments(t *testing.T) {
	inv := operationstest.NewRecordingInvoker()
	fqID := testStrkey(t, strkey.VersionByteContract, 1)
	cache := NewTokenMetadataCache()

	_, err := newFeeQuoterReader(nil, fqID, cache)
	require.ErrorContains(t, err, "invoker is nil")
	_, err = newFeeQuoterReader(inv, "", cache)
	require.ErrorContains(t, err, "contract id is empty")
	_, err = newFeeQuoterReader(inv, fqID, nil)
	require.ErrorContains(t, err, "token metadata cache is nil")
}
