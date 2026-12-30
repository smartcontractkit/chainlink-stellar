package accessors

import (
	"context"
	"math/big"
	"testing"

	"github.com/google/uuid"
	protocolrpc "github.com/stellar/go-stellar-sdk/protocols/rpc"
	"github.com/stellar/go-stellar-sdk/strkey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-ccv/protocol"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	commontypes "github.com/smartcontractkit/chainlink-common/pkg/types"

	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
	"github.com/smartcontractkit/chainlink-stellar/ccv/common"
	"github.com/smartcontractkit/chainlink-stellar/ccv/common/events_fetcher/eventsfetchertest"
	"github.com/smartcontractkit/chainlink-stellar/deployment/operations/operationstest"
	"github.com/smartcontractkit/chainlink-stellar/relayer/txm"
)

// fakeTxm captures what the writer submits; it satisfies fqTxm.
type fakeTxm struct {
	enqueued []txmRequest
	err      error
	simulate protocolrpc.SimulateTransactionResponse
	status   map[string]commontypes.TransactionStatus
}

type txmRequest struct{ id, from string }

func (f *fakeTxm) Enqueue(_ context.Context, req txm.TxRequest) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	f.enqueued = append(f.enqueued, txmRequest{id: req.ID, from: req.FromAddress})
	return req.ID, nil
}

func (f *fakeTxm) GetStatus(txID string) (commontypes.TransactionStatus, error) {
	return f.status[txID], nil
}

func (f *fakeTxm) Simulate(context.Context, txm.TxRequest) (protocolrpc.SimulateTransactionResponse, error) {
	return f.simulate, nil
}

// writerToken returns a token strkey and its raw address bytes.
func writerToken(t *testing.T, seed byte) (string, protocol.UnknownAddress) {
	t.Helper()
	token := testStrkey(t, strkey.VersionByteContract, seed)
	raw, err := common.DecodeContractID(token)
	require.NoError(t, err)
	return token, protocol.UnknownAddress(raw)
}

func writerFixture(t *testing.T) (*feeQuoterWriter, *operationstest.RecordingInvoker) {
	t.Helper()
	fqID := testStrkey(t, strkey.VersionByteContract, 1)
	token, _ := writerToken(t, 2)
	inv := operationstest.NewRecordingInvoker()
	dec := scval.Uint32ToScVal(7)
	inv.WithSimulateResultForContract(token, "decimals", &dec)
	rpcClient := &fakeGasRPC{
		FakeRPC:  eventsfetchertest.New(1, 1000),
		feeStats: defaultFeeStats(),
		txs:      map[string]protocolrpc.GetTransactionResponse{},
	}
	w, err := newFeeQuoterWriter(logger.Test(t), fqID, inv, NewTokenMetadataCache(), rpcClient, 7, "P90")
	require.NoError(t, err)
	return w, inv
}

func tokenUpdate(t *testing.T, seed byte, usd *big.Int) protocol.FeeTokenPriceUpdate {
	t.Helper()
	_, addr := writerToken(t, seed)
	return protocol.FeeTokenPriceUpdate{Address: addr, Price: (*protocol.USDPerWholeToken)(usd)}
}

func gasUpdate(sel uint64, exec, da *big.Int) protocol.GasTokenPriceUpdate {
	return protocol.GasTokenPriceUpdate{
		ChainSelector: protocol.ChainSelector(sel),
		USDGasPrice: protocol.USDGasPrice{
			ExecutionFee: (*protocol.USDPerGasUnit)(exec),
			DAFee:        (*protocol.USDPerGasUnit)(da),
		},
	}
}

