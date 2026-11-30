package ccip

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	cldfops "github.com/smartcontractkit/chainlink-deployments-framework/operations"
	tokenpoolbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/token_pool"
	stellardeployment "github.com/smartcontractkit/chainlink-stellar/deployment"
	"github.com/smartcontractkit/chainlink-stellar/deployment/ccip/stellarutil"
	stellarops "github.com/smartcontractkit/chainlink-stellar/deployment/operations"
	lrpops "github.com/smartcontractkit/chainlink-stellar/deployment/operations/lock_release_pool"
	sacops "github.com/smartcontractkit/chainlink-stellar/deployment/operations/sac_token"
	slrpops "github.com/smartcontractkit/chainlink-stellar/deployment/operations/siloed_lock_release_pool"
	"github.com/smartcontractkit/chainlink-stellar/deployment/operations/stellardeps"
	tarops "github.com/smartcontractkit/chainlink-stellar/deployment/operations/token_admin_registry"
	tlbops "github.com/smartcontractkit/chainlink-stellar/deployment/operations/token_lock_box"
	poolops "github.com/smartcontractkit/chainlink-stellar/deployment/operations/token_pool"
)

// See [DevenvTestTokenPoolQualifier].

// initialPoolLiquidity is the amount of SAC base units seeded into the token lock box
// so that inbound release_or_mint calls on the siloed pool have liquidity.
// 100 tokens at 7 decimals = 1_000_000_000 base units.
const initialPoolLiquidity int64 = 1_000_000_000

const testTokenPoolDecimals uint32 = 7

// sacApproveLedgerBuffer is added to the current ledger when approving SAC spend for lockbox deposit.
const sacApproveLedgerBuffer uint32 = 1000

// DeployLockReleaseTestTokenPool deploys legacy lock-release and siloed lock-release (+ lock box)
// test pools. E2E token transfers use the siloed pool; the legacy pool remains available for
// lock-release-specific tests. Intended to run from PostDeployContractsForSelector.
func DeployLockReleaseTestTokenPool(ctx context.Context, opBundle cldfops.Bundle, host CCIPDevenvHost) error {
	tarClient := host.TokenAdminRegistryClient()
	if tarClient == nil {
		return fmt.Errorf("token admin registry client is nil before pool token setup")
	}

	if host.FriendbotURL() == "" {
		host.Logger().Warn().Msg("Friendbot URL not available; skipping test token deployment. Token transfer E2E tests will not work.")
		return nil
	}

	tokenContractID, err := host.CreateTestToken(ctx, host.FriendbotURL())
	if err != nil {
		return fmt.Errorf("failed to create test token: %w", err)
	}
	host.SetTestToken(tokenContractID)

	if err := deployLegacyLockReleasePool(ctx, opBundle, host, tokenContractID); err != nil {
		return err
	}
	if err := deploySiloedLockReleaseTestTokenPool(ctx, opBundle, host, tokenContractID, tarClient.ContractID()); err != nil {
		return err
	}
	return nil
}

