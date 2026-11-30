package sequences

import (
	"fmt"
	"slices"

	"github.com/smartcontractkit/chainlink-deployments-framework/datastore"
	cldf_ops "github.com/smartcontractkit/chainlink-deployments-framework/operations"

	cciputils "github.com/smartcontractkit/chainlink-ccip/deployment/utils"
	rmnremotebindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/rmn_remote"
	stellarccip "github.com/smartcontractkit/chainlink-stellar/deployment/ccip"
	"github.com/smartcontractkit/chainlink-stellar/deployment/mcmsutil"
	stellarops "github.com/smartcontractkit/chainlink-stellar/deployment/operations"
	rmnremoteops "github.com/smartcontractkit/chainlink-stellar/deployment/operations/rmn_remote"
)

// DeployRMNRemoteInput creates the RMN Remote contract.
// Owner defaults to the deployer address. CurseAdmins default to none;
// EnableFastCurse prepends the fast-curse timelock resolved from
// ExistingAddresses (qualifier FastCurseQualifier, default the Ultra Fast
// Curse qualifier), mirroring the EVM deploy.
type DeployRMNRemoteInput struct {
	ChainSelector      uint64                 `json:"chainSelector"`
	Owner              string                 `json:"owner,omitempty"`
	WasmPath           string                 `json:"wasmPath"`
	CurseAdmins        []string               `json:"curseAdmins,omitempty"`
	EnableFastCurse    bool                   `json:"enableFastCurse,omitempty"`
	FastCurseQualifier string                 `json:"fastCurseQualifier,omitempty"`
	ExistingAddresses  []datastore.AddressRef `json:"existingAddresses,omitempty"`
}

var DeployRMNRemote = cldf_ops.NewSequence(
	"stellar-deploy-rmn-remote",
	SequenceVersion,
	"Creates the RMN Remote Soroban contract through its constructor with skip-if-exists",
	func(b cldf_ops.Bundle, deps ComponentDeps, in DeployRMNRemoteInput) (ComponentDeployOutput, error) {
		owner := defaultOwner(in.Owner, deps.DeployerAddress)
		if err := statReleaseWasm(in.WasmPath, "RMN Remote"); err != nil {
			return ComponentDeployOutput{}, err
		}
		curseAdmins := in.CurseAdmins
		if in.EnableFastCurse {
			fastQual := in.FastCurseQualifier
			if fastQual == "" {
				fastQual = cciputils.UltraFastCurseMCMSQualifier
			}
			fastTL, ok := mcmsutil.FindExistingStellarTimelock(in.ExistingAddresses, in.ChainSelector, fastQual)
			if !ok {
				return ComponentDeployOutput{}, fmt.Errorf(
					"enable fast curse: no RBACTimelock deployed for qualifier %q on chain %d; deploy the fast-curse MCMS stack first", fastQual, in.ChainSelector)
			}
			curseAdmins = append([]string{fastTL}, curseAdmins...)
		}
		ctorArgs, err := rmnremotebindings.ConstructorArgs(owner, curseAdmins)
		if err != nil {
			return ComponentDeployOutput{}, fmt.Errorf("encode RMN Remote constructor args: %w", err)
		}
		ctx := b.GetContext()
		return DeployConstructedContract(ctx, b, deps, rmnremoteops.Deploy,
			stellarccip.RMNRemoteDatastoreRef(), in.ChainSelector, "rmn-remote", in.WasmPath, ctorArgs, in.ExistingAddresses,
			func(contractID string) error {
				c := rmnremotebindings.NewRmnRemoteClient(deps.Invoker, contractID)
				gotOwner, err := c.Owner(ctx)
				if err != nil {
					return err
				}
				if err := stellarops.RequireOwner(gotOwner, owner); err != nil {
					return err
				}
				admins, err := c.GetCurseAdmins(ctx)
				if err != nil {
					return err
				}
				if want := dedupeStrkeys(curseAdmins); !slices.Equal(admins, want) {
					return fmt.Errorf("curse admins are %v, expected %v", admins, want)
				}
				return nil
			})
	},
)

// defaultOwner fills the Owner default (P6): the deployer signer address.
func defaultOwner(owner, deployerAddress string) string {
	if owner == "" {
		return deployerAddress
	}
	return owner
}
