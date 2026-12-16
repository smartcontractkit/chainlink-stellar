package sequences

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"

	chainsel "github.com/smartcontractkit/chain-selectors"
	"github.com/smartcontractkit/chainlink-ccip/deployment/finality"
	seq_core "github.com/smartcontractkit/chainlink-ccip/deployment/utils/sequences"
	ccvadapters "github.com/smartcontractkit/chainlink-ccip/deployment/v2_0_0/adapters"
	"github.com/smartcontractkit/chainlink-ccip/deployment/v2_0_0/offchain"
	"github.com/smartcontractkit/chainlink-deployments-framework/datastore"
	cldf_ops "github.com/smartcontractkit/chainlink-deployments-framework/operations"
	recvbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/ccip_receiver"
	cvbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/committee_verifier"
	executorbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/executor"
	fqbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/fee_quoter"
	offrampbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/offramp"
	onrampbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/onramp"
	rampregistrybindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/ramp_registry"
	routerbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/router"
	tarbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/token_admin_registry"
	vvrbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/versioned_verifier_resolver"
	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
	stellarccip "github.com/smartcontractkit/chainlink-stellar/deployment/ccip"
	"github.com/smartcontractkit/chainlink-stellar/deployment/ccip/stellarutil"
	recvops "github.com/smartcontractkit/chainlink-stellar/deployment/operations/ccip_receiver"
	cvops "github.com/smartcontractkit/chainlink-stellar/deployment/operations/committee_verifier"
	execops "github.com/smartcontractkit/chainlink-stellar/deployment/operations/executor"
	fqops "github.com/smartcontractkit/chainlink-stellar/deployment/operations/fee_quoter"
	rrops "github.com/smartcontractkit/chainlink-stellar/deployment/operations/ramp_registry"
	routerops "github.com/smartcontractkit/chainlink-stellar/deployment/operations/router"
	"github.com/smartcontractkit/chainlink-stellar/deployment/operations/stellardeps"
	vvrops "github.com/smartcontractkit/chainlink-stellar/deployment/operations/versioned_verifier_resolver"
	"github.com/stellar/go-stellar-sdk/xdr"
)

func execStellarCCIPOp[IN, OUT any](
	b cldf_ops.Bundle,
	deps stellardeps.StellarDeps,
	op *cldf_ops.Operation[IN, OUT, stellardeps.StellarDeps],
	in IN,
	opts ...cldf_ops.ExecuteOption[IN, stellardeps.StellarDeps],
) (OUT, error) {
	rep, err := cldf_ops.ExecuteOperation(b, op, deps, in, opts...)
	if err != nil {
		var z OUT
		return z, err
	}
	return rep.Output, nil
}

// CvGasForVerificationForRemote returns the per-CCV dest verification gas for
// a remote chain in that family's own scale: EVM 75_000, stellar 60_000, and
// the registered family adapter's GetDefaultCommitteeVerifierRemoteChainConfig
// otherwise (e.g. Solana 300_000 CU). The full deploy is the only writer of
// stellar CV remote configs; a wrong-scale value under-budgets the on-wire
// execution_gas_limit (see the remoteChainConfigs loop above).
func CvGasForVerificationForRemote(remoteSelector uint64) (uint32, error) {
	family, err := chainsel.GetSelectorFamily(remoteSelector)
	if err != nil {
		return 0, fmt.Errorf("get selector family for %d: %w", remoteSelector, err)
	}
	switch family {
	case chainsel.FamilyEVM:
		return 75_000, nil
	case chainsel.FamilyStellar:
		return 60_000, nil
	default:
		fam, ok := ccvadapters.GetChainFamilyRegistry().GetChainFamily(family)
		if !ok {
			return 0, fmt.Errorf("no chain-family adapter registered for family %q; cannot resolve its gas-for-verification default", family)
		}
		return fam.GetDefaultCommitteeVerifierRemoteChainConfig().GasForVerification, nil
	}
}

// statReleaseWasm checks that a release-profile WASM path exists and is a regular file.
func statReleaseWasm(path, displayName string) error {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("%s WASM not found at %s. Run 'make build'", displayName, path)
		}
		return fmt.Errorf("stat %s WASM at %s: %w", displayName, path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s WASM at %s is not a regular file (mode %s)", displayName, path, info.Mode())
	}
	return nil
}

