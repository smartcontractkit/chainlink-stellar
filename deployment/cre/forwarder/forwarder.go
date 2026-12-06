package forwarder

import (
	"context"
	"crypto/sha256"
	"fmt"

	"github.com/stellar/go-stellar-sdk/xdr"

	crebindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/cre"
	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"

	"github.com/smartcontractkit/chainlink-stellar/deployment"
	stellarops "github.com/smartcontractkit/chainlink-stellar/deployment/operations"
)

// DeployForwarder uploads + instantiates the Forwarder.
func DeployForwarder(ctx context.Context, deployer *deployment.Deployer, owner string, wasm []byte, salt [32]byte) (string, error) {
	if deployer == nil {
		return "", fmt.Errorf("deployer is nil")
	}
	if len(wasm) == 0 {
		return "", fmt.Errorf("forwarder wasm is empty")
	}
	ctorArgs, err := crebindings.ConstructorArgs(owner)
	if err != nil {
		return "", fmt.Errorf("forwarder constructor args: %w", err)
	}
	contractID, err := deployer.DeployContractBytesWithArgs(ctx, wasm, salt, ctorArgs)
	if err != nil {
		return "", fmt.Errorf("deploy forwarder wasm: %w", err)
	}
	got, err := crebindings.NewForwarderClient(deployer, contractID).Owner(ctx)
	if err != nil {
		return contractID, fmt.Errorf("read owner of forwarder %s: %w", contractID, err)
	}
	if err := stellarops.RequireOwner(got, owner); err != nil {
		return contractID, fmt.Errorf("forwarder %s: %w", contractID, err)
	}
	return contractID, nil
}

// DeployMockForwarder uploads + instantiates the permissionless MockForwarder
// used by workflow simulation, then extends its instance and code to the
// network's maximum TTL
func DeployMockForwarder(ctx context.Context, deployer *deployment.Deployer, wasm []byte, salt [32]byte) (string, error) {
	if deployer == nil {
		return "", fmt.Errorf("deployer is nil")
	}
	if len(wasm) == 0 {
		return "", fmt.Errorf("mock forwarder wasm is empty")
	}
	contractID, err := deployer.DeployContractBytes(ctx, wasm, salt)
	if err != nil {
		return "", fmt.Errorf("deploy mock forwarder wasm: %w", err)
	}
	instanceKey, err := deployment.ContractInstanceLedgerKey(contractID)
	if err != nil {
		return contractID, err
	}
	codeKey := deployment.ContractCodeLedgerKey(xdr.Hash(sha256.Sum256(wasm)))
	if _, err := deployer.ExtendTTLToMax(ctx, []xdr.LedgerKey{instanceKey, codeKey}); err != nil {
		return contractID, fmt.Errorf("extend TTL of mock forwarder %s: %w", contractID, err)
	}
	return contractID, nil
}

// ConfigureForwarder sets the DON signer configuration on an already-deployed forwarder.
func ConfigureForwarder(ctx context.Context, deployer *deployment.Deployer, contractID string, donID, configVersion, f uint32, signers [][32]byte) error {
	if deployer == nil {
		return fmt.Errorf("deployer is nil")
	}
	client := crebindings.NewForwarderClient(deployer, contractID)
	if err := client.SetConfig(ctx, donID, configVersion, f, signers); err != nil {
		return fmt.Errorf("set_config on forwarder %s (don %d cfgVersion %d f %d, %d signers): %w", contractID, donID, configVersion, f, len(signers), err)
	}
	return nil
}

// AddForwarder registers an account as an authorized transmitter for
// quorum-signed reports (report()) on the forwarder.
func AddForwarder(ctx context.Context, deployer *deployment.Deployer, contractID, forwarder string) error {
	if deployer == nil {
		return fmt.Errorf("deployer is nil")
	}
	client := crebindings.NewForwarderClient(deployer, contractID)
	if err := client.AddForwarder(ctx, forwarder); err != nil {
		return fmt.Errorf("add_forwarder %s on forwarder %s: %w", forwarder, contractID, err)
	}
	return nil
}

// AddRelayer registers an account as an authorized relayer for self-verified
// payloads (relay()) on the forwarder. This list is independent from the
// report() transmitter list; the forwarder performs no signature verification
// on the relay path, so only add accounts whose receivers verify their own
// payloads.
func AddRelayer(ctx context.Context, deployer *deployment.Deployer, contractID, relayer string) error {
	if deployer == nil {
		return fmt.Errorf("deployer is nil")
	}
	// TODO: switch to crebindings.ForwarderClient.AddRelayer once the root
	// go.mod picks up a bindings release that includes the relay entrypoints.
	args := []xdr.ScVal{scval.AddressToScVal(relayer)}
	if _, err := deployer.InvokeContract(ctx, contractID, "add_relayer", args); err != nil {
		return fmt.Errorf("add_relayer %s on forwarder %s: %w", relayer, contractID, err)
	}
	return nil
}
