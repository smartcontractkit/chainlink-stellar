package sequences

import (
	"fmt"

	"github.com/smartcontractkit/chainlink-deployments-framework/datastore"
	cldf_ops "github.com/smartcontractkit/chainlink-deployments-framework/operations"

	routerbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/router"
	stellarccip "github.com/smartcontractkit/chainlink-stellar/deployment/ccip"
	stellarops "github.com/smartcontractkit/chainlink-stellar/deployment/operations"
	routerops "github.com/smartcontractkit/chainlink-stellar/deployment/operations/router"
)

// DeployRouterInput creates the Router contract. RmnProxy is a
// required input.
type DeployRouterInput struct {
	ChainSelector     uint64                 `json:"chainSelector"`
	Owner             string                 `json:"owner,omitempty"`
	WasmPath          string                 `json:"wasmPath"`
	RmnProxy          string                 `json:"rmnProxy"`
	ExistingAddresses []datastore.AddressRef `json:"existingAddresses,omitempty"`
}

var DeployRouter = cldf_ops.NewSequence(
	"stellar-deploy-router",
	SequenceVersion,
	"Creates the Router Soroban contract through its constructor with skip-if-exists",
	func(b cldf_ops.Bundle, deps ComponentDeps, in DeployRouterInput) (ComponentDeployOutput, error) {
		owner := defaultOwner(in.Owner, deps.DeployerAddress)
		if err := statReleaseWasm(in.WasmPath, "Router"); err != nil {
			return ComponentDeployOutput{}, err
		}
		if in.RmnProxy == "" {
			return ComponentDeployOutput{}, fmt.Errorf("rmnProxy is required: deploy RMN Proxy first")
		}
		ctorArgs, err := routerbindings.ConstructorArgs(owner, in.RmnProxy)
		if err != nil {
			return ComponentDeployOutput{}, fmt.Errorf("encode Router constructor args: %w", err)
		}
		ctx := b.GetContext()
		return DeployConstructedContract(ctx, b, deps, routerops.Deploy,
			stellarccip.RouterDatastoreRef(), in.ChainSelector, "router", in.WasmPath, ctorArgs, in.ExistingAddresses,
			func(contractID string) error {
				c := routerbindings.NewRouterClient(deps.Invoker, contractID)
				gotOwner, err := c.Owner(ctx)
				if err != nil {
					return err
				}
				if err := stellarops.RequireOwner(gotOwner, owner); err != nil {
					return err
				}
				config, err := c.GetConfig(ctx)
				if err != nil {
					return err
				}
				return stellarops.RequireField("rmn proxy", config.RmnProxy, in.RmnProxy)
			})
	},
)