// RunStellarCCIPFullDeploy deploys and configures the full Stellar CCIP Soroban stack for devenv using CLDF
// operations on the given bundle. It mirrors the phased devenv pipeline (foundation → verification/fees
// → ramps → receiver). Each component deploys and initializes through its own
// rerun-safe sequence; this orchestrator passes dependencies, applies the config
// ops and updates the host.
//
// topology is optional: committee verifier signature quorums are applied at lane-configuration
// time, not during the deploy, so the deploy itself needs no NOP/committee data. It is kept as a
// parameter for callers that hold one (CCV's stash → [StellarDeployChainContracts], or
// [RunStellarCCIPFullDeployForCCV] which converts CCV topology) and for future deploy-time needs.
//
// Output addresses carry only the refs this run recorded (new deploys, adoptions, strkey→hex
// rewrites); refs seeded from ExistingAddresses are never re-reported, so a re-run where every
// contract already exists records no refs.
// Post-deploy configuration (executor dest chains, FeeQuoter configs and prices,
func RunStellarCCIPFullDeploy(
	// VVR mappings, CV remote configs, Router/RampRegistry ramp maps, receiver
	ctx context.Context,
	// enablement) applies only to components this run deployed or initialized:
	b cldf_ops.Bundle,
	// reused contracts keep their live settings, so a rerun never resets
	deps stellardeps.StellarDeps,
	// configuration nor needs owner-gated writes.
	h stellarccip.CCIPDevenvHost,
	topology *offchain.EnvironmentTopology,
	in DeployStellarCCIPInnerInput,
) (seq_core.OnChainOutput, error) {
	if h == nil {
		return seq_core.OnChainOutput{}, fmt.Errorf("RunStellarCCIPFullDeploy: CCIPDevenvHost is nil")
	}
	if deps.Deploy == nil || deps.Invoker == nil {
		return seq_core.OnChainOutput{}, fmt.Errorf("RunStellarCCIPFullDeploy: incomplete StellarDeps")
	}
	// topology (possibly nil) is retained for the stash contract and future deploy-time needs; committee
	// signer quorums are applied later, at lane-configuration time (see the comment below).

	ds := datastore.NewMemoryDataStore()
	if err := stellarccip.MergeExistingAddressRefs(ds, in.ExistingAddresses); err != nil {
		return seq_core.OnChainOutput{}, err
	}
	// Baseline of the seeded refs: the final output reports only refs recorded
	// past this point, never the seeded ExistingAddresses rows.
	baseline, err := ds.AddressRefStore.Fetch()
	if err != nil {
		return seq_core.OnChainOutput{}, err
	}

	// Component deps for the per-component sequences: plain op deps plus the
	// skip-if-exists inputs that must stay out of the sequence input hash.
	componentDeps := ComponentDeps{
		StellarDeps:       deps,
		NetworkPassphrase: h.NetworkPassphrase(),
		DeployerAddress:   h.DeployerKeypair().Address(),
		Ledger:            h.Deployer(),
	}

	stellarRoot, err := stellarutil.FindStellarRoot()
	if err != nil {
		return seq_core.OnChainOutput{}, fmt.Errorf("locate chainlink-stellar root: %w", err)
	}

	selector := in.ChainSelector
	allSelectors := in.AllSelectors
	remoteSelectors := stellarutil.FilterRemoteSelectors(allSelectors, selector)

	var (
		feeTokenContractID  string
		onrampContractID    string
		rmnRemoteContractID string
		rmnProxyContractID  string
		feeQuoterContractID string
		tarContractID       string
		vvrContractID       string
		cvContractID        string
		offRampContractID   string
		routerContractID    string
	)

	// --- Foundation → verification/fees → ramps → receiver, via component sequences ---
	rmnRemoteWasmPath := filepath.Join(stellarRoot, "target", "wasm32v1-none", "release", "rmn_remote.wasm")
	currentRefs, err := ds.AddressRefStore.Fetch()
	if err != nil {
		return seq_core.OnChainOutput{}, err
	}
	rmnRemoteOut, err := execComponentSequence(b, componentDeps, DeployRMNRemote, DeployRMNRemoteInput{
		ChainSelector:      selector,
		WasmPath:           rmnRemoteWasmPath,
		CurseAdmins:        in.CurseAdmins,
		EnableFastCurse:    in.EnableFastCurse,
		FastCurseQualifier: in.FastCurseQualifier,
		ExistingAddresses:  currentRefs,
	})
	if err != nil {
		return seq_core.OnChainOutput{}, fmt.Errorf("deploy RMN Remote: %w", err)
	}
	rmnRemoteContractID = rmnRemoteOut.ContractID
	if err := upsertComponentRefs(ds, rmnRemoteOut.Refs); err != nil {
		return seq_core.OnChainOutput{}, err
	}
	h.Logger().Info().Str("rmnRemoteContractID", rmnRemoteContractID).Msg("RMN Remote deployed and initialized")

	rmnProxyWasmPath := filepath.Join(stellarRoot, "target", "wasm32v1-none", "release", "rmn_proxy.wasm")
	currentRefs, err = ds.AddressRefStore.Fetch()
	if err != nil {
		return seq_core.OnChainOutput{}, err
	}
	rmnProxyOut, err := execComponentSequence(b, componentDeps, DeployRMNProxy, DeployRMNProxyInput{
		ChainSelector:     selector,
		WasmPath:          rmnProxyWasmPath,
		RmnRemote:         rmnRemoteContractID,
		ExistingAddresses: currentRefs,
	})
	if err != nil {
		return seq_core.OnChainOutput{}, fmt.Errorf("deploy RMN Proxy: %w", err)
	}
	rmnProxyContractID = rmnProxyOut.ContractID
	if err := upsertComponentRefs(ds, rmnProxyOut.Refs); err != nil {
		return seq_core.OnChainOutput{}, err
	}
	h.Logger().Info().Str("rmnProxyContractID", rmnProxyContractID).Msg("RMN Proxy deployed and initialized")
	// Record the RMN proxy on the host so post-deploy pool initialization can pass it
	// into each pool's initialize (EVM `immutable i_rmnProxy` parity — pools store it once
	// and consult it directly for curse checks, not via the Router).
	h.SetRmnProxy(rmnProxyContractID)

	feeQuoterWasmPath := filepath.Join(stellarRoot, "target", "wasm32v1-none", "release", "fee_quoter.wasm")
	if h.FriendbotURL() != "" {
		feeTokenID, feeTokenErr := h.CreateFeeToken(ctx, h.FriendbotURL())
		if feeTokenErr != nil {
			return seq_core.OnChainOutput{}, fmt.Errorf("create fee token: %w", feeTokenErr)
		}
		h.SetFeeToken(feeTokenID)
		feeTokenContractID = feeTokenID
		h.Logger().Info().Str("contractID", feeTokenID).Msg("Fee token SAC deployed for CCIP fee payments")
	} else {
		h.Logger().Warn().Msg("Friendbot URL not available; using mock fee token ID (fee transfers will not work)")
		feeTokenContractID = stellarutil.MustGenerateMockContractID(h.DeployerKeypair().Address(), "fee-token")
	}
	currentRefs, err = ds.AddressRefStore.Fetch()
	if err != nil {
		return seq_core.OnChainOutput{}, err
	}
	feeQuoterOut, err := execComponentSequence(b, componentDeps, DeployFeeQuoter, DeployFeeQuoterInput{
		ChainSelector:     selector,
		WasmPath:          feeQuoterWasmPath,
		FeeToken:          feeTokenContractID,
		ExistingAddresses: currentRefs,
	})
	if err != nil {
		return seq_core.OnChainOutput{}, fmt.Errorf("deploy FeeQuoter: %w", err)
	}
	feeQuoterContractID = feeQuoterOut.ContractID
	if err := upsertComponentRefs(ds, feeQuoterOut.Refs); err != nil {
		return seq_core.OnChainOutput{}, err
	}
	feeQuoterClient := fqbindings.NewFeeQuoterClient(h.Deployer(), feeQuoterContractID)
	h.SetFeeQuoter(feeQuoterClient)
	h.Logger().Info().Str("feeQuoterContractID", feeQuoterContractID).Msg("FeeQuoter deployed and initialized")

	tarWasmPath := filepath.Join(stellarRoot, "target", "wasm32v1-none", "release", "token_admin_registry.wasm")
	currentRefs, err = ds.AddressRefStore.Fetch()
	if err != nil {
		return seq_core.OnChainOutput{}, err
	}
	tarOut, err := execComponentSequence(b, componentDeps, DeployTokenAdminRegistry, DeployTokenAdminRegistryInput{
		ChainSelector:     selector,
		WasmPath:          tarWasmPath,
		ExistingAddresses: currentRefs,
	})
	if err != nil {
		return seq_core.OnChainOutput{}, fmt.Errorf("deploy TokenAdminRegistry: %w", err)
	}
	tarContractID = tarOut.ContractID
	if err := upsertComponentRefs(ds, tarOut.Refs); err != nil {
		return seq_core.OnChainOutput{}, err
	}
	tarClient := tarbindings.NewTokenAdminRegistryClient(h.Deployer(), tarContractID)
	h.SetTokenAdminRegistry(tarContractID, tarClient)
	h.Logger().Info().Str("contractID", tarContractID).Msg("TokenAdminRegistry deployed and initialized")

	// Fee aggregator receivable account: devenv uses the deployer account (real on-chain identity, not a synthetic C… mock).
	feeAggregatorAddr := h.DeployerKeypair().Address()
	// OnRamp deploys and initializes in one step, after TAR (the monolith
	// deployed it first for no functional reason; addresses are
	// salt-deterministic, so only the transaction order changes — the one
	// reviewed op-order move of this refactor).
	onrampWasmPath := filepath.Join(stellarRoot, "target", "wasm32v1-none", "release", "onramp.wasm")
	currentRefs, err = ds.AddressRefStore.Fetch()
	if err != nil {
		return seq_core.OnChainOutput{}, err
	}
	onrampOut, err := execComponentSequence(b, componentDeps, DeployOnRamp, DeployOnRampInput{
		ChainSelector:      selector,
		WasmPath:           onrampWasmPath,
		TokenAdminRegistry: tarContractID,
		RmnProxy:           rmnProxyContractID,
		FeeQuoter:          feeQuoterContractID,
		FeeAggregator:      feeAggregatorAddr,
		ExistingAddresses:  currentRefs,
	})
	if err != nil {
		return seq_core.OnChainOutput{}, fmt.Errorf("deploy OnRamp: %w", err)
	}
	onrampContractID = onrampOut.ContractID
	if err := upsertComponentRefs(ds, onrampOut.Refs); err != nil {
		return seq_core.OnChainOutput{}, err
	}
	onRampClient := onrampbindings.NewOnRampClient(h.Deployer(), onrampContractID)
	h.SetOnRamp(onrampContractID, onRampClient)
	h.Logger().Info().Str("onRampContractID", onrampContractID).Msg("OnRamp deployed and initialized")

	// --- Verification + FeeQuoter config ---
	vvrWasmPath := filepath.Join(stellarRoot, "target", "wasm32v1-none", "release", "ccvs_versioned_verifier_resolver.wasm")
	currentRefs, err = ds.AddressRefStore.Fetch()
	if err != nil {
		return seq_core.OnChainOutput{}, err
	}
	vvrOut, err := execComponentSequence(b, componentDeps, DeployVVR, DeployVVRInput{
		ChainSelector:     selector,
		WasmPath:          vvrWasmPath,
		FeeAggregator:     feeAggregatorAddr,
		ExistingAddresses: currentRefs,
	})
	if err != nil {
		return seq_core.OnChainOutput{}, fmt.Errorf("deploy VVR: %w", err)
	}
	vvrContractID = vvrOut.ContractID
	if err := upsertComponentRefs(ds, vvrOut.Refs); err != nil {
		return seq_core.OnChainOutput{}, err
	}
	h.SetVVR(vvrContractID)
	h.Logger().Info().Str("vvrContractID", vvrContractID).Msg("VVR deployed and initialized")

	cvWasmPath := filepath.Join(stellarRoot, "target", "wasm32v1-none", "release", "ccvs_committee_verifier.wasm")
	currentRefs, err = ds.AddressRefStore.Fetch()
	if err != nil {
		return seq_core.OnChainOutput{}, err
	}
	mockStorageLocation := stellarutil.GenerateContractAddress("storage-location", h.NetworkPassphrase())
	cvOut, err := execComponentSequence(b, componentDeps, DeployCommitteeVerifier, DeployCommitteeVerifierInput{
		ChainSelector:     selector,
		WasmPath:          cvWasmPath,
		StorageLocations:  [][]byte{mockStorageLocation},
		RmnProxy:          rmnProxyContractID,
		FeeAggregator:     feeAggregatorAddr,
		ExistingAddresses: currentRefs,
	})
	if err != nil {
		return seq_core.OnChainOutput{}, fmt.Errorf("deploy Committee Verifier: %w", err)
	}
	cvContractID = cvOut.ContractID
	if err := upsertComponentRefs(ds, cvOut.Refs); err != nil {
		return seq_core.OnChainOutput{}, err
	}
	h.SetCV(cvContractID)
	h.Logger().Info().Str("cvContractID", cvContractID).Msg("Committee Verifier deployed and initialized")

	execWasmPath := filepath.Join(stellarRoot, "target", "wasm32v1-none", "release", "executor.wasm")
	currentRefs, err = ds.AddressRefStore.Fetch()
	if err != nil {
		return seq_core.OnChainOutput{}, err
	}
	// The source-side fee/policy Executor (EVM Executor.sol parity). The OnRamp's
	// get_fee path cross-calls Executor::get_fee on default_executor, so the
	// contract must be deployed+initialized with the dest chain enabled and an
	// allowed_finality_config that permits the requested finality the lane flows
	// send (the stellar family default; EVM deploy defaults apply the same to
	// executors — see FamilyDefaultAllowedFinality).
	execOut, err := execComponentSequence(b, componentDeps, DeployExecutor, DeployExecutorInput{
		ChainSelector:         selector,
		WasmPath:              execWasmPath,
		FeeAggregator:         feeAggregatorAddr,
		AllowedFinalityConfig: FamilyDefaultAllowedFinality,
		ExistingAddresses:     currentRefs,
	})
	if err != nil {
		return seq_core.OnChainOutput{}, fmt.Errorf("deploy Executor: %w", err)
	}
	executorContractID := execOut.ContractID
	if err := upsertComponentRefs(ds, execOut.Refs); err != nil {
		return seq_core.OnChainOutput{}, err
	}
	h.Logger().Info().Str("contractID", executorContractID).Msg("Executor deployed and initialized")

	execDestChainAdds := make([]executorbindings.RemoteChainConfigArgs, 0, len(remoteSelectors))
	for _, rs := range remoteSelectors {
		execDestChainAdds = append(execDestChainAdds, executorbindings.RemoteChainConfigArgs{
			DestChainSelector: rs,
			Config: executorbindings.RemoteChainConfig{
				Enabled:     true,
				UsdCentsFee: 0,
			},
		})
	}
	if execOut.NeedsConfiguration {
		if _, err := execStellarCCIPOp(b, deps, execops.ApplyDestChainUpdates, execops.ApplyDestChainUpdatesInput{
			ContractID: executorContractID,
			ToAdd:      execDestChainAdds,
		}); err != nil {
			return seq_core.OnChainOutput{}, fmt.Errorf("apply Executor dest chain updates: %w", err)
		}
	}
	h.Logger().Info().Str("contractID", executorContractID).Msg("Executor initialized and dest chains enabled")

	// Non-default executor pools whose chain_configs cover this chain (e.g. the
	// tcapi custom executor) each need their own Executor contract: the executor
	// config adapters resolve per-qualifier refs (GetDeployedChains,
	// DefaultExecutorAddress), and a pool qualifier with no stellar-side ref
	// yields executor job specs with no stellar chain config, which the executor
	// node rejects at proposal validation ("at least one chain must be
	// configured"). EVM parity: ccv's EVM phase deploys the qualified custom
	// executor on every chain and enables every remote chain on it (PostConnect).
	for _, qualifier := range nonDefaultExecutorQualifiers(topology, selector) {
		currentRefs, err = ds.AddressRefStore.Fetch()
		if err != nil {
			return seq_core.OnChainOutput{}, err
		}
		poolExecOut, err := execComponentSequence(b, componentDeps, DeployExecutor, DeployExecutorInput{
			ChainSelector:         selector,
			Qualifier:             qualifier,
			WasmPath:              execWasmPath,
			FeeAggregator:         feeAggregatorAddr,
			AllowedFinalityConfig: FamilyDefaultAllowedFinality,
			ExistingAddresses:     currentRefs,
		})
		if err != nil {
			return seq_core.OnChainOutput{}, fmt.Errorf("deploy Executor %q: %w", qualifier, err)
		}
		if err := upsertComponentRefs(ds, poolExecOut.Refs); err != nil {
			return seq_core.OnChainOutput{}, err
		}
		if poolExecOut.NeedsConfiguration {
			if _, err := execStellarCCIPOp(b, deps, execops.ApplyDestChainUpdates, execops.ApplyDestChainUpdatesInput{
				ContractID: poolExecOut.ContractID,
				ToAdd:      execDestChainAdds,
			}); err != nil {
				return seq_core.OnChainOutput{}, fmt.Errorf("apply Executor %q dest chain updates: %w", qualifier, err)
			}
		}
		h.Logger().Info().Str("qualifier", qualifier).Str("contractID", poolExecOut.ContractID).Msg("qualified Executor deployed and dest chains enabled")
	}

	if vvrOut.NeedsConfiguration {
		outboundImplUpdates := []vvrbindings.OutboundImplementationUpdate{}
		for _, remoteSelector := range allSelectors {
			outboundImplUpdates = append(outboundImplUpdates, vvrbindings.OutboundImplementationUpdate{
				DestChainSelector: remoteSelector,
				Verifier:          &cvContractID,
			})
		}
		if _, err := execStellarCCIPOp(b, deps, vvrops.ApplyOutboundImplUpdates, vvrops.ApplyOutboundImplUpdatesInput{
			ContractID:      vvrContractID,
			Implementations: outboundImplUpdates,
		}); err != nil {
			return seq_core.OnChainOutput{}, fmt.Errorf("apply outbound implementation updates: %w", err)
		}

		inboundImplUpdates := []vvrbindings.InboundImplementationUpdate{
			{
				Version:  stellarutil.DefaultCommitteeVerifierVersionTag(),
				Verifier: &cvContractID,
			},
		}
		if _, err := execStellarCCIPOp(b, deps, vvrops.ApplyInboundImplUpdates, vvrops.ApplyInboundImplUpdatesInput{
			ContractID:      vvrContractID,
			Implementations: inboundImplUpdates,
		}); err != nil {
			return seq_core.OnChainOutput{}, fmt.Errorf("apply inbound implementation updates: %w", err)
		}
	}

	// Non-default committees covering this chain (e.g. the tcapi secondary
	// committee) each need their own VVR + CV pair: lane wiring resolves
	// per-qualifier CV and VVR refs for every committee covering the chain.
	// CV contract IDs are collected here and configured after the Router deploy
	// (CommitteeVerifier RemoteChainConfig.Router requires the Router to exist).
	type committeeCVEntry struct {
		qualifier, cvID string
		fresh           bool // deployed or initialized this run
	}
	committeeCVs := make([]committeeCVEntry, 0)
	// stellarVvrIDs maps every committee qualifier covering this chain (the
	// default included) to its stellar-side VVR contract ID — the dest-family
	// CCV identities the qualified receivers' required/optional lists use.
	stellarVvrIDs := map[string]string{
		stellarccip.DefaultCommitteeVerifierQualifier: vvrContractID,
	}
	for _, qualifier := range nonDefaultCommitteeQualifiers(topology, selector) {
		currentRefs, err = ds.AddressRefStore.Fetch()
		if err != nil {
			return seq_core.OnChainOutput{}, err
		}
		committeeVvrOut, err := execComponentSequence(b, componentDeps, DeployVVR, DeployVVRInput{
			ChainSelector:     selector,
			Qualifier:         qualifier,
			WasmPath:          vvrWasmPath,
			FeeAggregator:     feeAggregatorAddr,
			ExistingAddresses: currentRefs,
		})
		if err != nil {
			return seq_core.OnChainOutput{}, fmt.Errorf("deploy VVR %q: %w", qualifier, err)
		}
		committeeVvrContractID := committeeVvrOut.ContractID
		stellarVvrIDs[qualifier] = committeeVvrContractID
		if err := upsertComponentRefs(ds, committeeVvrOut.Refs); err != nil {
			return seq_core.OnChainOutput{}, err
		}

		currentRefs, err = ds.AddressRefStore.Fetch()
		if err != nil {
			return seq_core.OnChainOutput{}, err
		}
		// Per-qualifier storage location so two committees never share one.
		committeeStorage := stellarutil.GenerateContractAddress(componentSaltLabel("storage-location", qualifier), h.NetworkPassphrase())
		committeeCvOut, err := execComponentSequence(b, componentDeps, DeployCommitteeVerifier, DeployCommitteeVerifierInput{
			ChainSelector:     selector,
			Qualifier:         qualifier,
			WasmPath:          cvWasmPath,
			StorageLocations:  [][]byte{committeeStorage},
			RmnProxy:          rmnProxyContractID,
			FeeAggregator:     feeAggregatorAddr,
			ExistingAddresses: currentRefs,
		})
		if err != nil {
			return seq_core.OnChainOutput{}, fmt.Errorf("deploy Committee Verifier %q: %w", qualifier, err)
		}
		committeeCvContractID := committeeCvOut.ContractID
		committeeCVs = append(committeeCVs, committeeCVEntry{
			qualifier: qualifier,
			cvID:      committeeCvContractID,
			fresh:     committeeCvOut.NeedsConfiguration,
		})
		if err := upsertComponentRefs(ds, committeeCvOut.Refs); err != nil {
			return seq_core.OnChainOutput{}, err
		}
		h.Logger().Info().Str("qualifier", qualifier).Str("cvContractID", committeeCvContractID).Msg("Committee Verifier pair deployed and initialized")

		if committeeVvrOut.NeedsConfiguration {
			committeeOutbound := make([]vvrbindings.OutboundImplementationUpdate, 0, len(allSelectors))
			for _, remoteSelector := range allSelectors {
				committeeOutbound = append(committeeOutbound, vvrbindings.OutboundImplementationUpdate{
					DestChainSelector: remoteSelector,
					Verifier:          &committeeCvContractID,
				})
			}
			if _, err := execStellarCCIPOp(b, deps, vvrops.ApplyOutboundImplUpdates, vvrops.ApplyOutboundImplUpdatesInput{
				ContractID:      committeeVvrContractID,
				Implementations: committeeOutbound,
			}); err != nil {
				return seq_core.OnChainOutput{}, fmt.Errorf("apply outbound implementation updates for %q: %w", qualifier, err)
			}

			committeeInbound := []vvrbindings.InboundImplementationUpdate{
				{
					Version:  stellarutil.DefaultCommitteeVerifierVersionTag(),
					Verifier: &committeeCvContractID,
				},
			}
			if _, err := execStellarCCIPOp(b, deps, vvrops.ApplyInboundImplUpdates, vvrops.ApplyInboundImplUpdatesInput{
				ContractID:      committeeVvrContractID,
				Implementations: committeeInbound,
			}); err != nil {
				return seq_core.OnChainOutput{}, fmt.Errorf("apply inbound implementation updates for %q: %w", qualifier, err)
			}
		}
	}

	// Signature quorum configs are deliberately NOT applied here. Since the
	// chainlink-ccv 2026-06-26 signing-key sync cutover, topology enrichment skips
	// families whose bootstrappers push signing keys to JD on connect, so signer
	// addresses are not reliably present at deploy time. They are resolved from JD
	// (with topology fallback) and applied during the lane-configuration phase by
	// StellarConfigureChainForLanes via ConfigureChainsForLanesFromTopology.

	if feeQuoterOut.NeedsConfiguration {
		fqDestChainConfigs := []fqbindings.DestChainConfigArgs{}
		for _, rs := range allSelectors {
			fqDestChainConfigs = append(fqDestChainConfigs, fqbindings.DestChainConfigArgs{
				DestChainSelector: rs,
				Config: fqbindings.DestChainConfig{
					IsEnabled: true,
					// The budget must fit the transport on BOTH axes. Tx-size:
					// a ccip_send tx carries the payload 3× (op args + the
					// auth tree's root and sub invocations), so
					// 3×(B−199)+3,761 ≤ 132,096 ⇒ B ≤ 42,977. Instructions: the
					// same 3× carries into execution cost — calibration
					// (tests/e2e/maxdata_calibration_test.go, 2026-10-15)
					// measured 13,613 bytes as the largest payload that
					// executes under the localnet 100M per-tx instruction cap
					// (24,801 fails even max-declared): 12,252 payload + 199
					// overhead + 10% headroom for token/CCV-bearing shapes.
					MaxDataBytes:          12_451,
					MaxPerMsgGasLimit:     4_000_000,
					DestGasOverhead:       350_000,
					DestGasPerPayloadByte: 16,
					DefaultTokenFeeUsd:    50,
					DefaultTokenDestGas:   50_000,
					DefaultTxGasLimit:     200_000,
					NetworkFeeUsdCents:    100,
					LinkPremiumPercent:    90,
				},
			})
		}
		if _, err := execStellarCCIPOp(b, deps, fqops.ApplyDestChainConfigs, fqops.ApplyDestChainConfigsInput{
			ContractID: feeQuoterContractID,
			Configs:    fqDestChainConfigs,
		}); err != nil {
			return seq_core.OnChainOutput{}, fmt.Errorf("apply dest chain configs on FeeQuoter: %w", err)
		}

		gasPriceUpdates := make([]fqbindings.GasPriceUpdate, 0, len(allSelectors))
		for _, rs := range allSelectors {
			gasPriceUpdates = append(gasPriceUpdates, fqbindings.GasPriceUpdate{
				DestChainSelector: rs,
				UsdPerUnitGas:     scval.U128(xdr.UInt128Parts{Hi: 0, Lo: 100_000_000_000_000}),
			})
		}
		if err := setUnsetPrices(b, deps, feeQuoterContractID, h.DeployerKeypair().Address(), fqbindings.PriceUpdates{
			TokenPriceUpdates: []fqbindings.TokenPriceUpdate{
				{
					Token: feeTokenContractID,
					// Devenv fee token is a 7-decimal SAC. USDPriceWith18Decimals
					// convention (EVM Internal.Price.usdPerToken) = "USD × 1e18 per
					// 1e18 smallest units", scaled by token decimals:
					// $1 × 10^(36-7) = 1e29. Using 1e18 (only valid for 18-dec tokens)
					// makes a 50¢ fee quote as 5e17 base units (50B tokens), unpayable.
					// See contracts/common/helpers/src/fee_math.rs.
					UsdPerToken: scval.U128(xdr.UInt128Parts{ // 1e29 = $1 × 10^(36-7); split into u64 limbs (Lo alone overflows u64).
						Hi: 5421010862, Lo: 7886392056514347008,
					}),
				},
			},
			GasPriceUpdates: gasPriceUpdates,
		}); err != nil {
			return seq_core.OnChainOutput{}, fmt.Errorf("update prices on FeeQuoter: %w", err)
		}

		if testToken := h.TestTokenContractID(); testToken != "" {
			if err := setUnsetPrices(b, deps, feeQuoterContractID, h.DeployerKeypair().Address(), fqbindings.PriceUpdates{
				TokenPriceUpdates: []fqbindings.TokenPriceUpdate{{
					Token: testToken,
					// 7-decimal SAC at $1 → 1e29 (see feeToken comment + fee_math.rs).
					UsdPerToken: scval.U128(xdr.UInt128Parts{ // 1e29 = $1 × 10^(36-7); split into u64 limbs (Lo alone overflows u64).
						Hi: 5421010862, Lo: 7886392056514347008,
					}),
				}},
			}); err != nil {
				return seq_core.OnChainOutput{}, fmt.Errorf("set test token price on FeeQuoter: %w", err)
			}
			tokenFeeConfigs := make([]fqbindings.TokenFeeConfigArgs, 0, len(allSelectors))
			for _, rs := range allSelectors {
				tokenFeeConfigs = append(tokenFeeConfigs, fqbindings.TokenFeeConfigArgs{
					Token:             testToken,
					DestChainSelector: rs,
					Config: fqbindings.TokenTransferFeeConfig{
						FeeUsdCents:       25,
						DestGasOverhead:   90_000,
						DestBytesOverhead: 32,
						IsEnabled:         true,
					},
				})
			}
			if _, err := execStellarCCIPOp(b, deps, fqops.ApplyTokenFeeConfigs, fqops.ApplyTokenFeeConfigsInput{
				ContractID: feeQuoterContractID,
				AddConfigs: tokenFeeConfigs,
			}); err != nil {
				return seq_core.OnChainOutput{}, fmt.Errorf("apply token fee configs on FeeQuoter: %w", err)
			}
		}
	}

	// --- Ramps, router, registry, provisional lanes ---
	offRampWasmPath := filepath.Join(stellarRoot, "target", "wasm32v1-none", "release", "offramp.wasm")
	currentRefs, err = ds.AddressRefStore.Fetch()
	if err != nil {
		return seq_core.OnChainOutput{}, err
	}
	offRampOut, err := execComponentSequence(b, componentDeps, DeployOffRamp, DeployOffRampInput{
		ChainSelector:      selector,
		WasmPath:           offRampWasmPath,
		RmnProxy:           rmnProxyContractID,
		TokenAdminRegistry: tarContractID,
		ExistingAddresses:  currentRefs,
	})
	if err != nil {
		return seq_core.OnChainOutput{}, fmt.Errorf("deploy OffRamp: %w", err)
	}
	offRampContractID = offRampOut.ContractID
	if err := upsertComponentRefs(ds, offRampOut.Refs); err != nil {
		return seq_core.OnChainOutput{}, err
	}
	offRampClient := offrampbindings.NewOffRampClient(h.Deployer(), offRampContractID)
	h.SetOffRamp(offRampContractID, offRampClient)
	h.Logger().Info().Str("offRampContractID", offRampContractID).Msg("OffRamp deployed and initialized")

	routerWasmPath := filepath.Join(stellarRoot, "target", "wasm32v1-none", "release", "router.wasm")
	currentRefs, err = ds.AddressRefStore.Fetch()
	if err != nil {
		return seq_core.OnChainOutput{}, err
	}
	routerOut, err := execComponentSequence(b, componentDeps, DeployRouter, DeployRouterInput{
		ChainSelector:     selector,
		WasmPath:          routerWasmPath,
		RmnProxy:          rmnProxyContractID,
		ExistingAddresses: currentRefs,
	})
	if err != nil {
		return seq_core.OnChainOutput{}, fmt.Errorf("deploy Router: %w", err)
	}
	routerContractID = routerOut.ContractID
	if err := upsertComponentRefs(ds, routerOut.Refs); err != nil {
		return seq_core.OnChainOutput{}, err
	}
	routerClient := routerbindings.NewRouterClient(h.Deployer(), routerContractID)
	h.SetRouter(routerContractID, routerClient)
	h.Logger().Info().Str("routerContractID", routerContractID).Msg("Router deployed and initialized")

	// CommitteeVerifier RemoteChainConfig.Router must be this chain's Router contract (not the deployer);
	// router exists only after deploy + Initialize above (matches tests/integration/contract_deploy_helpers_test.go).
	//
	// GasForVerification is the remote family's per-CCV dest verification gas:
	// the CV's get_fee returns it as dest_gas_limit, which the stellar OnRamp
	// sums into every message's on-wire execution_gas_limit (contracts/onramp
	// src/lib.rs, H-5/INV-FEE-10 block) — so a stellar-scale 10_000 for an EVM
	// remote under-budgets exactly like a low OnRamp base_execution_gas_cost
	// does (EVM dest Router CallWithExactGas NOT_ENOUGH_GAS_FOR_CALL,
	// 0x37c3be29). This full deploy is the ONLY writer of the stellar CV
	// remote configs (the lane changeset's stellar leg never touches them),
	// so the family-appropriate value must be set here. Values mirror the
	// chain-family adapter defaults the changeset would coalesce to: EVM
	// 75_000 (chains/evm deployment/v2_0_0/adapters/chain_family.go
	// GetDefaultCommitteeVerifierRemoteChainConfig), stellar 60_000
	// (deployment/adapters/stellar_chain_family_adapter.go).
	routerRef := routerContractID
	remoteChainConfigs := make([]cvbindings.RemoteChainConfig, 0, len(allSelectors))
	for _, rs := range allSelectors {
		gasForVerification, err := CvGasForVerificationForRemote(rs)
		if err != nil {
			return seq_core.OnChainOutput{}, fmt.Errorf("gas for verification for remote %d: %w", rs, err)
		}
		remoteChainConfigs = append(remoteChainConfigs, cvbindings.RemoteChainConfig{
			RemoteChainSelector: rs,
			FeeUsdCents:         0,
			GasForVerification:  gasForVerification,
			PayloadSizeBytes:    0,
			AllowlistEnabled:    false,
			Router:              &routerRef,
		})
	}
	if cvOut.NeedsConfiguration {
		if _, err := execStellarCCIPOp(b, deps, cvops.ApplyRemoteChainCfgUpdates, cvops.ApplyRemoteChainCfgUpdatesInput{
			ContractID: cvContractID,
			Configs:    remoteChainConfigs,
		}); err != nil {
			return seq_core.OnChainOutput{}, fmt.Errorf("apply remote chain config updates on committee verifier: %w", err)
		}
	}
	// Same configs on every non-default committee CV: quoting a message that
	// names one of them (OnRamp get_fee → CV get_fee) errors with
	// RemoteChainNotSupported unless the dest chain is in remote_chains.
	for _, committeeCV := range committeeCVs {
		if !committeeCV.fresh {
			continue
		}
		if _, err := execStellarCCIPOp(b, deps, cvops.ApplyRemoteChainCfgUpdates, cvops.ApplyRemoteChainCfgUpdatesInput{
			ContractID: committeeCV.cvID,
			Configs:    remoteChainConfigs,
		}); err != nil {
			return seq_core.OnChainOutput{}, fmt.Errorf("apply remote chain config updates on committee verifier %q: %w", committeeCV.qualifier, err)
		}
	}

	// No OnRamp DestChainConfig / OffRamp SourceChainConfig wiring happens here.
	// EVM parity (and Solana parity): `DeployChainContracts` deploys and
	// initializes only — ramp lane configs are lane-configuration-time wiring,
	// applied with the remote chain's real ramp addresses resolved from the
	// datastore. Stellar's lane-time wiring homes: the shared CLD path
	// (StellarConfigureChainForLanes, invoked via the
	// ConfigureChainsForLanesFromTopology changeset) owns the OnRamp dest
	// configs, and the devenv path (ccvchain Chain.PostConnect,
	// ApplySourceChainCfgUpdates, datastore backed) covers the OffRamp source
	// configs. PostConnect deliberately no longer writes OnRamp dest configs —
	// it ran after the changeset and its flat values clobbered the changeset's
	// per-remote-family ones. There is no valid
	// placeholder for a deploy-time provisional entry: the OffRamp rejects an
	// all-zero onramp encoding with `ZeroAddressNotAllowed` (#808, EVM
	// `OffRamp.applySourceChainConfigUpdates` parity), and a nonzero fake value
	// would silently corrupt the allowlist.

	onRampEntries := make([]routerbindings.OnRampEntry, 0, len(remoteSelectors))
	offRampEntries := make([]routerbindings.OffRampEntry, 0, len(remoteSelectors))
	for _, rs := range remoteSelectors {
		onRampEntries = append(onRampEntries, routerbindings.OnRampEntry{
			DestChainSelector: rs,
			Onramp:            onrampContractID,
		})
		offRampEntries = append(offRampEntries, routerbindings.OffRampEntry{
			SourceChainSelector: rs,
			Offramp:             offRampContractID,
		})
	}
	if routerOut.NeedsConfiguration {
		if _, err := execStellarCCIPOp(b, deps, routerops.ApplyRampUpdates, routerops.ApplyRampUpdatesInput{
			ContractID:     routerContractID,
			OnRampUpdates:  onRampEntries,
			OffRampRemoves: []routerbindings.OffRampEntry{},
			OffRampAdds:    offRampEntries,
		}); err != nil {
			return seq_core.OnChainOutput{}, fmt.Errorf("apply ramp updates on Router: %w", err)
		}
	}

	rampRegistryWasmPath := filepath.Join(stellarRoot, "target", "wasm32v1-none", "release", "ccip_ramp_registry.wasm")
	currentRefs, err = ds.AddressRefStore.Fetch()
	if err != nil {
		return seq_core.OnChainOutput{}, err
	}
	rrOut, err := execComponentSequence(b, componentDeps, DeployRampRegistry, DeployRampRegistryInput{
		ChainSelector:     selector,
		WasmPath:          rampRegistryWasmPath,
		ExistingAddresses: currentRefs,
	})
	if err != nil {
		return seq_core.OnChainOutput{}, fmt.Errorf("deploy RampRegistry: %w", err)
	}
	rampRegistryContractID := rrOut.ContractID
	if err := upsertComponentRefs(ds, rrOut.Refs); err != nil {
		return seq_core.OnChainOutput{}, err
	}
	if rrOut.NeedsConfiguration {
		rrOnRamp := make([]rampregistrybindings.OnRampUpdate, len(onRampEntries))
		for i, e := range onRampEntries {
			onramp := e.Onramp
			rrOnRamp[i] = rampregistrybindings.OnRampUpdate{
				DestChainSelector: e.DestChainSelector,
				Onramp:            &onramp,
			}
		}
		if _, err := execStellarCCIPOp(b, deps, rrops.ApplyOnrampUpdates, rrops.ApplyOnrampUpdatesInput{
			ContractID: rampRegistryContractID,
			Updates:    rrOnRamp,
		}); err != nil {
			return seq_core.OnChainOutput{}, fmt.Errorf("apply onramp updates on RampRegistry: %w", err)
		}
		rrOffRamp := make([]rampregistrybindings.OffRampUpdate, len(offRampEntries))
		for i, e := range offRampEntries {
			rrOffRamp[i] = rampregistrybindings.OffRampUpdate{
				SourceChainSelector: e.SourceChainSelector,
				Offramp:             e.Offramp,
				Enabled:             true,
			}
		}
		if _, err := execStellarCCIPOp(b, deps, rrops.ApplyOfframpUpdates, rrops.ApplyOfframpUpdatesInput{
			ContractID: rampRegistryContractID,
			Updates:    rrOffRamp,
		}); err != nil {
			return seq_core.OnChainOutput{}, fmt.Errorf("apply offramp updates on RampRegistry: %w", err)
		}
	}
	h.SetRampRegistry(rampRegistryContractID)
	h.Logger().Info().Str("contractID", rampRegistryContractID).Msg("RampRegistry deployed and ramp maps synced with Router")

	// --- Receiver (remote-chain enablement stays here: config op) ---
	receiverWasmPath := filepath.Join(stellarRoot, "target", "wasm32v1-none", "release", "ccip_receiver_example.wasm")
	currentRefs, err = ds.AddressRefStore.Fetch()
	if err != nil {
		return seq_core.OnChainOutput{}, err
	}
	recvOut, err := execComponentSequence(b, componentDeps, DeployCCIPReceiver, DeployCCIPReceiverInput{
		ChainSelector:     selector,
		WasmPath:          receiverWasmPath,
		Router:            routerContractID,
		ExistingAddresses: currentRefs,
	})
	if err != nil {
		return seq_core.OnChainOutput{}, fmt.Errorf("deploy ccip_receiver_example: %w", err)
	}
	receiverContractID := recvOut.ContractID
	if err := upsertComponentRefs(ds, recvOut.Refs); err != nil {
		return seq_core.OnChainOutput{}, err
	}

	ownerAddr := h.DeployerKeypair().Address()
	placeholderExtra := []byte{0x01}
	if recvOut.NeedsConfiguration {
		for _, rs := range remoteSelectors {
			if _, err := execStellarCCIPOp(b, deps, recvops.EnableRemoteChain, recvops.EnableRemoteChainInput{
				ContractID:            receiverContractID,
				Caller:                ownerAddr,
				RemoteChainSelector:   rs,
				ExtraArgs:             placeholderExtra,
				AllowedFinalityConfig: 0,
			}); err != nil {
				return seq_core.OnChainOutput{}, fmt.Errorf("ccip_receiver_example EnableRemoteChain for source chain %d: %w", rs, err)
			}
		}
	}

	// --- Qualified CCIP receivers (tcapi receiver-verifier cases) ---
	// Mirrors ccv's EVM buildMockReceivers matrix (build/devenv/evm/impl.go):
	// each qualified instance is configured per remote source chain with the
	// stellar-side (dest-family) VVR contract IDs of the committees it
	// requires/allows, and the same permissive allowed-finality the EVM mock
	// receivers get at deploy time. Multi-committee receivers deploy only when
	// every referenced committee covers this chain. The default ("") receiver
	// above stays as-is (its finality stays 0: the e2e FTF negative control
	// relies on it).
	hasCommittee := func(qualifier string) bool {
		_, ok := stellarVvrIDs[qualifier]
		return ok
	}
	qualifiedReceivers := make([]qualifiedReceiverPlan, 0, 3)
	if hasCommittee(stellarccip.SecondaryCommitteeVerifierQualifier) {
		qualifiedReceivers = append(qualifiedReceivers, qualifiedReceiverPlan{
			qualifier:    stellarccip.SecondaryReceiverQualifier,
			requiredCcvs: []string{stellarVvrIDs[stellarccip.SecondaryCommitteeVerifierQualifier]},
		})
	}
	if hasCommittee(stellarccip.SecondaryCommitteeVerifierQualifier) &&
		hasCommittee(stellarccip.TertiaryCommitteeVerifierQualifier) {
		qualifiedReceivers = append(qualifiedReceivers, qualifiedReceiverPlan{
			qualifier:         stellarccip.TertiaryReceiverQualifier,
			requiredCcvs:      []string{stellarVvrIDs[stellarccip.SecondaryCommitteeVerifierQualifier]},
			optionalCcvs:      []string{stellarVvrIDs[stellarccip.TertiaryCommitteeVerifierQualifier]},
			optionalThreshold: 1,
		})
	}
	if hasCommittee(stellarccip.DefaultCommitteeVerifierQualifier) &&
		hasCommittee(stellarccip.SecondaryCommitteeVerifierQualifier) &&
		hasCommittee(stellarccip.TertiaryCommitteeVerifierQualifier) {
		qualifiedReceivers = append(qualifiedReceivers, qualifiedReceiverPlan{
			qualifier:    stellarccip.QuaternaryReceiverQualifier,
			requiredCcvs: []string{stellarVvrIDs[stellarccip.DefaultCommitteeVerifierQualifier]},
			optionalCcvs: []string{
				stellarVvrIDs[stellarccip.SecondaryCommitteeVerifierQualifier],
				stellarVvrIDs[stellarccip.TertiaryCommitteeVerifierQualifier],
			},
			optionalThreshold: 1,
		})
	}
	qualifiedFinalityRaw := finality.Config{BlockDepth: 1, WaitForSafe: true}.Raw()
	qualifiedFinality := binary.BigEndian.Uint32(qualifiedFinalityRaw[:])
	for _, qr := range qualifiedReceivers {
		currentRefs, err = ds.AddressRefStore.Fetch()
		if err != nil {
			return seq_core.OnChainOutput{}, err
		}
		qRecvOut, err := execComponentSequence(b, componentDeps, DeployCCIPReceiver, DeployCCIPReceiverInput{
			ChainSelector:     selector,
			WasmPath:          receiverWasmPath,
			Router:            routerContractID,
			Qualifier:         qr.qualifier,
			ExistingAddresses: currentRefs,
		})
		if err != nil {
			return seq_core.OnChainOutput{}, fmt.Errorf("deploy ccip_receiver_example %q: %w", qr.qualifier, err)
		}
		if err := upsertComponentRefs(ds, qRecvOut.Refs); err != nil {
			return seq_core.OnChainOutput{}, err
		}
		if qRecvOut.NeedsConfiguration {
			for _, rs := range remoteSelectors {
				if _, err := execStellarCCIPOp(b, deps, recvops.EnableRemoteChain, recvops.EnableRemoteChainInput{
					ContractID:            qRecvOut.ContractID,
					Caller:                ownerAddr,
					RemoteChainSelector:   rs,
					ExtraArgs:             placeholderExtra,
					AllowedFinalityConfig: qualifiedFinality,
				}); err != nil {
					return seq_core.OnChainOutput{}, fmt.Errorf("ccip_receiver_example %q EnableRemoteChain for source chain %d: %w", qr.qualifier, rs, err)
				}
				if _, err := execStellarCCIPOp(b, deps, recvops.ApplyCcvConfigUpdates, recvops.ApplyCcvConfigUpdatesInput{
					ContractID: qRecvOut.ContractID,
					Caller:     ownerAddr,
					Updates: []recvbindings.CcvConfigUpdate{{
						SourceChainSelector: rs,
						RequiredCcvs:        qr.requiredCcvs,
						OptionalCcvs:        qr.optionalCcvs,
						OptionalThreshold:   qr.optionalThreshold,
					}},
				}); err != nil {
					return seq_core.OnChainOutput{}, fmt.Errorf("ccip_receiver_example %q ApplyCcvConfigUpdates for source chain %d: %w", qr.qualifier, rs, err)
				}
			}
		}
		h.Logger().Info().Str("qualifier", qr.qualifier).Str("receiverContractID", qRecvOut.ContractID).Msg("Qualified CCIP receiver deployed and configured")
	}
	h.SetReceiver(receiverContractID)
	h.Logger().Info().Str("receiverContractID", receiverContractID).Msg("CCIP receiver example deployed and initialized")

	addrs, err := ds.AddressRefStore.Fetch()
	if err != nil {
		return seq_core.OnChainOutput{}, err
	}
	return seq_core.OnChainOutput{Addresses: refsRecordedThisRun(addrs, baseline)}, nil
}

