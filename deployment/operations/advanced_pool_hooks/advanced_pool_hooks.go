package advanced_pool_hooks

import (
	"context"
	"fmt"
	"math/big"
	"slices"

	cldfops "github.com/smartcontractkit/chainlink-deployments-framework/operations"
	"github.com/smartcontractkit/chainlink-stellar/bindings"
	aphbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/advanced_pool_hooks"
	stellarops "github.com/smartcontractkit/chainlink-stellar/deployment/operations"
	"github.com/smartcontractkit/chainlink-stellar/deployment/operations/stellardeps"
	"github.com/stellar/go-stellar-sdk/xdr"
)

// ContractType labels Advanced Pool Hooks (the per-token, issuer-owned hook
// contract through which a token issuer / pool owner configures the CCV set
// their token pool requires — CCIP 2.0 "AdvancedPoolHooks").
const ContractType = "AdvancedPoolHooks"

// Deploy uploads pools_advanced_pool_hooks.wasm.
//
// Unlike lane-mandated CCVs (Ramp-owner/Chainlink-gated) and pool-level config
// (pool-owner-gated), an Advanced Pool Hooks contract is owned by the TOKEN
// ISSUER: the issuer deploys it, initializes it with themselves as owner, wires
// it to their token pool, and then uses apply_ccv_config_updates to require the
// CCV(s) they choose for their token's transfers. This is the deployment entry
// point for that issuer-driven flow (CCV-7 deployment tooling).
var Deploy = stellarops.NewDeployOperation("advanced-pool-hooks:deploy", "Deploys the Advanced Pool Hooks Soroban contract from WASM")

// ConstructorInput holds the Advanced Pool Hooks __constructor arguments: its
// owner (the token issuer, the only principal allowed to change hook config),
// the sender allowlist, the threshold above which the hook applies enhanced
// checks, the pools allowed to call the hooks (EVM `AuthorizedCallers`), and an
// optional policy engine (nil leaves policy checks dormant, EVM `address(0)`).
type ConstructorInput struct {
	Owner             string   `json:"owner"`
	Allowlist         []string `json:"allowlist"`
	ThresholdAmount   *big.Int `json:"threshold_amount"` // nil = 0: the hook applies to every amount
	AuthorizedCallers []string `json:"authorized_callers"`
	PolicyEngine      *string  `json:"policy_engine"`
}

func (in ConstructorInput) threshold() *big.Int {
	if in.ThresholdAmount == nil {
		return big.NewInt(0)
	}
	return in.ThresholdAmount
}

// ConstructorArgs encodes the Advanced Pool Hooks __constructor arguments.
func ConstructorArgs(in ConstructorInput) ([]xdr.ScVal, error) {
	return aphbindings.ConstructorArgs(in.Owner, in.Allowlist, in.threshold(), in.AuthorizedCallers, in.PolicyEngine)
}

// zeroStrkeys are the addresses the contract treats as zero (common helpers
// `is_zero_address`): it skips them in the allowlist.
var zeroStrkeys = map[string]bool{
	"GAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAWHF": true,
	"CAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAABSC4": true,
}

// dedupe keeps the first occurrence of each address, dropping skip matches,
// the way the constructor stores its lists.
func dedupe(addrs []string, skip map[string]bool) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, a := range addrs {
		if skip[a] || seen[a] {
			continue
		}
		seen[a] = true
		out = append(out, a)
	}
	return out
}

// VerifyConstructed reads back every Advanced Pool Hooks constructor field of
// contractID, comparing lists after the constructor's dedupe and zero filtering.
func VerifyConstructed(ctx context.Context, inv bindings.Invoker, contractID string, want ConstructorInput) error {
	c := aphbindings.NewAdvancedPoolHooksClient(inv, contractID)
	owner, err := c.Owner(ctx)
	if err != nil {
		return err
	}
	if err := stellarops.RequireOwner(owner, want.Owner); err != nil {
		return err
	}
	allowlist, err := c.GetAllowlist(ctx)
	if err != nil {
		return err
	}
	if !slices.Equal(allowlist, dedupe(want.Allowlist, zeroStrkeys)) {
		return fmt.Errorf("allowlist is %v, expected %v", allowlist, dedupe(want.Allowlist, zeroStrkeys))
	}
	enabled, err := c.GetAllowlistEnabled(ctx)
	if err != nil {
		return err
	}
	if err := stellarops.RequireField("allowlist enabled", enabled, len(want.Allowlist) > 0); err != nil {
		return err
	}
	threshold, err := c.GetThresholdAmount(ctx)
	if err != nil {
		return err
	}
	if threshold == nil || threshold.Cmp(want.threshold()) != 0 {
		return fmt.Errorf("threshold amount is %v, expected %v", threshold, want.threshold())
	}
	callers, err := c.GetAllAuthorizedCallers(ctx)
	if err != nil {
		return err
	}
	if !slices.Equal(callers, dedupe(want.AuthorizedCallers, nil)) {
		return fmt.Errorf("authorized callers are %v, expected %v", callers, dedupe(want.AuthorizedCallers, nil))
	}
	engine, err := c.GetPolicyEngine(ctx)
	if err != nil {
		return err
	}
	return stellarops.RequireField("policy engine", ptrString(engine), ptrString(want.PolicyEngine))
}

