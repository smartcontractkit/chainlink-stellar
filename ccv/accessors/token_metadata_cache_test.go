package accessors

import (
	"context"
	"errors"
	"testing"

	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
	"github.com/smartcontractkit/chainlink-stellar/deployment/operations/operationstest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func cacheTestToken(t *testing.T) string {
	t.Helper()
	_, strkeyForm, _ := parserTestAddress()
	return strkeyForm
}

func TestTokenMetadataCache(t *testing.T) {
	ctx := context.Background()
	token := cacheTestToken(t)

	t.Run("decimals read and cached", func(t *testing.T) {
		inv := operationstest.NewRecordingInvoker()
		v := scval.Uint32ToScVal(7)
		inv.WithSimulateResultForContract(token, "decimals", &v)

		cache := NewTokenMetadataCache()
		got, err := cache.Decimals(ctx, inv, token)
		require.NoError(t, err)
		assert.EqualValues(t, 7, got)

		// Second read is served from the cache: no new simulate call.
		got, err = cache.Decimals(ctx, inv, token)
		require.NoError(t, err)
		assert.EqualValues(t, 7, got)
		var decimalCalls int
		for _, r := range inv.Records() {
			if r.Fn == "decimals" {
				decimalCalls++
			}
		}
		assert.Equal(t, 1, decimalCalls)
	})

	t.Run("symbol read via SEP-41 string and cached", func(t *testing.T) {
		inv := operationstest.NewRecordingInvoker()
		v := scval.StringToScVal("LINK")
		inv.WithSimulateResultForContract(token, "symbol", &v)

		cache := NewTokenMetadataCache()
		got, err := cache.Symbol(ctx, inv, token)
		require.NoError(t, err)
		assert.Equal(t, "LINK", got)

		_, err = cache.Symbol(ctx, inv, token)
		require.NoError(t, err)
		var symbolCalls int
		for _, r := range inv.Records() {
			if r.Fn == "symbol" {
				symbolCalls++
			}
		}
		assert.Equal(t, 1, symbolCalls)
	})

	t.Run("symbol falls back to ScvSymbol", func(t *testing.T) {
		inv := operationstest.NewRecordingInvoker()
		v := scval.SymbolToScVal("xlm")
		inv.WithSimulateResultForContract(token, "symbol", &v)

		got, err := NewTokenMetadataCache().Symbol(ctx, inv, token)
		require.NoError(t, err)
		assert.Equal(t, "xlm", got)
	})

	t.Run("decimals overflow rejected", func(t *testing.T) {
		inv := operationstest.NewRecordingInvoker()
		v := scval.Uint32ToScVal(300)
		inv.WithSimulateResultForContract(token, "decimals", &v)

		_, err := NewTokenMetadataCache().Decimals(ctx, inv, token)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeds uint8")
	})

	t.Run("non-u32 decimals rejected", func(t *testing.T) {
		inv := operationstest.NewRecordingInvoker()
		v := scval.StringToScVal("7")
		inv.WithSimulateResultForContract(token, "decimals", &v)

		_, err := NewTokenMetadataCache().Decimals(ctx, inv, token)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "decimals")
	})

	t.Run("simulate error propagates", func(t *testing.T) {
		inv := operationstest.NewRecordingInvoker()
		inv.WithSimulateErrorForContract(token, "symbol", errors.New("boom"))

		_, err := NewTokenMetadataCache().Symbol(ctx, inv, token)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "boom")
	})

	t.Run("missing return value rejected", func(t *testing.T) {
		// No stub configured: RecordingInvoker returns a nil result.
		_, err := NewTokenMetadataCache().Decimals(ctx, operationstest.NewRecordingInvoker(), token)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no return value")
	})
}
