package sequences

import (
	"fmt"

	"github.com/smartcontractkit/chainlink-deployments-framework/datastore"
	cldf_ops "github.com/smartcontractkit/chainlink-deployments-framework/operations"

	stellarccip "github.com/smartcontractkit/chainlink-stellar/deployment/ccip"
	tlbops "github.com/smartcontractkit/chainlink-stellar/deployment/operations/token_lock_box"
)

// DeployTokenLockBoxInput deploys and initializes a TokenLockBox — the box the
// canonical lock-release pool deposits user tokens into. The Qualifier
// identifies the box instance on chains with more than one (typically the token
// symbol, matching the pool it serves). Token comes from config; a lock-release
// pool takes the box strkey in its own config.
type DeployTokenLockBoxInput struct {
	ChainSelector     uint64                 `json:"chainSelector"`
	Qualifier         string                 `json:"qualifier"`
	Owner             string                 `json:"owner,omitempty"`
	WasmPath          string                 `json:"wasmPath"`
	Token             string                 `json:"token"`
	ExistingAddresses []datastore.AddressRef `json:"existingAddresses,omitempty"`
}

var DeployTokenLockBox = cldf_ops.NewSequence(
	"stellar-deploy-token-lock-box",
	SequenceVersion,
	"Creates the TokenLockBox Soroban contract through its constructor with skip-if-exists",
	func(b cldf_ops.Bundle, deps ComponentDeps, in DeployTokenLockBoxInput) (ComponentDeployOutput, error) {
		owner := defaultOwner(in.Owner, deps.DeployerAddress)
		if err := statReleaseWasm(in.WasmPath, "Token lock box"); err != nil {
			return ComponentDeployOutput{}, err
		}
		want := tlbops.ConstructorInput{Owner: owner, Token: in.Token}
		ctorArgs, err := tlbops.ConstructorArgs(want)
		if err != nil {
			return ComponentDeployOutput{}, fmt.Errorf("encode token lock box constructor args: %w", err)
		}
		ctx := b.GetContext()
		return DeployConstructedContract(ctx, b, deps, tlbops.Deploy,
			stellarccip.TokenLockBoxDatastoreRef(in.Qualifier), in.ChainSelector,
			componentSaltLabel("token-lock-box", in.Qualifier), in.WasmPath, ctorArgs, in.ExistingAddresses,
			func(contractID string) error {
				return tlbops.VerifyConstructed(ctx, deps.Invoker, contractID, want)
			})
	},
)
