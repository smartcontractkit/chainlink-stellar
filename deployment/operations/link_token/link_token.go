package link_token

import (
	"context"
	"fmt"

	"github.com/smartcontractkit/chainlink-stellar/bindings"
	linkbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/link_token"
	stellarops "github.com/smartcontractkit/chainlink-stellar/deployment/operations"
	"github.com/stellar/go-stellar-sdk/xdr"
)

// ContractType labels LINK token contracts — the custom (non-SAC) Soroban
// LINK token used as the CCIP fee token.
const ContractType = "LinkToken"

// Deploy uploads link_token.wasm.
var Deploy = stellarops.NewDeployOperation("link-token:deploy", "Deploys the LINK Soroban token contract from WASM")

// ConstructorInput holds the LINK token __constructor arguments. Admin becomes
// owner and first minter.
type ConstructorInput struct {
	Admin    string `json:"admin"`
	Name     string `json:"name"`
	Symbol   string `json:"symbol"`
	Decimals uint32 `json:"decimals"`
}

// ConstructorArgs encodes the LINK token __constructor arguments.
func ConstructorArgs(in ConstructorInput) ([]xdr.ScVal, error) {
	if in.Admin == "" {
		return nil, fmt.Errorf("link-token constructor: admin is required")
	}
	return linkbindings.ConstructorArgs(in.Admin, in.Name, in.Symbol, in.Decimals)
}

// VerifyConstructed reads back every LINK token constructor field of contractID.
func VerifyConstructed(ctx context.Context, inv bindings.Invoker, contractID string, want ConstructorInput) error {
	c := linkbindings.NewLinkTokenClient(inv, contractID)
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
