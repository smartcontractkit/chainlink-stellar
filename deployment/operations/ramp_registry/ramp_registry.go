package ramp_registry

import (
	cldfops "github.com/smartcontractkit/chainlink-deployments-framework/operations"
	rrbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/ramp_registry"
	stellarops "github.com/smartcontractkit/chainlink-stellar/deployment/operations"
	"github.com/smartcontractkit/chainlink-stellar/deployment/operations/stellardeps"
)

// ContractType labels RampRegistry.
const ContractType = "RampRegistry"

// Deploy uploads ccip_ramp_registry.wasm.
var Deploy = stellarops.NewDeployOperation("ramp-registry:deploy", "Deploys the RampRegistry Soroban contract from WASM")

// ApplyOnrampUpdatesInput updates the RampRegistry on-ramp map.
type ApplyOnrampUpdatesInput struct {
	ContractID string                    `json:"contract_id"`
	Updates    []rrbindings.OnRampUpdate `json:"updates"`
}

// ApplyOnrampUpdates calls RampRegistry `apply_onramp_updates`.
var ApplyOnrampUpdates = cldfops.NewOperation(
	"ramp-registry:apply-onramp-updates",
	stellarops.ContractDeploymentVersion,
	"Applies RampRegistry on-ramp map updates",
	func(b cldfops.Bundle, d stellardeps.StellarDeps, in ApplyOnrampUpdatesInput) (stellarops.Void, error) {
		c := rrbindings.NewRampRegistryClient(d.Invoker, in.ContractID)
		if err := c.ApplyOnrampUpdates(b.GetContext(), in.Updates); err != nil {
			return stellarops.Void{}, err
		}
		return stellarops.Void{}, nil
	},
)

// ApplyOfframpUpdatesInput updates the RampRegistry off-ramp map.
type ApplyOfframpUpdatesInput struct {
	ContractID string                     `json:"contract_id"`
	Updates    []rrbindings.OffRampUpdate `json:"updates"`
}

// ApplyOfframpUpdates calls RampRegistry `apply_offramp_updates`.
var ApplyOfframpUpdates = cldfops.NewOperation(
	"ramp-registry:apply-offramp-updates",
	stellarops.ContractDeploymentVersion,
	"Applies RampRegistry off-ramp map updates",
	func(b cldfops.Bundle, d stellardeps.StellarDeps, in ApplyOfframpUpdatesInput) (stellarops.Void, error) {
		c := rrbindings.NewRampRegistryClient(d.Invoker, in.ContractID)
		if err := c.ApplyOfframpUpdates(b.GetContext(), in.Updates); err != nil {
			return stellarops.Void{}, err
		}
		return stellarops.Void{}, nil
	},
)

// GetOnrampsInput identifies a RampRegistry on-ramp map read.
type GetOnrampsInput struct {
	ContractID string `json:"contract_id"`
}

// GetOnramps reads RampRegistry `get_onramps`.
var GetOnramps = cldfops.NewOperation(
	"ramp-registry:get-onramps",
	stellarops.ContractDeploymentVersion,
	"Reads the RampRegistry on-ramp map",
	func(b cldfops.Bundle, d stellardeps.StellarDeps, in GetOnrampsInput) ([]rrbindings.OnRampEntry, error) {
		return rrbindings.NewRampRegistryClient(d.Invoker, in.ContractID).GetOnramps(b.GetContext())
	},
)

// GetOfframpsInput identifies a RampRegistry off-ramp map read.
type GetOfframpsInput struct {
	ContractID string `json:"contract_id"`
}

// GetOfframps reads RampRegistry `get_offramps`.
var GetOfframps = cldfops.NewOperation(
	"ramp-registry:get-offramps",
	stellarops.ContractDeploymentVersion,
	"Reads the RampRegistry off-ramp map",
	func(b cldfops.Bundle, d stellardeps.StellarDeps, in GetOfframpsInput) ([]rrbindings.OffRampEntry, error) {
		return rrbindings.NewRampRegistryClient(d.Invoker, in.ContractID).GetOfframps(b.GetContext())
	},
)

// TransferOwnershipInput starts two-step ownership transfer.
type TransferOwnershipInput struct {
	ContractID string `json:"contract_id"`
	NewOwner   string `json:"new_owner"`
}

// TransferOwnership calls `transfer_ownership` on RampRegistry.
var TransferOwnership = cldfops.NewOperation(
	"ramp-registry:transfer-ownership",
	stellarops.ContractDeploymentVersion,
	"Transfers RampRegistry ownership to a pending new owner",
	func(b cldfops.Bundle, d stellardeps.StellarDeps, in TransferOwnershipInput) (stellarops.Void, error) {
		c := rrbindings.NewRampRegistryClient(d.Invoker, in.ContractID)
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

// AcceptOwnership calls `accept_ownership` on RampRegistry.
var AcceptOwnership = cldfops.NewOperation(
	"ramp-registry:accept-ownership",
	stellarops.ContractDeploymentVersion,
	"Accepts RampRegistry ownership after transfer_ownership",
	func(b cldfops.Bundle, d stellardeps.StellarDeps, in AcceptOwnershipInput) (stellarops.Void, error) {
		c := rrbindings.NewRampRegistryClient(d.Invoker, in.ContractID)
		if err := c.AcceptOwnership(b.GetContext()); err != nil {
			return stellarops.Void{}, err
		}
		return stellarops.Void{}, nil
	},
)

// UpgradeInput upgrades the RampRegistry contract in place to a new Wasm hash.
type UpgradeInput struct {
	ContractID  string   `json:"contract_id"`
	NewWasmHash [32]byte `json:"new_wasm_hash"`
}

// Upgrade calls `upgrade` on RampRegistry (owner-gated in-place self-upgrade).
var Upgrade = cldfops.NewOperation(
	"ramp-registry:upgrade",
	stellarops.ContractDeploymentVersion,
	"Upgrades the RampRegistry Soroban contract in place to a new WASM hash",
	func(b cldfops.Bundle, d stellardeps.StellarDeps, in UpgradeInput) (stellarops.Void, error) {
		c := rrbindings.NewRampRegistryClient(d.Invoker, in.ContractID)
		if err := c.Upgrade(b.GetContext(), in.NewWasmHash); err != nil {
			return stellarops.Void{}, err
		}
		return stellarops.Void{}, nil
	},
)
