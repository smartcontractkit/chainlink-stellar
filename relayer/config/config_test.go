package config

import (
	"testing"
	"time"

	chain_selectors "github.com/smartcontractkit/chain-selectors"

	"github.com/stretchr/testify/require"
)

func TestNewDecodedTOMLConfig_TxManagerOverrides(t *testing.T) {
	t.Parallel()

	raw := `
ChainID = "` + chain_selectors.STELLAR_TESTNET.ChainID + `"
[[Nodes]]
Name = "primary"
URL = "https://example.invalid"

[TxManager]
BroadcastChanSize = 77
`
	cfg, err := NewDecodedTOMLConfig(raw)
	require.NoError(t, err)
	require.NotNil(t, cfg.TxManager.BroadcastChanSize)
	require.Equal(t, uint(77), *cfg.TxManager.BroadcastChanSize)

	// SetDefaults merges TXM defaults via SetFrom, so no manual Resolve() needed.
	txmCfg := cfg.TxManager
	require.Equal(t, uint(77), *txmCfg.BroadcastChanSize)
	require.NotNil(t, txmCfg.MaxInclusionFee, "unset TXM fields should be resolved by SetDefaults")
	require.Equal(t, *Defaults().TxManager.MaxInclusionFee, *txmCfg.MaxInclusionFee,
		"unset TxManager fields should still resolve to txm defaults")
}

func TestSetDefaults_MultiNode(t *testing.T) {
	t.Parallel()

	t.Run("fills Stellar-appropriate defaults", func(t *testing.T) {
		raw := `
ChainID = "` + chain_selectors.STELLAR_TESTNET.ChainID + `"
[[Nodes]]
Name = "primary"
URL = "https://example.invalid"
`
		cfg, err := NewDecodedTOMLConfig(raw)
		require.NoError(t, err)

		m := &cfg.MultiNode

		require.True(t, m.Enabled())
		require.Equal(t, uint32(5), m.PollFailureThreshold())
		require.Equal(t, 10*time.Second, m.PollInterval())
		require.Equal(t, "HighestHead", m.SelectionMode())
		require.Equal(t, uint32(5), m.SyncThreshold())
		require.False(t, m.NodeIsSyncingEnabled())
		require.Equal(t, time.Duration(0), m.LeaseDuration())
		require.Equal(t, 3*time.Second, m.NewHeadsPollInterval())
		require.Equal(t, 3*time.Second, m.FinalizedBlockPollInterval())
		require.False(t, m.EnforceRepeatableRead())
		require.Equal(t, 20*time.Second, m.DeathDeclarationDelay())
		require.True(t, m.VerifyChainID())
		require.Equal(t, 30*time.Second, m.NodeNoNewHeadsThreshold())
		require.Equal(t, 30*time.Second, m.NoNewFinalizedHeadsThreshold())
		// Single-finality model: no finality tag, finalized == latest.
		require.False(t, m.FinalityTagEnabled())
		require.Equal(t, uint32(0), m.FinalityDepth())
		require.Equal(t, uint32(0), m.FinalizedBlockOffset())

		// RequestTimeout default is applied on TOMLConfig itself.
		require.NotNil(t, cfg.RequestTimeout)
		require.Equal(t, DefaultRequestTimeout, cfg.RequestTimeout.Duration())
	})

	t.Run("respects explicit overrides", func(t *testing.T) {
		raw := `
ChainID = "` + chain_selectors.STELLAR_TESTNET.ChainID + `"
[[Nodes]]
Name = "primary"
URL = "https://example.invalid"

[MultiNode]
SelectionMode = "RoundRobin"
NewHeadsPollInterval = "1s"
`
		cfg, err := NewDecodedTOMLConfig(raw)
		require.NoError(t, err)
		require.Equal(t, "RoundRobin", cfg.MultiNode.SelectionMode())
		require.Equal(t, 1*time.Second, cfg.MultiNode.NewHeadsPollInterval())
	})
}

