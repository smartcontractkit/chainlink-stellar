package common

import (
	"fmt"

	contracttransmitter "github.com/smartcontractkit/chainlink-stellar/ccv/contract_transmitter"
	destinationreader "github.com/smartcontractkit/chainlink-stellar/ccv/destination_reader"
	sourcereader "github.com/smartcontractkit/chainlink-stellar/ccv/source_reader"
)

// TODO: This should be a global constant in the ccv package.
const DefaultStellarConfigPath = "/etc/config/stellar.toml"

type Config struct {
	// ReaderConfigs is a map of chain selectors (as decimal strings) to reader
	// configurations.  The TOML key is "reader_configs".
	ReaderConfigs map[string]sourcereader.ReaderConfig `toml:"reader_configs"`
	// TransmitterConfigs is a map of chain selectors (as decimal strings) to transmitter
	// configurations.  The TOML key is "transmitter_configs".
	TransmitterConfigs map[string]contracttransmitter.ContractTransmitterConfig `toml:"transmitter_configs"`
	// DestinationReaderConfigs is a map of chain selectors (as decimal strings) to
	// destination reader configurations. The TOML key is "destination_reader_configs".
	DestinationReaderConfigs map[string]destinationreader.Config `toml:"destination_reader_configs"`
	// Pricer is the optional [pricer] table tuning the pricer's gas price
	// computation. Nil keeps the defaults (see PricerConfig.Resolved).
	Pricer *PricerConfig `toml:"pricer"`
}

// Pricer defaults; see PricerConfig and PricerConfig.Resolved.
const (
	// DefaultGasUnitsPerTx is default_tx_gas_limit (200k) + dest_gas_overhead
	// (350k): the FeeQuoter gas units a default data message is charged.
	DefaultGasUnitsPerTx = uint64(550_000)
	// DefaultResourceFeeStroops is the fallback Soroban resource-fee addend in
	// stroops, used only when no recent executor txs can be measured. 0 until
	// set from an e2e FeeCharged measurement (docs/pricer-integration-plan.md).
	DefaultResourceFeeStroops = uint64(0)
	// DefaultSafetyFactorPercent biases the computed gas price upward
	// (100 = unbiased), matching EVM economics where executors keep
	// gasLimit-actual as margin.
	DefaultSafetyFactorPercent = uint64(110)
	// DefaultInclusionFeePercentile is the getFeeStats percentile of the
	// fallback inclusion-fee term; P90 matches the relayer TXM first-send bid.
	DefaultInclusionFeePercentile = "P90"
)

// PricerConfig is the optional [pricer] table of the Stellar family TOML,
// tuning the pricer's gas price computation. Nil or unset fields keep the
// defaults; see Resolved for validation.
type PricerConfig struct {
	// GasUnitsPerTx divides one exec tx's real cost across the abstract gas
	// units the FeeQuoter charges per message.
	GasUnitsPerTx *uint64 `toml:"gas_units_per_tx"`
	// ResourceFeeStroops is the fallback Soroban resource-fee addend in
	// stroops (measured cost source unavailable / too few samples).
	ResourceFeeStroops *uint64 `toml:"resource_fee_stroops"`
	// SafetyFactorPercent scales the final price as a percent (110 = +10%).
	SafetyFactorPercent *uint64 `toml:"safety_factor_percent"`
	// InclusionFeePercentile picks the getFeeStats percentile: P50, P90, P99.
	InclusionFeePercentile *string `toml:"inclusion_fee_percentile"`
	// OffRampContractID enables the measured cost source (C… strkey or
	// 0x-hex); empty disables it and the reader uses the fallback formula.
	OffRampContractID *string `toml:"off_ramp_contract_id"`
}

// ResolvedPricerConfig is PricerConfig with defaults applied.
type ResolvedPricerConfig struct {
	GasUnitsPerTx          uint64
	ResourceFeeStroops     uint64
	SafetyFactorPercent    uint64
	InclusionFeePercentile string
	// OffRampContractID is a normalized C… strkey; "" disables the measured
	// cost source.
	OffRampContractID string
}

// Resolved applies the defaults and validates the fields. A nil *PricerConfig
// is the all-defaults config.
func (p *PricerConfig) Resolved() (ResolvedPricerConfig, error) {
	out := ResolvedPricerConfig{
		GasUnitsPerTx:          DefaultGasUnitsPerTx,
		ResourceFeeStroops:     DefaultResourceFeeStroops,
		SafetyFactorPercent:    DefaultSafetyFactorPercent,
		InclusionFeePercentile: DefaultInclusionFeePercentile,
	}
	if p == nil {
		return out, nil
	}
	if p.GasUnitsPerTx != nil {
		if *p.GasUnitsPerTx == 0 {
			return out, fmt.Errorf("pricer gas_units_per_tx must be > 0")
		}
		out.GasUnitsPerTx = *p.GasUnitsPerTx
	}
	if p.ResourceFeeStroops != nil {
		out.ResourceFeeStroops = *p.ResourceFeeStroops
	}
	if p.SafetyFactorPercent != nil {
		if *p.SafetyFactorPercent == 0 {
			return out, fmt.Errorf("pricer safety_factor_percent must be > 0")
		}
		out.SafetyFactorPercent = *p.SafetyFactorPercent
	}
	if p.InclusionFeePercentile != nil {
		switch *p.InclusionFeePercentile {
		case "P50", "P90", "P99":
			out.InclusionFeePercentile = *p.InclusionFeePercentile
		default:
			return out, fmt.Errorf("pricer inclusion_fee_percentile must be P50, P90 or P99, got %q", *p.InclusionFeePercentile)
		}
	}
	if p.OffRampContractID != nil && *p.OffRampContractID != "" {
		id, err := NormalizeContractID(*p.OffRampContractID)
		if err != nil {
			return out, fmt.Errorf("pricer off_ramp_contract_id: %w", err)
		}
		out.OffRampContractID = id
	}
	return out, nil
}
