package accessors

import (
	"context"
	"errors"
	"math/big"
	"testing"

	protocolrpc "github.com/stellar/go-stellar-sdk/protocols/rpc"
	"github.com/stellar/go-stellar-sdk/strkey"
	"github.com/stellar/go-stellar-sdk/xdr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
	"github.com/smartcontractkit/chainlink-stellar/ccv/common"
	"github.com/smartcontractkit/chainlink-stellar/ccv/common/events_fetcher/eventsfetchertest"
	destinationreader "github.com/smartcontractkit/chainlink-stellar/ccv/destination_reader"
)

// fakeGasRPC adds getFeeStats and getTransaction to the in-memory getEvents
// double; every seeded event matches the filter (FakeRPC semantics).
type fakeGasRPC struct {
	*eventsfetchertest.FakeRPC
	feeStats    protocolrpc.GetFeeStatsResponse
	feeStatsErr error
	txs         map[string]protocolrpc.GetTransactionResponse
	txErrs      map[string]error
}

func (f *fakeGasRPC) GetFeeStats(context.Context) (protocolrpc.GetFeeStatsResponse, error) {
	return f.feeStats, f.feeStatsErr
}

func (f *fakeGasRPC) GetTransaction(_ context.Context, req protocolrpc.GetTransactionRequest) (protocolrpc.GetTransactionResponse, error) {
	if err := f.txErrs[req.Hash]; err != nil {
		return protocolrpc.GetTransactionResponse{}, err
	}
	return f.txs[req.Hash], nil // zero value has status NOT_FOUND
}

func successTx(t *testing.T, fee int64) protocolrpc.GetTransactionResponse {
	t.Helper()
	inner, err := xdr.NewTransactionResultResult(xdr.TransactionResultCodeTxSuccess, []xdr.OperationResult{})
	require.NoError(t, err)
	res := xdr.TransactionResult{FeeCharged: xdr.Int64(fee), Result: inner}
	b64, err := xdr.MarshalBase64(res)
	require.NoError(t, err)
	return protocolrpc.GetTransactionResponse{
		TransactionDetails: protocolrpc.TransactionDetails{
			Status:    protocolrpc.TransactionStatusSuccess,
			ResultXDR: b64,
		},
	}
}

func failedTx() protocolrpc.GetTransactionResponse {
	return protocolrpc.GetTransactionResponse{
		TransactionDetails: protocolrpc.TransactionDetails{
			Status: protocolrpc.TransactionStatusFailed,
		},
	}
}

func defaultFeeStats() protocolrpc.GetFeeStatsResponse {
	return protocolrpc.GetFeeStatsResponse{
		SorobanInclusionFee: protocolrpc.FeeDistribution{P50: 100, P90: 200, P99: 300},
		LatestLedger:        1000,
	}
}

func newGasReader(t *testing.T, client gasRPCClient, mutate func(*common.ResolvedPricerConfig)) *gasPriceReader {
	t.Helper()
	cfg, err := (&common.PricerConfig{}).Resolved()
	require.NoError(t, err)
	// Fallback expectations need a calibrated resource fee: resource 0 is
	// refused (inclusion-only underpricing).
	cfg.ResourceFeeStroops = 100_000
	if mutate != nil {
		mutate(&cfg)
	}
	r, err := newGasPriceReader(client, 7, cfg)
	require.NoError(t, err)
	return r
}

// fallbackPrice computes the expected price with an independent ceil
// formulation: (num + den - 1) / den for perMsg × safety × 10^29 / (gasUnits × 100).
func fallbackPrice(perMsg uint64, cfg common.ResolvedPricerConfig) *big.Int {
	num := new(big.Int).Mul(new(big.Int).SetUint64(perMsg), big.NewInt(int64(cfg.SafetyFactorPercent)))
	num.Mul(num, new(big.Int).Exp(big.NewInt(10), big.NewInt(29), nil))
	den := new(big.Int).Mul(new(big.Int).SetUint64(cfg.GasUnitsPerTx), big.NewInt(100))
	return new(big.Int).Div(new(big.Int).Add(num, new(big.Int).Sub(den, big.NewInt(1))), den)
}

