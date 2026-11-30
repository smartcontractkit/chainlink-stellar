package adapters

import (
	"context"
	"crypto/sha256"
	"math/big"
	"os"
	"path/filepath"
	"testing"

	"github.com/Masterminds/semver/v3"
	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stellar/go-stellar-sdk/xdr"
	"github.com/stretchr/testify/require"

	tokens "github.com/smartcontractkit/chainlink-ccip/deployment/tokens"
	ccipsequences "github.com/smartcontractkit/chainlink-ccip/deployment/utils/sequences"
	cldf_chain "github.com/smartcontractkit/chainlink-deployments-framework/chain"
	"github.com/smartcontractkit/chainlink-deployments-framework/datastore"
	cldf_ops "github.com/smartcontractkit/chainlink-deployments-framework/operations"
	cldflogger "github.com/smartcontractkit/chainlink-deployments-framework/pkg/logger"

	tarbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/token_admin_registry"
	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
	stellardeployment "github.com/smartcontractkit/chainlink-stellar/deployment"
	stellarccip "github.com/smartcontractkit/chainlink-stellar/deployment/ccip"
	"github.com/smartcontractkit/chainlink-stellar/deployment/ccip/stellarutil"
	"github.com/smartcontractkit/chainlink-stellar/deployment/operations/operationstest"
	"github.com/smartcontractkit/chainlink-stellar/deployment/operations/stellardeps"
	stellarsequences "github.com/smartcontractkit/chainlink-stellar/deployment/sequences"
)

const adapterTestPassphrase = "Test SDF Network ; September 2015"

type adapterLedger map[string]xdr.Hash

func (l adapterLedger) ContractInstanceState(_ context.Context, id string) (bool, xdr.Hash, error) {
	h, ok := l[id]
	return ok, h, nil
}

// predictingDeployer lands each contract at the ID its salt predicts, as the
// chain does, and records every creation.
type predictingDeployer struct {
	deployer string
	created  []string
}

func (d *predictingDeployer) DeployContractWithArgs(_ context.Context, _ string, salt [32]byte, _ []xdr.ScVal) (string, error) {
	id, err := stellardeployment.ComputeContractID(adapterTestPassphrase, d.deployer, salt)
	if err != nil {
		return "", err
	}
	d.created = append(d.created, id)
	return id, nil
}

type tokenDeployFixture struct {
	b           cldf_ops.Bundle
	inv         *operationstest.RecordingInvoker
	deployer    *predictingDeployer
	deps        stellarsequences.ComponentDeps
	releaseWasm releaseWasmFunc
}

func newTokenDeployFixture(t *testing.T, ledger adapterLedger) tokenDeployFixture {
	t.Helper()
	seed := sha256.Sum256([]byte("stellar-token-adapter-deploy-test"))
	kp, err := keypair.FromRawSeed(seed)
	require.NoError(t, err)
	wasm := filepath.Join(t.TempDir(), "contract.wasm")
	require.NoError(t, os.WriteFile(wasm, []byte("wasm-bytes"), 0o644))

	inv := operationstest.NewRecordingInvoker()
	dep := &predictingDeployer{deployer: kp.Address()}
	return tokenDeployFixture{
		b:        cldf_ops.NewBundle(func() context.Context { return t.Context() }, cldflogger.Nop(), cldf_ops.NewMemoryReporter()),
		inv:      inv,
		deployer: dep,
		deps: stellarsequences.ComponentDeps{
			StellarDeps:       stellardeps.StellarDeps{Deploy: dep, Invoker: inv},
			NetworkPassphrase: adapterTestPassphrase,
			DeployerAddress:   kp.Address(),
			Ledger:            ledger,
		},
		releaseWasm: func(string, string) (string, error) { return wasm, nil },
	}
}

