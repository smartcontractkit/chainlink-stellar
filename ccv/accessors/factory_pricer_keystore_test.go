package accessors

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/rs/zerolog"
	chainsel "github.com/smartcontractkit/chain-selectors"
	"github.com/smartcontractkit/chainlink-ccv/pkg/chainaccess"
	"github.com/smartcontractkit/chainlink-ccv/protocol"
	"github.com/smartcontractkit/chainlink-common/keystore"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
	"github.com/smartcontractkit/chainlink-stellar/ccv/common"
	sourcereader "github.com/smartcontractkit/chainlink-stellar/ccv/source_reader"
)

// newPricerKeyedAccessor builds a pricer-configured accessor through the real
// factory path with a family TOML whose passphrase matches the chain ID's
// canonical one, so wirePricer's cross-check passes.
func newPricerKeyedAccessor(t *testing.T, keyName string, passphrase string) (*accessor, keystore.Keystore) {
	t.Helper()
	sel := chainsel.STELLAR_LOCALNET.Selector
	selStr := selStr(t, sel)
	canonical, err := chainsel.StellarPassphraseFromChainId(chainsel.STELLAR_LOCALNET.ChainID)
	require.NoError(t, err)
	if passphrase == "" {
		passphrase = canonical
	}

	tomlPath := filepath.Join(t.TempDir(), "stellar.toml")
	toml := `
[reader_configs.` + selStr + `]
network_passphrase = "` + passphrase + `"
soroban_rpc_url = "http://localhost:8000"
`
	require.NoError(t, os.WriteFile(tomlPath, []byte(toml), 0o600))
	t.Setenv(StellarConfigPathEnv, tomlPath)

	fqStrkey, err := scval.HexToContractStrkey(validContractHex)
	require.NoError(t, err)
	gc := chainaccess.GenericConfig{
		FeeQuoterAddresses: map[string]string{selStr: validContractHex},
		ChainConfiguration: map[string]chainaccess.DestinationChainConfig{
			selStr: {TransmitterKeyName: keyName},
		},
	}
	factory, err := CreateStellarAccessorFactory(logger.Test(t), gc)
	require.NoError(t, err)
	acc, err := factory.GetAccessor(context.Background(), protocol.ChainSelector(sel))
	require.NoError(t, err)
	a, ok := acc.(*accessor)
	require.True(t, ok)
	require.Equal(t, fqStrkey, a.pricerCfg.feeQuoterID)

	ks := newTestKeystore(t)
	return a, ks
}

func selStr(t *testing.T, sel uint64) string {
	t.Helper()
	return strconv.FormatUint(sel, 10)
}

