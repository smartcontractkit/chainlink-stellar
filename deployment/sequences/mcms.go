package sequences

import (
	"context"
	"encoding/hex"
	"fmt"

	cldfchain "github.com/smartcontractkit/chainlink-deployments-framework/chain"
	evmcontract "github.com/smartcontractkit/chainlink-deployments-framework/chain/evm/operations/contract"
	cldfstellar "github.com/smartcontractkit/chainlink-deployments-framework/chain/stellar"
	"github.com/smartcontractkit/chainlink-deployments-framework/datastore"
	cldfops "github.com/smartcontractkit/chainlink-deployments-framework/operations"
	mcmstypes "github.com/smartcontractkit/mcms/types"

	"github.com/smartcontractkit/chainlink-ccip/deployment/deploy"
	"github.com/smartcontractkit/chainlink-ccip/deployment/utils"
	seqcore "github.com/smartcontractkit/chainlink-ccip/deployment/utils/sequences"

	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
	stellardeployment "github.com/smartcontractkit/chainlink-stellar/deployment"
	"github.com/smartcontractkit/chainlink-stellar/deployment/mcmsutil"
	stellarops "github.com/smartcontractkit/chainlink-stellar/deployment/operations"
	mcmsops "github.com/smartcontractkit/chainlink-stellar/deployment/operations/mcms"
	"github.com/smartcontractkit/chainlink-stellar/deployment/operations/stellardeps"
	timelockops "github.com/smartcontractkit/chainlink-stellar/deployment/operations/timelock"
	"github.com/smartcontractkit/chainlink-stellar/deployment/ownership"
	"github.com/stellar/go-stellar-sdk/xdr"
)

func stellarDeployerFromChain(ch cldfstellar.Chain, opts ...stellardeployment.DeployerOption) (*stellardeployment.Deployer, error) {
	return stellardeployment.NewDeployerFromChain(ch, opts...)
}

func timelockMinDelay(in deploy.MCMSDeploymentConfigPerChainWithAddress) (uint64, error) {
	if in.TimelockMinDelay == nil {
		return 0, nil
	}
	if !in.TimelockMinDelay.IsUint64() {
		return 0, fmt.Errorf("timelockMinDelay must fit uint64")
	}
	return in.TimelockMinDelay.Uint64(), nil
}

// DeployStellarMCMS creates three role-specific Soroban MCMS instances (proposer, canceller,
// bypasser) plus one self-administered RBACTimelock, each through its constructor. Each MCMS gets
// an independent signer config, its own deterministic salt/address, an immutable instance label,
// and the timelock as owner from creation (no deployer ownership ever exists). Timelock roles
// follow the matrix: proposer MCMS holds PROPOSER and CANCELLER, canceller MCMS holds CANCELLER,
// bypasser MCMS holds BYPASSER; execution is permissionless. Reruns are idempotent: a live
// ref-backed instance is left untouched (config changes go through governance).
var DeployStellarMCMS = cldfops.NewSequence(
	"stellar-deploy-mcms",
	deploy.MCMSVersion,
	"Deploy three role-specific Soroban MCMS instances and a self-administered RBACTimelock",
	func(b cldfops.Bundle, chains cldfchain.BlockChains, in deploy.MCMSDeploymentConfigPerChainWithAddress) (seqcore.OnChainOutput, error) {
		ch, ok := chains.StellarChains()[in.ChainSelector]
		if !ok {
			return seqcore.OnChainOutput{}, fmt.Errorf("stellar chain %d not found in environment", in.ChainSelector)
		}
		dep, err := stellarDeployerFromChain(ch, stellardeployment.WithLogger(b.Logger))
		if err != nil {
			return seqcore.OnChainOutput{}, err
		}
		deps := ComponentDeps{
			StellarDeps:       stellardeps.FromDeployer(dep),
			NetworkPassphrase: ch.NetworkPassphrase,
			DeployerAddress:   dep.SignerAddress(),
			Ledger:            dep,
		}
		return deployStellarMCMS(b, deps, in, governanceWasm{
			mcms:     mcmsutil.ResolveMCMSWasmPath,
			timelock: mcmsutil.ResolveTimelockWasmPath,
		})
	},
)

