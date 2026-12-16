package accessors

import (
	"context"
	"fmt"
	"math"
	"sync"

	"github.com/smartcontractkit/chainlink-stellar/bindings"
	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
)

// TokenMetadataCache holds SEP-41 token symbols and decimals, which never
// change once read; the FeeQuoter reader and writer share one per chain so
// each token is simulated once.
type TokenMetadataCache struct {
	mu       sync.Mutex
	decimals map[string]uint8
	symbols  map[string]string
}

func NewTokenMetadataCache() *TokenMetadataCache {
	return &TokenMetadataCache{
		decimals: make(map[string]uint8),
		symbols:  make(map[string]string),
	}
}

// Decimals returns the token's SEP-41 decimals, simulating the token contract
// on a cache miss.
func (c *TokenMetadataCache) Decimals(ctx context.Context, invoker bindings.Invoker, token string) (uint8, error) {
	c.mu.Lock()
	cached, ok := c.decimals[token]
	c.mu.Unlock()
	if ok {
		return cached, nil
	}
	result, err := invoker.SimulateContract(ctx, token, "decimals", nil)
	if err != nil {
		return 0, fmt.Errorf("read decimals of token %s: %w", token, err)
	}
	if result == nil {
		return 0, fmt.Errorf("no return value from decimals of token %s", token)
	}
	u32, err := scval.Uint32FromScVal(*result)
	if err != nil {
		return 0, fmt.Errorf("decimals of token %s: %w", token, err)
	}
	if u32 > math.MaxUint8 {
		return 0, fmt.Errorf("decimals of token %s exceeds uint8: %d", token, u32)
	}
	decimals := uint8(u32)
	c.mu.Lock()
	c.decimals[token] = decimals
	c.mu.Unlock()
	return decimals, nil
}

// Symbol returns the token's SEP-41 symbol, simulating the token contract on
// a cache miss. ScvSymbol is accepted defensively alongside the SEP-41
// ScvString form.
func (c *TokenMetadataCache) Symbol(ctx context.Context, invoker bindings.Invoker, token string) (string, error) {
	c.mu.Lock()
	cached, ok := c.symbols[token]
	c.mu.Unlock()
	if ok {
		return cached, nil
	}
	result, err := invoker.SimulateContract(ctx, token, "symbol", nil)
	if err != nil {
		return "", fmt.Errorf("read symbol of token %s: %w", token, err)
	}
	if result == nil {
		return "", fmt.Errorf("no return value from symbol of token %s", token)
	}
	symbol, err := scval.StringFromScVal(*result)
	if err != nil {
		symbol, err = scval.SymbolFromScVal(*result)
		if err != nil {
			return "", fmt.Errorf("symbol of token %s: %w", token, err)
		}
	}
	c.mu.Lock()
	c.symbols[token] = symbol
	c.mu.Unlock()
	return symbol, nil
}
