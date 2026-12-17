package common

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPricerConfigResolved(t *testing.T) {
	_, strkeyForm, hexForm := testContractID()

	defaults := ResolvedPricerConfig{
		GasUnitsPerTx:          DefaultGasUnitsPerTx,
		ResourceFeeStroops:     DefaultResourceFeeStroops,
		SafetyFactorPercent:    DefaultSafetyFactorPercent,
		InclusionFeePercentile: DefaultInclusionFeePercentile,
		OffRampContractID:      "",
	}

	t.Run("nil config is all defaults", func(t *testing.T) {
		var p *PricerConfig
		got, err := p.Resolved()
		require.NoError(t, err)
		assert.Equal(t, defaults, got)
	})

	t.Run("empty config is all defaults", func(t *testing.T) {
		got, err := (&PricerConfig{}).Resolved()
		require.NoError(t, err)
		assert.Equal(t, defaults, got)
	})

	t.Run("overrides applied", func(t *testing.T) {
		gas, resource, safety, percentile := uint64(600_000), uint64(100_000), uint64(125), "P99"
		got, err := (&PricerConfig{
			GasUnitsPerTx:          &gas,
			ResourceFeeStroops:     &resource,
			SafetyFactorPercent:    &safety,
			InclusionFeePercentile: &percentile,
			OffRampContractID:      &strkeyForm,
		}).Resolved()
		require.NoError(t, err)
		assert.Equal(t, ResolvedPricerConfig{
			GasUnitsPerTx:          600_000,
			ResourceFeeStroops:     100_000,
			SafetyFactorPercent:    125,
			InclusionFeePercentile: "P99",
			OffRampContractID:      strkeyForm,
		}, got)
	})

	t.Run("zero gas units rejected", func(t *testing.T) {
		gas := uint64(0)
		_, err := (&PricerConfig{GasUnitsPerTx: &gas}).Resolved()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "gas_units_per_tx")
	})

	t.Run("zero safety factor rejected", func(t *testing.T) {
		safety := uint64(0)
		_, err := (&PricerConfig{SafetyFactorPercent: &safety}).Resolved()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "safety_factor_percent")
	})

	t.Run("unknown percentile rejected", func(t *testing.T) {
		percentile := "P75"
		_, err := (&PricerConfig{InclusionFeePercentile: &percentile}).Resolved()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "P75")
	})

	t.Run("offramp hex normalized to strkey", func(t *testing.T) {
		got, err := (&PricerConfig{OffRampContractID: &hexForm}).Resolved()
		require.NoError(t, err)
		assert.Equal(t, strkeyForm, got.OffRampContractID)
	})

	t.Run("invalid offramp rejected", func(t *testing.T) {
		bad := "0xZZ"
		_, err := (&PricerConfig{OffRampContractID: &bad}).Resolved()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "off_ramp_contract_id")
	})

	t.Run("empty offramp keeps the measured source disabled", func(t *testing.T) {
		empty := ""
		got, err := (&PricerConfig{OffRampContractID: &empty}).Resolved()
		require.NoError(t, err)
		assert.Empty(t, got.OffRampContractID)
	})
}
