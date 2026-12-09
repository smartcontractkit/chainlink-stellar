package mcms

import (
	"context"
	"fmt"

	cldfops "github.com/smartcontractkit/chainlink-deployments-framework/operations"
	"github.com/stellar/go-stellar-sdk/xdr"

	"github.com/smartcontractkit/chainlink-stellar/bindings"
	mcmsbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/mcms"
	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"

	stellarops "github.com/smartcontractkit/chainlink-stellar/deployment/operations"
	"github.com/smartcontractkit/chainlink-stellar/deployment/operations/stellardeps"
)

// ContractType labels MCMS.
const ContractType = "MCMS"

// Deploy uploads mcms.wasm and creates the contract through its constructor.
var Deploy = stellarops.NewDeployOperation("mcms:deploy", "Deploys the MCMS Soroban contract from WASM")

// ConstructorInput holds the MCMS __constructor arguments: the owner, the
// network id (SHA-256 of the passphrase), the initial signer config, and the
// immutable introspection-only role label (e.g. "PROPOSER").
type ConstructorInput struct {
	Owner           string                       `json:"owner"`
	ChainNetworkID  [32]byte                     `json:"chain_network_id"`
	SignerAddresses mcmsbindings.SignerAddresses `json:"signer_addresses"`
	SignerGroups    mcmsbindings.SignerGroups    `json:"signer_groups"`
	GroupQuorums    [32]byte                     `json:"group_quorums"`
	GroupParents    [32]byte                     `json:"group_parents"`
	InstanceLabel   string                       `json:"instance_label"`
}

// ConstructorArgs encodes the MCMS __constructor arguments.
func ConstructorArgs(in ConstructorInput) ([]xdr.ScVal, error) {
	return mcmsbindings.ConstructorArgs(in.Owner, in.ChainNetworkID, in.SignerAddresses, in.SignerGroups, in.GroupQuorums, in.GroupParents, in.InstanceLabel)
}

// VerifyConstructed reads back every MCMS constructor field of contractID
// through simulation.
func VerifyConstructed(ctx context.Context, inv bindings.Invoker, contractID string, want ConstructorInput) error {
	c := mcmsbindings.NewMcmsClient(inv, contractID)
	owner, err := c.Owner(ctx)
	if err != nil {
		return err
	}
	if err := stellarops.RequireOwner(owner, want.Owner); err != nil {
		return err
	}
	// The generated ChainNetworkId submits a transaction, so simulate instead.
	netVal, err := inv.SimulateContract(ctx, contractID, "chain_network_id", nil)
	if err != nil {
		return fmt.Errorf("read chain_network_id: %w", err)
	}
	if netVal == nil {
		return fmt.Errorf("no return value from chain_network_id")
	}
	netID, err := scval.Bytes32FromScVal(*netVal)
	if err != nil {
		return err
	}
	if err := stellarops.RequireField("chain network id", netID, want.ChainNetworkID); err != nil {
		return err
	}
	label, err := c.GetInstanceLabel(ctx)
	if err != nil {
		return err
	}
	if err := stellarops.RequireField("instance label", label, want.InstanceLabel); err != nil {
		return err
	}
	cfg, err := c.GetConfig(ctx)
	if err != nil {
		return err
	}
	return requireConfig(cfg, want)
}

// requireConfig compares get_config with the constructor's signer config. The
// contract stores signers in input order with their position as index.
func requireConfig(cfg *mcmsbindings.Config, want ConstructorInput) error {
	if cfg == nil {
		return fmt.Errorf("get_config returned no config")
	}
	if err := stellarops.RequireField("group quorums", cfg.GroupQuorums, want.GroupQuorums); err != nil {
		return err
	}
	if err := stellarops.RequireField("group parents", cfg.GroupParents, want.GroupParents); err != nil {
		return err
	}
	addrs, groups := want.SignerAddresses.Inner, want.SignerGroups.Inner
	if len(cfg.Signers) != len(addrs) || len(addrs) != len(groups) {
		return fmt.Errorf("config has %d signers, expected %d addresses and %d groups", len(cfg.Signers), len(addrs), len(groups))
	}
	var index uint32
	for i, got := range cfg.Signers {
		if want := (mcmsbindings.Signer{Addr: addrs[i], Group: groups[i], Index: index}); got != want {
			return fmt.Errorf("signer %d is %+v, expected %+v", i, got, want)
		}
		index++
	}
	return nil
}

// SetConfigInput configures MCMS signer addresses, group hierarchy, quorums, and clear-root flag.
type SetConfigInput struct {
	ContractID      string                       `json:"contract_id"`
	SignerAddresses mcmsbindings.SignerAddresses `json:"signer_addresses"`
	SignerGroups    mcmsbindings.SignerGroups    `json:"signer_groups"`
	GroupQuorums    [32]byte                     `json:"group_quorums"`
	GroupParents    [32]byte                     `json:"group_parents"`
	ClearRoot       bool                         `json:"clear_root"`
}

// SetConfig calls MCMS `set_config`.
var SetConfig = cldfops.NewOperation(
	"mcms:set-config",
	stellarops.ContractDeploymentVersion,
	"Updates MCMS signer set, group hierarchy, and quorums",
	func(b cldfops.Bundle, d stellardeps.StellarDeps, in SetConfigInput) (stellarops.Void, error) {
		c := mcmsbindings.NewMcmsClient(d.Invoker, in.ContractID)
		if err := c.SetConfig(b.GetContext(), in.SignerAddresses, in.SignerGroups, in.GroupQuorums, in.GroupParents, in.ClearRoot); err != nil {
			return stellarops.Void{}, err
		}
		return stellarops.Void{}, nil
	},
)

