package accessors

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/smartcontractkit/chainlink-ccv/pkg/chainaccess"
	"github.com/smartcontractkit/chainlink-ccv/protocol"

	"github.com/smartcontractkit/chainlink-stellar/bindings"
	fqbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/fee_quoter"
	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
	"github.com/smartcontractkit/chainlink-stellar/ccv/common"
)

var _ chainaccess.FeeQuoterReader = (*feeQuoterReader)(nil)

// feeQuoterReader reads a Stellar Fee Quoter. Soroban RPC has no multi-call
// batching, so GetFQState runs the EVM reader's phases as sequential
// simulations; results are non-atomic and may span multiple ledger boundaries.
type feeQuoterReader struct {
	fq      *fqbindings.FeeQuoterClient
	invoker bindings.Invoker
	tokens  *TokenMetadataCache

	mu   sync.Mutex
	self []string
}

// newFeeQuoterReader builds a reader over a read-only invoker. It does not
// call the chain.
func newFeeQuoterReader(invoker bindings.Invoker, feeQuoterContractID string, tokens *TokenMetadataCache) (*feeQuoterReader, error) {
	if invoker == nil {
		return nil, errors.New("invoker is nil")
	}
	if feeQuoterContractID == "" {
		return nil, errors.New("fee quoter contract id is empty")
	}
	if tokens == nil {
		return nil, errors.New("token metadata cache is nil")
	}
	return &feeQuoterReader{
		fq:      fqbindings.NewFeeQuoterClient(invoker, feeQuoterContractID),
		invoker: invoker,
		tokens:  tokens,
	}, nil
}

// SetServiceAddresses sets the G… addresses GetFQState looks for in the
// authorized callers; call it once the keystore is available.
func (r *feeQuoterReader) SetServiceAddresses(self []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.self = slices.Clone(self)
}

// GetFQState reads the Fee Quoter's state: fee tokens with SEP-41 metadata,
// token and destination gas prices, and service authorization.
func (r *feeQuoterReader) GetFQState(ctx context.Context) (protocol.FQState, error) {
	r.mu.Lock()
	self := slices.Clone(r.self)
	r.mu.Unlock()

	// Structure: fee tokens, destination selectors, authorized callers.
	tokens, err := r.fq.GetFeeTokens(ctx)
	if err != nil {
		return protocol.FQState{}, fmt.Errorf("read fee tokens: %w", err)
	}
	addresses := make([]protocol.UnknownAddress, len(tokens))
	for i, token := range tokens {
		raw, err := common.DecodeContractID(token)
		if err != nil {
			return protocol.FQState{}, fmt.Errorf("fee token %q: %w", token, err)
		}
		addresses[i] = protocol.UnknownAddress(raw)
	}
	destSelectors, _, err := r.fq.GetAllDestConfigs(ctx)
	if err != nil {
		return protocol.FQState{}, fmt.Errorf("read dest chain configs: %w", err)
	}
	callers, err := r.fq.GetAuthorizedCallers(ctx)
	if err != nil {
		return protocol.FQState{}, fmt.Errorf("read authorized callers: %w", err)
	}

	// Prices: one call for all token prices, one per destination.
	tokenPrices, err := r.fq.GetTokenPrices(ctx, tokens)
	if err != nil {
		return protocol.FQState{}, fmt.Errorf("read token prices: %w", err)
	}
	if len(tokenPrices) != len(tokens) {
		return protocol.FQState{}, fmt.Errorf("fee quoter returned %d token prices for %d tokens", len(tokenPrices), len(tokens))
	}
	gasPrices := make([]*fqbindings.TimestampedPrice, len(destSelectors))
	for i, selector := range destSelectors {
		gasPrices[i], err = r.fq.GetDestChainGasPrice(ctx, selector)
		if err != nil {
			return protocol.FQState{}, fmt.Errorf("read gas price for dest chain %d: %w", selector, err)
		}
	}

	// Metadata: failing to read it fails the whole state — a price scaled
	// with absent decimals would be silently wrong (EVM parity).
	decimals := make(map[string]uint8, len(tokens))
	symbols := make(map[string]string, len(tokens))
	for _, token := range tokens {
		d, err := r.tokens.Decimals(ctx, r.invoker, token)
		if err != nil {
			return protocol.FQState{}, fmt.Errorf("read decimals of fee token %s: %w", token, err)
		}
		decimals[token] = d
		s, err := r.tokens.Symbol(ctx, r.invoker, token)
		if err != nil {
			return protocol.FQState{}, fmt.Errorf("read symbol of fee token %s: %w", token, err)
		}
		symbols[token] = s
	}

	state := protocol.FQState{
		FeeTokens:           make([]protocol.FeeToken, 0, len(tokens)),
		FeeTokenPrices:      make(map[string]protocol.FeeTokenPrice, len(tokens)),
		DestinationChains:   make([]protocol.ChainSelector, 0, len(destSelectors)),
		GasPrices:           make(map[protocol.ChainSelector]protocol.GasTokenPrice, len(destSelectors)),
		ServiceIsAuthorized: slices.ContainsFunc(self, func(a string) bool { return slices.Contains(callers, a) }),
	}
	for i, token := range tokens {
		address := addresses[i]
		state.FeeTokens = append(state.FeeTokens, protocol.FeeToken{Address: address, Symbol: symbols[token], Decimals: decimals[token]})
		// A zero timestamp means that the token has no price on chain.
		if tokenPrices[i].Timestamp == 0 {
			continue
		}
		state.FeeTokenPrices[address.String()] = protocol.FeeTokenPrice{
			Price:     onChainTokenPriceToUSDPerWholeToken(scval.U128ToBigInt(tokenPrices[i].Value), decimals[token]),
			UpdatedAt: time.Unix(int64(tokenPrices[i].Timestamp), 0),
		}
	}
	for i, selector := range destSelectors {
		chainSelector := protocol.ChainSelector(selector)
		state.DestinationChains = append(state.DestinationChains, chainSelector)
		if gasPrices[i] == nil || gasPrices[i].Timestamp == 0 {
			continue
		}
		state.GasPrices[chainSelector] = protocol.GasTokenPrice{
			// One u128 per dest: USD × 1e18 per gas unit, no DA component.
			USDGasPrice: protocol.USDGasPrice{ExecutionFee: (*protocol.USDPerGasUnit)(scval.U128ToBigInt(gasPrices[i].Value))},
			UpdatedAt:   time.Unix(int64(gasPrices[i].Timestamp), 0),
		}
	}
	return state, nil
}
