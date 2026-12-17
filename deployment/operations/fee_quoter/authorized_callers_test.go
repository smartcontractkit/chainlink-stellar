package fee_quoter_test

import (
	"testing"

	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stellar/go-stellar-sdk/xdr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cldfops "github.com/smartcontractkit/chainlink-deployments-framework/operations"

	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
	"github.com/smartcontractkit/chainlink-stellar/deployment/ccip/stellarutil"
	"github.com/smartcontractkit/chainlink-stellar/deployment/operations/fee_quoter"
	"github.com/smartcontractkit/chainlink-stellar/deployment/operations/operationstest"
	"github.com/smartcontractkit/chainlink-stellar/deployment/operations/stellardeps"
)

func accountStrkey(t *testing.T, seed string) string {
	t.Helper()
	var raw [32]byte
	copy(raw[:], seed)
	kp, err := keypair.FromRawSeed(raw)
	require.NoError(t, err)
	return kp.Address()
}

func mustScValBytes(t *testing.T, v xdr.ScVal) string {
	t.Helper()
	b64, err := xdr.MarshalBase64(v)
	require.NoError(t, err)
	return b64
}

func TestGetAuthorizedCallers_operation(t *testing.T) {
	t.Parallel()
	contractID := stellarutil.MustGenerateMockContractID("fee-quoter", "get-authorized-callers-op-test")
	caller1 := accountStrkey(t, "01")
	caller2 := accountStrkey(t, "02")
	input := fee_quoter.GetAuthorizedCallersInput{ContractID: contractID}

	t.Run("returns the on-chain callers", func(t *testing.T) {
		t.Parallel()
		val := scval.AddressSliceToScVal([]string{caller1, caller2})
		inv := operationstest.NewRecordingInvoker().
			WithSimulateResultForContract(contractID, "get_authorized_callers", &val)
		report, err := cldfops.ExecuteOperation(operationstest.NewBundle(t), fee_quoter.GetAuthorizedCallers,
			stellardeps.StellarDeps{Invoker: inv}, input)
		require.NoError(t, err)
		assert.Equal(t, []string{caller1, caller2}, report.Output)
	})

	t.Run("error propagates", func(t *testing.T) {
		t.Parallel()
		inv := operationstest.NewRecordingInvoker().
			WithSimulateErrorForContract(contractID, "get_authorized_callers", assert.AnError)
		_, err := cldfops.ExecuteOperation(operationstest.NewBundle(t), fee_quoter.GetAuthorizedCallers,
			stellardeps.StellarDeps{Invoker: inv}, input)
		require.Error(t, err)
	})
}

func TestApplyAuthorizedCallerUpdates_operation(t *testing.T) {
	t.Parallel()
	contractID := stellarutil.MustGenerateMockContractID("fee-quoter", "apply-authorized-callers-op-test")
	caller := accountStrkey(t, "00")
	added := []string{accountStrkey(t, "01")}
	removed := []string{accountStrkey(t, "02")}
	input := fee_quoter.ApplyAuthorizedCallerUpdatesInput{
		ContractID: contractID,
		Caller:    caller,
		Added:     added,
		Removed:   removed,
	}

	inv := operationstest.NewRecordingInvoker()
	_, err := cldfops.ExecuteOperation(operationstest.NewBundle(t), fee_quoter.ApplyAuthorizedCallerUpdates,
		stellardeps.StellarDeps{Invoker: inv}, input)
	require.NoError(t, err)

	invocations := inv.Invocations()
	require.Len(t, invocations, 1)
	assert.Equal(t, contractID, invocations[0].ContractID)
	assert.Equal(t, "apply_authorized_caller_updates", invocations[0].Fn)
	wantArgs := []xdr.ScVal{
		scval.AddressToScVal(caller),
		scval.AddressSliceToScVal(added),
		scval.AddressSliceToScVal(removed),
	}
	require.Len(t, invocations[0].Args, len(wantArgs))
	for i, want := range wantArgs {
		assert.Equal(t, mustScValBytes(t, want), mustScValBytes(t, invocations[0].Args[i]), "arg %d", i)
	}
}
