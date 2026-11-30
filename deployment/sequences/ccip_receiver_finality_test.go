package sequences

import (
	"errors"
	"testing"

	"github.com/smartcontractkit/chainlink-ccip/deployment/finality"
	cldfops "github.com/smartcontractkit/chainlink-deployments-framework/operations"
	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
	stellarccip "github.com/smartcontractkit/chainlink-stellar/deployment/ccip"
	"github.com/smartcontractkit/chainlink-stellar/deployment/ccip/stellarutil"
)

func receiverRemoteChainTestInput(sel uint64, timelock string, extraArgs []byte, cfg finality.Config) StellarEnableCCIPReceiverRemoteChainInput {
	recvID := stellarutil.MustGenerateMockContractID("deployer", "ccip-recv-remote-chain")
	return StellarEnableCCIPReceiverRemoteChainInput{
		ChainSelector:       sel,
		CCIPReceiver:        stellarccip.CCIPReceiverDatastoreRefWithQualifier("mcms-governance-test").FullAddressRef(sel, recvID),
		Timelock:            timelock,
		RemoteChainSelector: 16015286601757825753,
		ExtraArgs:           extraArgs,
		AllowedFinality:     cfg,
	}
}

func TestStellarEnableCCIPReceiverRemoteChain_ProposesWhenTimelockOwns(t *testing.T) {
	// No t.Parallel: mutates the readContractOwner seam.
	sel := uint64(424242420048)
	timelock := stellarutil.MustGenerateMockContractID("deployer", "ccip-recv-remote-chain-timelock")
	stubContractOwner(t, timelock, nil)
	extraArgs := []byte{0x01}
	in := receiverRemoteChainTestInput(sel, timelock, extraArgs, finality.Config{WaitForSafe: true, BlockDepth: 5})

	report, err := cldfops.ExecuteSequence(newTestBundle(t), StellarEnableCCIPReceiverRemoteChain, withdrawTestChains(sel), in)
	require.NoError(t, err)
	require.Len(t, report.Output.BatchOps, 1)
	bo := report.Output.BatchOps[0]
	require.EqualValues(t, sel, bo.ChainSelector)
	require.Len(t, bo.Transactions, 1)
	tx := bo.Transactions[0]
	require.Equal(t, in.CCIPReceiver.Address, tx.To)
	require.Equal(t, "CcipReceiverExample", tx.OperationMetadata.ContractType)
	require.JSONEq(t, `{"family":"stellar","encodingVersion":1}`, string(tx.AdditionalFields))

	fn, args := decodeWithdrawPayload(t, tx.Data)
	require.Equal(t, "enable_remote_chain", fn)
	require.Len(t, args, 4)
	caller, err := scval.AddressFromScVal(args[0])
	require.NoError(t, err)
	require.Equal(t, timelock, caller)
	remote, err := scval.Uint64FromScVal(args[1])
	require.NoError(t, err)
	require.Equal(t, in.RemoteChainSelector, remote)
	gotExtra, err := scval.BytesFromScVal(args[2])
	require.NoError(t, err)
	require.Equal(t, extraArgs, gotExtra)
	allowed, err := scval.Uint32FromScVal(args[3])
	require.NoError(t, err)
	require.Equal(t, uint32(0x00010005), allowed)
}

func TestStellarEnableCCIPReceiverRemoteChain_Rejects(t *testing.T) {
	// No t.Parallel: mutates the readContractOwner seam.
	sel := uint64(424242420049)
	timelock := stellarutil.MustGenerateMockContractID("deployer", "ccip-recv-remote-chain-timelock")
	for _, tt := range []struct {
		name    string
		owner   string
		readErr error
		extra   []byte
		cfg     finality.Config
		wantErr string
	}{
		{name: "empty finality", owner: timelock, extra: []byte{0x01}, wantErr: "finality config is empty"},
		{name: "empty extra args", owner: timelock, cfg: finality.Config{WaitForFinality: true}, wantErr: "must restate the receiver's stored outbound config"},
		{name: "foreign owner", owner: keypair.MustRandom().Address(), extra: []byte{0x01}, cfg: finality.Config{WaitForFinality: true}, wantErr: "is neither the deployer"},
		{name: "owner read error", readErr: errors.New("rpc down"), extra: []byte{0x01}, cfg: finality.Config{WaitForFinality: true}, wantErr: "rpc down"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stubContractOwner(t, tt.owner, tt.readErr)
			_, err := cldfops.ExecuteSequence(newTestBundle(t), StellarEnableCCIPReceiverRemoteChain, withdrawTestChains(sel), receiverRemoteChainTestInput(sel, timelock, tt.extra, tt.cfg))
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}
