package fee_quoter

import (
	cldfops "github.com/smartcontractkit/chainlink-deployments-framework/operations"

	fqbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/fee_quoter"
	stellarops "github.com/smartcontractkit/chainlink-stellar/deployment/operations"
	"github.com/smartcontractkit/chainlink-stellar/deployment/operations/stellardeps"
)

// ApplyAuthorizedCallerUpdatesInput applies an authorized-caller add/remove
// set. Caller must be the owner executing the update: the deployer on the
// direct path, the timelock on the MCMS path.
type ApplyAuthorizedCallerUpdatesInput struct {
	ContractID string   `json:"contract_id"`
	Caller     string   `json:"caller"`
	Added      []string `json:"added"`
	Removed    []string `json:"removed"`
}

// ApplyAuthorizedCallerUpdates calls FeeQuoter `apply_authorized_caller_updates`.
var ApplyAuthorizedCallerUpdates = cldfops.NewOperation(
	"fee-quoter:apply-authorized-caller-updates",
	stellarops.ContractDeploymentVersion,
	"Applies authorized caller add and remove sets on Stellar FeeQuoter",
	func(b cldfops.Bundle, d stellardeps.StellarDeps, in ApplyAuthorizedCallerUpdatesInput) (stellarops.Void, error) {
		c := fqbindings.NewFeeQuoterClient(d.Invoker, in.ContractID)
		if err := c.ApplyAuthorizedCallerUpdates(b.GetContext(), in.Caller, in.Added, in.Removed); err != nil {
			return stellarops.Void{}, err
		}
		return stellarops.Void{}, nil
	},
)

// GetAuthorizedCallersInput identifies a FeeQuoter authorized-callers read.
type GetAuthorizedCallersInput struct {
	ContractID string `json:"contract_id"`
}

// GetAuthorizedCallers reads FeeQuoter `get_authorized_callers`.
var GetAuthorizedCallers = cldfops.NewOperation(
	"fee_quoter:get-authorized-callers",
	stellarops.ContractDeploymentVersion,
	"Reads the authorized callers of the Stellar FeeQuoter",
	func(b cldfops.Bundle, d stellardeps.StellarDeps, in GetAuthorizedCallersInput) ([]string, error) {
		c := fqbindings.NewFeeQuoterClient(d.Invoker, in.ContractID)
		return c.GetAuthorizedCallers(b.GetContext())
	},
)
