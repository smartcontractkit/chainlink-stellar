package accessors

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sort"

	"github.com/smartcontractkit/chainlink-ccv/pkg/chainaccess"
	"github.com/smartcontractkit/chainlink-ccv/protocol"
	protocolrpc "github.com/stellar/go-stellar-sdk/protocols/rpc"
	"github.com/stellar/go-stellar-sdk/xdr"

	"github.com/smartcontractkit/chainlink-stellar/ccv/common"
	"github.com/smartcontractkit/chainlink-stellar/ccv/common/events_fetcher"
	destinationreader "github.com/smartcontractkit/chainlink-stellar/ccv/destination_reader"
)

var _ chainaccess.GasPriceReader = (*gasPriceReader)(nil)

// maxNativeTokenDecimals mirrors pricereader.MaxNativeTokenDecimals (the EVM
// package is not importable from here): 10^(36-decimals) must be whole.
const maxNativeTokenDecimals = 36

// nativeGasPrecision is the precision of protocol.WholeNativeTokenPerGasUnit.
const nativeGasPrecision = 36

const (
	// measuredWindowLedgers bounds how far back the measured cost source
	// looks for executor transactions (~200 ledgers ≈ 17 min at ~5s each).
	measuredWindowLedgers = 200
	// minMeasuredTxs is the smallest executor-tx sample that overrides the
	// fallback formula; below it the sample is too noisy to price from.
	minMeasuredTxs = 5
	// maxMeasuredTxs caps the getTransaction calls of one GetGasPrice call.
	maxMeasuredTxs = 64
)

// gasRPCClient is the RPC surface the reader needs; the shared rpclimit-
// wrapped *rpcclient.Client satisfies it (and eventsfetcher.Client).
type gasRPCClient interface {
	GetFeeStats(ctx context.Context) (protocolrpc.GetFeeStatsResponse, error)
	GetEvents(ctx context.Context, req protocolrpc.GetEventsRequest) (protocolrpc.GetEventsResponse, error)
	GetTransaction(ctx context.Context, req protocolrpc.GetTransactionRequest) (protocolrpc.GetTransactionResponse, error)
}

type gasPriceReader struct {
	client         gasRPCClient
	nativeDecimals uint8
	cfg            common.ResolvedPricerConfig
}

// newGasPriceReader builds a gas price reader. cfg must be resolved
// (PricerConfig.Resolved); the constructor does not call the chain.
func newGasPriceReader(client gasRPCClient, nativeDecimals uint8, cfg common.ResolvedPricerConfig) (*gasPriceReader, error) {
	if client == nil {
		return nil, errors.New("rpc client is nil")
	}
	if nativeDecimals > maxNativeTokenDecimals {
		return nil, fmt.Errorf("native decimals %d exceeds %d", nativeDecimals, maxNativeTokenDecimals)
	}
	if cfg.GasUnitsPerTx == 0 || cfg.SafetyFactorPercent == 0 {
		return nil, errors.New("pricer config is not resolved: gas_units_per_tx and safety_factor_percent must be > 0")
	}
	return &gasPriceReader{client: client, nativeDecimals: nativeDecimals, cfg: cfg}, nil
}

// GetGasPrice returns the gas price in whole native tokens per gas unit with
// 1e36 precision. DAFee is nil: Stellar has no data-availability fee. The
// per-message cost comes from the measured source when enough recent executor
// transactions exist, else the getFeeStats percentile plus the resource-fee
// addend; the safety factor then scales it (110 = +10%).
func (r *gasPriceReader) GetGasPrice(ctx context.Context) (protocol.NativeGasPrice, error) {
	stats, err := r.client.GetFeeStats(ctx)
	if err != nil {
		return protocol.NativeGasPrice{}, fmt.Errorf("read fee stats: %w", err)
	}
	perMsg, err := r.perMessageCost(ctx, stats)
	if err != nil {
		return protocol.NativeGasPrice{}, err
	}
	if perMsg.Sign() <= 0 {
		return protocol.NativeGasPrice{}, fmt.Errorf("computed a non-positive per-message cost %s stroops", perMsg)
	}
	num := new(big.Int).Mul(perMsg, big.NewInt(int64(r.cfg.SafetyFactorPercent)))
	num.Mul(num, pow10(nativeGasPrecision-int(r.nativeDecimals)))
	den := new(big.Int).Mul(new(big.Int).SetUint64(r.cfg.GasUnitsPerTx), big.NewInt(100))
	return protocol.NativeGasPrice{
		ExecutionFee: (*protocol.WholeNativeTokenPerGasUnit)(ceilDiv(num, den)),
		DAFee:        nil,
	}, nil
}