// GetOpCountInput identifies the MCMS instance to read the on-chain op counter from.
type GetOpCountInput struct {
	ContractID string `json:"contract_id"`
}

// GetOpCountOutput is the current MCMS op count, used by MCMSReader to derive a fresh op for new proposals.
type GetOpCountOutput struct {
	OpCount uint64 `json:"op_count"`
}

// GetOpCount calls MCMS `get_op_count` (simulation, read-only).
var GetOpCount = cldfops.NewOperation(
	"mcms:get-op-count",
	stellarops.ContractDeploymentVersion,
	"Reads the current MCMS op count via simulation",
	func(b cldfops.Bundle, d stellardeps.StellarDeps, in GetOpCountInput) (GetOpCountOutput, error) {
		c := mcmsbindings.NewMcmsClient(d.Invoker, in.ContractID)
		count, err := c.GetOpCount(b.GetContext())
		if err != nil {
			return GetOpCountOutput{}, err
		}
		return GetOpCountOutput{OpCount: count}, nil
	},
)

// GetConfigInput identifies the MCMS instance to read the on-chain config from.
type GetConfigInput struct {
	ContractID string `json:"contract_id"`
}

// GetConfigOutput is the current MCMS configuration, used by MCMSReader to compare on-chain state against desired state.
type GetConfigOutput struct {
	Config *mcmsbindings.Config `json:"config"`
}

// GetConfig calls MCMS `get_config` (simulation, read-only).
var GetConfig = cldfops.NewOperation(
	"mcms:get-config",
	stellarops.ContractDeploymentVersion,
	"Reads the current MCMS signer/group configuration via simulation",
	func(b cldfops.Bundle, d stellardeps.StellarDeps, in GetConfigInput) (GetConfigOutput, error) {
		c := mcmsbindings.NewMcmsClient(d.Invoker, in.ContractID)
		cfg, err := c.GetConfig(b.GetContext())
		if err != nil {
			return GetConfigOutput{}, err
		}
		return GetConfigOutput{Config: cfg}, nil
	},
)

// TransferOwnershipInput starts two-step MCMS ownership transfer.
type TransferOwnershipInput struct {
	ContractID string `json:"contract_id"`
	NewOwner   string `json:"new_owner"`
}

// TransferOwnership calls `transfer_ownership` on MCMS.
var TransferOwnership = cldfops.NewOperation(
	"mcms:transfer-ownership",
	stellarops.ContractDeploymentVersion,
	"Transfers MCMS ownership to a pending new owner",
	func(b cldfops.Bundle, d stellardeps.StellarDeps, in TransferOwnershipInput) (stellarops.Void, error) {
		c := mcmsbindings.NewMcmsClient(d.Invoker, in.ContractID)
		if err := c.TransferOwnership(b.GetContext(), in.NewOwner); err != nil {
			return stellarops.Void{}, err
		}
		return stellarops.Void{}, nil
	},
)

// AcceptOwnershipInput completes two-step MCMS ownership transfer for the caller.
type AcceptOwnershipInput struct {
	ContractID string `json:"contract_id"`
}

// AcceptOwnership calls `accept_ownership` on MCMS.
var AcceptOwnership = cldfops.NewOperation(
	"mcms:accept-ownership",
	stellarops.ContractDeploymentVersion,
	"Accepts MCMS ownership after transfer_ownership",
	func(b cldfops.Bundle, d stellardeps.StellarDeps, in AcceptOwnershipInput) (stellarops.Void, error) {
		c := mcmsbindings.NewMcmsClient(d.Invoker, in.ContractID)
		if err := c.AcceptOwnership(b.GetContext()); err != nil {
			return stellarops.Void{}, err
		}
		return stellarops.Void{}, nil
	},
)

// UpgradeInput upgrades the MCMS contract in place to a new Wasm hash.
type UpgradeInput struct {
	ContractID  string   `json:"contract_id"`
	NewWasmHash [32]byte `json:"new_wasm_hash"`
}

// Upgrade calls `upgrade` on MCMS (owner-gated in-place self-upgrade).
var Upgrade = cldfops.NewOperation(
	"mcms:upgrade",
	stellarops.ContractDeploymentVersion,
	"Upgrades the MCMS Soroban contract in place to a new WASM hash",
	func(b cldfops.Bundle, d stellardeps.StellarDeps, in UpgradeInput) (stellarops.Void, error) {
		c := mcmsbindings.NewMcmsClient(d.Invoker, in.ContractID)
		if err := c.Upgrade(b.GetContext(), in.NewWasmHash); err != nil {
			return stellarops.Void{}, err
		}
		return stellarops.Void{}, nil
	},
)

// GetConfigVersionInput identifies the MCMS instance to read the on-chain
// config version from.
type GetConfigVersionInput struct {
	ContractID string `json:"contract_id"`
}

// GetConfigVersionOutput is the current MCMS config version, used by MCMSReader
// so proposals carry the version set_config has bumped to.
type GetConfigVersionOutput struct {
	ConfigVersion uint64 `json:"config_version"`
}

// GetConfigVersion calls MCMS `get_config_version` (simulation, read-only).
var GetConfigVersion = cldfops.NewOperation(
	"mcms:get-config-version",
	stellarops.ContractDeploymentVersion,
	"Reads the current MCMS config version via simulation",
	func(b cldfops.Bundle, d stellardeps.StellarDeps, in GetConfigVersionInput) (GetConfigVersionOutput, error) {
		c := mcmsbindings.NewMcmsClient(d.Invoker, in.ContractID)
		version, err := c.GetConfigVersion(b.GetContext())
		if err != nil {
			return GetConfigVersionOutput{}, err
		}
		return GetConfigVersionOutput{ConfigVersion: version}, nil
	},
)