func deployLegacyLockReleasePool(ctx context.Context, opBundle cldfops.Bundle, host CCIPDevenvHost, tokenContractID string) error {
	stellarRoot, err := stellarutil.FindStellarRoot()
	if err != nil {
		return fmt.Errorf("find stellar root: %w", err)
	}

	poolWasmPath := filepath.Join(stellarRoot, "target", "wasm32v1-none", "release", "pools_lock_release_pool.wasm")
	if _, statErr := os.Stat(poolWasmPath); os.IsNotExist(statErr) {
		return fmt.Errorf("LockReleasePool WASM not found at %s. Run 'make build'.", poolWasmPath)
	}
	lockBoxWasm := filepath.Join(stellarRoot, "target", "wasm32v1-none", "release", "pools_token_lock_box.wasm")
	if _, statErr := os.Stat(lockBoxWasm); os.IsNotExist(statErr) {
		return fmt.Errorf("TokenLockBox WASM not found at %s. Run 'make build'.", lockBoxWasm)
	}

	host.Logger().Info().Str("wasmPath", poolWasmPath).Msg("Deploying legacy LockRelease pool (post-deploy, not used for E2E transfers)...")
	deployerAddr := host.DeployerKeypair().Address()
	deps := stellardeps.FromDeployer(host.Deployer())

	// The canonical lock-release pool escrows in a single immutable lockbox fixed
	// at `initialize` (EVM `LockReleaseTokenPool.i_lockBox` constructor parity):
	// `release_or_mint` withdraws from the lockbox and `lock_or_burn` deposits the
	// post-fee amount into it, so the pool's own token balance equals only accrued
	// fees. Seed liquidity into the lockbox, not onto the pool address. The legacy
	// pool is a deployed reference artifact (the siloed pool is the one wired for
	// E2E), so its lockbox is deployed + funded here but no remote-chain wiring is
	// needed — a test exercising the legacy pool only has to `apply_chain_updates`
	// for its remote chains.
	lockBoxSalt := stellardeployment.GenerateDeterministicSalt(deployerAddr, "legacy-token-lock-box")
	lockBoxID, err := deployLockBox(ctx, opBundle, deps, lockBoxWasm, lockBoxSalt, tlbops.ConstructorInput{Owner: deployerAddr, Token: tokenContractID})
	if err != nil {
		return fmt.Errorf("legacy pool: %w", err)
	}
	host.Logger().Info().Str("contractID", lockBoxID).Msg("Legacy pool token lock box deployed")

	routerContractID := host.RouterContractID()
	if routerContractID == "" {
		return fmt.Errorf("router contract ID is empty; token pool constructor requires router (deploy core CCIP first)")
	}
	rampRegistryContractID := host.RampRegistryContractID()
	if rampRegistryContractID == "" {
		return fmt.Errorf("ramp registry contract ID is empty; token pool constructor requires ramp registry (deploy core CCIP first)")
	}
	rmnProxyContractID := host.RmnProxyContractID()
	if rmnProxyContractID == "" {
		return fmt.Errorf("rmn proxy contract ID is empty; token pool curse checks require it (deploy core CCIP first)")
	}
	want := lrpops.ConstructorInput{
		ConstructorInput: poolops.ConstructorInput{
			Owner:         deployerAddr,
			Token:         tokenContractID,
			TokenDecimals: testTokenPoolDecimals,
			Router:        routerContractID,
			RampRegistry:  rampRegistryContractID,
			RmnProxy:      rmnProxyContractID,
		},
		LockBox: lockBoxID,
	}
	ctorArgs, err := lrpops.ConstructorArgs(want)
	if err != nil {
		return fmt.Errorf("encode legacy LockRelease pool constructor args: %w", err)
	}
	poolSalt := stellardeployment.GenerateDeterministicSalt(deployerAddr, "lock-release-pool")
	poolRep, err := cldfops.ExecuteOperation(opBundle, poolops.Deploy, deps, stellarops.DeployInput{WasmPath: poolWasmPath, Salt: poolSalt, ConstructorArgs: ctorArgs})
	if err != nil {
		return fmt.Errorf("failed to deploy legacy LockRelease pool: %w", err)
	}
	poolContractID := poolRep.Output.ContractID
	if err := lrpops.VerifyConstructed(ctx, deps.Invoker, poolContractID, want); err != nil {
		return fmt.Errorf("legacy LockRelease pool %s constructor state: %w", poolContractID, err)
	}
	host.SetLegacyLockReleasePool(poolContractID)
	host.Logger().Info().Str("contractID", poolContractID).Msg("Legacy LockRelease pool deployed")

	if _, err := cldfops.ExecuteOperation(opBundle, tlbops.AddAllowedCallers, deps, tlbops.AddAllowedCallersInput{
		ContractID: lockBoxID,
		Callers:    []string{poolContractID, deployerAddr},
	}); err != nil {
		return fmt.Errorf("add legacy pool and deployer as lock box callers: %w", err)
	}

	expirationLedger, err := host.LatestLedgerSequence(ctx)
	if err != nil {
		host.Logger().Warn().Err(err).Msg("could not read latest ledger; using far-future SAC approve expiration")
		expirationLedger = 9_999_999
	} else {
		expirationLedger += sacApproveLedgerBuffer
	}
	if _, err := cldfops.ExecuteOperation(opBundle, sacops.Approve, deps, sacops.ApproveInput{
		ContractID:       tokenContractID,
		From:             deployerAddr,
		Spender:          lockBoxID,
		Amount:           initialPoolLiquidity,
		ExpirationLedger: expirationLedger,
	}); err != nil {
		return fmt.Errorf("approve legacy lock box to pull SAC for deposit: %w", err)
	}
	if _, err := cldfops.ExecuteOperation(opBundle, tlbops.Deposit, deps, tlbops.DepositInput{
		ContractID: lockBoxID,
		Caller:     deployerAddr,
		Amount:     initialPoolLiquidity,
	}); err != nil {
		return fmt.Errorf("deposit SAC liquidity into legacy lock box: %w", err)
	}
	host.Logger().Info().
		Str("lockBox", lockBoxID).
		Str("pool", poolContractID).
		Int64("amount", initialPoolLiquidity).
		Msg("Funded legacy pool lock box with SAC liquidity (pool balance is fees-only)")
	return nil
}