// addressRefIdentity is the datastore row identity of an address ref.
type addressRefIdentity struct {
	chain   uint64
	typ     datastore.ContractType
	qual    string
	version string
}

func refIdentity(r datastore.AddressRef) addressRefIdentity {
	version := ""
	if r.Version != nil {
		version = r.Version.String()
	}
	return addressRefIdentity{
		chain:   r.ChainSelector,
		typ:     r.Type,
		qual:    r.Qualifier,
		version: version,
	}
}

// refsRecordedThisRun filters final down to the refs recorded this run: rows whose
// identity is absent from the baseline, or whose address changed against it (the
// hand-recorded strkey → hex rewrite). Unchanged baseline rows are not re-reported.
func refsRecordedThisRun(final, baseline []datastore.AddressRef) []datastore.AddressRef {
	base := make(map[addressRefIdentity]string, len(baseline))
	for _, r := range baseline {
		base[refIdentity(r)] = r.Address
	}
	recorded := make([]datastore.AddressRef, 0, len(final))
	for _, r := range final {
		id := refIdentity(r)
		if addr, ok := base[id]; ok && addr == r.Address {
			continue
		}
		recorded = append(recorded, r)
	}
	return recorded
}

// qualifiedReceiverPlan mirrors one row of ccv's EVM buildMockReceivers matrix
// (build/devenv/evm/impl.go): a receiver instance qualified by qualifier, whose
// per-source-chain CCV config requires requiredCcvs and allows optionalCcvs
// with optionalThreshold of them.
type qualifiedReceiverPlan struct {
	qualifier         string
	requiredCcvs      []string
	optionalCcvs      []string
	optionalThreshold uint32
}