func ptrString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// ApplyCCVConfigUpdatesInput applies per-remote-chain CCV configuration on an
// Advanced Pool Hooks contract. Each CCVConfigArg sets the required inbound and
// outbound CCVs (and whether to additionally include lane defaults) for one
// remote chain selector. This is the operation a token issuer runs to require
// their own chosen CCV(s) on transfers of their token (CCV-7).
type ApplyCCVConfigUpdatesInput struct {
	ContractID string                     `json:"contract_id"`
	Configs    []aphbindings.CCVConfigArg `json:"configs"`
}

// ApplyCCVConfigUpdates calls Advanced Pool Hooks `apply_ccv_config_updates`.
// Hooks-owner-gated (the token issuer); the pool relays the resulting required
// CCVs to the OnRamp/OffRamp via get_required_ccvs.
var ApplyCCVConfigUpdates = cldfops.NewOperation(
	"advanced-pool-hooks:apply-ccv-config-updates",
	stellarops.ContractDeploymentVersion,
	"Applies per-remote-chain CCV configuration (required CCVs + include-defaults) on Advanced Pool Hooks",
	func(b cldfops.Bundle, d stellardeps.StellarDeps, in ApplyCCVConfigUpdatesInput) (stellarops.Void, error) {
		c := aphbindings.NewAdvancedPoolHooksClient(d.Invoker, in.ContractID)
		if err := c.ApplyCcvConfigUpdates(b.GetContext(), in.Configs); err != nil {
			return stellarops.Void{}, err
		}
		return stellarops.Void{}, nil
	},
)

// ApplyAllowlistUpdatesInput updates the sender allowlist on an Advanced Pool
// Hooks contract (hooks-owner-gated).
type ApplyAllowlistUpdatesInput struct {
	ContractID string   `json:"contract_id"`
	Removes    []string `json:"removes"`
	Adds       []string `json:"adds"`
}

// ApplyAllowlistUpdates calls Advanced Pool Hooks `apply_allowlist_updates`.
var ApplyAllowlistUpdates = cldfops.NewOperation(
	"advanced-pool-hooks:apply-allowlist-updates",
	stellarops.ContractDeploymentVersion,
	"Updates the sender allowlist on Advanced Pool Hooks",
	func(b cldfops.Bundle, d stellardeps.StellarDeps, in ApplyAllowlistUpdatesInput) (stellarops.Void, error) {
		c := aphbindings.NewAdvancedPoolHooksClient(d.Invoker, in.ContractID)
		if err := c.ApplyAllowlistUpdates(b.GetContext(), in.Removes, in.Adds); err != nil {
			return stellarops.Void{}, err
		}
		return stellarops.Void{}, nil
	},
)

// ApplyAuthorizedCallersUpdatesInput updates the authorized-callers set on an
// Advanced Pool Hooks contract (hooks-owner-gated) — the pools permitted to
// invoke `preflight_check`/`postflight_check` (EVM `AuthorizedCallers`).
// Removals are applied first, then adds.
type ApplyAuthorizedCallersUpdatesInput struct {
	ContractID string   `json:"contract_id"`
	Removes    []string `json:"removes"`
	Adds       []string `json:"adds"`
}