func TestGetGasPriceFallback(t *testing.T) {
	client := &fakeGasRPC{FakeRPC: eventsfetchertest.New(1, 1000), feeStats: defaultFeeStats(), txs: map[string]protocolrpc.GetTransactionResponse{}}
	base := common.ResolvedPricerConfig{GasUnitsPerTx: 550_000, SafetyFactorPercent: 110}

	t.Run("calibrated fallback: P90 + 100k resource, x1.10, 550k units", func(t *testing.T) {
		r := newGasReader(t, client, nil)
		got, err := r.GetGasPrice(context.Background())
		require.NoError(t, err)
		// (200 + 100_000) × 110 × 10^29 / (550_000 × 100).
		assert.Equal(t, fallbackPrice(100_200, base), got.ExecutionFee.ToInt())
		assert.Nil(t, got.DAFee)
	})

	t.Run("resource fee addend", func(t *testing.T) {
		r := newGasReader(t, client, func(c *common.ResolvedPricerConfig) { c.ResourceFeeStroops = 200_000 })
		got, err := r.GetGasPrice(context.Background())
		require.NoError(t, err)
		assert.Equal(t, fallbackPrice(200_200, base), got.ExecutionFee.ToInt())
	})

	t.Run("percentile knob", func(t *testing.T) {
		for _, tt := range []struct {
			percentile string
			perMsg     uint64
		}{{"P50", 100_100}, {"P99", 100_300}} {
			r := newGasReader(t, client, func(c *common.ResolvedPricerConfig) { c.InclusionFeePercentile = tt.percentile })
			got, err := r.GetGasPrice(context.Background())
			require.NoError(t, err)
			assert.Equal(t, fallbackPrice(tt.perMsg, base), got.ExecutionFee.ToInt(), tt.percentile)
		}
	})

	t.Run("rounds up when not divisible", func(t *testing.T) {
		r := newGasReader(t, client, func(c *common.ResolvedPricerConfig) { c.GasUnitsPerTx = 7 })
		got, err := r.GetGasPrice(context.Background())
		require.NoError(t, err)
		want := fallbackPrice(100_200, common.ResolvedPricerConfig{GasUnitsPerTx: 7, SafetyFactorPercent: 110})
		assert.Equal(t, want, got.ExecutionFee.ToInt())
	})

	t.Run("native decimals other than 7", func(t *testing.T) {
		cfg, err := (&common.PricerConfig{}).Resolved()
		require.NoError(t, err)
		cfg.ResourceFeeStroops = 100_000
		r, err := newGasPriceReader(client, 8, cfg)
		require.NoError(t, err)
		got, err := r.GetGasPrice(context.Background())
		require.NoError(t, err)
		// scale 10^28: (200 + 100_000) × 110 × 10^28 / (550_000 × 100) = 2.004 × 10^27.
		assert.Equal(t, new(big.Int).Mul(big.NewInt(2004), new(big.Int).Exp(big.NewInt(10), big.NewInt(24), nil)), got.ExecutionFee.ToInt())
	})
}

