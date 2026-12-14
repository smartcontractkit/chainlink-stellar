package adapters

import (
	"context"
	"encoding/hex"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"

	tokens "github.com/smartcontractkit/chainlink-ccip/deployment/tokens"
	datastore_utils "github.com/smartcontractkit/chainlink-ccip/deployment/utils/datastore"
	"github.com/smartcontractkit/chainlink-ccip/deployment/utils/sequences"
	cldf_chain "github.com/smartcontractkit/chainlink-deployments-framework/chain"
	"github.com/smartcontractkit/chainlink-deployments-framework/datastore"
	"github.com/smartcontractkit/chainlink-deployments-framework/deployment"
	cldf_ops "github.com/smartcontractkit/chainlink-deployments-framework/operations"
	"github.com/stellar/go-stellar-sdk/strkey"

	bnmbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/bnm_token"
	tarbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/token_admin_registry"
	stellarccip "github.com/smartcontractkit/chainlink-stellar/deployment/ccip"
	stellarutil "github.com/smartcontractkit/chainlink-stellar/deployment/ccip/stellarutil"
	stellarops "github.com/smartcontractkit/chainlink-stellar/deployment/operations"
	bnmops "github.com/smartcontractkit/chainlink-stellar/deployment/operations/bnm_token"
	bmpops "github.com/smartcontractkit/chainlink-stellar/deployment/operations/burn_mint_pool"
	lrpops "github.com/smartcontractkit/chainlink-stellar/deployment/operations/lock_release_pool"
	sacops "github.com/smartcontractkit/chainlink-stellar/deployment/operations/sac_token"
	stellardeps "github.com/smartcontractkit/chainlink-stellar/deployment/operations/stellardeps"
	tarops "github.com/smartcontractkit/chainlink-stellar/deployment/operations/token_admin_registry"
	tlbops "github.com/smartcontractkit/chainlink-stellar/deployment/operations/token_lock_box"
	poolops "github.com/smartcontractkit/chainlink-stellar/deployment/operations/token_pool"
	"github.com/smartcontractkit/chainlink-stellar/deployment/ownership"
	stellarsequences "github.com/smartcontractkit/chainlink-stellar/deployment/sequences"
)

var _ tokens.TokenAdapter = (*StellarTokenAdapter)(nil)

// StellarTokenAdapter implements tokens.TokenAdapter for Stellar token pools.
// Pool deployment is handled by the deploy sequences below (shared
// TokenExpansion pipeline); pool ops (UpdateAuthorities, rate limits, TAR
// registration, per-remote chain updates) live in token_adapter_pool_ops.go
// and token_adapter_configure_transfers.go. Address/decimals resolution lets
// the shared ConfigureTokensForTransfers changeset resolve Stellar pool/token
// addresses when configuring EVM pools with Stellar remotes.
type StellarTokenAdapter struct{}

func (a *StellarTokenAdapter) AddressRefToBytes(ref datastore.AddressRef) ([]byte, error) {
	addr := strings.TrimPrefix(ref.Address, "0x")
	return hex.DecodeString(addr)
}

// DeriveTokenCounterpart implements tokens.TokenCounterpartDeriver: the bytes
// a local (EVM) pool stores as its Stellar remote token — the destination-side
// Option B form (the ASCII strkey), which the EVM OnRamp carries into
// dest_token_address and the Stellar OffRamp strkey-decodes. Remote POOL
// entries keep AddressRefToBytes (raw ids) — they authenticate incoming
// messages, whose source_pool_address is the Stellar OnRamp's raw form.
// pool is unused: Stellar keys the form on the token alone. Pure encode.
func (a *StellarTokenAdapter) DeriveTokenCounterpart(e deployment.Environment, chainSelector uint64, pool, token []byte) ([]byte, error) {
	s, err := strkey.Encode(strkey.VersionByteContract, token)
	if err != nil {
		return nil, fmt.Errorf("encode contract strkey: %w", err)
	}
	return []byte(s), nil
}

var _ tokens.TokenCounterpartDeriver = (*StellarTokenAdapter)(nil)

