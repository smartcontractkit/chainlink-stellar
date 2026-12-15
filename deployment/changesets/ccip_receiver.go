package changesets

import (
	"cmp"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/smartcontractkit/chainlink-ccip/deployment/finality"
	cciputils "github.com/smartcontractkit/chainlink-ccip/deployment/utils"
	"github.com/smartcontractkit/chainlink-ccip/deployment/utils/changesets"
	"github.com/smartcontractkit/chainlink-deployments-framework/datastore"
	cldf "github.com/smartcontractkit/chainlink-deployments-framework/deployment"
	cldf_ops "github.com/smartcontractkit/chainlink-deployments-framework/operations"

	stellarccip "github.com/smartcontractkit/chainlink-stellar/deployment/ccip"
	"github.com/smartcontractkit/chainlink-stellar/deployment/mcmsutil"
	"github.com/smartcontractkit/chainlink-stellar/deployment/sequences"
)

var ccipReceiverDeps = []componentDep{
	{name: "Router", ref: stellarccip.RouterDatastoreRef()},
}

// DeployCCIPReceiverConfig is the input of the ccip_receiver_example deploy
// changeset. The Router strkey is resolved from the environment datastore,
// not configured here. Enabling remote chains is a config op and stays with
// the orchestrator.
type DeployCCIPReceiverConfig struct {
	ChainSelector uint64 `json:"chainSelector" yaml:"chainSelector"`
	Owner         string `json:"owner,omitempty" yaml:"owner,omitempty"`
	WasmPath      string `json:"wasmPath,omitempty" yaml:"wasmPath,omitempty"`
}

// DeployCCIPReceiver deploys and initializes the ccip_receiver_example
// contract on one Stellar chain. Requires Router.
type DeployCCIPReceiver struct{}

var _ cldf.ChangeSetV2[DeployCCIPReceiverConfig] = DeployCCIPReceiver{}

func (DeployCCIPReceiver) VerifyPreconditions(e cldf.Environment, cfg DeployCCIPReceiverConfig) error {
	return verifyComponent(e, cfg.ChainSelector, ccipReceiverDeps, nil)
}

func (DeployCCIPReceiver) Apply(e cldf.Environment, cfg DeployCCIPReceiverConfig) (cldf.ChangesetOutput, error) {
	return applyComponent(e, cfg.ChainSelector, ccipReceiverDeps, cfg.WasmPath, "ccip_receiver_example.wasm", sequences.DeployCCIPReceiver,
		func(resolved map[string]string, wasmPath string, existing []datastore.AddressRef) sequences.DeployCCIPReceiverInput {
			return sequences.DeployCCIPReceiverInput{
				ChainSelector:     cfg.ChainSelector,
				Owner:             cfg.Owner,
				WasmPath:          wasmPath,
				Router:            resolved["Router"],
				ExistingAddresses: existing,
			}
		})
}

const defaultEnableCCIPReceiverRemoteChainDescription = "Enable a remote chain on the Stellar CCIP receiver"

// EnableCCIPReceiverRemoteChainConfig is the input of the EnableCCIPReceiverRemoteChain
// changeset.
type EnableCCIPReceiverRemoteChainConfig struct {
	ChainSelector uint64 `json:"chainSelector" yaml:"chainSelector"`
	// Qualifier selects the receiver; empty keeps the default instance.
	Qualifier string `json:"qualifier,omitempty" yaml:"qualifier,omitempty"`
	// RemoteChainSelector is the source chain the receiver admits messages from.
	RemoteChainSelector uint64 `json:"remoteChainSelector" yaml:"remoteChainSelector"`
	// ExtraArgs is the receiver's outbound extra args in hex. enable_remote_chain overwrites
	// the stored RemoteChainConfig, so it must restate the current value.
	ExtraArgs       string          `json:"extraArgs" yaml:"extraArgs"`
	AllowedFinality finality.Config `json:"allowedFinality" yaml:"allowedFinality"`
}

// EnableCCIPReceiverRemoteChain re-enables one remote chain on a ccip_receiver_example
// instance. A deployer-owned receiver is updated directly; a timelock-owned one gets a
// proposal on the MCMS stack named by the MCMS qualifier (default CLLCCIP), with the
// requested timelock action (default schedule).
func EnableCCIPReceiverRemoteChain(mcmsRegistry *changesets.MCMSReaderRegistry) cldf.ChangeSetV2[changesets.WithMCMS[EnableCCIPReceiverRemoteChainConfig]] {
	return cldf.CreateChangeSet(
		func(e cldf.Environment, input changesets.WithMCMS[EnableCCIPReceiverRemoteChainConfig]) (cldf.ChangesetOutput, error) {
			return applyEnableCCIPReceiverRemoteChain(e, mcmsRegistry, input)
		},
		verifyEnableCCIPReceiverRemoteChain,
	)
}

