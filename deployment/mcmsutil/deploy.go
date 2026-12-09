package mcmsutil

import (
	"context"
	"fmt"

	"github.com/smartcontractkit/chainlink-stellar/deployment"
	"github.com/smartcontractkit/chainlink-stellar/deployment/cre"
	mcmsops "github.com/smartcontractkit/chainlink-stellar/deployment/operations/mcms"

	stellarmcms "github.com/smartcontractkit/mcms/sdk/stellar"
	"github.com/smartcontractkit/mcms/types"
)

// DeployMCMS uploads the MCMS Wasm and creates the contract through its
// constructor in one transaction, then reads back every constructor field.
func DeployMCMS(
	ctx context.Context,
	deployer *deployment.Deployer,
	owner string,
	chainNetworkID [32]byte,
	config *types.Config,
	instanceLabel string,
	salt [32]byte,
) (string, error) {
	if deployer == nil {
		return "", fmt.Errorf("deployer is nil")
	}
	if owner == "" {
		return "", fmt.Errorf("owner is empty")
	}
	if config == nil {
		return "", fmt.Errorf("config is nil")
	}
	if instanceLabel == "" {
		return "", fmt.Errorf("instance label is empty")
	}

	signerAddresses, signerGroups, groupQuorums, groupParents, err :=
		stellarmcms.ConfigToSetConfigInputs(config)
	if err != nil {
		return "", fmt.Errorf("convert mcms config: %w", err)
	}

	wasm, err := cre.Artifact(cre.MCMSWasm)
	if err != nil {
		return "", fmt.Errorf("artifact wasm: %w", err)
	}

	want := mcmsops.ConstructorInput{
		Owner:           owner,
		ChainNetworkID:  chainNetworkID,
		SignerAddresses: signerAddresses,
		SignerGroups:    signerGroups,
		GroupQuorums:    groupQuorums,
		GroupParents:    groupParents,
		InstanceLabel:   instanceLabel,
	}
	ctorArgs, err := mcmsops.ConstructorArgs(want)
	if err != nil {
		return "", fmt.Errorf("encode mcms constructor args: %w", err)
	}

	contractID, err := deployer.DeployContractBytesWithArgs(ctx, wasm, salt, ctorArgs)
	if err != nil {
		return "", fmt.Errorf("deploy mcms wasm: %w", err)
	}
	if err := mcmsops.VerifyConstructed(ctx, deployer, contractID, want); err != nil {
		return "", fmt.Errorf("mcms %s constructor state: %w", contractID, err)
	}

	return contractID, nil
}