func deploySiloedLockReleaseTestTokenPool(
	ctx context.Context,
	opBundle cldfops.Bundle,
	host CCIPDevenvHost,
	tokenContractID, tarID string,
) error {
	stellarRoot, err := stellarutil.FindStellarRoot()
	if err != nil {
		return fmt.Errorf("find stellar root: %w", err)
	}

	lockBoxWasm := filepath.Join(stellarRoot, "target", "wasm32v1-none", "release", "pools_token_lock_box.wasm")
	if _, statErr := os.Stat(lockBoxWasm); os.IsNotExist(statErr) {
		return fmt.Errorf("TokenLockBox WASM not found at %s. Run 'make build'.", lockBoxWasm)
	}
	siloedWasm := filepath.Join(stellarRoot, "target", "wasm32v1-none", "release", "pools_siloed_lock_release_pool.wasm")
	if _, statErr := os.Stat(siloedWasm); os.IsNotExist(statErr) {
		return fmt.Errorf("SiloedLockReleasePool WASM not found at %s. Run 'make build'.", siloedWasm)
	}

	deployerAddr := host.DeployerKeypair().Address()
	deps := stellardeps.FromDeployer(host.Deployer())

	lockBoxSalt := stellardeployment.GenerateDeterministicSalt(deployerAddr, "token-lock-box")
	lockBoxID, err := deployLockBox(ctx, opBundle, deps, lockBoxWasm, lockBoxSalt, tlbops.ConstructorInput{Owner: deployerAddr, Token: tokenContractID})
	if err != nil {
		return err
	}
	host.SetTokenLockBox(lockBoxID)
	host.Logger().Info().Str("contractID", lockBoxID).Msg("Token lock box deployed")

	rmnProxyContractID := host.RmnProxyContractID()
	if rmnProxyContractID == "" {
		return fmt.Errorf("rmn proxy contract ID is empty; token pool curse checks require it (deploy core CCIP first)")
	}
	want := poolops.ConstructorInput{
		Owner:         deployerAddr,
		Token:         tokenContractID,
		TokenDecimals: testTokenPoolDecimals,
		Router:        host.RouterContractID(),
		RampRegistry:  host.RampRegistryContractID(),
		RmnProxy:      rmnProxyContractID,
	}
	ctorArgs, err := slrpops.ConstructorArgs(want)
	if err != nil {
		return fmt.Errorf("encode siloed lock-release pool constructor args: %w", err)
	}
	siloedSalt := stellardeployment.GenerateDeterministicSalt(deployerAddr, "siloed-lock-release-pool")
	siloedRep, err := cldfops.ExecuteOperation(opBundle, slrpops.Deploy, deps, stellarops.DeployInput{WasmPath: siloedWasm, Salt: siloedSalt, ConstructorArgs: ctorArgs})
	if err != nil {
		return fmt.Errorf("deploy siloed lock-release pool: %w", err)
	}
	siloedPoolID := siloedRep.Output.ContractID
	if err := poolops.VerifyConstructed(ctx, deps.Invoker, siloedPoolID, want); err != nil {
		return fmt.Errorf("siloed lock-release pool %s constructor state: %w", siloedPoolID, err)
	}

	if _, err := cldfops.ExecuteOperation(opBundle, tlbops.AddAllowedCallers, deps, tlbops.AddAllowedCallersInput{
		ContractID: lockBoxID,
		Callers:    []string{siloedPoolID, deployerAddr},
	}); err != nil {
		return fmt.Errorf("add siloed pool and deployer as lock box callers: %w", err)
	}

	expirationLedger, err := host.LatestLedgerSequence(ctx)
	if err != nil {
		host.Logger().Warn().Err(err).Msg("could not read latest ledger; using far-future SAC approve expiration")
		expirationLedger = 9_999_999
	} else {
		expirationLedger += sacApproveLedgerBuffer
	}
	if _, err := cldfops.ExecuteOperation(opBundle, sacops.Approve, deps, sacops.ApproveInput{
		ContractID:       tokenContractID,
		From:             deployerAddr,
		Spender:          lockBoxID,
		Amount:           initialPoolLiquidity,
		ExpirationLedger: expirationLedger,
	}); err != nil {
		return fmt.Errorf("approve lock box to pull SAC for deposit: %w", err)
	}
	if _, err := cldfops.ExecuteOperation(opBundle, tlbops.Deposit, deps, tlbops.DepositInput{
		ContractID: lockBoxID,
		Caller:     deployerAddr,
		Amount:     initialPoolLiquidity,
	}); err != nil {
		return fmt.Errorf("deposit SAC liquidity into lock box: %w", err)
	}
	host.Logger().Info().
		Str("lockBox", lockBoxID).
		Int64("amount", initialPoolLiquidity).
		Msg("Funded token lock box with SAC liquidity for inbound transfers")

	siloedClient := tokenpoolbindings.NewTokenPoolClient(host.Deployer(), siloedPoolID)
	host.SetTokenPool(siloedPoolID, siloedClient)
	host.Logger().Info().Str("contractID", siloedPoolID).Msg("Siloed lock-release pool ready for E2E token transfers")

	if _, err := cldfops.ExecuteOperation(opBundle, tarops.ProposeAdministrator, deps, tarops.ProposeAdministratorInput{
		ContractID:    tarID,
		Caller:        deployerAddr,
		LocalToken:    tokenContractID,
		Administrator: deployerAddr,
	}); err != nil {
		return fmt.Errorf("propose administrator in TokenAdminRegistry: %w", err)
	}
	if _, err := cldfops.ExecuteOperation(opBundle, tarops.AcceptAdminRole, deps, tarops.AcceptAdminRoleInput{
		ContractID: tarID,
		LocalToken: tokenContractID,
	}); err != nil {
		return fmt.Errorf("accept admin role in TokenAdminRegistry: %w", err)
	}
	poolID := siloedPoolID
	if _, err := cldfops.ExecuteOperation(opBundle, tarops.SetPool, deps, tarops.SetPoolInput{
		ContractID: tarID,
		LocalToken: tokenContractID,
		Pool:       &poolID,
	}); err != nil {
		return fmt.Errorf("register siloed pool in TokenAdminRegistry: %w", err)
	}
	host.Logger().Info().
		Str("token", tokenContractID).
		Str("pool", siloedPoolID).
		Msg("Siloed token pool registered in TokenAdminRegistry")
	return nil
}

// deployLockBox creates a token lock box through its constructor and reads
// back its owner and token.
func deployLockBox(ctx context.Context, opBundle cldfops.Bundle, deps stellardeps.StellarDeps, wasmPath string, salt [32]byte, want tlbops.ConstructorInput) (string, error) {
	ctorArgs, err := tlbops.ConstructorArgs(want)
	if err != nil {
		return "", fmt.Errorf("encode token lock box constructor args: %w", err)
	}
	rep, err := cldfops.ExecuteOperation(opBundle, tlbops.Deploy, deps, stellarops.DeployInput{WasmPath: wasmPath, Salt: salt, ConstructorArgs: ctorArgs})
	if err != nil {
		return "", fmt.Errorf("deploy token lock box: %w", err)
	}
	id := rep.Output.ContractID
	if err := tlbops.VerifyConstructed(ctx, deps.Invoker, id, want); err != nil {
		return "", fmt.Errorf("token lock box %s constructor state: %w", id, err)
	}
	return id, nil
}