func verifyEnableCCIPReceiverRemoteChain(e cldf.Environment, input changesets.WithMCMS[EnableCCIPReceiverRemoteChainConfig]) error {
	cfg := input.Cfg
	recvDep := []componentDep{{name: "CCIP Receiver", ref: stellarccip.CCIPReceiverDatastoreRefWithQualifier(cfg.Qualifier)}}
	return verifyComponent(e, cfg.ChainSelector, recvDep, func() error {
		if err := cfg.AllowedFinality.Validate(); err != nil {
			return err
		}
		extraArgs, err := hex.DecodeString(cfg.ExtraArgs)
		if err != nil {
			return fmt.Errorf("extraArgs %q is not valid hex: %w", cfg.ExtraArgs, err)
		}
		if len(extraArgs) == 0 {
			return errors.New("extraArgs must restate the receiver's stored outbound config")
		}
		refs, err := e.DataStore.Addresses().Fetch()
		if err != nil {
			return fmt.Errorf("fetch existing address refs: %w", err)
		}
		// The MCMS stack is only a prerequisite when the input explicitly
		// requests one (a set MCMS qualifier): the sequence reads the
		// receiver's actual owner and executes directly when the deployer
		// owns it — no stack needed. Environments without the stack (e.g.
		// deployer-owned receivers) must stay runnable without it.
		if input.MCMS.Qualifier != "" {
			if _, ok := mcmsutil.FindExistingStellarTimelock(refs, cfg.ChainSelector, input.MCMS.Qualifier); !ok {
				return fmt.Errorf("deploy the %s MCMS stack (RBACTimelock) on chain %d first", input.MCMS.Qualifier, cfg.ChainSelector)
			}
		}
		return nil
	})
}

func applyEnableCCIPReceiverRemoteChain(
	e cldf.Environment,
	mcmsRegistry *changesets.MCMSReaderRegistry,
	input changesets.WithMCMS[EnableCCIPReceiverRemoteChainConfig],
) (cldf.ChangesetOutput, error) {
	cfg := input.Cfg
	recvRef := stellarccip.CCIPReceiverDatastoreRefWithQualifier(cfg.Qualifier)
	recvID, err := recvRef.LookupStrkey(e.DataStore, cfg.ChainSelector)
	if err != nil {
		return cldf.ChangesetOutput{}, fmt.Errorf("resolve ccip receiver: %w", err)
	}
	extraArgs, err := hex.DecodeString(cfg.ExtraArgs)
	if err != nil {
		return cldf.ChangesetOutput{}, fmt.Errorf("decode extraArgs %q: %w", cfg.ExtraArgs, err)
	}
	refs, err := e.DataStore.Addresses().Fetch()
	if err != nil {
		return cldf.ChangesetOutput{}, fmt.Errorf("fetch existing address refs: %w", err)
	}
	mcmsInput := input.MCMS
	// mcmsRequested distinguishes an explicit MCMS block in the input (a set
	// qualifier) from the defaulted one below: only an explicit request makes
	// the stack a hard prerequisite.
	mcmsRequested := mcmsInput.Qualifier != ""
	mcmsInput.Qualifier = cmp.Or(mcmsInput.Qualifier, cciputils.CLLQualifier)
	mcmsInput.Description = cmp.Or(mcmsInput.Description, defaultEnableCCIPReceiverRemoteChainDescription)
	// The stack is resolved tolerantly: the sequence reads the receiver's
	// actual owner and executes directly when the deployer owns it, so an
	// absent stack is fine for a direct run. A timelock-owned receiver with
	// no resolvable stack fails in the sequence's ownership switch, which
	// names the owner.
	timelock, ok := mcmsutil.FindExistingStellarTimelock(refs, cfg.ChainSelector, mcmsInput.Qualifier)
	if !ok && mcmsRequested {
		return cldf.ChangesetOutput{}, fmt.Errorf("no RBACTimelock for qualifier %q on chain %d (MCMS requested); deploy the stack first or omit the MCMS block for a direct run", mcmsInput.Qualifier, cfg.ChainSelector)
	}

	report, err := cldf_ops.ExecuteSequence(e.OperationsBundle, sequences.StellarEnableCCIPReceiverRemoteChain, e.BlockChains, sequences.StellarEnableCCIPReceiverRemoteChainInput{
		ChainSelector:       cfg.ChainSelector,
		CCIPReceiver:        recvRef.FullAddressRef(cfg.ChainSelector, recvID),
		Timelock:            timelock,
		RemoteChainSelector: cfg.RemoteChainSelector,
		ExtraArgs:           extraArgs,
		AllowedFinality:     cfg.AllowedFinality,
	})
	if err != nil {
		return cldf.ChangesetOutput{}, fmt.Errorf("enable remote chain on ccip receiver on chain %d: %w", cfg.ChainSelector, err)
	}
	return changesets.NewOutputBuilder(e, mcmsRegistry).
		WithReports(report.ExecutionReports).
		WithBatchOps(report.Output.BatchOps).
		Build(mcmsInput)
}