// perMessageCost resolves the stroops one executed message costs: the
// measured source when it yields enough samples, else the getFeeStats
// percentile plus the calibrated resource-fee addend.
func (r *gasPriceReader) perMessageCost(ctx context.Context, stats protocolrpc.GetFeeStatsResponse) (*big.Int, error) {
	if r.cfg.OffRampContractID != "" {
		measured, ok, err := r.measuredPerMessageCost(ctx, stats.LatestLedger)
		// A cancelled or expired context must never become a fallback price.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("measured cost source: %w", ctxErr)
		}
		if err == nil && ok {
			return measured, nil
		}
		// Non-context measured-source RPC failures degrade to the fallback.
	}
	if r.cfg.ResourceFeeStroops == 0 {
		return nil, errors.New("refusing to publish an inclusion-only price: [pricer] resource_fee_stroops is 0 and no measured exec costs are available")
	}
	inclusion, err := inclusionPercentile(stats.SorobanInclusionFee, r.cfg.InclusionFeePercentile)
	if err != nil {
		return nil, err
	}
	return new(big.Int).Add(inclusion, new(big.Int).SetUint64(r.cfg.ResourceFeeStroops)), nil
}

// measuredPerMessageCost reads what executing messages actually cost: it
// counts ExecutionStateChanged events per executor transaction in a recent
// ledger window, divides each successful transaction's charged fee by its
// message count, and returns the nearest-rank P90 of the per-message costs.
// ok is false when the sample is below minMeasuredTxs.
func (r *gasPriceReader) measuredPerMessageCost(ctx context.Context, latestLedger uint32) (*big.Int, bool, error) {
	filter, err := eventsfetcher.ContractTopicFilter(r.cfg.OffRampContractID, destinationreader.ExecutionStateChangedEventTopic)
	if err != nil {
		return nil, false, fmt.Errorf("build execution event filter: %w", err)
	}
	from := uint32(1)
	if latestLedger > measuredWindowLedgers {
		from = latestLedger - measuredWindowLedgers + 1
	}
	res, err := eventsfetcher.FetchRange(ctx, r.client, []protocolrpc.EventFilter{filter}, from, latestLedger, eventsfetcher.Options{})
	if err != nil {
		return nil, false, fmt.Errorf("fetch execution events in ledgers [%d, %d]: %w", from, latestLedger, err)
	}
	// Events come in ascending position order, so the unique tx hashes do too.
	counts := make(map[string]int, len(res.Events))
	order := make([]string, 0, len(res.Events))
	for _, e := range res.Events {
		if _, seen := counts[e.TransactionHash]; !seen {
			order = append(order, e.TransactionHash)
		}
		counts[e.TransactionHash]++
	}
	if len(order) > maxMeasuredTxs {
		order = order[len(order)-maxMeasuredTxs:]
	}
	samples := make([]*big.Int, 0, len(order))
	for _, hash := range order {
		fee, ok, err := r.txSuccessFee(ctx, hash)
		if err != nil || !ok || fee.Sign() <= 0 {
			continue // failed, unknown or zero-fee txs do not price execution
		}
		samples = append(samples, ceilDiv(fee, big.NewInt(int64(counts[hash]))))
	}
	if len(samples) < minMeasuredTxs {
		return nil, false, nil
	}
	sort.Slice(samples, func(i, j int) bool { return samples[i].Cmp(samples[j]) < 0 })
	// Nearest-rank P90: the ceil(90n/100)-th smallest sample.
	rank := (90*len(samples) + 99) / 100
	return samples[rank-1], true, nil
}

// txSuccessFee returns the fee the network charged for a successful
// transaction, from its on-chain result.
func (r *gasPriceReader) txSuccessFee(ctx context.Context, hash string) (*big.Int, bool, error) {
	resp, err := r.client.GetTransaction(ctx, protocolrpc.GetTransactionRequest{Hash: hash})
	if err != nil {
		return nil, false, fmt.Errorf("get transaction %s: %w", hash, err)
	}
	if resp.Status != protocolrpc.TransactionStatusSuccess || resp.ResultXDR == "" {
		return nil, false, nil
	}
	var txResult xdr.TransactionResult
	if err := xdr.SafeUnmarshalBase64(resp.ResultXDR, &txResult); err != nil {
		return nil, false, fmt.Errorf("decode result of transaction %s: %w", hash, err)
	}
	return big.NewInt(int64(txResult.FeeCharged)), true, nil
}

// inclusionPercentile picks the configured percentile of the charged Soroban
// inclusion fees.
func inclusionPercentile(d protocolrpc.FeeDistribution, percentile string) (*big.Int, error) {
	var v uint64
	switch percentile {
	case "P50":
		v = d.P50
	case "P90":
		v = d.P90
	case "P99":
		v = d.P99
	default:
		return nil, fmt.Errorf("unknown inclusion fee percentile %q", percentile)
	}
	return new(big.Int).SetUint64(v), nil
}

// ceilDiv returns ceil(a/b) for non-negative a and positive b.
func ceilDiv(a, b *big.Int) *big.Int {
	q, rem := new(big.Int).QuoRem(a, b, new(big.Int))
	if rem.Sign() > 0 {
		q.Add(q, big.NewInt(1))
	}
	return q
}