// governanceWasm locates the MCMS and Timelock release Wasm; tests swap it.
type governanceWasm struct {
	mcms, timelock func() (string, error)
}

// governanceContract is one of the four governance contracts: its address
// (a live ref or the salt's prediction) and the salt that creates it.
type governanceContract struct {
	id      string
	salt    [32]byte
	fromRef bool
}

// deployStellarMCMS resolves the MCMS and Timelock address cycle: each
// contract is a live datastore ref or the ID its salt predicts, so every MCMS
// is created owned by the Timelock and the Timelock with the MCMS roles,
// neither waiting for the other. Created and adopted contracts are read back;
// ref-backed ones only have to be live.
func deployStellarMCMS(b cldfops.Bundle, deps ComponentDeps, in deploy.MCMSDeploymentConfigPerChainWithAddress, wasm governanceWasm) (seqcore.OnChainOutput, error) {
	ctx := b.GetContext()
	qual := mcmsutil.QualifierStr(in.Qualifier)
	label := mcmsutil.QualifierStr(in.Label)

	resolve := func(typ datastore.ContractType, existing string, found bool, salt [32]byte) (governanceContract, error) {
		if found {
			id, err := RequireLiveContractRef(ctx, deps.Ledger, datastore.AddressRef{Address: existing, Type: typ})
			return governanceContract{id: id, fromRef: true}, err
		}
		id, err := stellardeployment.ComputeContractID(deps.NetworkPassphrase, deps.DeployerAddress, salt)
		if err != nil {
			return governanceContract{}, fmt.Errorf("predict %s contract ID: %w", typ, err)
		}
		return governanceContract{id: id, salt: salt}, nil
	}

	roles := map[mcmsutil.MCMSRole]governanceContract{}
	for _, role := range mcmsutil.AllMCMSRoles {
		typ, err := role.DatastoreType()
		if err != nil {
			return seqcore.OnChainOutput{}, err
		}
		existing, found, err := mcmsutil.FindExistingStellarMCMSByRole(in.ExistingAddresses, in.ChainSelector, qual, role)
		if err != nil {
			return seqcore.OnChainOutput{}, err
		}
		if roles[role], err = resolve(typ, existing, found, mcmsutil.MCMSRoleDeploySalt(in.ChainSelector, qual, label, role)); err != nil {
			return seqcore.OnChainOutput{}, err
		}
	}
	existingTL, foundTL := mcmsutil.FindExistingStellarTimelock(in.ExistingAddresses, in.ChainSelector, qual)
	tl, err := resolve(datastore.ContractType(utils.RBACTimelock), existingTL, foundTL, mcmsutil.TimelockDeploySalt(in.ChainSelector, qual, label))
	if err != nil {
		return seqcore.OnChainOutput{}, err
	}

	// Encode every constructor before creating anything, so a bad signer config fails with no transaction.
	chainNetID := mcmsutil.ChainNetworkID(deps.NetworkPassphrase)
	wants := map[mcmsutil.MCMSRole]mcmsops.ConstructorInput{}
	for _, role := range mcmsutil.AllMCMSRoles {
		if roles[role].fromRef {
			continue
		}
		cfg := mcmsRoleConfig(in, role)
		if err := cfg.Validate(); err != nil {
			return seqcore.OnChainOutput{}, fmt.Errorf("mcms config (%s): %w", role, err)
		}
		signerAddrs, signerGroups, gq, gp, _, err := mcmsutil.ConfigToStellarSetConfig(&cfg, true)
		if err != nil {
			return seqcore.OnChainOutput{}, fmt.Errorf("mcms config (%s): %w", role, err)
		}
		wants[role] = mcmsops.ConstructorInput{
			Owner:           tl.id,
			ChainNetworkID:  chainNetID,
			SignerAddresses: signerAddrs,
			SignerGroups:    signerGroups,
			GroupQuorums:    gq,
			GroupParents:    gp,
			InstanceLabel:   role.InstanceLabel(),
		}
	}
	for _, role := range mcmsutil.AllMCMSRoles {
		want, ok := wants[role]
		if !ok {
			continue
		}
		ctorArgs, err := mcmsops.ConstructorArgs(want)
		if err != nil {
			return seqcore.OnChainOutput{}, fmt.Errorf("encode mcms constructor args (%s): %w", role, err)
		}
		if err := createGovernanceContract(b, deps, mcmsops.Deploy, mcmsops.ContractType, roles[role], wasm.mcms, ctorArgs, in.ChainSelector,
			func(id string) error { return mcmsops.VerifyConstructed(ctx, deps.Invoker, id, want) }); err != nil {
			return seqcore.OnChainOutput{}, fmt.Errorf("mcms (%s): %w", role, err)
		}
	}

	if !tl.fromRef {
		minDelay, err := timelockMinDelay(in)
		if err != nil {
			return seqcore.OnChainOutput{}, err
		}
		proposer, canceller, bypasser := roles[mcmsutil.RoleProposer].id, roles[mcmsutil.RoleCanceller].id, roles[mcmsutil.RoleBypasser].id
		// proposer also holds CANCELLER, same as EVM; execution is permissionless.
		want := timelockops.ConstructorInput{
			MinDelay:   minDelay,
			Proposers:  []string{proposer},
			Cancellers: []string{proposer, canceller},
			Bypassers:  []string{bypasser},
		}
		ctorArgs, err := timelockops.ConstructorArgs(want)
		if err != nil {
			return seqcore.OnChainOutput{}, fmt.Errorf("encode timelock constructor args: %w", err)
		}
		if err := createGovernanceContract(b, deps, timelockops.Deploy, timelockops.ContractType, tl, wasm.timelock, ctorArgs, in.ChainSelector,
			func(id string) error { return timelockops.VerifyConstructed(ctx, deps.Invoker, id, want) }); err != nil {
			return seqcore.OnChainOutput{}, fmt.Errorf("timelock: %w", err)
		}
	}

	refs := make([]datastore.AddressRef, 0, len(mcmsutil.AllMCMSRoles)+1)
	for _, role := range mcmsutil.AllMCMSRoles {
		ref, err := mcmsutil.StellarMCMSRoleDatastoreRef(in.ChainSelector, qual, role, roles[role].id)
		if err != nil {
			return seqcore.OnChainOutput{}, err
		}
		refs = append(refs, ref)
	}
	refs = append(refs, mcmsutil.StellarTimelockDatastoreRef(in.ChainSelector, qual, tl.id))
	return seqcore.OnChainOutput{Addresses: refs}, nil
}