// stubBnmReadback makes the BnM constructor readback and the deployer balance
// read return what a fresh token with balance bal would.
func (f tokenDeployFixture) stubBnmReadback(symbol string, bal *big.Int) {
	admin := scval.AddressToScVal(f.deps.DeployerAddress)
	name := scval.StringToScVal(symbol)
	decimals := scval.Uint32ToScVal(bnmTokenDecimals)
	balance := scval.I128ToScVal(bal)
	f.inv.WithSimulateResultForFn("owner", &admin).
		WithSimulateResultForFn("admin", &admin).
		WithSimulateResultForFn("name", &name).
		WithSimulateResultForFn("symbol", &name).
		WithSimulateResultForFn("decimals", &decimals).
		WithSimulateResultForFn("balance", &balance)
}

func (f tokenDeployFixture) mintAsAmounts(t *testing.T) []*big.Int {
	t.Helper()
	var out []*big.Int
	for _, rec := range f.inv.Invocations() {
		if rec.Fn != "mint_as" {
			continue
		}
		amount, err := scval.I128FromScVal(rec.Args[2])
		require.NoError(t, err)
		out = append(out, amount)
	}
	return out
}

func tokenUnits(n int64) *big.Int {
	return new(big.Int).Mul(big.NewInt(n), big.NewInt(10_000_000))
}

func TestDeployToken_PreMintMintsOnlyTheShortfall(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		balance  *big.Int
		wantMint []*big.Int
	}{
		{name: "below target", balance: tokenUnits(30), wantMint: []*big.Int{tokenUnits(70)}},
		{name: "equal to target", balance: tokenUnits(100), wantMint: nil},
		{name: "above target", balance: tokenUnits(150), wantMint: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// #given a fresh token whose deployer already holds tc.balance
			f := newTokenDeployFixture(t, adapterLedger{})
			f.stubBnmReadback("TKN", tc.balance)
			preMint := uint64(100)

			// #when the token deploy runs with a 100-token pre-mint target
			out, err := deployToken(f.b, f.deps, tokens.DeployTokenInput{
				ChainSelector: 1, Symbol: "TKN", PreMint: &preMint, ExistingDataStore: dataStoreWith(t),
			}, f.releaseWasm)

			// #then it creates the token once and mints only the shortfall
			require.NoError(t, err)
			require.Len(t, f.deployer.created, 1)
			require.Len(t, out.Addresses, 1)
			require.Equal(t, tc.wantMint, f.mintAsAmounts(t))
		})
	}
}

func TestDeployToken_ExistingHexRefRerunSendsNothing(t *testing.T) {
	t.Parallel()
	// #given a token ref in the datastore's hex form whose instance is live
	tokenID := predictedAdapterID(t, "bnm-token-TKN")
	f := newTokenDeployFixture(t, adapterLedger{tokenID: {0x01}})
	ref := hexRef(t, stellarccip.BnmTokenDatastoreRef(), "TKN", tokenID)
	preMint := uint64(100)

	// #when the token deploy reruns
	out, err := deployToken(f.b, f.deps, tokens.DeployTokenInput{
		ChainSelector: 1, Symbol: "TKN", PreMint: &preMint, ExistingDataStore: dataStoreWith(t, ref),
	}, f.releaseWasm)

	// #then it returns the ref with no creation and no invocation
	require.NoError(t, err)
	require.Equal(t, []datastore.AddressRef{ref}, out.Addresses)
	require.Empty(t, f.deployer.created)
	require.Empty(t, f.inv.Invocations())
}

func TestDeployToken_ExistingStrkeyRefIsReturnedAsHex(t *testing.T) {
	t.Parallel()
	// #given a hand-recorded strkey token ref whose instance is live
	tokenID := predictedAdapterID(t, "bnm-token-TKN")
	f := newTokenDeployFixture(t, adapterLedger{tokenID: {0x01}})
	want := hexRef(t, stellarccip.BnmTokenDatastoreRef(), "TKN", tokenID)
	strkeyRef := want
	strkeyRef.Address = tokenID

	// #when the token deploy reruns
	out, err := deployToken(f.b, f.deps, tokens.DeployTokenInput{
		ChainSelector: 1, Symbol: "TKN", ExistingDataStore: dataStoreWith(t, strkeyRef),
	}, f.releaseWasm)

	// #then it returns the hex form that the pool deploy can decode, sending nothing
	require.NoError(t, err)
	require.Equal(t, []datastore.AddressRef{want}, out.Addresses)
	require.Empty(t, f.inv.Invocations())
}