func TestSetDefaults_BalanceMonitor(t *testing.T) {
	t.Parallel()

	t.Run("fills the 30s default", func(t *testing.T) {
		raw := `
ChainID = "` + chain_selectors.STELLAR_TESTNET.ChainID + `"
[[Nodes]]
Name = "primary"
URL = "https://example.invalid"
`
		cfg, err := NewDecodedTOMLConfig(raw)
		require.NoError(t, err)
		require.NotNil(t, cfg.BalanceMonitor.BalancePollPeriod)
		require.Equal(t, 30*time.Second, cfg.BalanceMonitor.BalancePollPeriod.Duration())
	})

	t.Run("respects explicit override", func(t *testing.T) {
		raw := `
ChainID = "` + chain_selectors.STELLAR_TESTNET.ChainID + `"
[[Nodes]]
Name = "primary"
URL = "https://example.invalid"

[BalanceMonitor]
BalancePollPeriod = "10s"
`
		cfg, err := NewDecodedTOMLConfig(raw)
		require.NoError(t, err)
		require.Equal(t, 10*time.Second, cfg.BalanceMonitor.BalancePollPeriod.Duration())
	})
}

// TestSetDefaults_Idempotent ensures double SetDefaults doesn't clobber overrides.
func TestSetDefaults_Idempotent(t *testing.T) {
	t.Parallel()

	raw := `
ChainID = "` + chain_selectors.STELLAR_TESTNET.ChainID + `"
[[Nodes]]
Name = "primary"
URL = "https://example.invalid"

[TxManager]
BroadcastChanSize = 77
[MultiNode]
SelectionMode = "RoundRobin"
`
	cfg, err := NewDecodedTOMLConfig(raw)
	require.NoError(t, err)

	// Snapshot the resolved state after SetDefaults (inside NewDecodedTOMLConfig).
	firstBroadcast := *cfg.TxManager.BroadcastChanSize
	firstSelection := cfg.MultiNode.SelectionMode()
	firstMaxInclusion := *cfg.TxManager.MaxInclusionFee

	// Call SetDefaults again.
	cfg.SetDefaults()

	// User overrides survive; defaults are unchanged.
	require.Equal(t, firstBroadcast, *cfg.TxManager.BroadcastChanSize, "user override must survive double SetDefaults")
	require.Equal(t, firstSelection, cfg.MultiNode.SelectionMode(), "user override must survive double SetDefaults")
	require.Equal(t, firstMaxInclusion, *cfg.TxManager.MaxInclusionFee, "default must be stable across double SetDefaults")
}

// TestSetDefaults_FillsSimulationHints ensures SetDefaults fills built-in hints
// (docs.toml has empty arrays; Resolve fills the built-ins).
func TestSetDefaults_FillsSimulationHints(t *testing.T) {
	t.Parallel()

	raw := `
ChainID = "` + chain_selectors.STELLAR_TESTNET.ChainID + `"
[[Nodes]]
Name = "primary"
URL = "https://example.invalid"
`
	cfg, err := NewDecodedTOMLConfig(raw)
	require.NoError(t, err)
	require.NotEmpty(t, cfg.TxManager.SimulationTerminalHints,
		"SetDefaults should fill built-in simulation hints")
	require.Contains(t, cfg.TxManager.SimulationTerminalHints, "trapped")
	require.NotEmpty(t, cfg.TxManager.SimulationRetryableHints)
	require.Contains(t, cfg.TxManager.SimulationRetryableHints, "timeout")
}

func TestNodeURL_IsNotExposed(t *testing.T) {
	t.Parallel()

	secrets := []string{"SECRETPW", "SECRETKEY", "SECRETQUERY"}

	// A well-formed credentialed URL must stay usable for dialing but not leak when
	// the config is serialised (status APIs) or printed.
	raw := `
ChainID = "` + chain_selectors.STELLAR_TESTNET.ChainID + `"
[[Nodes]]
Name = "primary"
URL = "https://user:SECRETPW@node.example.com/v2/SECRETKEY?apikey=SECRETQUERY"
`
	cfg, err := NewDecodedTOMLConfig(raw)
	require.NoError(t, err)
	require.Equal(t, "https://user:SECRETPW@node.example.com/v2/SECRETKEY?apikey=SECRETQUERY", cfg.Nodes[0].URL.URL().String())

	out, err := cfg.TOMLString()
	require.NoError(t, err)
	for _, s := range secrets {
		require.NotContains(t, out, s)
		require.NotContains(t, cfg.Nodes[0].URL.String(), s)
	}

	// A malformed credentialed URL must not be echoed back in the decode error.
	_, err = NewDecodedTOMLConfig(`
ChainID = "` + chain_selectors.STELLAR_TESTNET.ChainID + `"
[[Nodes]]
Name = "primary"
URL = "https://user:SECRETPW@node.example.com:badport/v2/SECRETKEY?apikey=SECRETQUERY"
`)
	require.Error(t, err)
	for _, s := range secrets {
		require.NotContains(t, err.Error(), s)
	}
}