func mcmsRoleConfig(in deploy.MCMSDeploymentConfigPerChainWithAddress, role mcmsutil.MCMSRole) mcmstypes.Config {
	switch role {
	case mcmsutil.RoleCanceller:
		return in.Canceller
	case mcmsutil.RoleBypasser:
		return in.Bypasser
	default:
		return in.Proposer
	}
}

// createGovernanceContract creates or adopts c at its predicted ID and reads
// back its constructor state.
func createGovernanceContract(
	b cldfops.Bundle,
	deps ComponentDeps,
	deployOp *cldfops.Operation[stellarops.DeployInput, stellarops.DeployOutput, stellardeps.StellarDeps],
	typeName string,
	c governanceContract,
	resolveWasm func() (string, error),
	ctorArgs []xdr.ScVal,
	chainSelector uint64,
	verify func(contractID string) error,
) error {
	wasmPath, err := resolveWasm()
	if err != nil {
		return err
	}
	got, err := createOrAdoptAtSalt(b.GetContext(), b, deps, deployOp, typeName, c.salt, wasmPath, ctorArgs,
		componentIdempotencyKey(chainSelector, hex.EncodeToString(c.salt[:])))
	if err != nil {
		return err
	}
	if got.ID != c.id {
		return fmt.Errorf("%s landed at %s, but the address cycle used %s", typeName, got.ID, c.id)
	}
	if err := verify(got.ID); err != nil {
		return fmt.Errorf("%s contract %s constructor state: %w", typeName, got.ID, err)
	}
	return nil
}

