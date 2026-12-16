package changesets

import (
	"testing"

	"github.com/stretchr/testify/require"

	chainsel "github.com/smartcontractkit/chain-selectors"
	"github.com/smartcontractkit/chainlink-ccip/deployment/finality"
	cciputils "github.com/smartcontractkit/chainlink-ccip/deployment/utils"
	"github.com/smartcontractkit/chainlink-ccip/deployment/utils/changesets"
	mcmsutils "github.com/smartcontractkit/chainlink-ccip/deployment/utils/mcms"
	"github.com/smartcontractkit/chainlink-deployments-framework/datastore"

	stellarccip "github.com/smartcontractkit/chainlink-stellar/deployment/ccip"
	"github.com/smartcontractkit/chainlink-stellar/deployment/mcmsutil"
)

// The MCMS stack is a prerequisite only when the input explicitly requests
// one (a set MCMS qualifier): the sequence reads the receiver's actual
// on-chain owner and executes directly when the deployer owns it, so an
// environment without the stack must stay runnable for direct runs.
func TestEnableCCIPReceiverRemoteChain_VerifyPreconditions(t *testing.T) {
	sel := chainsel.STELLAR_LOCALNET.Selector
	recv := testRef(stellarccip.CCIPReceiverDatastoreRefWithQualifier(""), sel)
	cll := mcmsutil.StellarTimelockDatastoreRef(sel, cciputils.CLLQualifier, "CAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAK24")
	safe := finality.Config{WaitForSafe: true}

	for _, tt := range []struct {
		name      string
		withChain bool
		refs      []datastore.AddressRef
		mcmsQual  string
		extraArgs string
		fin       finality.Config
		wantErr   string
	}{
		{name: "missing chain", refs: []datastore.AddressRef{recv, cll}, extraArgs: "01", fin: safe, wantErr: "stellar chain"},
		{name: "missing receiver", withChain: true, refs: []datastore.AddressRef{cll}, extraArgs: "01", fin: safe, wantErr: "deploy CCIP Receiver first"},
		{name: "no stack, no MCMS requested — direct run allowed", withChain: true, refs: []datastore.AddressRef{recv}, extraArgs: "01", fin: safe},
		{name: "no stack, MCMS requested", withChain: true, refs: []datastore.AddressRef{recv}, mcmsQual: cciputils.CLLQualifier, extraArgs: "01", fin: safe, wantErr: "deploy the CLLCCIP MCMS stack"},
		{name: "stack present, MCMS requested", withChain: true, refs: []datastore.AddressRef{recv, cll}, mcmsQual: cciputils.CLLQualifier, extraArgs: "01", fin: safe},
		{name: "stack present, no MCMS requested — also fine", withChain: true, refs: []datastore.AddressRef{recv, cll}, extraArgs: "01", fin: safe},
		{name: "empty extraArgs", withChain: true, refs: []datastore.AddressRef{recv}, fin: safe, wantErr: "extraArgs must restate"},
		{name: "invalid extraArgs hex", withChain: true, refs: []datastore.AddressRef{recv}, extraArgs: "zz", fin: safe, wantErr: "is not valid hex"},
		{name: "empty finality", withChain: true, refs: []datastore.AddressRef{recv}, extraArgs: "01", wantErr: "finality config is empty"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := testEnvironment(t, sel, tt.withChain, tt.refs...)
			err := EnableCCIPReceiverRemoteChain(changesets.GetRegistry()).VerifyPreconditions(env, changesets.WithMCMS[EnableCCIPReceiverRemoteChainConfig]{
				MCMS: mcmsutils.Input{Qualifier: tt.mcmsQual},
				Cfg: EnableCCIPReceiverRemoteChainConfig{
					ChainSelector:       sel,
					RemoteChainSelector: 16015286601757825753, // arbitrary dest — not validated in verify
					ExtraArgs:           tt.extraArgs,
					AllowedFinality:     tt.fin,
				},
			})
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}
