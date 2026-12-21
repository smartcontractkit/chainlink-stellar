package accessors

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/smartcontractkit/chainlink-stellar/ccv/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeStellarToml(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stellar.toml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	return path
}

func TestLoadStellarFileConfigPricer(t *testing.T) {
	_, strkeyForm, hexForm := parserTestAddress()

	t.Run("absent table decodes to nil and resolves to defaults", func(t *testing.T) {
		cfg, err := loadStellarFileConfig(writeStellarToml(t, ""))
		require.NoError(t, err)
		assert.Nil(t, cfg.Pricer)

		resolved, err := cfg.Pricer.Resolved()
		require.NoError(t, err)
		assert.Equal(t, common.DefaultGasUnitsPerTx, resolved.GasUnitsPerTx)
		assert.Equal(t, common.DefaultInclusionFeePercentile, resolved.InclusionFeePercentile)
	})

	t.Run("decodes the pricer table", func(t *testing.T) {
		cfg, err := loadStellarFileConfig(writeStellarToml(t, `
[pricer]
gas_units_per_tx = 600000
resource_fee_stroops = 100000
safety_factor_percent = 125
inclusion_fee_percentile = "P99"
off_ramp_contract_id = "`+hexForm+`"
`))
		require.NoError(t, err)
		require.NotNil(t, cfg.Pricer)
		require.NotNil(t, cfg.Pricer.GasUnitsPerTx)
		assert.Equal(t, uint64(600_000), *cfg.Pricer.GasUnitsPerTx)
		require.NotNil(t, cfg.Pricer.ResourceFeeStroops)
		assert.Equal(t, uint64(100_000), *cfg.Pricer.ResourceFeeStroops)
		require.NotNil(t, cfg.Pricer.SafetyFactorPercent)
		assert.Equal(t, uint64(125), *cfg.Pricer.SafetyFactorPercent)
		require.NotNil(t, cfg.Pricer.InclusionFeePercentile)
		assert.Equal(t, "P99", *cfg.Pricer.InclusionFeePercentile)
		require.NotNil(t, cfg.Pricer.OffRampContractID)
		assert.Equal(t, hexForm, *cfg.Pricer.OffRampContractID)

		resolved, err := cfg.Pricer.Resolved()
		require.NoError(t, err)
		assert.Equal(t, strkeyForm, resolved.OffRampContractID)
	})

	t.Run("partial table keeps defaults for unset fields", func(t *testing.T) {
		cfg, err := loadStellarFileConfig(writeStellarToml(t, "[pricer]\nresource_fee_stroops = 100\n"))
		require.NoError(t, err)
		resolved, err := cfg.Pricer.Resolved()
		require.NoError(t, err)
		assert.Equal(t, common.DefaultGasUnitsPerTx, resolved.GasUnitsPerTx)
		assert.Equal(t, uint64(100), resolved.ResourceFeeStroops)
	})

	t.Run("unknown key inside pricer is rejected by strict decode", func(t *testing.T) {
		_, err := loadStellarFileConfig(writeStellarToml(t, "[pricer]\nbogus = 1\n"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unknown fields")
	})
}