// DeriveTokenAddress resolves the token a Stellar pool wraps for cross-family
// config. EVM parity: the pool contract itself is authoritative — its wrapped
// token is read on chain — with the qualified BnmToken row (the pipeline
// convention: one BnM token per pool, keyed by the pool's qualifier) as the
// fallback; the bespoke lock-release pools wrap the single SAC test token.
func (a *StellarTokenAdapter) DeriveTokenAddress(e deployment.Environment, chainSelector uint64, poolRef datastore.AddressRef) (string, error) {
	switch string(poolRef.Type) {
	case stellarccip.DevenvCatalogBurnMintTokenPoolType, stellarccip.DevenvCatalogLockReleaseTokenPoolType, bmpops.ContractType:
		var tokenHex string
		var onChainErr error
		if deps, err := stellarReadDeps(e.BlockChains, chainSelector); err != nil {
			onChainErr = err
		} else {
			tokenHex, onChainErr = poolWrappedTokenHex(e.OperationsBundle, deps, poolRef.Address)
		}
		if onChainErr == nil {
			return tokenHex, nil
		}
		ref, dsErr := stellarccip.LookupAddressRef(e.DataStore, chainSelector,
			datastore.ContractType(bnmops.ContractType), stellarops.ContractRefVersion, poolRef.Qualifier)
		if dsErr == nil {
			return ref.Address, nil
		}
		return "", fmt.Errorf(
			"read wrapped token of pool on chain %d on chain (%v) and via the BnmToken row for pool qualifier %q: %w",
			chainSelector, onChainErr, poolRef.Qualifier, dsErr)
	default:
		qualifier := poolRef.Qualifier
		if qualifier == "" {
			qualifier = stellarccip.DevenvTestTokenPoolQualifier
		}
		tokenRef, err := datastore_utils.FindAndFormatRef(e.DataStore, datastore.AddressRef{
			Type:      datastore.ContractType(stellarccip.TestTokenContractType),
			Version:   stellarops.ContractRefVersion,
			Qualifier: qualifier,
		}, chainSelector, datastore_utils.FullRef)
		if err != nil {
			return "", fmt.Errorf("find test token ref for chain %d: %w", chainSelector, err)
		}
		// The caller feeds this straight back into ResolveTokenRef as a datastore AddressRef.Address
		// and does its own AddressRefToBytes conversion, so return the datastore address form.
		return tokenRef.Address, nil
	}
}

const stellarTestTokenDecimals = 7

// poolWrappedTokenHex reads the token a pool wraps via pool get_token (EVM
// GetToken parity) and returns it in the datastore hex form the caller feeds
// back into ResolveTokenRef.
func poolWrappedTokenHex(b cldf_ops.Bundle, deps stellardeps.StellarDeps, poolAddress string) (string, error) {
	poolStrkey, err := ownership.NormalizeContractAddress(poolAddress)
	if err != nil {
		return "", fmt.Errorf("normalize pool address: %w", err)
	}
	report, err := cldf_ops.ExecuteOperation(b, poolops.GetToken, deps, poolops.GetTokenInput{ContractID: poolStrkey})
	if err != nil {
		return "", fmt.Errorf("read wrapped token of pool %s: %w", poolStrkey, err)
	}
	tokenHex, err := stellarutil.StrkeyToHex(report.Output)
	if err != nil {
		return "", fmt.Errorf("convert wrapped token %s to hex: %w", report.Output, err)
	}
	return tokenHex, nil
}

func (a *StellarTokenAdapter) DeriveTokenDecimals(_ deployment.Environment, _ uint64, _ datastore.AddressRef, _ []byte) (uint8, error) {
	return stellarTestTokenDecimals, nil
}

func (a *StellarTokenAdapter) DeriveTokenPoolCounterpart(_ deployment.Environment, _ uint64, tokenPool []byte, _ []byte) ([]byte, error) {
	return tokenPool, nil
}

// bnmTokenDecimals is the decimals every lane BnM token uses (SAC convention).
const bnmTokenDecimals uint32 = 7

// DeployToken deploys a BnM Soroban token for a shared-pipeline pair and
// pre-mints the deployer allocation. The pre-mint goes through mint_as before
// any pool exists: the deployer is still MINTERS[0] right after construction
// (DeployTokenPoolForToken hands mint authority to the pool afterwards), so no
// secondary-minter setup is needed — the adapter's equivalent of the EVM
// constructor pre-mint.
func (a *StellarTokenAdapter) DeployToken() *cldf_ops.Sequence[tokens.DeployTokenInput, sequences.OnChainOutput, cldf_chain.BlockChains] {
	return stellarDeployToken
}