func TestFeeQuoterWriterLogOnly(t *testing.T) {
	w, _ := writerFixture(t)

	t.Run("builds, logs and returns empty", func(t *testing.T) {
		txID, err := w.UpdatePrices(context.Background(),
			[]protocol.FeeTokenPriceUpdate{tokenUpdate(t, 2, big.NewInt(1e18))},
			[]protocol.GasTokenPriceUpdate{gasUpdate(1001, big.NewInt(1e16), nil)})
		require.NoError(t, err)
		assert.Empty(t, txID)
	})

	t.Run("estimate errors", func(t *testing.T) {
		_, err := w.EstimateUpdateCost(context.Background(), nil, []protocol.GasTokenPriceUpdate{gasUpdate(1001, big.NewInt(1e16), nil)})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no transaction manager")
	})

	t.Run("status errors", func(t *testing.T) {
		_, err := w.GetTransactionStatus(context.Background(), "id")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no transaction manager")
	})

	t.Run("empty input errors", func(t *testing.T) {
		_, err := w.UpdatePrices(context.Background(), nil, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no token and gas price updates")
	})
}

func TestFeeQuoterWriterBuildPriceUpdates(t *testing.T) {
	w, _ := writerFixture(t)

	t.Run("scales token prices by decimals and gas verbatim", func(t *testing.T) {
		got, err := w.buildPriceUpdates(context.Background(),
			[]protocol.FeeTokenPriceUpdate{tokenUpdate(t, 2, big.NewInt(1e18))},
			[]protocol.GasTokenPriceUpdate{gasUpdate(1001, big.NewInt(1e16), nil)})
		require.NoError(t, err)
		require.Len(t, got.TokenPriceUpdates, 1)
		// $1 at 7 decimals: 1e18 × 1e18 / 1e7 = 1e29 on-chain.
		assert.Equal(t, new(big.Int).Exp(big.NewInt(10), big.NewInt(29), nil),
			scval.U128ToBigInt(got.TokenPriceUpdates[0].UsdPerToken))
		require.Len(t, got.GasPriceUpdates, 1)
		assert.EqualValues(t, 1001, got.GasPriceUpdates[0].DestChainSelector)
		assert.Equal(t, big.NewInt(1e16), scval.U128ToBigInt(got.GasPriceUpdates[0].UsdPerUnitGas))
	})

	t.Run("rejects a non-positive token price", func(t *testing.T) {
		_, err := w.buildPriceUpdates(context.Background(),
			[]protocol.FeeTokenPriceUpdate{tokenUpdate(t, 2, big.NewInt(0))}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no positive price")
	})

	t.Run("drops the DA fee and uses the execution fee", func(t *testing.T) {
		got, err := w.buildPriceUpdates(context.Background(), nil,
			[]protocol.GasTokenPriceUpdate{gasUpdate(1001, big.NewInt(1e16), big.NewInt(5e15))})
		require.NoError(t, err)
		require.Len(t, got.GasPriceUpdates, 1)
		assert.Equal(t, big.NewInt(1e16), scval.U128ToBigInt(got.GasPriceUpdates[0].UsdPerUnitGas))
	})

	t.Run("rejects a non-positive execution fee", func(t *testing.T) {
		_, err := w.buildPriceUpdates(context.Background(), nil,
			[]protocol.GasTokenPriceUpdate{gasUpdate(1001, big.NewInt(0), nil)})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no positive execution gas price")
	})

	t.Run("rejects an overflowing token price", func(t *testing.T) {
		huge := new(big.Int).Lsh(big.NewInt(1), 130)
		_, err := w.buildPriceUpdates(context.Background(),
			[]protocol.FeeTokenPriceUpdate{tokenUpdate(t, 2, huge)}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "128-bit limit")
	})

	t.Run("drops unreadable decimals and keeps gas updates", func(t *testing.T) {
		got, err := w.buildPriceUpdates(context.Background(),
			[]protocol.FeeTokenPriceUpdate{tokenUpdate(t, 9, big.NewInt(1e18))},
			[]protocol.GasTokenPriceUpdate{gasUpdate(1001, big.NewInt(1e16), nil)})
		require.NoError(t, err)
		assert.Empty(t, got.TokenPriceUpdates, "unreadable decimals drop the token update")
		require.Len(t, got.GasPriceUpdates, 1)
	})

	t.Run("errors when everything was dropped", func(t *testing.T) {
		_, err := w.buildPriceUpdates(context.Background(),
			[]protocol.FeeTokenPriceUpdate{tokenUpdate(t, 9, big.NewInt(1e18))}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unable to get all token decimals")
	})
}

func TestFeeQuoterWriterKeyed(t *testing.T) {
	w, _ := writerFixture(t)
	from := testStrkey(t, strkey.VersionByteAccountID, 5)
	txmFake := &fakeTxm{status: map[string]commontypes.TransactionStatus{}}
	// Test seam: swap the fake in where SetKeystore will attach the real TXM.
	w.txm = txmFake
	w.fromAddress = from

	t.Run("submits one update_prices op with a uuid key", func(t *testing.T) {
		txID, err := w.UpdatePrices(context.Background(),
			[]protocol.FeeTokenPriceUpdate{tokenUpdate(t, 2, big.NewInt(1e18))},
			[]protocol.GasTokenPriceUpdate{gasUpdate(1001, big.NewInt(1e16), nil)})
		require.NoError(t, err)
		_, err = uuid.Parse(txID)
		require.NoError(t, err, "txID is a uuid")

		require.Len(t, txmFake.enqueued, 1)
		assert.Equal(t, txID, txmFake.enqueued[0].id)
		assert.Equal(t, from, txmFake.enqueued[0].from)
	})

	t.Run("status maps through", func(t *testing.T) {
		txmFake.status["known"] = commontypes.Finalized
		got, err := w.GetTransactionStatus(context.Background(), "known")
		require.NoError(t, err)
		assert.Equal(t, commontypes.Finalized, got)
	})

	t.Run("estimate scales the simulated cost to 1e36", func(t *testing.T) {
		txmFake.simulate = protocolrpc.SimulateTransactionResponse{MinResourceFee: 15000}
		got, err := w.EstimateUpdateCost(context.Background(), nil,
			[]protocol.GasTokenPriceUpdate{gasUpdate(1001, big.NewInt(1e16), nil)})
		require.NoError(t, err)
		// (15000 + P90 200) stroops × 10^29.
		want := new(big.Int).Mul(big.NewInt(15200), new(big.Int).Exp(big.NewInt(10), big.NewInt(29), nil))
		assert.Equal(t, want, got)
	})

	t.Run("estimate rejects a restoration-required simulation", func(t *testing.T) {
		txmFake.simulate = protocolrpc.SimulateTransactionResponse{MinResourceFee: 15000, RestorePreamble: &protocolrpc.RestorePreamble{}}
		_, err := w.EstimateUpdateCost(context.Background(), nil,
			[]protocol.GasTokenPriceUpdate{gasUpdate(1001, big.NewInt(1e16), nil)})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "archived footprint entries must be restored")
	})

	t.Run("enqueue error propagates", func(t *testing.T) {
		failing := &fakeTxm{status: map[string]commontypes.TransactionStatus{}, err: assert.AnError}
		w.txm = failing
		defer func() { w.txm = txmFake }()
		_, err := w.UpdatePrices(context.Background(), nil,
			[]protocol.GasTokenPriceUpdate{gasUpdate(1001, big.NewInt(1e16), nil)})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "enqueue update_prices")
	})
}