func TestGetGasPriceMeasuredSource(t *testing.T) {
	offRamp := testStrkey(t, strkey.VersionByteContract, 9)
	client := &fakeGasRPC{
		FakeRPC:   eventsfetchertest.New(1, 1000),
		feeStats:  defaultFeeStats(),
		txs:       map[string]protocolrpc.GetTransactionResponse{},
		txErrs:    map[string]error{},
	}
	// Six successful txs (one failed, one of which spans ledgers within its
	// tx) over ledgers 950-999, well inside the 200-ledger window.
	client.Add(
		eventsfetchertest.Event(950, 1, 0, 0, "tx1"),
		eventsfetchertest.Event(950, 1, 0, 1, "tx1"),
		eventsfetchertest.Event(950, 1, 0, 2, "tx1"), // 3 msgs
		eventsfetchertest.Event(960, 1, 0, 0, "tx2"),
		eventsfetchertest.Event(960, 1, 0, 1, "tx2"), // 2 msgs
		eventsfetchertest.Event(970, 1, 0, 0, "tx3"), // 1 msg
		eventsfetchertest.Event(980, 1, 0, 0, "tx4"), // 1 msg
		eventsfetchertest.Event(990, 1, 0, 0, "tx5"),
		eventsfetchertest.Event(990, 1, 0, 1, "tx5"), // 2 msgs
		eventsfetchertest.Event(999, 1, 0, 0, "tx6"), // 1 msg
		eventsfetchertest.Event(995, 1, 0, 0, "tx7"), // failed, excluded
	)
	client.txs["tx1"] = successTx(t, 300_000) // 100_000 / msg
	client.txs["tx2"] = successTx(t, 200_000) // 100_000 / msg
	client.txs["tx3"] = successTx(t, 150_000)
	client.txs["tx4"] = successTx(t, 90_000)
	client.txs["tx5"] = successTx(t, 220_000) // 110_000 / msg
	client.txs["tx6"] = successTx(t, 120_000)
	client.txs["tx7"] = failedTx()

	r := newGasReader(t, client, func(c *common.ResolvedPricerConfig) { c.OffRampContractID = offRamp })
	got, err := r.GetGasPrice(context.Background())
	require.NoError(t, err)
	// Samples 90k..150k, P90 nearest-rank over 6 = 150_000;
	// 150_000 × 110 × 10^29 / (550_000 × 100) = 3 × 10^28.
	assert.Equal(t, new(big.Int).Mul(big.NewInt(3), big.NewInt(0).Exp(big.NewInt(10), big.NewInt(28), nil)), got.ExecutionFee.ToInt())
	assert.Nil(t, got.DAFee)

	// The event fetch filters on the OffRamp and the execution topic, within
	// the 200-ledger window ending at the fee-stats ledger.
	reqs := client.Requests()
	require.NotEmpty(t, reqs)
	require.Len(t, reqs[0].Filters, 1)
	assert.Equal(t, []string{offRamp}, reqs[0].Filters[0].ContractIDs)
	require.NotEmpty(t, reqs[0].Filters[0].Topics)
	wantTopic, err := scval.SymbolToScValView(destinationreader.ExecutionStateChangedEventTopic)
	require.NoError(t, err)
	assert.Equal(t, wantTopic, reqs[0].Filters[0].Topics[0][0].ScVal)
	assert.Equal(t, uint32(1000-200+1), reqs[0].StartLedger)
}

func TestGetGasPriceMeasuredFallsBack(t *testing.T) {
	offRamp := testStrkey(t, strkey.VersionByteContract, 9)

	newClient := func() *fakeGasRPC {
		return &fakeGasRPC{
			FakeRPC:  eventsfetchertest.New(1, 1000),
			feeStats: defaultFeeStats(),
			txs:      map[string]protocolrpc.GetTransactionResponse{},
			txErrs:   map[string]error{},
		}
	}
	fallback := fallbackPrice(100_200, common.ResolvedPricerConfig{GasUnitsPerTx: 550_000, SafetyFactorPercent: 110})

	t.Run("too few executor txs", func(t *testing.T) {
		client := newClient()
		client.Add(
			eventsfetchertest.Event(950, 1, 0, 0, "tx1"),
			eventsfetchertest.Event(950, 1, 0, 1, "tx1"),
			eventsfetchertest.Event(950, 1, 0, 2, "tx1"),
			eventsfetchertest.Event(960, 1, 0, 0, "tx2"),
			eventsfetchertest.Event(960, 1, 0, 1, "tx2"),
		)
		client.txs["tx1"] = successTx(t, 300_000)
		client.txs["tx2"] = successTx(t, 999_999_999)

		got, err := newGasReader(t, client, func(c *common.ResolvedPricerConfig) { c.OffRampContractID = offRamp }).GetGasPrice(context.Background())
		require.NoError(t, err)
		assert.Equal(t, fallback, got.ExecutionFee.ToInt())
	})

	t.Run("getEvents error", func(t *testing.T) {
		client := newClient()
		client.Override = func(_ int, _ protocolrpc.GetEventsRequest) (protocolrpc.GetEventsResponse, error, bool) {
			return protocolrpc.GetEventsResponse{}, errors.New("boom"), true
		}
		got, err := newGasReader(t, client, func(c *common.ResolvedPricerConfig) { c.OffRampContractID = offRamp }).GetGasPrice(context.Background())
		require.NoError(t, err)
		assert.Equal(t, fallback, got.ExecutionFee.ToInt())
	})

	t.Run("getTransaction errors for every tx", func(t *testing.T) {
		client := newClient()
		for i := 0; i < 6; i++ {
			hash := "tx" + string(rune('1'+i))
			client.Add(eventsfetchertest.Event(950+uint32(i), 1, 0, 0, hash))
			client.txErrs[hash] = errors.New("boom")
		}
		got, err := newGasReader(t, client, func(c *common.ResolvedPricerConfig) { c.OffRampContractID = offRamp }).GetGasPrice(context.Background())
		require.NoError(t, err)
		assert.Equal(t, fallback, got.ExecutionFee.ToInt())
	})
}