// ApplyAuthorizedCallersUpdates calls Advanced Pool Hooks
// `apply_authorized_callers_updates`.
var ApplyAuthorizedCallersUpdates = cldfops.NewOperation(
	"advanced-pool-hooks:apply-authorized-callers-updates",
	stellarops.ContractDeploymentVersion,
	"Updates the authorized pool callers (EVM AuthorizedCallers) on Advanced Pool Hooks",
	func(b cldfops.Bundle, d stellardeps.StellarDeps, in ApplyAuthorizedCallersUpdatesInput) (stellarops.Void, error) {
		c := aphbindings.NewAdvancedPoolHooksClient(d.Invoker, in.ContractID)
		if err := c.ApplyAuthorizedCallersUpdates(b.GetContext(), in.Removes, in.Adds); err != nil {
			return stellarops.Void{}, err
		}
		return stellarops.Void{}, nil
	},
)

// TransferOwnershipInput starts two-step ownership transfer of the hooks
// contract (e.g. issuer → MCMS after initial configuration).
type TransferOwnershipInput struct {
	ContractID string `json:"contract_id"`
	NewOwner   string `json:"new_owner"`
}

// TransferOwnership calls `transfer_ownership` on Advanced Pool Hooks.
var TransferOwnership = cldfops.NewOperation(
	"advanced-pool-hooks:transfer-ownership",
	stellarops.ContractDeploymentVersion,
	"Transfers Advanced Pool Hooks ownership to a pending new owner",
	func(b cldfops.Bundle, d stellardeps.StellarDeps, in TransferOwnershipInput) (stellarops.Void, error) {
		c := aphbindings.NewAdvancedPoolHooksClient(d.Invoker, in.ContractID)
		if err := c.TransferOwnership(b.GetContext(), in.NewOwner); err != nil {
			return stellarops.Void{}, err
		}
		return stellarops.Void{}, nil
	},
)

// AcceptOwnershipInput completes two-step ownership transfer for the caller.
type AcceptOwnershipInput struct {
	ContractID string `json:"contract_id"`
}

// AcceptOwnership calls `accept_ownership` on Advanced Pool Hooks.
var AcceptOwnership = cldfops.NewOperation(
	"advanced-pool-hooks:accept-ownership",
	stellarops.ContractDeploymentVersion,
	"Accepts Advanced Pool Hooks ownership after transfer_ownership",
	func(b cldfops.Bundle, d stellardeps.StellarDeps, in AcceptOwnershipInput) (stellarops.Void, error) {
		c := aphbindings.NewAdvancedPoolHooksClient(d.Invoker, in.ContractID)
		if err := c.AcceptOwnership(b.GetContext()); err != nil {
			return stellarops.Void{}, err
		}
		return stellarops.Void{}, nil
	},
)

// UpgradeInput upgrades the Advanced Pool Hooks contract in place to a new Wasm hash.
type UpgradeInput struct {
	ContractID  string   `json:"contract_id"`
	NewWasmHash [32]byte `json:"new_wasm_hash"`
}

// Upgrade calls `upgrade` on Advanced Pool Hooks (owner-gated in-place self-upgrade).
var Upgrade = cldfops.NewOperation(
	"advanced-pool-hooks:upgrade",
	stellarops.ContractDeploymentVersion,
	"Upgrades the Advanced Pool Hooks Soroban contract in place to a new WASM hash",
	func(b cldfops.Bundle, d stellardeps.StellarDeps, in UpgradeInput) (stellarops.Void, error) {
		c := aphbindings.NewAdvancedPoolHooksClient(d.Invoker, in.ContractID)
		if err := c.Upgrade(b.GetContext(), in.NewWasmHash); err != nil {
			return stellarops.Void{}, err
		}
		return stellarops.Void{}, nil
	},
)

// GetCcvConfigInput identifies an Advanced Pool Hooks CCV config read.
type GetCcvConfigInput struct {
	ContractID          string `json:"contract_id"`
	RemoteChainSelector uint64 `json:"remote_chain_selector"`
}

// GetCcvConfig reads the hooks' stored CCV config for one remote chain; nil
// when the remote has no config.
var GetCcvConfig = cldfops.NewOperation(
	"advanced-pool-hooks:get-ccv-config",
	stellarops.ContractDeploymentVersion,
	"Reads the CCV config stored on Advanced Pool Hooks for one remote chain",
	func(b cldfops.Bundle, d stellardeps.StellarDeps, in GetCcvConfigInput) (*aphbindings.CCVConfig, error) {
		c := aphbindings.NewAdvancedPoolHooksClient(d.Invoker, in.ContractID)
		return c.GetCcvConfig(b.GetContext(), in.RemoteChainSelector)
	},
)
