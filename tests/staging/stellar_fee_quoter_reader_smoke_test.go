package staging_tests

// Read-only smoke for the pricer's FeeQuoter and gas price readers against a
// deployed staging FeeQuoter. Skips unless STAGING_STELLAR_FEE_QUOTER is set.
// Needs no funded account and writes nothing on chain.

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	chainsel "github.com/smartcontractkit/chain-selectors"
	cldflogger "github.com/smartcontractkit/chainlink-deployments-framework/pkg/logger"
	"github.com/smartcontractkit/chainlink-ccv/pkg/chainaccess"
	"github.com/smartcontractkit/chainlink-ccv/protocol"
	"github.com/stellar/go-stellar-sdk/network"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-stellar/ccv/accessors"
)

const envStellarFeeQuoter = "STAGING_STELLAR_FEE_QUOTER" // required: C... FeeQuoter

func TestStellarFeeQuoterReaderSmoke(t *testing.T) {
	fq := strings.TrimSpace(os.Getenv(envStellarFeeQuoter))
	if fq == "" {
		t.Skipf("staging env not configured, missing: %s (see tests/staging/README.md)", envStellarFeeQuoter)
	}
	fqID := mustContractID(t, envStellarFeeQuoter, fq)
	rpcURL := envOr(envStellarRPCURL, "https://soroban-testnet.stellar.org")
	passphrase := envOr(envStellarPassphrase, network.TestNetworkPassphrase)
	selector := mustUint(t, envSourceChainSel, chainsel.STELLAR_TESTNET.Selector)
	feeToken := strings.TrimSpace(os.Getenv(envStellarFeeToken)) // optional parser cross-check

	// Built through the real factory path, so the family TOML, the pricer
	// gating and the read-only invoker are exercised too.
	sel := strconv.FormatUint(selector, 10)
	toml := `
[reader_configs.` + sel + `]
network_passphrase = "` + passphrase + `"
soroban_rpc_url = "` + rpcURL + `"

# Placeholder fallback resource fee: the reader refuses inclusion-only prices.
[pricer]
resource_fee_stroops = 100000
`
	tomlPath := filepath.Join(t.TempDir(), "stellar.toml")
	require.NoError(t, os.WriteFile(tomlPath, []byte(toml), 0o600))
	t.Setenv(accessors.StellarConfigPathEnv, tomlPath)

	factory, err := accessors.CreateStellarAccessorFactory(cldflogger.Test(t), chainaccess.GenericConfig{
		FeeQuoterAddresses: map[string]string{sel: fqID},
	})
	require.NoError(t, err)
	acc, err := factory.GetAccessor(context.Background(), protocol.ChainSelector(selector))
	require.NoError(t, err)

	reader, err := acc.FeeQuoterReader()
	require.NoError(t, err)
	state, err := reader.GetFQState(context.Background())
	require.NoError(t, err)

	t.Logf("FeeQuoter %s: %d fee tokens, %d priced, %d dest chains, %d gas prices, serviceAuthorized=%v",
		fqID, len(state.FeeTokens), len(state.FeeTokenPrices), len(state.DestinationChains), len(state.GasPrices), state.ServiceIsAuthorized)

	require.NotEmpty(t, state.FeeTokens, "no fee tokens on the staging FeeQuoter")
	priced := 0
	for _, tok := range state.FeeTokens {
		require.NotEmpty(t, tok.Symbol, "fee token %s has no symbol", tok.Address)
		require.NotZero(t, tok.Decimals, "fee token %s has no decimals", tok.Address)
		price, ok := state.FeeTokenPrices[tok.Address.String()]
		if !ok {
			t.Logf("fee token %s (%d dec): unpriced", tok.Symbol, tok.Decimals)
			continue
		}
		require.NotNil(t, price.Price)
		require.Positive(t, price.Price.ToInt().Sign(), "fee token %s price is not positive", tok.Symbol)
		require.False(t, price.UpdatedAt.IsZero(), "fee token %s price has no timestamp", tok.Symbol)
		t.Logf("fee token %s (%d dec): USD %s per whole token, updated %s",
			tok.Symbol, tok.Decimals, price.Price.ToInt(), price.UpdatedAt.UTC().Format(time.RFC3339))
		priced++
	}
	require.NotZero(t, priced, "no fee token has a price on the staging FeeQuoter")

	require.NotEmpty(t, state.DestinationChains, "no destination chains on the staging FeeQuoter")
	gas := 0
	for _, dest := range state.DestinationChains {
		entry, ok := state.GasPrices[dest]
		if !ok {
			t.Logf("dest chain %d: unpriced", dest)
			continue
		}
		require.NotNil(t, entry.USDGasPrice.ExecutionFee)
		require.Positive(t, entry.USDGasPrice.ExecutionFee.ToInt().Sign(), "dest chain %d gas price is not positive", dest)
		require.Nil(t, entry.USDGasPrice.DAFee)
		require.False(t, entry.UpdatedAt.IsZero())
		t.Logf("dest chain %d: USD %s per gas unit, updated %s",
			dest, entry.USDGasPrice.ExecutionFee.ToInt(), entry.UpdatedAt.UTC().Format(time.RFC3339))
		gas++
	}
	require.NotZero(t, gas, "no destination chain has a gas price on the staging FeeQuoter")

	require.False(t, state.ServiceIsAuthorized, "an unkeyed accessor must report unauthorized")

	// Native gas price: whole XLM per gas unit at 1e36, from the live fee
	// stats (measured exec costs when an OffRamp is configured later).
	gasReader, err := acc.GasPriceReader()
	require.NoError(t, err)
	gasPrice, err := gasReader.GetGasPrice(context.Background())
	require.NoError(t, err)
	require.NotNil(t, gasPrice.ExecutionFee)
	require.Positive(t, gasPrice.ExecutionFee.ToInt().Sign(), "native gas price is not positive")
	require.Nil(t, gasPrice.DAFee)
	t.Logf("native gas price: %s whole-XLM per gas unit (1e36 precision)", gasPrice.ExecutionFee.ToInt())

	// The parser must key the CCIP API's fee-token spelling exactly like the
	// reader keys prices, or the pricer's workload stats would not line up.
	if feeToken != "" {
		parser, err := acc.CCIPAPIParser()
		require.NoError(t, err)
		addr, err := parser.DecodeAddress(feeToken)
		require.NoError(t, err)
		price, ok := state.FeeTokenPrices[addr.String()]
		require.True(t, ok, "parsed fee token %s is not a priced fee token of the FeeQuoter", feeToken)
		t.Logf("parser: fee token %s decodes to %s, priced at USD %s per whole token",
			feeToken, addr, price.Price.ToInt())
	}
}