// FinalizeStellarDeployMCMS verifies the post-deployment authority invariants and fails the
// deployment if any residual deployer authority remains or the timelock does not own each MCMS.
var FinalizeStellarDeployMCMS = cldfops.NewSequence(
	"stellar-finalize-deploy-mcms",
	deploy.MCMSVersion,
	"Verify no residual deployer authority and timelock ownership of each MCMS after deploy",
	func(b cldfops.Bundle, chains cldfchain.BlockChains, in deploy.MCMSDeploymentConfigPerChainWithAddress) (seqcore.OnChainOutput, error) {
		ch, ok := chains.StellarChains()[in.ChainSelector]
		if !ok {
			return seqcore.OnChainOutput{}, fmt.Errorf("stellar chain %d not found in environment", in.ChainSelector)
		}
		dep, err := stellarDeployerFromChain(ch, stellardeployment.WithLogger(b.Logger))
		if err != nil {
			return seqcore.OnChainOutput{}, err
		}
		if err := VerifyStellarMCMSGovernance(b.GetContext(), stellardeps.FromDeployer(dep), in.ExistingAddresses, in.ChainSelector, mcmsutil.QualifierStr(in.Qualifier), dep.SignerAddress()); err != nil {
			return seqcore.OnChainOutput{}, fmt.Errorf("mcms deployment finalize: %w", err)
		}
		return seqcore.OnChainOutput{}, nil
	},
)

// GrantAdminRoleToTimelockStellar is a no-op (no Stellar CallProxy; timelock executors can be added in a follow-up).
var GrantAdminRoleToTimelockStellar = cldfops.NewSequence(
	"stellar-grant-admin-role-to-timelock",
	deploy.MCMSVersion,
	"No-op: Stellar has no CallProxy executor grant step (EVM parity stub)",
	func(b cldfops.Bundle, chains cldfchain.BlockChains, in deploy.GrantAdminRoleToTimelockConfigPerChainWithSelector) (seqcore.OnChainOutput, error) {
		return seqcore.OnChainOutput{}, nil
	},
)