func TestRegisterTokenPool_SkipsStepsAnEarlierRunLanded(t *testing.T) {
	t.Parallel()
	tarID := predictedAdapterID(t, "tar")
	tokenID := predictedAdapterID(t, "token")
	poolID := predictedAdapterID(t, "pool")
	other := predictedAdapterID(t, "other")
	deployer := newTokenDeployFixture(t, adapterLedger{}).deps.DeployerAddress
	for _, tc := range []struct {
		name    string
		cfg     tarbindings.TokenConfig
		wantFns []string
		wantErr string
	}{
		{name: "unregistered token", cfg: tarbindings.TokenConfig{}, wantFns: []string{"propose_administrator", "accept_admin_role", "set_pool"}},
		{name: "proposed but not accepted", cfg: tarbindings.TokenConfig{PendingAdministrator: &deployer}, wantFns: []string{"accept_admin_role", "set_pool"}},
		{name: "accepted without pool", cfg: tarbindings.TokenConfig{Administrator: &deployer}, wantFns: []string{"set_pool"}},
		{name: "fully registered", cfg: tarbindings.TokenConfig{Administrator: &deployer, TokenPool: &poolID}, wantFns: nil},
		{name: "another pool registered", cfg: tarbindings.TokenConfig{Administrator: &deployer, TokenPool: &other}, wantFns: []string{"set_pool"}},
		{name: "another administrator", cfg: tarbindings.TokenConfig{Administrator: &other}, wantErr: "already has TokenAdminRegistry administrator"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// #given the registry holds tc.cfg for the token
			f := newTokenDeployFixture(t, adapterLedger{})
			cfg, err := tc.cfg.ToScVal()
			require.NoError(t, err)
			f.inv.WithSimulateResultForFn("get_token_config", &cfg)

			// #when the pool is registered
			err = registerTokenPool(f.b, f.deps.StellarDeps, tarID, tokenID, poolID, deployer)

			// #then only the missing steps are sent
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Empty(t, f.inv.Invocations())
				return
			}
			require.NoError(t, err)
			var fns []string
			for _, rec := range f.inv.Invocations() {
				fns = append(fns, rec.Fn)
			}
			require.Equal(t, tc.wantFns, fns)
		})
	}
}

func TestDeployToken_ExistingRefWithMissingInstanceErrors(t *testing.T) {
	t.Parallel()
	// #given a token ref whose instance is gone from the ledger
	f := newTokenDeployFixture(t, adapterLedger{})
	ref := hexRef(t, stellarccip.BnmTokenDatastoreRef(), "TKN", predictedAdapterID(t, "bnm-token-TKN"))

	// #when the token deploy reruns
	_, err := deployToken(f.b, f.deps, tokens.DeployTokenInput{
		ChainSelector: 1, Symbol: "TKN", ExistingDataStore: dataStoreWith(t, ref),
	}, f.releaseWasm)

	// #then it names the missing instance and creates nothing
	require.ErrorContains(t, err, "no live contract instance")
	require.Empty(t, f.deployer.created)
}

func TestDeployTokenPool_ExistingRefWithMissingInstanceErrors(t *testing.T) {
	t.Parallel()
	// #given a pool ref whose instance is gone from the ledger
	f := newTokenDeployFixture(t, adapterLedger{})
	poolRef := stellarccip.DatastoreSorobanContractRef{
		Type: datastore.ContractType(stellarccip.DevenvCatalogBurnMintTokenPoolType), Version: semver.MustParse("2.0.0"),
	}
	ref := hexRef(t, poolRef, "TKN", predictedAdapterID(t, "burn-mint-pool-TKN"))

	// #when the pool deploy reruns
	_, err := deployTokenPool(f.b, f.deps, tokens.DeployTokenPoolInput{
		ChainSelector: 1, PoolType: stellarccip.DevenvCatalogBurnMintTokenPoolType, TokenPoolVersion: semver.MustParse("2.0.0"),
		TokenPoolQualifier: "TKN", ExistingDataStore: dataStoreWith(t, ref),
	}, f.releaseWasm)

	// #then it names the missing instance and creates nothing
	require.ErrorContains(t, err, "no live contract instance")
	require.Empty(t, f.deployer.created)
}