func TestSetKeystore_PricerWiring(t *testing.T) {
	ctx := context.Background()

	t.Run("keyed: TXM attached, service addresses set, degraded nil", func(t *testing.T) {
		a, ks := newPricerKeyedAccessor(t, "pricer/stellar_key", "")
		createKey(t, ks, "pricer/stellar_key", keystore.Ed25519)

		require.NoError(t, a.SetKeystore(ctx, ks))
		t.Cleanup(func() { require.NoError(t, a.Close()) })

		txmInst, from := a.feeQuoterWriter.txmState()
		require.NotNil(t, txmInst, "writer must be TXM-backed after SetKeystore")
		require.NotEmpty(t, from)

		a.mu.Lock()
		self := append([]string(nil), a.feeQuoterReader.self...)
		a.mu.Unlock()
		require.Len(t, self, 1)
		assert.Equal(t, from, self[0], "the reader must look for the pricer key's address in the authorized callers")

		require.NoError(t, a.Degraded())
	})

	t.Run("missing pricer key: writer stays log-only, degraded reports it", func(t *testing.T) {
		a, ks := newPricerKeyedAccessor(t, "pricer/stellar_key", "")
		// No key created under the pricer key name.

		require.NoError(t, a.SetKeystore(ctx, ks))
		txmInst, _ := a.feeQuoterWriter.txmState()
		require.Nil(t, txmInst, "writer must stay log-only without the key")

		err := a.Degraded()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "load pricer keystore signer")
	})

	t.Run("passphrase mismatch: writer stays log-only, degraded reports it", func(t *testing.T) {
		a, ks := newPricerKeyedAccessor(t, "pricer/stellar_key", "Network Mismatch ; Not Real")
		createKey(t, ks, "pricer/stellar_key", keystore.Ed25519)

		require.NoError(t, a.SetKeystore(ctx, ks))
		txmInst, _ := a.feeQuoterWriter.txmState()
		require.Nil(t, txmInst)

		err := a.Degraded()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "network passphrase mismatch")
	})

	t.Run("retry after the key appears", func(t *testing.T) {
		a, ks := newPricerKeyedAccessor(t, "pricer/stellar_key", "")
		require.NoError(t, a.SetKeystore(ctx, ks))
		require.Error(t, a.Degraded(), "first call degrades: no key yet")

		createKey(t, ks, "pricer/stellar_key", keystore.Ed25519)
		require.NoError(t, a.SetKeystore(ctx, ks))
		t.Cleanup(func() { require.NoError(t, a.Close()) })

		txmInst, _ := a.feeQuoterWriter.txmState()
		require.NotNil(t, txmInst, "second SetKeystore must retry the wiring")
		require.NoError(t, a.Degraded())
	})

	t.Run("identity failure after wiring: stop, degrade, recover", func(t *testing.T) {
		a, ks := newPricerKeyedAccessor(t, "pricer/stellar_key", "")
		createKey(t, ks, "pricer/stellar_key", keystore.Ed25519)
		require.NoError(t, a.SetKeystore(ctx, ks))
		old := a.pricerTxm
		require.NotNil(t, old)

		a.mu.Lock()
		a.networkVerify = func(context.Context, sourcereader.ReaderConfig, protocol.ChainSelector, zerolog.Logger) error {
			return errors.New("wrong network")
		}
		a.mu.Unlock()
		require.NoError(t, a.SetKeystore(ctx, ks))

		txmInst, _ := a.feeQuoterWriter.txmState()
		require.Nil(t, txmInst, "the failed re-verification must leave the writer log-only")
		require.Error(t, a.Degraded())
		require.Error(t, old.Close(), "the old TXM was already stopped by the failure path")

		a.mu.Lock()
		a.networkVerify = nil
		a.mu.Unlock()
		require.NoError(t, a.SetKeystore(ctx, ks))
		t.Cleanup(func() { require.NoError(t, a.Close()) })
		txmInst, _ = a.feeQuoterWriter.txmState()
		require.NotNil(t, txmInst, "a later SetKeystore must re-wire")
		require.NoError(t, a.Degraded())
	})

	t.Run("shared signing key with the executor is rejected", func(t *testing.T) {
		// Both configs fall back to the same default TransmitterKeyName: the
		// combined deployment must be refused until distinct keys are configured.
		selStr := strconv.FormatUint(chainsel.STELLAR_LOCALNET.Selector, 10)
		gas, err := (&common.PricerConfig{}).Resolved()
		require.NoError(t, err)
		f := &factory{
			lggr:         logger.Test(t),
			readerConfig: map[string]sourcereader.ReaderConfig{selStr: {SorobanRPCURL: "http://localhost:8000", NetworkPassphrase: "p"}},
			destConfig:   map[string]destinationConfig{selStr: {keyName: common.StellarTransmitterKeyName}},
			pricerConfig: map[string]pricerChainConfig{selStr: {feeQuoterID: validContractHex, keyName: common.StellarTransmitterKeyName, gas: gas}},
		}
		acc, err := f.GetAccessor(ctx, protocol.ChainSelector(chainsel.STELLAR_LOCALNET.Selector))
		require.NoError(t, err)
		a := acc.(*accessor)

		ks := newTestKeystore(t)
		createKey(t, ks, common.StellarTransmitterKeyName, keystore.Ed25519)
		require.NoError(t, a.SetKeystore(ctx, ks))

		txmInst, _ := a.feeQuoterWriter.txmState()
		require.Nil(t, txmInst, "the shared key must keep the writer log-only")
		err = a.Degraded()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "distinct transmitter_key_name")
	})

	t.Run("Close stops the TXM", func(t *testing.T) {
		a, ks := newPricerKeyedAccessor(t, "pricer/stellar_key", "")
		createKey(t, ks, "pricer/stellar_key", keystore.Ed25519)
		require.NoError(t, a.SetKeystore(ctx, ks))
		txClosed := a.pricerTxm
		require.NotNil(t, txClosed)

		require.NoError(t, a.Close())
		// The manager's own StopOnce reports already-stopped; the accessor
		// itself is nil-safe once the manager is detached.
		require.Error(t, txClosed.Close())
		require.NoError(t, a.Close())
	})

	t.Run("nil keystore: unwired writer reports degraded", func(t *testing.T) {
		a, _ := newPricerKeyedAccessor(t, "pricer/stellar_key", "")
		require.NoError(t, a.SetKeystore(ctx, nil))

		txmInst, _ := a.feeQuoterWriter.txmState()
		require.Nil(t, txmInst)
		err := a.Degraded()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not keyed")
	})

	t.Run("no pricer config: nothing wires, degraded nil", func(t *testing.T) {
		selStr := strconv.FormatUint(chainsel.STELLAR_LOCALNET.Selector, 10)
		f := NewReaderFactory(logger.Test(t), map[string]sourcereader.ReaderConfig{
			selStr: {SorobanRPCURL: "http://localhost:8000", NetworkPassphrase: "p"},
		})
		acc, err := f.GetAccessor(ctx, protocol.ChainSelector(chainsel.STELLAR_LOCALNET.Selector))
		require.NoError(t, err)
		a := acc.(*accessor)

		require.NoError(t, a.SetKeystore(ctx, newTestKeystore(t)))
		require.NoError(t, a.Degraded())
		require.Nil(t, a.feeQuoterWriter, "no pricer config means no writer at all")
		require.NoError(t, a.Close())
	})
}