var stellarDeployToken = cldf_ops.NewSequence(
	"StellarTokenAdapter.DeployToken",
	stellarops.ContractDeploymentVersion,
	"Deploys a BnM Soroban token and pre-mints the deployer allocation",
	func(b cldf_ops.Bundle, chains cldf_chain.BlockChains, in tokens.DeployTokenInput) (sequences.OnChainOutput, error) {
		ch, ok := chains.StellarChains()[in.ChainSelector]
		if !ok {
			return sequences.OnChainOutput{}, fmt.Errorf("stellar chain %d not found", in.ChainSelector)
		}
		deps, err := stellarComponentDeps(ch, b)
		if err != nil {
			return sequences.OnChainOutput{}, err
		}
		return deployToken(b, deps, in, stellarReleaseWasm)
	},
)

// releaseWasmFunc locates a built release WASM by file name; tests swap it.
type releaseWasmFunc func(name, what string) (string, error)

func deployToken(b cldf_ops.Bundle, deps stellarsequences.ComponentDeps, in tokens.DeployTokenInput, releaseWasm releaseWasmFunc) (sequences.OnChainOutput, error) {
	ctx := b.GetContext()
	deployerAddr := deps.DeployerAddress
	tokenRef := stellarccip.BnmTokenDatastoreRef()
	tokenRef.Qualifier = in.Symbol
	if existing, err := tokenRef.LookupAddressRef(in.ExistingDataStore, in.ChainSelector); err == nil {
		return liveRefOutput(ctx, deps.Ledger, existing)
	}

	wasmPath, err := releaseWasm("bnm_token.wasm", "BnM token")
	if err != nil {
		return sequences.OnChainOutput{}, err
	}
	name := in.Name
	if name == "" {
		name = in.Symbol
	}
	want := bnmops.ConstructorInput{Admin: deployerAddr, Name: name, Symbol: in.Symbol, Decimals: bnmTokenDecimals}
	ctorArgs, err := bnmops.ConstructorArgs(want)
	if err != nil {
		return sequences.OnChainOutput{}, fmt.Errorf("encode BnM token constructor args: %w", err)
	}
	out, err := stellarsequences.DeployConstructedContract(ctx, b, deps, bnmops.Deploy, tokenRef, in.ChainSelector,
		"bnm-token-"+in.Symbol, wasmPath, ctorArgs, nil,
		func(contractID string) error {
			return bnmops.VerifyConstructed(ctx, deps.Invoker, contractID, want)
		})
	if err != nil {
		return sequences.OnChainOutput{}, fmt.Errorf("deploy BnM token: %w", err)
	}

	if in.PreMint != nil && *in.PreMint > 0 {
		target := new(big.Int).Mul(
			new(big.Int).SetUint64(*in.PreMint),
			new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(bnmTokenDecimals)), nil),
		)
		if err := mintShortfall(b, deps.StellarDeps, out.ContractID, deployerAddr, target); err != nil {
			return sequences.OnChainOutput{}, fmt.Errorf("pre-mint BnM deployer allocation: %w", err)
		}
	}
	return sequences.OnChainOutput{Addresses: out.Refs}, nil
}

// mintShortfall mints only what the deployer's balance lacks of target, so a
// rerun after an interrupted pre-mint never mints twice. The balance is read
// live: a cached Balance report could predate a mint whose report was lost.
func mintShortfall(b cldf_ops.Bundle, deps stellardeps.StellarDeps, tokenID, deployerAddr string, target *big.Int) error {
	bal, err := bnmbindings.NewBnmTokenClient(deps.Invoker, tokenID).Balance(b.GetContext(), deployerAddr)
	if err != nil {
		return fmt.Errorf("read deployer balance: %w", err)
	}
	shortfall := new(big.Int).Sub(target, bal)
	if shortfall.Sign() <= 0 {
		return nil
	}
	_, err = execStellarAdapterOp(b, deps, bnmops.MintAs, bnmops.MintAsInput{
		ContractID: tokenID,
		Caller:     deployerAddr,
		To:         deployerAddr,
		Amount:     shortfall,
	})
	return err
}

// DeployTokenPoolForToken deploys a stellar burn-mint pool for the token the
// shared pipeline deployed for the pair: create the pool against the core CCIP
// stack (Router/RampRegistry/RMN proxy resolved from the pipeline datastore),
// hand the token's mint authority to it via set_admin, and register the
// token↔pool link in the TokenAdminRegistry.
func (a *StellarTokenAdapter) DeployTokenPoolForToken() *cldf_ops.Sequence[tokens.DeployTokenPoolInput, sequences.OnChainOutput, cldf_chain.BlockChains] {
	return stellarDeployTokenPool
}