func TestAdapterDeploySequences_ReportsAtOldVersionDoNotReplay(t *testing.T) {
	t.Parallel()
	preMint := uint64(1)
	for _, tc := range []struct {
		name string
		run  func(cldf_ops.Bundle) error
		def  cldf_ops.Definition
		in   any
	}{
		{
			name: "DeployToken",
			def:  cldf_ops.Definition{ID: stellarDeployToken.ID(), Description: stellarDeployToken.Description()},
			in:   tokens.DeployTokenInput{ChainSelector: 1, Symbol: "TKN", PreMint: &preMint},
			run: func(b cldf_ops.Bundle) error {
				_, err := cldf_ops.ExecuteSequence(b, stellarDeployToken, cldf_chain.BlockChains{},
					tokens.DeployTokenInput{ChainSelector: 1, Symbol: "TKN", PreMint: &preMint})
				return err
			},
		},
		{
			name: "DeployTokenPoolForToken",
			def:  cldf_ops.Definition{ID: stellarDeployTokenPool.ID(), Description: stellarDeployTokenPool.Description()},
			in:   tokens.DeployTokenPoolInput{ChainSelector: 1, TokenPoolVersion: semver.MustParse("2.0.0"), TokenPoolQualifier: "TKN"},
			run: func(b cldf_ops.Bundle) error {
				_, err := cldf_ops.ExecuteSequence(b, stellarDeployTokenPool, cldf_chain.BlockChains{},
					tokens.DeployTokenPoolInput{ChainSelector: 1, TokenPoolVersion: semver.MustParse("2.0.0"), TokenPoolQualifier: "TKN"})
				return err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// #given a successful 2.0.0 report for identical input, as staging stores
			tc.def.Version = semver.MustParse("2.0.0")
			stale := cldf_ops.NewReport(tc.def, tc.in, ccipsequences.OnChainOutput{}, nil)
			reporter := cldf_ops.NewMemoryReporter(cldf_ops.WithReports([]cldf_ops.Report[any, any]{stale.ToGenericReport()}))
			b := cldf_ops.NewBundle(func() context.Context { return t.Context() }, cldflogger.Nop(), reporter)

			// #when the current sequence runs
			err := tc.run(b)

			// #then it executes instead of replaying: no chain is configured, so it fails
			require.ErrorContains(t, err, "stellar chain 1 not found")
		})
	}
}

func predictedAdapterID(t *testing.T, saltLabel string) string {
	t.Helper()
	seed := sha256.Sum256([]byte("stellar-token-adapter-deploy-test"))
	kp, err := keypair.FromRawSeed(seed)
	require.NoError(t, err)
	salt := stellardeployment.GenerateDeterministicSalt(kp.Address(), saltLabel)
	id, err := stellardeployment.ComputeContractID(adapterTestPassphrase, kp.Address(), salt)
	require.NoError(t, err)
	return id
}

func hexRef(t *testing.T, ref stellarccip.DatastoreSorobanContractRef, qualifier, contractID string) datastore.AddressRef {
	t.Helper()
	hexAddr, err := stellarutil.StrkeyToHex(contractID)
	require.NoError(t, err)
	ref.Qualifier = qualifier
	return ref.FullAddressRef(1, hexAddr)
}

func dataStoreWith(t *testing.T, refs ...datastore.AddressRef) datastore.DataStore {
	t.Helper()
	ds := datastore.NewMemoryDataStore()
	for _, r := range refs {
		require.NoError(t, ds.AddressRefStore.Add(r))
	}
	return ds.Seal()
}