func TestGetGasPriceWithoutOffRampNeverFetchesEvents(t *testing.T) {
	client := &fakeGasRPC{FakeRPC: eventsfetchertest.New(1, 1000), feeStats: defaultFeeStats(), txs: map[string]protocolrpc.GetTransactionResponse{}}
	got, err := newGasReader(t, client, nil).GetGasPrice(context.Background())
	require.NoError(t, err)
	assert.Equal(t, fallbackPrice(100_200, common.ResolvedPricerConfig{GasUnitsPerTx: 550_000, SafetyFactorPercent: 110}), got.ExecutionFee.ToInt())
	assert.Empty(t, client.Requests(), "no getEvents call without an OffRamp configured")
}

func TestGetGasPriceRefusesInclusionOnlyFallback(t *testing.T) {
	offRamp := testStrkey(t, strkey.VersionByteContract, 9)
	noResource := func(c *common.ResolvedPricerConfig) { c.ResourceFeeStroops = 0 }

	t.Run("no offramp configured", func(t *testing.T) {
		client := &fakeGasRPC{FakeRPC: eventsfetchertest.New(1, 1000), feeStats: defaultFeeStats(), txs: map[string]protocolrpc.GetTransactionResponse{}}
		_, err := newGasReader(t, client, noResource).GetGasPrice(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "inclusion-only")
	})

	t.Run("measured source unavailable", func(t *testing.T) {
		client := &fakeGasRPC{FakeRPC: eventsfetchertest.New(1, 1000), feeStats: defaultFeeStats(), txs: map[string]protocolrpc.GetTransactionResponse{}}
		client.Override = func(_ int, _ protocolrpc.GetEventsRequest) (protocolrpc.GetEventsResponse, error, bool) {
			return protocolrpc.GetEventsResponse{}, errors.New("boom"), true
		}
		_, err := newGasReader(t, client, func(c *common.ResolvedPricerConfig) {
			noResource(c)
			c.OffRampContractID = offRamp
		}).GetGasPrice(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "inclusion-only")
	})
}

func TestGetGasPriceCancelledContextPropagates(t *testing.T) {
	offRamp := testStrkey(t, strkey.VersionByteContract, 9)
	client := &fakeGasRPC{FakeRPC: eventsfetchertest.New(1, 1000), feeStats: defaultFeeStats(), txs: map[string]protocolrpc.GetTransactionResponse{}}
	client.Add(eventsfetchertest.Event(950, 1, 0, 0, "tx1"))

	r := newGasReader(t, client, func(c *common.ResolvedPricerConfig) { c.OffRampContractID = offRamp })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := r.GetGasPrice(ctx)
	require.Error(t, err)
	require.ErrorIs(t, err, context.Canceled)
}

func TestGetGasPriceErrors(t *testing.T) {
	t.Run("fee stats error", func(t *testing.T) {
		client := &fakeGasRPC{FakeRPC: eventsfetchertest.New(1, 1000), feeStatsErr: errors.New("boom"), txs: map[string]protocolrpc.GetTransactionResponse{}}
		_, err := newGasReader(t, client, nil).GetGasPrice(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "read fee stats")
	})
}

func TestNewGasPriceReaderRejectsInvalidArguments(t *testing.T) {
	client := &fakeGasRPC{FakeRPC: eventsfetchertest.New(1, 1000), txs: map[string]protocolrpc.GetTransactionResponse{}}
	cfg, err := (&common.PricerConfig{}).Resolved()
	require.NoError(t, err)

	_, err = newGasPriceReader(nil, 7, cfg)
	require.ErrorContains(t, err, "rpc client is nil")
	_, err = newGasPriceReader(client, 37, cfg)
	require.ErrorContains(t, err, "exceeds 36")
	unresolved := common.ResolvedPricerConfig{SafetyFactorPercent: 110}
	_, err = newGasPriceReader(client, 7, unresolved)
	require.ErrorContains(t, err, "not resolved")
}