var stellarDeployTokenPool = cldf_ops.NewSequence(
	"StellarTokenAdapter.DeployTokenPoolForToken",
	stellarops.ContractDeploymentVersion,
	"Deploys a stellar token pool (burn-mint or lock-release) and onboards its token",
	func(b cldf_ops.Bundle, chains cldf_chain.BlockChains, in tokens.DeployTokenPoolInput) (sequences.OnChainOutput, error) {
		if in.TokenPoolVersion == nil || in.TokenPoolVersion.String() != "2.0.0" {
			return sequences.OnChainOutput{}, fmt.Errorf("unsupported stellar token pool version %v", in.TokenPoolVersion)
		}
		ch, ok := chains.StellarChains()[in.ChainSelector]
		if !ok {
			return sequences.OnChainOutput{}, fmt.Errorf("stellar chain %d not found", in.ChainSelector)
		}
		deps, err := stellarComponentDeps(ch, b)
		if err != nil {
			return sequences.OnChainOutput{}, err
		}
		return deployTokenPool(b, deps, in, stellarReleaseWasm)
	},
)

func deployTokenPool(b cldf_ops.Bundle, deps stellarsequences.ComponentDeps, in tokens.DeployTokenPoolInput, releaseWasm releaseWasmFunc) (sequences.OnChainOutput, error) {
	ctx := b.GetContext()
	deployerAddr := deps.DeployerAddress

	poolQualifier := in.TokenPoolQualifier
	if poolQualifier == "" && in.TokenRef != nil {
		poolQualifier = in.TokenRef.Qualifier
	}
	if poolQualifier == "" {
		return sequences.OnChainOutput{}, fmt.Errorf("token pool qualifier is required")
	}
	poolRef := stellarccip.DatastoreSorobanContractRef{
		Type:      datastore.ContractType(in.PoolType),
		Version:   in.TokenPoolVersion,
		Qualifier: poolQualifier,
	}
	if existing, err := poolRef.LookupAddressRef(in.ExistingDataStore, in.ChainSelector); err == nil {
		// Caveat: the exit keys on the pool row only, so a pool row without its
		// lock box row skips the box (acceptable for fresh devenvs).
		return liveRefOutput(ctx, deps.Ledger, existing)
	}

	if in.TokenRef == nil || in.TokenRef.Address == "" {
		return sequences.OnChainOutput{}, fmt.Errorf("token ref is required")
	}
	tokenStrkey, err := ownership.NormalizeContractAddress(in.TokenRef.Address)
	if err != nil {
		return sequences.OnChainOutput{}, fmt.Errorf("convert token ref address %s: %w", in.TokenRef.Address, err)
	}

	routerID, err := stellarccip.RouterDatastoreRef().LookupStrkey(in.ExistingDataStore, in.ChainSelector)
	if err != nil {
		return sequences.OnChainOutput{}, fmt.Errorf("lookup local router: %w", err)
	}
	rampRegistryID, err := stellarccip.RampRegistryDatastoreRef().LookupStrkey(in.ExistingDataStore, in.ChainSelector)
	if err != nil {
		return sequences.OnChainOutput{}, fmt.Errorf("lookup local ramp registry: %w", err)
	}
	rmnProxyID, err := stellarccip.RMNProxyDatastoreRef().LookupStrkey(in.ExistingDataStore, in.ChainSelector)
	if err != nil {
		return sequences.OnChainOutput{}, fmt.Errorf("lookup local RMN proxy: %w", err)
	}
	tarID, err := stellarccip.TokenAdminRegistryDatastoreRef().LookupStrkey(in.ExistingDataStore, in.ChainSelector)
	if err != nil {
		return sequences.OnChainOutput{}, fmt.Errorf("lookup local token admin registry: %w", err)
	}
	base := poolops.ConstructorInput{
		Owner:         deployerAddr,
		Token:         tokenStrkey,
		TokenDecimals: bnmTokenDecimals,
		Router:        routerID,
		RampRegistry:  rampRegistryID,
		RmnProxy:      rmnProxyID,
	}

	var pool stellarsequences.ComponentDeployOutput
	var lockBoxRefs []datastore.AddressRef
	switch in.PoolType {
	case stellarccip.DevenvCatalogLockReleaseTokenPoolType:
		// Plain LockRelease pool (EVM LockReleaseTokenPool 2.0.0 parity): a
		// single immutable lock box fixed at construction holds all liquidity
		// (deposit at lock_or_burn, withdraw at release_or_mint); PostTokenDeploy
		// seeds the box. No set_admin: the pool never takes mint authority.
		boxWasm, err := releaseWasm("pools_token_lock_box.wasm", "token lock box")
		if err != nil {
			return sequences.OnChainOutput{}, err
		}
		boxWant := tlbops.ConstructorInput{Owner: deployerAddr, Token: tokenStrkey}
		boxArgs, err := tlbops.ConstructorArgs(boxWant)
		if err != nil {
			return sequences.OnChainOutput{}, fmt.Errorf("encode token lock box constructor args: %w", err)
		}
		box, err := stellarsequences.DeployConstructedContract(ctx, b, deps, tlbops.Deploy,
			stellarccip.TokenLockBoxDatastoreRef(poolQualifier), in.ChainSelector,
			"lock-release-box-"+poolQualifier, boxWasm, boxArgs, nil,
			func(contractID string) error {
				return tlbops.VerifyConstructed(ctx, deps.Invoker, contractID, boxWant)
			})
		if err != nil {
			return sequences.OnChainOutput{}, fmt.Errorf("deploy token lock box: %w", err)
		}
		lockBoxRefs = box.Refs

		poolWasm, err := releaseWasm("pools_lock_release_pool.wasm", "lock-release pool")
		if err != nil {
			return sequences.OnChainOutput{}, err
		}
		poolWant := lrpops.ConstructorInput{ConstructorInput: base, LockBox: box.ContractID}
		poolArgs, err := lrpops.ConstructorArgs(poolWant)
		if err != nil {
			return sequences.OnChainOutput{}, fmt.Errorf("encode lock-release pool constructor args: %w", err)
		}
		pool, err = stellarsequences.DeployConstructedContract(ctx, b, deps, poolops.Deploy, poolRef, in.ChainSelector,
			"lock-release-pool-"+poolQualifier, poolWasm, poolArgs, nil,
			func(contractID string) error {
				return lrpops.VerifyConstructed(ctx, deps.Invoker, contractID, poolWant)
			})
		if err != nil {
			return sequences.OnChainOutput{}, fmt.Errorf("deploy lock-release pool: %w", err)
		}
		if _, err := execStellarAdapterOp(b, deps.StellarDeps, tlbops.AddAllowedCallers, tlbops.AddAllowedCallersInput{
			ContractID: box.ContractID,
			Callers:    []string{pool.ContractID, deployerAddr},
		}); err != nil {
			return sequences.OnChainOutput{}, fmt.Errorf("add lock-release pool and deployer as lock box callers: %w", err)
		}
	case stellarccip.DevenvCatalogBurnMintTokenPoolType, bmpops.ContractType:
		wasmPath, err := releaseWasm("pools_burn_mint_pool.wasm", "burn-mint pool")
		if err != nil {
			return sequences.OnChainOutput{}, err
		}
		poolArgs, err := bmpops.ConstructorArgs(base)
		if err != nil {
			return sequences.OnChainOutput{}, fmt.Errorf("encode burn-mint pool constructor args: %w", err)
		}
		pool, err = stellarsequences.DeployConstructedContract(ctx, b, deps, bmpops.Deploy, poolRef, in.ChainSelector,
			"burn-mint-pool-"+poolQualifier, wasmPath, poolArgs, nil,
			func(contractID string) error {
				return poolops.VerifyConstructed(ctx, deps.Invoker, contractID, base)
			})
		if err != nil {
			return sequences.OnChainOutput{}, fmt.Errorf("deploy burn-mint pool: %w", err)
		}
		if _, err := execStellarAdapterOp(b, deps.StellarDeps, sacops.SetAdmin, sacops.SetAdminInput{
			ContractID: tokenStrkey,
			NewAdmin:   pool.ContractID,
		}); err != nil {
			return sequences.OnChainOutput{}, fmt.Errorf("set_admin (BnM mint authority → pool): %w", err)
		}
	default:
		return sequences.OnChainOutput{}, fmt.Errorf("unsupported stellar pool type %q", in.PoolType)
	}
	if err := registerTokenPool(b, deps.StellarDeps, tarID, tokenStrkey, pool.ContractID, deployerAddr); err != nil {
		return sequences.OnChainOutput{}, err
	}

	// The lock box row rides along so PostTokenDeploy can resolve and fund it.
	return sequences.OnChainOutput{Addresses: append(pool.Refs, lockBoxRefs...)}, nil
}

