package timelock

import (
	"context"
	"fmt"
	"slices"

	cldfops "github.com/smartcontractkit/chainlink-deployments-framework/operations"
	"github.com/stellar/go-stellar-sdk/xdr"

	"github.com/smartcontractkit/chainlink-stellar/bindings"
	tlbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/timelock"
	stellarops "github.com/smartcontractkit/chainlink-stellar/deployment/operations"
	"github.com/smartcontractkit/chainlink-stellar/deployment/operations/stellardeps"
)

// ContractType labels Timelock.
const ContractType = "Timelock"

// Deploy uploads timelock.wasm and creates the contract through its constructor.
var Deploy = stellarops.NewDeployOperation("timelock:deploy", "Deploys the Timelock Soroban contract from WASM")

// Timelock role symbols (contracts/timelock/src/types.rs).
const (
	RoleAdmin     = "ADMIN"
	RoleProposer  = "PROPOSER"
	RoleCanceller = "CANCELLER"
	RoleBypasser  = "BYPASSER"
)

// ConstructorInput holds the Timelock __constructor arguments. There is no
// admin or executor field: the constructor grants ADMIN only to the contract
// itself, and execute_batch is permissionless once an operation is ready.
type ConstructorInput struct {
	MinDelay   uint64   `json:"min_delay"`
	Proposers  []string `json:"proposers"`
	Cancellers []string `json:"cancellers"`
	Bypassers  []string `json:"bypassers"`
}

// ConstructorArgs encodes the Timelock __constructor arguments.
func ConstructorArgs(in ConstructorInput) ([]xdr.ScVal, error) {
	return tlbindings.ConstructorArgs(in.MinDelay, in.Proposers, in.Cancellers, in.Bypassers)
}

// VerifyConstructed reads back the Timelock min delay and every role's members
// of contractID: ADMIN must be the contract alone and the other roles must
// hold exactly the requested accounts.
func VerifyConstructed(ctx context.Context, inv bindings.Invoker, contractID string, want ConstructorInput) error {
	c := tlbindings.NewTimelockClient(inv, contractID)
	delay, err := c.GetMinDelay(ctx)
	if err != nil {
		return err
	}
	if err := stellarops.RequireField("min delay", delay, want.MinDelay); err != nil {
		return err
	}
	for _, r := range []struct {
		role    string
		members []string
	}{
		{RoleAdmin, []string{contractID}},
		{RoleProposer, want.Proposers},
		{RoleCanceller, want.Cancellers},
		{RoleBypasser, want.Bypassers},
	} {
		got, err := roleMembers(ctx, c, r.role)
		if err != nil {
			return fmt.Errorf("read %s members: %w", r.role, err)
		}
		if !slices.Equal(sortedUnique(got), sortedUnique(r.members)) {
			return fmt.Errorf("%s members are %v, expected %v", r.role, got, r.members)
		}
	}
	return nil
}

func roleMembers(ctx context.Context, c *tlbindings.TimelockClient, role string) ([]string, error) {
	n, err := c.GetRoleMemberCount(ctx, role)
	if err != nil {
		return nil, err
	}
	members := make([]string, 0, n)
	for i := range n {
		m, err := c.GetRoleMember(ctx, role, i)
		if err != nil {
			return nil, err
		}
		members = append(members, m)
	}
	return members, nil
}

func sortedUnique(addrs []string) []string {
	out := slices.Clone(addrs)
	slices.Sort(out)
	return slices.Compact(out)
}

// GrantRoleInput grants a role on Timelock to an account. Used by Deployer to grant ADMIN_ROLE
// to the Timelock itself so role administration goes through scheduled ops.
type GrantRoleInput struct {
	ContractID string `json:"contract_id"`
	Caller     string `json:"caller"`
	Role       string `json:"role"`
	Account    string `json:"account"`
}

// GrantRole calls Timelock `grant_role`.
var GrantRole = cldfops.NewOperation(
	"timelock:grant-role",
	stellarops.ContractDeploymentVersion,
	"Grants a Timelock role (e.g. ADMIN_ROLE) to an account",
	func(b cldfops.Bundle, d stellardeps.StellarDeps, in GrantRoleInput) (stellarops.Void, error) {
		c := tlbindings.NewTimelockClient(d.Invoker, in.ContractID)
		if err := c.GrantRole(b.GetContext(), in.Caller, in.Role, in.Account); err != nil {
			return stellarops.Void{}, err
		}
		return stellarops.Void{}, nil
	},
)

// RevokeRoleInput revokes a role on Timelock from an account.
type RevokeRoleInput struct {
	ContractID string `json:"contract_id"`
	Caller     string `json:"caller"`
	Role       string `json:"role"`
	Account    string `json:"account"`
}

// RevokeRole calls Timelock `revoke_role`.
var RevokeRole = cldfops.NewOperation(
	"timelock:revoke-role",
	stellarops.ContractDeploymentVersion,
	"Revokes a Timelock role from an account",
	func(b cldfops.Bundle, d stellardeps.StellarDeps, in RevokeRoleInput) (stellarops.Void, error) {
		c := tlbindings.NewTimelockClient(d.Invoker, in.ContractID)
		if err := c.RevokeRole(b.GetContext(), in.Caller, in.Role, in.Account); err != nil {
			return stellarops.Void{}, err
		}
		return stellarops.Void{}, nil
	},
)

// UpdateDelayInput changes the Timelock's minimum delay (must be scheduled through itself).
type UpdateDelayInput struct {
	ContractID string `json:"contract_id"`
	Caller     string `json:"caller"`
	NewDelay   uint64 `json:"new_delay"`
}

// UpdateDelay calls Timelock `update_delay`.
var UpdateDelay = cldfops.NewOperation(
	"timelock:update-delay",
	stellarops.ContractDeploymentVersion,
	"Updates Timelock minimum delay",
	func(b cldfops.Bundle, d stellardeps.StellarDeps, in UpdateDelayInput) (stellarops.Void, error) {
		c := tlbindings.NewTimelockClient(d.Invoker, in.ContractID)
		if err := c.UpdateDelay(b.GetContext(), in.Caller, in.NewDelay); err != nil {
			return stellarops.Void{}, err
		}
		return stellarops.Void{}, nil
	},
)

// GetMinDelayInput identifies the Timelock instance to read the configured min delay from.
type GetMinDelayInput struct {
	ContractID string `json:"contract_id"`
}

// GetMinDelayOutput is the current Timelock min delay (in seconds).
type GetMinDelayOutput struct {
	MinDelay uint64 `json:"min_delay"`
}

// GetMinDelay calls Timelock `get_min_delay` (simulation, read-only).
var GetMinDelay = cldfops.NewOperation(
	"timelock:get-min-delay",
	stellarops.ContractDeploymentVersion,
	"Reads the current Timelock minimum delay via simulation",
	func(b cldfops.Bundle, d stellardeps.StellarDeps, in GetMinDelayInput) (GetMinDelayOutput, error) {
		c := tlbindings.NewTimelockClient(d.Invoker, in.ContractID)
		delay, err := c.GetMinDelay(b.GetContext())
		if err != nil {
			return GetMinDelayOutput{}, err
		}
		return GetMinDelayOutput{MinDelay: delay}, nil
	},
)
