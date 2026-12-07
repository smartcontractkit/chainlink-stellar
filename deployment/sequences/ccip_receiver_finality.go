package sequences

import (
	"encoding/binary"
	"fmt"

	cldfchain "github.com/smartcontractkit/chainlink-deployments-framework/chain"
	"github.com/smartcontractkit/chainlink-deployments-framework/datastore"
	cldfops "github.com/smartcontractkit/chainlink-deployments-framework/operations"
	mcmstypes "github.com/smartcontractkit/mcms/types"
	"github.com/stellar/go-stellar-sdk/xdr"

	"github.com/smartcontractkit/chainlink-ccip/deployment/finality"
	seqcore "github.com/smartcontractkit/chainlink-ccip/deployment/utils/sequences"

	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
	stellardeployment "github.com/smartcontractkit/chainlink-stellar/deployment"
	"github.com/smartcontractkit/chainlink-stellar/deployment/mcmsutil"
	stellarops "github.com/smartcontractkit/chainlink-stellar/deployment/operations"
	recvops "github.com/smartcontractkit/chainlink-stellar/deployment/operations/ccip_receiver"
	"github.com/smartcontractkit/chainlink-stellar/deployment/operations/stellardeps"
)

// StellarEnableCCIPReceiverRemoteChainInput enables one remote chain on a ccip_receiver_example
// instance: its outbound extra args plus the allowed finality admitted for inbound messages.
type StellarEnableCCIPReceiverRemoteChainInput struct {
	ChainSelector uint64
	// CCIPReceiver is the receiver ref; Address must be the contract strkey.
	CCIPReceiver datastore.AddressRef
	// Timelock is the RBACTimelock strkey allowed to own the receiver.
	Timelock string
	// RemoteChainSelector is the source chain the receiver admits messages from.
	RemoteChainSelector uint64
	// ExtraArgs restates the receiver's outbound extra args: enable_remote_chain overwrites
	// the whole RemoteChainConfig.
	ExtraArgs       []byte
	AllowedFinality finality.Config
}

// StellarEnableCCIPReceiverRemoteChain calls enable_remote_chain directly when the deployer
// owns the receiver, and emits it as an MCMS batch op when the timelock does.
var StellarEnableCCIPReceiverRemoteChain = cldfops.NewSequence(
	"stellar-seq-ccip-receiver-enable-remote-chain",
	stellarops.ContractDeploymentVersion,
	"Enables a remote chain on the Stellar CCIP receiver, directly or via MCMS",
	func(b cldfops.Bundle, chains cldfchain.BlockChains, in StellarEnableCCIPReceiverRemoteChainInput) (output seqcore.OnChainOutput, err error) {
		if err := in.AllowedFinality.Validate(); err != nil {
			return output, err
		}
		if len(in.ExtraArgs) == 0 {
			return output, fmt.Errorf("extra args must restate the receiver's stored outbound config")
		}
		raw := in.AllowedFinality.Raw()
		allowed := binary.BigEndian.Uint32(raw[:])

		ch, ok := chains.StellarChains()[in.ChainSelector]
		if !ok {
			return output, fmt.Errorf("stellar chain %d not found in environment", in.ChainSelector)
		}
		dep, err := stellardeployment.NewDeployerFromChain(ch, stellardeployment.WithLogger(b.Logger))
		if err != nil {
			return output, fmt.Errorf("stellar deployer from chain: %w", err)
		}
		deps := stellardeps.FromDeployer(dep)

		owner, err := readContractOwner(b.GetContext(), deps, in.CCIPReceiver)
		if err != nil {
			return output, fmt.Errorf("read owner of ccip receiver %s: %w", in.CCIPReceiver.Address, err)
		}
		switch owner {
		case dep.SignerAddress():
			_, err := cldfops.ExecuteOperation(b, recvops.EnableRemoteChain, deps, recvops.EnableRemoteChainInput{
				ContractID:            in.CCIPReceiver.Address,
				Caller:                owner,
				RemoteChainSelector:   in.RemoteChainSelector,
				ExtraArgs:             in.ExtraArgs,
				AllowedFinalityConfig: allowed,
			})
			return output, err
		case in.Timelock:
			data, err := mcmsutil.EncodeSorobanMCMSInvokePayload("enable_remote_chain", []xdr.ScVal{
				scval.AddressToScVal(in.Timelock),
				scval.Uint64ToScVal(in.RemoteChainSelector),
				scval.BytesToScVal(in.ExtraArgs),
				scval.Uint32ToScVal(allowed),
			})
			if err != nil {
				return output, fmt.Errorf("encode enable_remote_chain payload: %w", err)
			}
			output.BatchOps = []mcmstypes.BatchOperation{mcmsutil.MCMSInvokeTx(in.CCIPReceiver, data)}
			return output, nil
		default:
			return output, fmt.Errorf("ccip receiver %s owner %q is neither the deployer %q nor the timelock %q",
				in.CCIPReceiver.Address, owner, dep.SignerAddress(), in.Timelock)
		}
	},
)
