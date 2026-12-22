package accessors

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sync"

	"github.com/google/uuid"
	protocolrpc "github.com/stellar/go-stellar-sdk/protocols/rpc"
	"github.com/stellar/go-stellar-sdk/txnbuild"
	"github.com/stellar/go-stellar-sdk/xdr"

	"github.com/smartcontractkit/chainlink-ccv/pkg/chainaccess"
	"github.com/smartcontractkit/chainlink-ccv/protocol"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	commontypes "github.com/smartcontractkit/chainlink-common/pkg/types"

	"github.com/smartcontractkit/chainlink-stellar/bindings"
	fqbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/fee_quoter"
	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
	"github.com/smartcontractkit/chainlink-stellar/relayer/txm"
)

var _ chainaccess.FeeQuoterWriter = (*feeQuoterWriter)(nil)

// fqTxm is the TXM surface the writer needs; *txm.StellarTxm satisfies it.
type fqTxm interface {
	Enqueue(ctx context.Context, req txm.TxRequest) (string, error)
	GetStatus(transactionID string) (commontypes.TransactionStatus, error)
	Simulate(ctx context.Context, req txm.TxRequest) (protocolrpc.SimulateTransactionResponse, error)
}

// feeQuoterWriter updates a Stellar FeeQuoter's prices. It is log-only until
// a TXM is attached at SetKeystore (EVM parity), and EstimateUpdateCost and
// GetTransactionStatus error in that state.
type feeQuoterWriter struct {
	lggr                logger.Logger
	feeQuoterID         string
	tokens              *TokenMetadataCache
	invoker             bindings.Invoker
	client              gasRPCClient
	nativeDecimals      uint8
	inclusionPercentile string

	mu          sync.Mutex
	txm         fqTxm  // nil = log-only
	fromAddress string // G… of the pricer key
}

func newFeeQuoterWriter(
	lggr logger.Logger,
	feeQuoterID string,
	invoker bindings.Invoker,
	tokens *TokenMetadataCache,
	client gasRPCClient,
	nativeDecimals uint8,
	inclusionPercentile string,
) (*feeQuoterWriter, error) {
	if nativeDecimals > maxNativeTokenDecimals {
		return nil, fmt.Errorf("native token decimals %d exceeds %d", nativeDecimals, maxNativeTokenDecimals)
	}
	return &feeQuoterWriter{
		lggr:                lggr,
		feeQuoterID:         feeQuoterID,
		invoker:             invoker,
		tokens:              tokens,
		client:              client,
		nativeDecimals:      nativeDecimals,
		inclusionPercentile: inclusionPercentile,
	}, nil
}

// attachTxm swaps the log-only writer for the TXM-backed one at SetKeystore.
func (w *feeQuoterWriter) attachTxm(t *txm.StellarTxm, fromAddress string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.txm = t
	w.fromAddress = fromAddress
}

func (w *feeQuoterWriter) txmState() (fqTxm, string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.txm, w.fromAddress
}

// UpdatePrices scales the updates to the on-chain format and submits one
// update_prices transaction to the TXM, returning once it is accepted.
// Without a TXM it only logs.
func (w *feeQuoterWriter) UpdatePrices(ctx context.Context, tokenPrices []protocol.FeeTokenPriceUpdate, gasPrices []protocol.GasTokenPriceUpdate) (string, error) {
	priceUpdates, err := w.buildPriceUpdates(ctx, tokenPrices, gasPrices)
	if err != nil {
		return "", err
	}
	t, from := w.txmState()
	if t == nil {
		w.lggr.Infow("Fee quoter price update not sent, the writer has no transaction manager",
			"feeQuoter", w.feeQuoterID,
			"prices", priceUpdates,
		)
		return "", nil
	}
	return w.send(ctx, t, from, priceUpdates)
}

// GetTransactionStatus returns the TXM's status of a transaction, by the
// idempotency key UpdatePrices logs as "txm key". It errors without a TXM.
func (w *feeQuoterWriter) GetTransactionStatus(_ context.Context, txID string) (commontypes.TransactionStatus, error) {
	t, _ := w.txmState()
	if t == nil {
		return commontypes.Unknown, errors.New("fee quoter writer has no transaction manager")
	}
	return t.GetStatus(txID)
}

// EstimateUpdateCost returns the cost of the update_prices transaction for
// the given updates, in whole native tokens with 1e36 precision. Nothing
// is sent. It errors without a TXM.
func (w *feeQuoterWriter) EstimateUpdateCost(ctx context.Context, tokenPrices []protocol.FeeTokenPriceUpdate, gasPrices []protocol.GasTokenPriceUpdate) (*big.Int, error) {
	t, from := w.txmState()
	if t == nil {
		return nil, errors.New("fee quoter writer has no transaction manager")
	}
	priceUpdates, err := w.buildPriceUpdates(ctx, tokenPrices, gasPrices)
	if err != nil {
		return nil, err
	}
	op, err := w.updatePricesOp(from, priceUpdates)
	if err != nil {
		return nil, err
	}
	resp, err := t.Simulate(ctx, txm.TxRequest{FromAddress: from, Operations: []txnbuild.Operation{op}})
	if err != nil {
		return nil, fmt.Errorf("simulate update_prices: %w", err)
	}
	// A RestorePreamble prices the restore transaction, not the update: its
	// MinResourceFee would be an incomplete estimate (InvokerAdapter parity).
	if resp.RestorePreamble != nil {
		return nil, errors.New("simulate update_prices: archived footprint entries must be restored before an estimate is available")
	}
	stats, err := w.client.GetFeeStats(ctx)
	if err != nil {
		return nil, fmt.Errorf("read fee stats: %w", err)
	}
	inclusion, err := inclusionPercentile(stats.SorobanInclusionFee, w.inclusionPercentile)
	if err != nil {
		return nil, err
	}
	// Stroops to whole native tokens at 1e36: an exact scale, no rounding.
	costStroops := new(big.Int).Add(big.NewInt(resp.MinResourceFee), inclusion)
	return costStroops.Mul(costStroops, pow10(nativeGasPrecision-int(w.nativeDecimals))), nil
}