// registerTokenPool skips registry steps a crashed run already landed, since
// propose_administrator reverts once the token has an administrator. The config
// is read live: a lost op report must not hide a landed step.
func registerTokenPool(b cldf_ops.Bundle, deps stellardeps.StellarDeps, tarID, tokenID, poolID, deployerAddr string) error {
	cfg, err := tarbindings.NewTokenAdminRegistryClient(deps.Invoker, tarID).GetTokenConfig(b.GetContext(), tokenID)
	if err != nil {
		return fmt.Errorf("read BnM token config in TokenAdminRegistry: %w", err)
	}
	switch {
	case cfg.Administrator != nil && *cfg.Administrator != deployerAddr:
		return fmt.Errorf("token %s already has TokenAdminRegistry administrator %s, expected %s", tokenID, *cfg.Administrator, deployerAddr)
	case cfg.Administrator == nil:
		if cfg.PendingAdministrator == nil || *cfg.PendingAdministrator != deployerAddr {
			if _, err := execStellarAdapterOp(b, deps, tarops.ProposeAdministrator, tarops.ProposeAdministratorInput{
				ContractID:    tarID,
				Caller:        deployerAddr,
				LocalToken:    tokenID,
				Administrator: deployerAddr,
			}); err != nil {
				return fmt.Errorf("propose BnM administrator in TokenAdminRegistry: %w", err)
			}
		}
		if _, err := execStellarAdapterOp(b, deps, tarops.AcceptAdminRole, tarops.AcceptAdminRoleInput{
			ContractID: tarID,
			LocalToken: tokenID,
		}); err != nil {
			return fmt.Errorf("accept BnM admin role in TokenAdminRegistry: %w", err)
		}
	}
	if cfg.TokenPool != nil && *cfg.TokenPool == poolID {
		return nil
	}
	if _, err := execStellarAdapterOp(b, deps, tarops.SetPool, tarops.SetPoolInput{
		ContractID: tarID,
		LocalToken: tokenID,
		Pool:       &poolID,
	}); err != nil {
		return fmt.Errorf("register BnM pool in TokenAdminRegistry: %w", err)
	}
	return nil
}

