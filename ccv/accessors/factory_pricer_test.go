package accessors

import (
	"context"
	"strconv"
	"testing"

	chainsel "github.com/smartcontractkit/chain-selectors"
	"github.com/smartcontractkit/chainlink-ccv/pkg/chainaccess"
	"github.com/smartcontractkit/chainlink-ccv/protocol"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
	"github.com/smartcontractkit/chainlink-stellar/ccv/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func selectorStr(t *testing.T) string {
	t.Helper()
	return strconv.FormatUint(chainsel.STELLAR_LOCALNET.Selector, 10)
}

func TestBuildPricerConfigs(t *testing.T) {
	sel := selectorStr(t)
	wantStrkey, err := scval.HexToContractStrkey(validContractHex)
	require.NoError(t, err)

	build := func(mutate func(gc *chainaccess.GenericConfig)) (map[string]pricerChainConfig, error) {
		gc := chainaccess.GenericConfig{FeeQuoterAddresses: map[string]string{sel: validContractHex}}
		if mutate != nil {
			mutate(&gc)
		}
		return buildPricerConfigs(&common.Config{}, gc)
	}

	t.Run("defaults", func(t *testing.T) {
		out, err := build(nil)
		require.NoError(t, err)
		require.Contains(t, out, sel)
		assert.Equal(t, wantStrkey, out[sel].feeQuoterID)
		assert.EqualValues(t, 7, out[sel].nativeDecimals)
		assert.Equal(t, common.StellarTransmitterKeyName, out[sel].keyName)
		assert.Equal(t, common.DefaultGasUnitsPerTx, out[sel].gas.GasUnitsPerTx)
		assert.Equal(t, common.DefaultInclusionFeePercentile, out[sel].gas.InclusionFeePercentile)
	})

	t.Run("strkey and 0x-hex normalize to the same fee quoter", func(t *testing.T) {
		fromHex, err := build(nil)
		require.NoError(t, err)
		fromStrkey, err := build(func(gc *chainaccess.GenericConfig) {
			gc.FeeQuoterAddresses[sel] = wantStrkey
		})
		require.NoError(t, err)
		assert.Equal(t, fromHex[sel].feeQuoterID, fromStrkey[sel].feeQuoterID)
	})

	t.Run("empty entry is skipped", func(t *testing.T) {
		out, err := build(func(gc *chainaccess.GenericConfig) { gc.FeeQuoterAddresses[sel] = "" })
		require.NoError(t, err)
		assert.Empty(t, out)
	})

	t.Run("invalid address is a hard error", func(t *testing.T) {
		for _, addr := range []string{"0xZZ", "not-an-address", "GAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"} {
			_, err := build(func(gc *chainaccess.GenericConfig) { gc.FeeQuoterAddresses[sel] = addr })
			require.Error(t, err, "address %q", addr)
			assert.Contains(t, err.Error(), "fee quoter address")
		}
	})

	t.Run("native decimals default, override and limit", func(t *testing.T) {
		out, err := build(func(gc *chainaccess.GenericConfig) {
			gc.NativeTokenDecimals = map[string]uint8{sel: 9}
		})
		require.NoError(t, err)
		assert.EqualValues(t, 9, out[sel].nativeDecimals)

		_, err = build(func(gc *chainaccess.GenericConfig) {
			gc.NativeTokenDecimals = map[string]uint8{sel: 40}
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeds 36")
	})

	t.Run("transmitter key name read from the overlay, not the pruned dest configs", func(t *testing.T) {
		// A ChainConfiguration entry with only TransmitterKeyName (no offRamp)
		// is pruned by buildStellarDestConfigs; the pricer must still see it.
		gc := chainaccess.GenericConfig{
			FeeQuoterAddresses: map[string]string{sel: validContractHex},
			ChainConfiguration: map[string]chainaccess.DestinationChainConfig{
				sel: {TransmitterKeyName: "pricer/stellar_key"},
			},
		}
		destConfigs, err := buildStellarDestConfigs(&common.Config{}, gc)
		require.NoError(t, err)
		assert.NotContains(t, destConfigs, sel, "precondition: pricer-only entry is pruned")

		out, err := buildPricerConfigs(&common.Config{}, gc)
		require.NoError(t, err)
		assert.Equal(t, "pricer/stellar_key", out[sel].keyName)
	})

	t.Run("pricer table flows through resolved", func(t *testing.T) {
		gc := chainaccess.GenericConfig{FeeQuoterAddresses: map[string]string{sel: validContractHex}}
		fileCfg := &common.Config{}
		resource := uint64(100_000)
		fileCfg.Pricer = &common.PricerConfig{ResourceFeeStroops: &resource}
		out, err := buildPricerConfigs(fileCfg, gc)
		require.NoError(t, err)
		assert.EqualValues(t, 100_000, out[sel].gas.ResourceFeeStroops)

		bad := "P75"
		fileCfg.Pricer = &common.PricerConfig{InclusionFeePercentile: &bad}
		_, err = buildPricerConfigs(fileCfg, gc)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "[pricer]")
	})
}

func TestGetAccessorPricerOnlyChain(t *testing.T) {
	sel := selectorStr(t)
	t.Setenv(StellarConfigPathEnv, writeStellarToml(t, `
[reader_configs.`+sel+`]
network_passphrase = "pass"
soroban_rpc_url = "http://rpc"
`))
	gc := chainaccess.GenericConfig{
		FeeQuoterAddresses: map[string]string{sel: validContractHex},
		ChainConfiguration: map[string]chainaccess.DestinationChainConfig{
			sel: {TransmitterKeyName: "pricer/stellar_key"},
		},
	}

	accessorFactory, err := CreateStellarAccessorFactory(logger.Test(t), gc)
	require.NoError(t, err)

	ctx := context.Background()
	acc, err := accessorFactory.GetAccessor(ctx, protocol.ChainSelector(chainsel.STELLAR_LOCALNET.Selector))
	require.NoError(t, err)

	fqReader, err := acc.FeeQuoterReader()
	require.NoError(t, err)
	assert.NotNil(t, fqReader)
	gasReader, err := acc.GasPriceReader()
	require.NoError(t, err)
	assert.NotNil(t, gasReader)
	parser, err := acc.CCIPAPIParser()
	require.NoError(t, err)
	assert.NotNil(t, parser)

	// The executor path is not configured for this chain.
	_, err = acc.DestinationReader()
	assert.Error(t, err)

	// The pricer key name survived the dest-config pruning.
	a, ok := acc.(*accessor)
	require.True(t, ok)
	assert.Equal(t, "pricer/stellar_key", a.pricerCfg.keyName)
	assert.Equal(t, uint8(7), a.pricerCfg.nativeDecimals)
}

func TestGetAccessorPricerMissingRPC(t *testing.T) {
	sel := selectorStr(t)
	t.Setenv(StellarConfigPathEnv, writeStellarToml(t, ""))
	gc := chainaccess.GenericConfig{FeeQuoterAddresses: map[string]string{sel: validContractHex}}

	accessorFactory, err := CreateStellarAccessorFactory(logger.Test(t), gc)
	require.NoError(t, err)

	acc, err := accessorFactory.GetAccessor(context.Background(), protocol.ChainSelector(chainsel.STELLAR_LOCALNET.Selector))
	require.NoError(t, err)

	for _, getter := range []struct {
		name string
		call func() error
	}{
		{"FeeQuoterReader", func() error { _, err := acc.FeeQuoterReader(); return err }},
		{"FeeQuoterWriter", func() error { _, err := acc.FeeQuoterWriter(); return err }},
		{"GasPriceReader", func() error { _, err := acc.GasPriceReader(); return err }},
	} {
		t.Run(getter.name, func(t *testing.T) {
			err := getter.call()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "soroban rpc url and network passphrase are required")
		})
	}
}

func TestGetAccessorPricerNotConfigured(t *testing.T) {
	sel := selectorStr(t)
	t.Setenv(StellarConfigPathEnv, writeStellarToml(t, `
[reader_configs.`+sel+`]
network_passphrase = "pass"
soroban_rpc_url = "http://rpc"
`))
	accessorFactory, err := CreateStellarAccessorFactory(logger.Test(t), chainaccess.GenericConfig{})
	require.NoError(t, err)

	acc, err := accessorFactory.GetAccessor(context.Background(), protocol.ChainSelector(chainsel.STELLAR_LOCALNET.Selector))
	require.NoError(t, err)

	_, err = acc.FeeQuoterReader()
	assert.ErrorContains(t, err, "no fee quoter configured")
	_, err = acc.GasPriceReader()
	assert.ErrorContains(t, err, "no fee quoter configured")
}