// nonDefaultCommitteeQualifiers returns the sorted qualifiers of committees
// whose chain_configs cover selector, excluding the default instance the
// deploy above already handles. Mirrors the EVM side's committee selection in
// ccv buildCommitteeVerifierParams (committee must have a chain_config for the
// local chain).
func nonDefaultCommitteeQualifiers(topology *offchain.EnvironmentTopology, selector uint64) []string {
	if topology == nil || topology.NOPTopology == nil {
		return nil
	}
	chainKey := strconv.FormatUint(selector, 10)
	qualifiers := make([]string, 0, len(topology.NOPTopology.Committees))
	for qualifier, committee := range topology.NOPTopology.Committees {
		if qualifier == stellarccip.DefaultCommitteeVerifierQualifier {
			continue
		}
		if _, ok := committee.ChainConfigs[chainKey]; ok {
			qualifiers = append(qualifiers, qualifier)
		}
	}
	sort.Strings(qualifiers)
	return qualifiers
}

// nonDefaultExecutorQualifiers returns the sorted qualifiers of executor pools
// whose chain_configs cover selector, excluding the default instance the
// deploy above already handles.
func nonDefaultExecutorQualifiers(topology *offchain.EnvironmentTopology, selector uint64) []string {
	if topology == nil {
		return nil
	}
	chainKey := strconv.FormatUint(selector, 10)
	qualifiers := make([]string, 0, len(topology.ExecutorPools))
	for qualifier, pool := range topology.ExecutorPools {
		if qualifier == stellarccip.DefaultExecutorQualifier {
			continue
		}
		if _, ok := pool.ChainConfigs[chainKey]; ok {
			qualifiers = append(qualifiers, qualifier)
		}
	}
	sort.Strings(qualifiers)
	return qualifiers
}

