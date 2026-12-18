package contracttransmitter

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/stellar/go-stellar-sdk/strkey"

	"github.com/smartcontractkit/chainlink-deployments-framework/datastore"
	"github.com/smartcontractkit/chainlink-stellar/bindings"
	offrampbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/offramp"
	vvrbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/versioned_verifier_resolver"
	"github.com/smartcontractkit/chainlink-stellar/deployment/ownership"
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

// WithDataStore trusts every token pool recorded for chainSelector in ds.
// Addresses are read when the option is applied, so later datastore changes
// require reconstructing the transmitter. Both datastore hex addresses and
// contract strkeys are accepted.
func WithDataStore(ds datastore.DataStore, chainSelector uint64) Option {
	return func(ct *ContractTransmitter) error {
		if ds == nil {
			return fmt.Errorf("datastore is required")
		}
		refs, err := ds.Addresses().Fetch()
		if err != nil {
			return fmt.Errorf("fetch datastore address refs: %w", err)
		}
		for _, ref := range refs {
			if ref.ChainSelector != chainSelector || !isTokenPoolContractType(ref.Type) {
				continue
			}
			pool, err := ownership.NormalizeContractAddress(ref.Address)
			if err != nil {
				return fmt.Errorf("normalize %s token pool address %q: %w", ref.Type, ref.Address, err)
			}
			ct.trust.extra = append(ct.trust.extra, pool)
		}
		return nil
	}
}

func isTokenPoolContractType(typ datastore.ContractType) bool {
	switch typ {
	case "BurnMintPool", "LockReleasePool", "SiloedLockReleasePool":
		return true
	default:
		// Includes the base TokenPool type and catalog types such as
		// BurnMintTokenPool and LockReleaseTokenPool.
		return strings.HasSuffix(string(typ), "TokenPool")
	}
}

type laneTrust struct {
	contracts []string
	fetchedAt time.Time
}

// restoreTrust resolves the CCIP contracts whose archived entries an execute
// may restore at the transmitter's expense: the OffRamp and RMN Remote, the
// OffRamp's static config (RMN proxy, TokenAdminRegistry), the source lane's
// config (Router, default and lane-mandated CCV resolvers), the inbound verifier
// implementations registered on those resolvers, and operator/datastore extras.
// CCVs named only in a report are not trusted: the sender or receiver picks them.
type restoreTrust struct {
	invoker bindings.Invoker
	offramp *offrampbindings.OffRampClient
	base    []string
	extra   []string
	now     func() time.Time

	mu     sync.Mutex
	static []string // nil until the immutable static config is read
	lanes  map[uint64]laneTrust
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
	}

	lane, ok := r.lanes[sourceChain]
	if !ok || r.now().Sub(lane.fetchedAt) >= sourceChainTrustTTL {
		cfg, err := r.offramp.GetSourceChainConfig(ctx, sourceChain)
		if err != nil {
			return nil, fmt.Errorf("read offramp source chain %d config: %w", sourceChain, err)
		}
		lane = laneTrust{fetchedAt: r.now()}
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
			r.lanes = make(map[uint64]laneTrust)
		}
		r.lanes[sourceChain] = lane
	}

	seen := map[string]struct{}{}
	var out []string
	for _, group := range [][]string{r.base, r.static, lane.contracts, r.extra} {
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
