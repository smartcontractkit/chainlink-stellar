package contracttransmitter

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/stellar/go-stellar-sdk/strkey"

	"github.com/smartcontractkit/chainlink-stellar/bindings"
	offrampbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/offramp"
	tarbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/token_admin_registry"
	vvrbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/versioned_verifier_resolver"
)

// MaxUntrustedRestoreFee is the highest fee, in stroops, the transmitter pays
// to restore archived entries owned by contracts outside the trusted CCIP set.
// Receivers (and anything they call) are chosen by the message sender, so any
// such restore is refused and the message is left for manual execution rather
// than charged to the transmitter account.
const MaxUntrustedRestoreFee int64 = 0

// sourceChainTrustTTL bounds how long a lane's Router/CCV resolver/verifier set
// is reused before it is re-read, so lane and resolver reconfiguration are picked up.
// 24 hours maps to the minimum expected on-chain ledger-entry TTL.
const sourceChainTrustTTL = 24 * time.Hour

// tokenPoolTrustTTL bounds how long the CLL-administered token-pool set is
// reused before the TokenAdminRegistry owner and token configs are re-read.
const tokenPoolTrustTTL = 24 * time.Hour

const tokenPoolPageSize uint32 = 100

// Option configures optional ContractTransmitter behaviour.
type Option func(*ContractTransmitter) error

// WithTrustedRestoreContracts adds contracts (strkey C...) whose archived
// entries the transmitter restores as an operating cost, on top of the set it
// derives from the OffRamp. Use it for contracts outside the OffRamp's config
// that execution touches, e.g. tokens and token-related peripheral contracts.
func WithTrustedRestoreContracts(contracts []string) Option {
	return func(ct *ContractTransmitter) error {
		for _, c := range contracts {
			if !strkey.IsValidContractAddress(c) {
				return fmt.Errorf("trusted restore contract %q is not a contract strkey", c)
			}
		}
		ct.trust.extra = append(ct.trust.extra, contracts...)
		return nil
	}
}

type trustSnapshot struct {
	contracts []string
	fetchedAt time.Time
}

// restoreTrust resolves the CCIP contracts whose archived entries an execute
// may restore at the transmitter's expense: the OffRamp and RMN Remote, the
// OffRamp's static config (RMN proxy, TokenAdminRegistry), the source lane's
// config (Router, default and lane-mandated CCV resolvers), the inbound verifier
// implementations registered on those resolvers, token pools whose active
// administrator is the TokenAdminRegistry owner, and operator extras.
// CCVs named only in a report are not trusted: the sender or receiver picks them.
type restoreTrust struct {
	invoker bindings.Invoker
	offramp *offrampbindings.OffRampClient
	base    []string
	extra   []string
	now     func() time.Time

	mu                 sync.Mutex
	static             []string // nil until the immutable static config is read
	tokenAdminRegistry string
	tokenPools         trustSnapshot
	lanes              map[uint64]trustSnapshot
}

func (r *restoreTrust) contracts(ctx context.Context, sourceChain uint64) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.static == nil {
		cfg, err := r.offramp.GetStaticConfig(ctx)
		if err != nil {
			return nil, fmt.Errorf("read offramp static config: %w", err)
		}
		r.static = []string{cfg.RmnProxy, cfg.TokenAdminRegistry}
		r.tokenAdminRegistry = cfg.TokenAdminRegistry
	}

	lane, ok := r.lanes[sourceChain]
	if !ok || r.now().Sub(lane.fetchedAt) >= sourceChainTrustTTL {
		cfg, err := r.offramp.GetSourceChainConfig(ctx, sourceChain)
		if err != nil {
			return nil, fmt.Errorf("read offramp source chain %d config: %w", sourceChain, err)
		}
		lane = trustSnapshot{fetchedAt: r.now()}
		lane.contracts = append(lane.contracts, cfg.Router)
		resolvers := make([]string, 0, len(cfg.DefaultCcvs)+len(cfg.LaneMandatedCcvs))
		resolvers = append(resolvers, cfg.DefaultCcvs...)
		resolvers = append(resolvers, cfg.LaneMandatedCcvs...)
		lane.contracts = append(lane.contracts, resolvers...)
		for _, resolverAddress := range resolvers {
			resolver := vvrbindings.NewVersionedVerifierResolverClient(r.invoker, resolverAddress)
			implementations, err := resolver.GetAllInboundImplementations(ctx)
			if err != nil {
				return nil, fmt.Errorf("read inbound implementations from CCV resolver %s: %w", resolverAddress, err)
			}
			for _, implementation := range implementations {
				lane.contracts = append(lane.contracts, implementation.Verifier)
			}
		}
		if r.lanes == nil {
			r.lanes = make(map[uint64]trustSnapshot)
		}
		r.lanes[sourceChain] = lane
	}

	if r.tokenPools.fetchedAt.IsZero() || r.now().Sub(r.tokenPools.fetchedAt) >= tokenPoolTrustTTL {
		pools, err := r.cllTokenPools(ctx, r.tokenAdminRegistry)
		if err != nil {
			return nil, err
		}
		r.tokenPools = trustSnapshot{contracts: pools, fetchedAt: r.now()}
	}

	seen := map[string]struct{}{}
	var out []string
	for _, group := range [][]string{r.base, r.static, lane.contracts, r.tokenPools.contracts, r.extra} {
		for _, c := range group {
			if _, dup := seen[c]; dup || !strkey.IsValidContractAddress(c) {
				continue
			}
			seen[c] = struct{}{}
			out = append(out, c)
		}
	}
	return out, nil
}

// cllTokenPools returns pools whose active administrator in the CLL-owned
// TokenAdminRegistry is the registry's current owner. All values come from the
// registry; no token-pool contract is called or trusted to report its owner.
func (r *restoreTrust) cllTokenPools(ctx context.Context, registryAddress string) ([]string, error) {
	registry := tarbindings.NewTokenAdminRegistryClient(r.invoker, registryAddress)
	owner, err := registry.Owner(ctx)
	if err != nil {
		return nil, fmt.Errorf("read token admin registry %s owner: %w", registryAddress, err)
	}
	if owner == nil {
		return nil, fmt.Errorf("token admin registry %s has no owner", registryAddress)
	}

	var pools []string
	for startIndex := uint32(0); ; {
		tokens, err := registry.GetAllConfiguredTokens(ctx, startIndex, tokenPoolPageSize)
		if err != nil {
			return nil, fmt.Errorf("read configured tokens from token admin registry %s at index %d: %w", registryAddress, startIndex, err)
		}
		for _, token := range tokens {
			cfg, err := registry.GetTokenConfig(ctx, token)
			if err != nil {
				return nil, fmt.Errorf("read token %s config from token admin registry %s: %w", token, registryAddress, err)
			}
			if cfg == nil {
				return nil, fmt.Errorf("token admin registry %s returned no config for token %s", registryAddress, token)
			}
			if cfg.Administrator == nil || *cfg.Administrator != *owner || cfg.TokenPool == nil {
				continue
			}
			pools = append(pools, *cfg.TokenPool)
		}
		if len(tokens) < int(tokenPoolPageSize) {
			break
		}
		startIndex += uint32(len(tokens))
	}
	return pools, nil
}
