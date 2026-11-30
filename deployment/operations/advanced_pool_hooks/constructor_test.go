package advanced_pool_hooks

import (
	"math/big"
	"testing"

	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stellar/go-stellar-sdk/xdr"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
	"github.com/smartcontractkit/chainlink-stellar/deployment/operations/operationstest"
)

const zeroAccount = "GAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAWHF"

func addrVec(addrs ...string) *xdr.ScVal {
	vals := make([]xdr.ScVal, len(addrs))
	for i, a := range addrs {
		vals[i] = scval.AddressToScVal(a)
	}
	v := scval.VecToScVal(vals)
	return &v
}

// stubHooks makes the readback see the state a constructor stores.
func stubHooks(owner string, allowlist, callers []string) *operationstest.RecordingInvoker {
	ownerVal := scval.AddressToScVal(owner)
	enabled := scval.BoolToScVal(true)
	threshold := scval.I128ToScVal(big.NewInt(0))
	none := xdr.ScVal{Type: xdr.ScValTypeScvVoid}
	return operationstest.NewRecordingInvoker().
		WithSimulateResultForFn("owner", &ownerVal).
		WithSimulateResultForFn("get_allowlist", addrVec(allowlist...)).
		WithSimulateResultForFn("get_allowlist_enabled", &enabled).
		WithSimulateResultForFn("get_threshold_amount", &threshold).
		WithSimulateResultForFn("get_all_authorized_callers", addrVec(callers...)).
		WithSimulateResultForFn("get_policy_engine", &none)
}

func TestVerifyConstructed_ComparesAfterDedupeAndZeroFiltering(t *testing.T) {
	t.Parallel()
	// #given input with a duplicate and a zero allowlist entry, and the deduped state on chain
	owner, sender, pool := keypair.MustRandom().Address(), keypair.MustRandom().Address(), keypair.MustRandom().Address()
	inv := stubHooks(owner, []string{sender}, []string{pool})
	want := ConstructorInput{Owner: owner, Allowlist: []string{sender, zeroAccount, sender}, AuthorizedCallers: []string{pool, pool}}

	// #when the readback runs
	err := VerifyConstructed(t.Context(), inv, operationstest.MockContractID, want)

	// #then it matches
	require.NoError(t, err)
}

func TestVerifyConstructed_ExtraAuthorizedCallerErrors(t *testing.T) {
	t.Parallel()
	// #given an authorized caller on chain that the input does not name
	owner, pool, extra := keypair.MustRandom().Address(), keypair.MustRandom().Address(), keypair.MustRandom().Address()
	inv := stubHooks(owner, []string{pool}, []string{pool, extra})
	want := ConstructorInput{Owner: owner, Allowlist: []string{pool}, AuthorizedCallers: []string{pool}}

	// #when the readback runs
	err := VerifyConstructed(t.Context(), inv, operationstest.MockContractID, want)

	// #then it reports the caller mismatch
	require.ErrorContains(t, err, "authorized callers are")
}
