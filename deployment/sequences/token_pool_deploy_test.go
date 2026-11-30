package sequences

import (
	"math/big"
	"testing"

	"github.com/stellar/go-stellar-sdk/xdr"
	"github.com/stretchr/testify/require"

	cldf_ops "github.com/smartcontractkit/chainlink-deployments-framework/operations"

	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
	stellarops "github.com/smartcontractkit/chainlink-stellar/deployment/operations"
)

func TestTokenAndPoolSequences_CreateThroughConstructorAndReadBack(t *testing.T) {
	t.Parallel()
	token, router, rampRegistry, rmnProxy := predictedID(t, "token"), predictedID(t, "router"), predictedID(t, "ramp-registry"), predictedID(t, "rmn-proxy")
	lockBox, caller, engine := predictedID(t, "lock-box"), predictedID(t, "caller"), predictedID(t, "policy-engine")
	for _, tc := range []struct {
		name     string
		wasm     string
		deployOp string
		run      func(cldf_ops.Bundle, ComponentDeps, string) (ComponentDeployOutput, error)
	}{
		{"BnM token", "bnm_token.wasm", "bnm-token:deploy", func(b cldf_ops.Bundle, d ComponentDeps, w string) (ComponentDeployOutput, error) {
			return execComponentSequence(b, d, DeployBnmToken, DeployBnmTokenContractInput{ChainSelector: 1, WasmPath: w})
		}},
		{"LINK token", "link_token.wasm", "link-token:deploy", func(b cldf_ops.Bundle, d ComponentDeps, w string) (ComponentDeployOutput, error) {
			return execComponentSequence(b, d, DeployLinkToken, DeployLinkTokenInput{ChainSelector: 1, WasmPath: w})
		}},
		{"burn-mint pool", "pools_burn_mint_pool.wasm", "burn-mint-pool:deploy", func(b cldf_ops.Bundle, d ComponentDeps, w string) (ComponentDeployOutput, error) {
			return execComponentSequence(b, d, DeployBurnMintPool, DeployBurnMintPoolInput{
				ChainSelector: 1, Qualifier: "TKN", WasmPath: w, Token: token, TokenDecimals: 7, Router: router, RampRegistry: rampRegistry, RmnProxy: rmnProxy,
			})
		}},
		{"siloed lock-release pool", "pools_siloed_lock_release_pool.wasm", "siloed-lock-release-pool:deploy", func(b cldf_ops.Bundle, d ComponentDeps, w string) (ComponentDeployOutput, error) {
			return execComponentSequence(b, d, DeploySiloedLockReleasePool, DeploySiloedLockReleasePoolInput{
				ChainSelector: 1, Qualifier: "TKN", WasmPath: w, Token: token, TokenDecimals: 7, Router: router, RampRegistry: rampRegistry, RmnProxy: rmnProxy,
			})
		}},
		{"lock-release pool", "pools_lock_release_pool.wasm", "lock-release-pool:deploy", func(b cldf_ops.Bundle, d ComponentDeps, w string) (ComponentDeployOutput, error) {
			return execComponentSequence(b, d, DeployLockReleasePool, DeployLockReleasePoolInput{
				ChainSelector: 1, Qualifier: "TKN", WasmPath: w, Token: token, TokenDecimals: 7, Router: router, RampRegistry: rampRegistry, RmnProxy: rmnProxy, LockBox: lockBox,
			})
		}},
		{"token lock box", "pools_token_lock_box.wasm", "token-lock-box:deploy", func(b cldf_ops.Bundle, d ComponentDeps, w string) (ComponentDeployOutput, error) {
			return execComponentSequence(b, d, DeployTokenLockBox, DeployTokenLockBoxInput{ChainSelector: 1, Qualifier: "TKN", WasmPath: w, Token: token})
		}},
		{"advanced pool hooks", "pools_advanced_pool_hooks.wasm", "advanced-pool-hooks:deploy", func(b cldf_ops.Bundle, d ComponentDeps, w string) (ComponentDeployOutput, error) {
			return execComponentSequence(b, d, DeployAdvancedPoolHooks, DeployAdvancedPoolHooksInput{
				ChainSelector: 1, Qualifier: "TKN", WasmPath: w, Allowlist: []string{caller}, ThresholdAmount: big.NewInt(5),
				AuthorizedCallers: []string{caller}, PolicyEngine: &engine,
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// #given an empty ledger
			wasmPath, b, inv, reporter, deps := componentTestSetup(t, fakeLedger{})

			// #when the component sequence runs
			out, err := tc.run(b, deps, releaseWasm(t, wasmPath, tc.wasm))

			// #then one constructed deploy creates it, the readback passes, and no initialize is sent
			require.NoError(t, err)
			require.True(t, out.Deployed)
			require.True(t, out.NeedsConfiguration)
			require.Len(t, out.Refs, 1)
			require.NotEmpty(t, opInput[stellarops.DeployInput](t, reporter, tc.deployOp).ConstructorArgs)
			require.Empty(t, inv.Invocations())
		})
	}
}

func TestDeployLinkToken_NonDeployerAdminErrors(t *testing.T) {
	t.Parallel()
	// #given a LINK admin that is not the deployer source account
	wasmPath, b, _, reporter, deps := componentTestSetup(t, fakeLedger{})

	// #when the LINK sequence runs
	_, err := execComponentSequence(b, deps, DeployLinkToken, DeployLinkTokenInput{
		ChainSelector: 1, WasmPath: releaseWasm(t, wasmPath, "link_token.wasm"), Owner: foreignOwnerAddress(),
	})

	// #then it fails before creation with the reason
	require.ErrorContains(t, err, "must be the deployer")
	requireOnlyFailedSequenceReports(t, reporter, DeployLinkToken.ID())
}

func TestDeployBurnMintPool_RequiresRmnProxy(t *testing.T) {
	t.Parallel()
	// #given a pool input without an RMN proxy
	wasmPath, b, _, reporter, deps := componentTestSetup(t, fakeLedger{})

	// #when the burn-mint pool sequence runs
	_, err := execComponentSequence(b, deps, DeployBurnMintPool, DeployBurnMintPoolInput{
		ChainSelector: 1, Qualifier: "TKN", WasmPath: wasmPath, Token: predictedID(t, "token"), TokenDecimals: 7,
		Router: predictedID(t, "router"), RampRegistry: predictedID(t, "ramp-registry"),
	})

	// #then it fails before creation
	require.ErrorContains(t, err, "rmn_proxy is required")
	requireOnlyFailedSequenceReports(t, reporter, DeployBurnMintPool.ID())
}

func TestDeployTokenLockBox_AdoptedForeignTokenErrors(t *testing.T) {
	t.Parallel()
	// #given a constructed lock box at the predicted address that holds another token
	id := predictedID(t, "token-lock-box-TKN")
	instances := map[string]xdr.Hash{}
	wasmPath, b, inv, _, deps := componentTestSetup(t, fakeLedger{instances: instances})
	instances[id] = localWasmHash(t, wasmPath)
	owner := scval.AddressToScVal(deps.DeployerAddress)
	other := scval.AddressToScVal(predictedID(t, "other-token"))
	inv.WithSimulateResultForContract(id, "owner", &owner).WithSimulateResultForContract(id, "get_token", &other)

	// #when the lock box sequence runs without a ref
	_, err := execComponentSequence(b, deps, DeployTokenLockBox, DeployTokenLockBoxInput{
		ChainSelector: 1, Qualifier: "TKN", WasmPath: wasmPath, Token: predictedID(t, "token"),
	})

	// #then adoption fails on the token readback
	require.ErrorContains(t, err, "token is")
	require.Empty(t, inv.Invocations())
}
