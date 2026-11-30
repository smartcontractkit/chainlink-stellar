package bnm_token

import (
	"context"
	"fmt"
	"math/big"

	cldfops "github.com/smartcontractkit/chainlink-deployments-framework/operations"
	"github.com/smartcontractkit/chainlink-stellar/bindings"
	bnmbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/bnm_token"
	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
	stellarops "github.com/smartcontractkit/chainlink-stellar/deployment/operations"
	"github.com/smartcontractkit/chainlink-stellar/deployment/operations/stellardeps"
	"github.com/stellar/go-stellar-sdk/xdr"
)

// ContractType labels BnM token contracts.
const ContractType = "BnmToken"

// Deploy uploads bnm_token.wasm. The BnM token is a custom Soroban contract
// implementing the full `token::StellarAssetInterface`, so the existing
// `BurnMintTokenPool` can mint/burn it with no pool-side changes.
var Deploy = stellarops.NewDeployOperation("bnm-token:deploy", "Deploys the BnM Soroban token contract from WASM")

// ConstructorInput holds the BnM token __constructor arguments. Admin becomes
// owner and first minter.
type ConstructorInput struct {
	Admin    string `json:"admin"`
	Name     string `json:"name"`
	Symbol   string `json:"symbol"`
	Decimals uint32 `json:"decimals"`
}

// ConstructorArgs encodes the BnM token __constructor arguments.
func ConstructorArgs(in ConstructorInput) ([]xdr.ScVal, error) {
	if in.Admin == "" {
		return nil, fmt.Errorf("bnm-token constructor: admin is required")
	}
	return bnmbindings.ConstructorArgs(in.Admin, in.Name, in.Symbol, in.Decimals)
}

// VerifyConstructed reads back every BnM token constructor field of contractID.
func VerifyConstructed(ctx context.Context, inv bindings.Invoker, contractID string, want ConstructorInput) error {
	c := bnmbindings.NewBnmTokenClient(inv, contractID)
	owner, err := c.Owner(ctx)
	if err != nil {
		return err
	}
	if err := stellarops.RequireOwner(owner, want.Admin); err != nil {
		return err
	}
	admin, err := c.Admin(ctx)
	if err != nil {
		return err
	}
	if err := stellarops.RequireField("admin", admin, want.Admin); err != nil {
		return err
	}
	name, err := c.Name(ctx)
	if err != nil {
		return err
	}
	if err := stellarops.RequireField("name", name, want.Name); err != nil {
		return err
	}
	symbol, err := c.Symbol(ctx)
	if err != nil {
		return err
	}
	if err := stellarops.RequireField("symbol", symbol, want.Symbol); err != nil {
		return err
	}
	decimals, err := c.Decimals(ctx)
	if err != nil {
		return err
	}
	return stellarops.RequireField("decimals", decimals, want.Decimals)
}

// DripInput matches BnM `drip(to)`.
type DripInput struct {
	ContractID string `json:"contract_id"`
	To         string `json:"to"`
}

// Drip calls BnM `drip(to)` — the permissionless faucet that mints 0.1 token
// (10^6 at 7 decimals) to `to`. No admin/signer requirement (the contract
// performs no `require_auth`), matching EVM `BurnMintERC20WithDrip.drip(to)`.
var Drip = cldfops.NewOperation(
	"bnm-token:drip",
	stellarops.ContractDeploymentVersion,
	"Mints 0.1 BnM (permissionless drip faucet) to the given address",
	func(b cldfops.Bundle, d stellardeps.StellarDeps, in DripInput) (stellarops.Void, error) {
		if in.To == "" {
			return stellarops.Void{}, fmt.Errorf("bnm-token drip: to is required")
		}
		args := []xdr.ScVal{
			scval.AddressToScVal(in.To),
		}
		if _, err := d.Invoker.InvokeContract(b.GetContext(), in.ContractID, "drip", args); err != nil {
			return stellarops.Void{}, err
		}
		return stellarops.Void{}, nil
	},
)

// AdminInput is the input for the BnM `admin` read.
type AdminInput struct {
	ContractID string `json:"contract_id"`
}

// AdminOutput is the output of the BnM `admin` read.
type AdminOutput struct {
	Admin string `json:"admin"`
}

// Admin reads the BnM token's current admin (the address holding mint
// authority — typically the burn-mint pool after the `set_admin` handoff).
var Admin = cldfops.NewOperation(
	"bnm-token:admin",
	stellarops.ContractDeploymentVersion,
	"Reads the BnM token admin address",
	func(b cldfops.Bundle, d stellardeps.StellarDeps, in AdminInput) (AdminOutput, error) {
		res, err := d.Invoker.SimulateContract(b.GetContext(), in.ContractID, "admin", nil)
		if err != nil {
			return AdminOutput{}, err
		}
		if res == nil {
			return AdminOutput{}, fmt.Errorf("bnm-token admin: nil simulation result")
		}
		admin, err := scval.AddressFromScVal(*res)
		if err != nil {
			return AdminOutput{}, fmt.Errorf("bnm-token admin: decode: %w", err)
		}
		return AdminOutput{Admin: admin}, nil
	},
)