// liveRefOutput returns a live ref in the hex form later readers decode,
// rewriting hand-recorded strkey rows.
func liveRefOutput(ctx context.Context, ledger stellarsequences.InstanceStateReader, ref datastore.AddressRef) (sequences.OnChainOutput, error) {
	id, err := stellarsequences.RequireLiveContractRef(ctx, ledger, ref)
	if err != nil {
		return sequences.OnChainOutput{}, err
	}
	if !strings.HasPrefix(ref.Address, "0x") {
		if ref.Address, err = stellarutil.StrkeyToHex(id); err != nil {
			return sequences.OnChainOutput{}, fmt.Errorf("convert %s ref to hex: %w", ref.Type, err)
		}
	}
	return sequences.OnChainOutput{Addresses: []datastore.AddressRef{ref}}, nil
}

// DeployTokenVerify validates a shared-pipeline BnM token deploy (EVM parity):
// only the inputs are checked — the framework runs verify before the deploy
// that creates the BnmToken row, so a missing row must not fail. The deploy
// sequence is idempotent on the row (qualifier = symbol).
func (a *StellarTokenAdapter) DeployTokenVerify(_ deployment.Environment, in tokens.DeployTokenInput) error {
	if in.Symbol == "" {
		return fmt.Errorf("symbol is required to deploy a BnM token on chain %d", in.ChainSelector)
	}
	return nil
}

func (a *StellarTokenAdapter) MigrateLockReleasePoolLiquiditySequence() *cldf_ops.Sequence[tokens.MigrateLockReleasePoolLiquidityInput, sequences.OnChainOutput, cldf_chain.BlockChains] {
	return nil
}

// execStellarAdapterOp runs a stellar op through the recording bundle.
func execStellarAdapterOp[IN, OUT any](
	b cldf_ops.Bundle,
	deps stellardeps.StellarDeps,
	op *cldf_ops.Operation[IN, OUT, stellardeps.StellarDeps],
	in IN,
) (OUT, error) {
	rep, err := cldf_ops.ExecuteOperation(b, op, deps, in)
	if err != nil {
		var z OUT
		return z, err
	}
	return rep.Output, nil
}

// stellarReleaseWasm locates a built Soroban release WASM under the repo root.
func stellarReleaseWasm(name, what string) (string, error) {
	root, err := stellarutil.FindStellarRoot()
	if err != nil {
		return "", err
	}
	path := filepath.Join(root, "target", "wasm32v1-none", "release", name)
	if _, err := os.Stat(path); err != nil {
		return "", fmt.Errorf("%s wasm not built (%s); run make build: %w", what, path, err)
	}
	return path, nil
}
