package ccvchain

import (
	"sync"

	chainsel "github.com/smartcontractkit/chain-selectors"
	"github.com/smartcontractkit/chainlink-ccv/build/devenv/chainreg"
	"github.com/smartcontractkit/chainlink-ccv/build/devenv/localnetwork"

	// Triggers the Solana adapters package init: family adapter, token
	// adapters, and core registrations in the shared CCIP registries.
	_ "github.com/smartcontractkit/chainlink-ccip-solana/deployment/v2_0_0/adapters"
	soldevenv "github.com/smartcontractkit/chainlink-ccip-solana/devenv"
	"github.com/smartcontractkit/chainlink-ccip-solana/devenv/ccvregistry"
)

var registerSolanaOnce sync.Once

// RegisterSolanaComponents registers the Solana chain with chainlink-ccv's
// devenv chainreg, mirroring chainlink-ccip-solana's own devenv main
// (devenv/cmd/ccv/main.go) verbatim. Call before building Solana chains or
// resolving Solana selectors through the shared family registry.
func RegisterSolanaComponents() {
	registerSolanaOnce.Do(func() {
		factory := soldevenv.NewImplFactory()
		if err := chainreg.Register(chainsel.FamilySolana, chainreg.Registration{
			ImplFactory:              factory,
			ExecutorInfo:             factory,
			CLDFProvider:             ccvregistry.SolanaCLDFProviderFactory,
			ChainConfigLoader:        ccvregistry.SolanaChainConfigLoader,
			LocalNetworkConfigurator: localnetwork.Configurator(chainsel.FamilySolana),
			VerifierModifier:         ccvregistry.SolanaVerifierModifier,
			ExecutorModifier:         ccvregistry.SolanaExecutorModifier,
			TokenVerifierModifier:    ccvregistry.SolanaTokenVerifierModifier,
			AddressResolver:          soldevenv.NewAddressResolver(),
		}); err != nil {
			panic("solana chainreg: " + err.Error())
		}
	})
}