// buildPriceUpdates validates and scales the updates to the on-chain format:
// token prices to USD × 1e18 per 1e18 smallest units, gas prices to the one
// u128 the FQ stores per destination.
func (w *feeQuoterWriter) buildPriceUpdates(ctx context.Context, tokenPrices []protocol.FeeTokenPriceUpdate, gasPrices []protocol.GasTokenPriceUpdate) (fqbindings.PriceUpdates, error) {
	if len(tokenPrices) == 0 && len(gasPrices) == 0 {
		return fqbindings.PriceUpdates{}, errors.New("no token and gas price updates to be made")
	}
	tokenUpdates := make([]fqbindings.TokenPriceUpdate, 0, len(tokenPrices))
	for _, update := range tokenPrices {
		token, err := scval.BytesToContractStrkey(update.Address)
		if err != nil {
			return fqbindings.PriceUpdates{}, fmt.Errorf("token address 0x%x: %w", []byte(update.Address), err)
		}
		// Unreadable decimals drop the update (EVM withDecimals parity).
		decimals, err := w.tokens.Decimals(ctx, w.invoker, token)
		if err != nil {
			w.lggr.Warnw("Skipping token price update, token decimals unavailable", "token", token)
			continue
		}
		if update.Price == nil || update.Price.ToInt().Sign() <= 0 {
			return fqbindings.PriceUpdates{}, fmt.Errorf("token %s has no positive price", token)
		}
		usdPerToken, err := scval.U128FromBigInt(usdPerWholeTokenToOnChain(update.Price.ToInt(), decimals))
		if err != nil {
			return fqbindings.PriceUpdates{}, fmt.Errorf("token %s price: %w", token, err)
		}
		tokenUpdates = append(tokenUpdates, fqbindings.TokenPriceUpdate{Token: token, UsdPerToken: usdPerToken})
	}
	gasUpdates := make([]fqbindings.GasPriceUpdate, 0, len(gasPrices))
	for _, update := range gasPrices {
		// The FQ stores one u128 per destination: no DA component.
		if update.USDGasPrice.DAFee != nil {
			w.lggr.Warnw("Dropping data availability fee: the FeeQuoter stores one gas price per destination",
				"destChainSelector", update.ChainSelector)
		}
		if update.USDGasPrice.ExecutionFee == nil || update.USDGasPrice.ExecutionFee.ToInt().Sign() <= 0 {
			return fqbindings.PriceUpdates{}, fmt.Errorf("dest chain %d has no positive execution gas price", update.ChainSelector)
		}
		usdPerUnitGas, err := scval.U128FromBigInt(update.USDGasPrice.ExecutionFee.ToInt())
		if err != nil {
			return fqbindings.PriceUpdates{}, fmt.Errorf("dest chain %d gas price: %w", update.ChainSelector, err)
		}
		gasUpdates = append(gasUpdates, fqbindings.GasPriceUpdate{
			DestChainSelector: uint64(update.ChainSelector),
			UsdPerUnitGas:     usdPerUnitGas,
		})
	}
	if len(tokenUpdates) == 0 && len(gasUpdates) == 0 {
		return fqbindings.PriceUpdates{}, errors.New("no gas price updates, and unable to get all token decimals")
	}
	return fqbindings.PriceUpdates{GasPriceUpdates: gasUpdates, TokenPriceUpdates: tokenUpdates}, nil
}

// send submits update_prices to the TXM. It does not wait for the transaction
// to be included.
func (w *feeQuoterWriter) send(ctx context.Context, t fqTxm, from string, priceUpdates fqbindings.PriceUpdates) (string, error) {
	op, err := w.updatePricesOp(from, priceUpdates)
	if err != nil {
		return "", err
	}
	txID := uuid.NewString()
	if _, err := t.Enqueue(ctx, txm.TxRequest{ID: txID, FromAddress: from, Operations: []txnbuild.Operation{op}}); err != nil {
		return "", fmt.Errorf("enqueue update_prices: %w", err)
	}
	w.lggr.Infow("Submitted fee quoter price update to txm",
		"feeQuoter", w.feeQuoterID,
		"tokenUpdates", len(priceUpdates.TokenPriceUpdates),
		"gasUpdates", len(priceUpdates.GasPriceUpdates),
		"txm key", txID,
	)
	return txID, nil
}

// updatePricesOp builds the invoke_contract operation: the updater must be an
// authorized caller of the FeeQuoter.
func (w *feeQuoterWriter) updatePricesOp(from string, priceUpdates fqbindings.PriceUpdates) (txnbuild.Operation, error) {
	args := []xdr.ScVal{
		scval.AddressToScVal(from),
		scval.MustToScVal(priceUpdates.ToScVal()),
	}
	op, err := txm.BuildInvokeContractOperation(w.feeQuoterID, "update_prices", args, from)
	if err != nil {
		return nil, fmt.Errorf("build update_prices operation: %w", err)
	}
	return op, nil
}