// setStellarMCMSConfigForRef sets the signer config on one MCMS. When the
// deployer owns the MCMS it calls set_config directly. When governanceAddr (the
// timelock of the MCMS's own stack) owns it, it returns the call as an MCMS
// proposal transaction instead.
func setStellarMCMSConfigForRef(
	ctx context.Context,
	b cldfops.Bundle,
	deps stellardeps.StellarDeps,
	deployerAddr, governanceAddr string,
	chainSelector uint64,
	ref datastore.AddressRef,
	cfg mcmsops.SetConfigInput,
) (evmcontract.WriteOutput, error) {
	cid, err := ownership.NormalizeContractAddress(ref.Address)
	if err != nil {
		return evmcontract.WriteOutput{}, fmt.Errorf("set_config on chain %d: %w", chainSelector, err)
	}
	cfg.ContractID = cid

	owner, err := ownership.ContractOwner(ctx, deps, datastore.AddressRef{Address: cid, Type: mcmsops.ContractType})
	if err != nil {
		return evmcontract.WriteOutput{}, fmt.Errorf("read owner %s: %w", cid, err)
	}
	switch {
	case owner == deployerAddr:
		if _, err := cldfops.ExecuteOperation(b, mcmsops.SetConfig, deps, cfg); err != nil {
			return evmcontract.WriteOutput{}, fmt.Errorf("set_config on %s: %w", cid, err)
		}
		return evmcontract.WriteOutput{
			ChainSelector: chainSelector,
			ExecInfo:      &evmcontract.ExecInfo{Hash: "stellar-direct-set-config"},
		}, nil
	case governanceAddr != "" && owner == governanceAddr:
		signerAddrs, err := cfg.SignerAddresses.ToScVal()
		if err != nil {
			return evmcontract.WriteOutput{}, err
		}
		signerGroups, err := cfg.SignerGroups.ToScVal()
		if err != nil {
			return evmcontract.WriteOutput{}, err
		}
		data, err := mcmsutil.EncodeSorobanMCMSInvokePayload("set_config", []xdr.ScVal{
			signerAddrs,
			signerGroups,
			scval.Bytes32ToScVal(cfg.GroupQuorums),
			scval.Bytes32ToScVal(cfg.GroupParents),
			scval.BoolToScVal(cfg.ClearRoot),
		})
		if err != nil {
			return evmcontract.WriteOutput{}, err
		}
		return evmcontract.WriteOutput{
			ChainSelector: chainSelector,
			Tx: mcmstypes.Transaction{
				OperationMetadata: mcmstypes.OperationMetadata{ContractType: string(ref.Type)},
				To:                cid,
				Data:              data,
				AdditionalFields:  mcmsutil.StellarMCMSTxAdditionalFields(),
			},
		}, nil
	default:
		return evmcontract.WriteOutput{}, fmt.Errorf(
			"MCMS %s owner %q is neither deployer %q nor its %q timelock %q",
			cid, owner, deployerAddr, ref.Qualifier, governanceAddr,
		)
	}
}

// UpdateStellarMCMSConfig sets the signer config on each listed MCMS. Each MCMS
// is updated directly when the deployer owns it, or through an MCMS batch op
// when the timelock of its own stack (same qualifier) owns it.
var UpdateStellarMCMSConfig = cldfops.NewSequence(
	"stellar-update-mcms-config",
	deploy.MCMSVersion,
	"Updates signer config on Stellar MCMS directly or through its timelock",
	func(b cldfops.Bundle, chains cldfchain.BlockChains, in deploy.UpdateMCMSConfigInputPerChainWithSelector) (output seqcore.OnChainOutput, err error) {
		ch, ok := chains.StellarChains()[in.ChainSelector]
		if !ok {
			return output, fmt.Errorf("stellar chain %d not found in environment", in.ChainSelector)
		}
		dep, err := stellarDeployerFromChain(ch, stellardeployment.WithLogger(b.Logger))
		if err != nil {
			return output, err
		}
		deps := stellardeps.FromDeployer(dep)
		signerAddrs, signerGroups, gq, gp, _, err := mcmsutil.ConfigToStellarSetConfig(&in.MCMConfig, true)
		if err != nil {
			return output, err
		}
		cfg := mcmsops.SetConfigInput{
			SignerAddresses: signerAddrs,
			SignerGroups:    signerGroups,
			GroupQuorums:    gq,
			GroupParents:    gp,
			ClearRoot:       true,
		}
		for _, ref := range in.MCMContracts {
			if ref.Address == "" {
				continue
			}
			governanceAddr, _ := mcmsutil.FindExistingStellarTimelock(in.ExistingAddresses, in.ChainSelector, ref.Qualifier)
			wo, err := setStellarMCMSConfigForRef(b.GetContext(), b, deps, dep.SignerAddress(), governanceAddr, in.ChainSelector, ref, cfg)
			if err != nil {
				return output, err
			}
			if wo.Executed() {
				continue
			}
			batchOp, err := evmcontract.NewBatchOperationFromWrites([]evmcontract.WriteOutput{wo})
			if err != nil {
				return output, err
			}
			output.BatchOps = append(output.BatchOps, batchOp)
		}
		return output, nil
	},
)
