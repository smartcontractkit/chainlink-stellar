package adapters

import (
	"testing"

	"github.com/Masterminds/semver/v3"
	chainsel "github.com/smartcontractkit/chain-selectors"
	cldfchain "github.com/smartcontractkit/chainlink-deployments-framework/chain"
	cldf_stellar "github.com/smartcontractkit/chainlink-deployments-framework/chain/stellar"
	cldfops "github.com/smartcontractkit/chainlink-deployments-framework/operations"
	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	api "github.com/smartcontractkit/chainlink-ccip/deployment/authorizedcallers"

	"github.com/smartcontractkit/chainlink-stellar/deployment/ccip/stellarutil"
	fqops "github.com/smartcontractkit/chainlink-stellar/deployment/operations/fee_quoter"
	"github.com/smartcontractkit/chainlink-stellar/deployment/operations/operationstest"
)

func adapterAccountStrkey(t *testing.T, seed string) string {
	t.Helper()
	var raw [32]byte
	copy(raw[:], seed)
	kp, err := keypair.FromRawSeed(raw)
	require.NoError(t, err)
	return kp.Address()
}

func TestStellarAuthorizedCallersAdapterRegistrations(t *testing.T) {
	t.Parallel()
	_, ok := api.GetAuthorizedCallersRegistry().GetAdapter(
		chainsel.FamilyStellar,
		fqops.ContractType,
		semver.MustParse(fqops.Deploy.Version()))
	require.True(t, ok, "FeeQuoter authorized callers adapter registered")
}

func TestStellarAuthorizedCallersAdapter_NormalizeCaller(t *testing.T) {
	t.Parallel()
	a := &StellarAuthorizedCallersAdapter{}

	t.Run("strkey and hex forms canonicalize equal", func(t *testing.T) {
		t.Parallel()
		fromStrkey, err := a.NormalizeCaller(adapterAccountStrkey(t, "01"))
		require.NoError(t, err)
		fromHex, err := a.NormalizeCaller(fromStrkey)
		require.NoError(t, err)
		assert.Equal(t, fromStrkey, fromHex)
		assert.Len(t, fromStrkey, 66) // 0x + 64 hex chars
	})

	t.Run("rejects non-account and malformed callers", func(t *testing.T) {
		t.Parallel()
		for _, c := range []string{
			"",
			"not-an-address",
			"0x0102",                                             // wrong length
			"0xZZ",                                               // not hex
			stellarutil.MustGenerateMockContractID("caller", "not-an-account"), // contract strkey
		} {
			_, err := a.NormalizeCaller(c)
			require.Error(t, err, "caller %q", c)
		}
	})
}

func TestStellarAuthorizedCallersAdapter_ApplyAuthorizedCallerUpdates_errors(t *testing.T) {
	t.Parallel()
	a := &StellarAuthorizedCallersAdapter{}
	in := api.ApplyInput{
		ContractType: fqops.ContractType,
		Version:      semver.MustParse("1.0.0"),
		Update: api.CallerUpdate{
			AddedCallers:   []api.Caller{mustNormalize(t, a, adapterAccountStrkey(t, "01"))},
			RemovedCallers: []api.Caller{mustNormalize(t, a, adapterAccountStrkey(t, "02"))},
		},
	}

	t.Run("sequence metadata", func(t *testing.T) {
		t.Parallel()
		seq := a.ApplyAuthorizedCallerUpdates()
		assert.Equal(t, "stellar:authorized-callers:apply-updates", seq.ID())
		assert.Equal(t, "1.0.0", seq.Version())
	})

	t.Run("missing stellar chain", func(t *testing.T) {
		t.Parallel()
		in := in
		in.ChainSelector = chainsel.STELLAR_LOCALNET.Selector
		_, err := cldfops.ExecuteSequence(operationstest.NewBundle(t), a.ApplyAuthorizedCallerUpdates(), cldfchain.NewBlockChains(nil), in)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found")
	})

	t.Run("address not initialized", func(t *testing.T) {
		t.Parallel()
		sel := uint64(424242420021)
		ch := cldf_stellar.Chain{ChainMetadata: cldf_stellar.ChainMetadata{Selector: sel}}
		chains := cldfchain.NewBlockChains(map[uint64]cldfchain.BlockChain{sel: ch})
		in := in
		in.ChainSelector = sel
		_, err := cldfops.ExecuteSequence(operationstest.NewBundle(t), a.ApplyAuthorizedCallerUpdates(), chains, in)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "call Initialize first")
	})
}

func mustNormalize(t *testing.T, a *StellarAuthorizedCallersAdapter, caller string) api.Caller {
	t.Helper()
	c, err := a.NormalizeCaller(caller)
	require.NoError(t, err)
	return c
}