// setUnsetPrices sends only the price updates whose on-chain price was never
// set, so a rerun after ledger adoption keeps prices written since and does
// not refresh their timestamps.
func setUnsetPrices(b cldf_ops.Bundle, deps stellardeps.StellarDeps, feeQuoterID, updater string, desired fqbindings.PriceUpdates) error {
	ctx := b.GetContext()
	fq := fqbindings.NewFeeQuoterClient(deps.Invoker, feeQuoterID)
	var pending fqbindings.PriceUpdates
	for _, u := range desired.TokenPriceUpdates {
		cur, err := fq.GetTokenPrice(ctx, u.Token)
		if err != nil {
			return fmt.Errorf("read token price %s: %w", u.Token, err)
		}
		if cur.Timestamp == 0 {
			pending.TokenPriceUpdates = append(pending.TokenPriceUpdates, u)
		}
	}
	for _, u := range desired.GasPriceUpdates {
		cur, err := fq.GetDestChainGasPrice(ctx, u.DestChainSelector)
		if err != nil {
			return fmt.Errorf("read gas price for chain %d: %w", u.DestChainSelector, err)
		}
		if cur.Timestamp == 0 {
			pending.GasPriceUpdates = append(pending.GasPriceUpdates, u)
		}
	}
	if len(pending.TokenPriceUpdates) == 0 && len(pending.GasPriceUpdates) == 0 {
		return nil
	}
	_, err := execStellarCCIPOp(b, deps, fqops.UpdatePrices, fqops.UpdatePricesInput{
		ContractID:   feeQuoterID,
		Updater:      updater,
		PriceUpdates: pending,
	})
	return err
}