// DecimalsInput is the input for the BnM `decimals` read.
type DecimalsInput struct {
	ContractID string `json:"contract_id"`
}

// DecimalsOutput is the output of the BnM `decimals` read.
type DecimalsOutput struct {
	Decimals uint32 `json:"decimals"`
}

// Decimals reads the BnM token decimals (7, the Stellar SAC convention).
var Decimals = cldfops.NewOperation(
	"bnm-token:decimals",
	stellarops.ContractDeploymentVersion,
	"Reads the BnM token decimals",
	func(b cldfops.Bundle, d stellardeps.StellarDeps, in DecimalsInput) (DecimalsOutput, error) {
		res, err := d.Invoker.SimulateContract(b.GetContext(), in.ContractID, "decimals", nil)
		if err != nil {
			return DecimalsOutput{}, err
		}
		if res == nil {
			return DecimalsOutput{}, fmt.Errorf("bnm-token decimals: nil simulation result")
		}
		decimals, err := scval.Uint32FromScVal(*res)
		if err != nil {
			return DecimalsOutput{}, fmt.Errorf("bnm-token decimals: decode: %w", err)
		}
		return DecimalsOutput{Decimals: decimals}, nil
	},
)

// BalanceInput is the input for the BnM `balance` read.
type BalanceInput struct {
	ContractID string `json:"contract_id"`
	ID         string `json:"id"`
}

// BalanceOutput is the output of the BnM `balance` read.
type BalanceOutput struct {
	Balance *big.Int `json:"balance"`
}

// Balance reads the BnM balance of `id` as an i128 (returned as *big.Int since
// i128 exceeds int64 range).
var Balance = cldfops.NewOperation(
	"bnm-token:balance",
	stellarops.ContractDeploymentVersion,
	"Reads the BnM token balance of an address",
	func(b cldfops.Bundle, d stellardeps.StellarDeps, in BalanceInput) (BalanceOutput, error) {
		args := []xdr.ScVal{
			scval.AddressToScVal(in.ID),
		}
		res, err := d.Invoker.SimulateContract(b.GetContext(), in.ContractID, "balance", args)
		if err != nil {
			return BalanceOutput{}, err
		}
		if res == nil {
			return BalanceOutput{}, fmt.Errorf("bnm-token balance: nil simulation result")
		}
		bal, err := scval.I128FromScVal(*res)
		if err != nil {
			return BalanceOutput{}, fmt.Errorf("bnm-token balance: decode: %w", err)
		}
		return BalanceOutput{Balance: bal}, nil
	},
)

// AddMinterInput matches BnM `add_minter(minter)` (owner-gated).
type AddMinterInput struct {
	ContractID string `json:"contract_id"`
	Minter     string `json:"minter"`
}

// AddMinter adds a secondary BnM minter (owner-gated). The lane deploy uses it
// after the `set_admin` handoff demotes the deployer out of MINTERS — the
// deployer stays the token owner, so it can re-add itself to fund test
// senders through MintAs.
var AddMinter = cldfops.NewOperation(
	"bnm-token:add-minter",
	stellarops.ContractDeploymentVersion,
	"Adds a secondary BnM minter (owner-gated)",
	func(b cldfops.Bundle, d stellardeps.StellarDeps, in AddMinterInput) (stellarops.Void, error) {
		if in.Minter == "" {
			return stellarops.Void{}, fmt.Errorf("bnm-token add_minter: minter is required")
		}
		args := []xdr.ScVal{scval.AddressToScVal(in.Minter)}
		if _, err := d.Invoker.InvokeContract(b.GetContext(), in.ContractID, "add_minter", args); err != nil {
			return stellarops.Void{}, err
		}
		return stellarops.Void{}, nil
	},
)

// MintAsInput matches BnM `mint_as(caller, to, amount)` (caller must be in
// the minters set and signs the transaction).
type MintAsInput struct {
	ContractID string   `json:"contract_id"`
	Caller     string   `json:"caller"`
	To         string   `json:"to"`
	Amount     *big.Int `json:"amount"`
}

// MintAs mints BnM through the multi-minter path (the pool stays MINTERS[0];
// secondary minters such as the lane deployer mint alongside it).
var MintAs = cldfops.NewOperation(
	"bnm-token:mint-as",
	stellarops.ContractDeploymentVersion,
	"Mints BnM through mint_as (caller must be in the minters set)",
	func(b cldfops.Bundle, d stellardeps.StellarDeps, in MintAsInput) (stellarops.Void, error) {
		if in.To == "" {
			return stellarops.Void{}, fmt.Errorf("bnm-token mint_as: to is required")
		}
		if in.Amount == nil || in.Amount.Sign() <= 0 {
			return stellarops.Void{}, fmt.Errorf("bnm-token mint_as: positive amount is required")
		}
		args := []xdr.ScVal{
			scval.AddressToScVal(in.Caller),
			scval.AddressToScVal(in.To),
			scval.I128ToScVal(in.Amount),
		}
		if _, err := d.Invoker.InvokeContract(b.GetContext(), in.ContractID, "mint_as", args); err != nil {
			return stellarops.Void{}, err
		}
		return stellarops.Void{}, nil
	},
)
