package adapters

import (
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/Masterminds/semver/v3"
	cldfchain "github.com/smartcontractkit/chainlink-deployments-framework/chain"
	evmcontract "github.com/smartcontractkit/chainlink-deployments-framework/chain/evm/operations/contract"
	"github.com/smartcontractkit/chainlink-deployments-framework/datastore"
	cldf "github.com/smartcontractkit/chainlink-deployments-framework/deployment"
	cldfops "github.com/smartcontractkit/chainlink-deployments-framework/operations"
	mcmstypes "github.com/smartcontractkit/mcms/types"
	"github.com/stellar/go-stellar-sdk/strkey"
	"github.com/stellar/go-stellar-sdk/xdr"

	chainsel "github.com/smartcontractkit/chain-selectors"
	api "github.com/smartcontractkit/chainlink-ccip/deployment/authorizedcallers"
	"github.com/smartcontractkit/chainlink-ccip/deployment/utils/changesets"
	mcms "github.com/smartcontractkit/chainlink-ccip/deployment/utils/mcms"
	datastore_utils "github.com/smartcontractkit/chainlink-ccip/deployment/utils/datastore"
	seqcore "github.com/smartcontractkit/chainlink-ccip/deployment/utils/sequences"

	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
	stellardeployment "github.com/smartcontractkit/chainlink-stellar/deployment"
	fqops "github.com/smartcontractkit/chainlink-stellar/deployment/operations/fee_quoter"
	"github.com/smartcontractkit/chainlink-stellar/deployment/operations/stellardeps"
	"github.com/smartcontractkit/chainlink-stellar/deployment/mcmsutil"
	"github.com/smartcontractkit/chainlink-stellar/deployment/ownership"
)

// StellarAuthorizedCallersAdapter implements api.AuthorizedCallersAdapter for
// the Stellar FeeQuoter. Routing mirrors StellarTransferOwnershipAdapter: the
// deployer applies directly when it owns the FeeQuoter; a timelock owner gets
// an MCMS batch op with the timelock as the updater.
type StellarAuthorizedCallersAdapter struct {
	addrCache      map[string]string
	governanceAddr map[uint64]string
}

var _ api.AuthorizedCallersAdapter = (*StellarAuthorizedCallersAdapter)(nil)

// Initialize resolves and caches the FeeQuoter strkey and the RBAC timelock
// address. Always re-reads the datastore so a singleton adapter never reuses
// an address from a prior Environment (EVM adapter contract).
func (a *StellarAuthorizedCallersAdapter) Initialize(e cldf.Environment, in api.ApplyInput) error {
	if err := api.ValidateApplyInput(in); err != nil {
		return err
	}
	if a.addrCache == nil {
		a.addrCache = make(map[string]string)
	}
	if a.governanceAddr == nil {
		a.governanceAddr = make(map[uint64]string)
	}
	fqStrkey, err := datastore_utils.FindAndFormatRef(e.DataStore, datastore.AddressRef{
		Type:    datastore.ContractType(in.ContractType),
		Version: in.Version,
	}, in.ChainSelector, func(ref datastore.AddressRef) (string, error) {
		// Refs are recorded in either encoding, by deploy path: hex from the
		// CLD tooling, strkey from applyComponent's UpsertDeployedStrKey.
		return ownership.NormalizeContractAddress(ref.Address)
	})
	if err != nil {
		return fmt.Errorf("failed to resolve %q v%s on chain %d: %w",
			in.ContractType, in.Version.String(), in.ChainSelector, err)
	}
	a.addrCache[adapterAddrCacheKey(in.ChainSelector, in.ContractType, in.Version)] = fqStrkey

	reader, ok := changesets.GetRegistry().GetMCMSReader(chainsel.FamilyStellar)
	if !ok {
		return fmt.Errorf("no MCMS reader registered for %s", chainsel.FamilyStellar)
	}
	tlRef, err := reader.GetTimelockRef(e, in.ChainSelector, mcms.Input{})
	if err != nil {
		return err
	}
	gov := ""
	if tlRef.Address != "" {
		// DeployStellarMCMS records the timelock ref as a C… strkey; other
		// deploy paths record hex. Normalize accepts both.
		gov, err = ownership.NormalizeContractAddress(tlRef.Address)
		if err != nil {
			return fmt.Errorf("timelock address for chain %d: %w", in.ChainSelector, err)
		}
	}
	a.governanceAddr[in.ChainSelector] = gov
	return nil
}

// GetAllAuthorizedCallers reads the current caller set over live chain RPC.
// A fresh reporter bundle avoids the environment bundle's read deduplication
// (EVM adapter contract).
func (a *StellarAuthorizedCallersAdapter) GetAllAuthorizedCallers(
	e cldf.Environment,
	selector uint64,
	contractType cldf.ContractType,
	version *semver.Version,
) ([]api.Caller, error) {
	fqStrkey, err := a.cachedAddr(selector, contractType, version)
	if err != nil {
		return nil, err
	}
	ch, ok := e.BlockChains.StellarChains()[selector]
	if !ok {
		return nil, fmt.Errorf("no stellar chain found for selector %d", selector)
	}
	dep, err := stellardeployment.NewDeployerFromChain(ch, stellardeployment.WithLogger(e.Logger))
	if err != nil {
		return nil, err
	}
	readBundle := cldfops.NewBundle(e.GetContext, e.Logger, cldfops.NewMemoryReporter())
	report, err := cldfops.ExecuteOperation(readBundle, fqops.GetAuthorizedCallers,
		stellardeps.FromDeployer(dep), fqops.GetAuthorizedCallersInput{ContractID: fqStrkey})
	if err != nil {
		return nil, fmt.Errorf("get_authorized_callers on chain %d: %w", selector, err)
	}
	callers := make([]api.Caller, len(report.Output))
	for i, c := range report.Output {
		callers[i], err = callerToHex(c)
		if err != nil {
			return nil, fmt.Errorf("caller %q read from chain %d: %w", c, selector, err)
		}
	}
	return callers, nil
}

// ApplyAuthorizedCallerUpdates returns the sequence that applies the caller
// update on the FeeQuoter: deployer-direct or MCMS batch op by owner.
func (a *StellarAuthorizedCallersAdapter) ApplyAuthorizedCallerUpdates() *cldfops.Sequence[api.ApplyInput, seqcore.OnChainOutput, cldfchain.BlockChains] {
	return cldfops.NewSequence(
		"stellar:authorized-callers:apply-updates",
		semver.MustParse("1.0.0"),
		"Applies authorized caller updates on the Stellar FeeQuoter via MCMS or deployer",
		func(b cldfops.Bundle, chains cldfchain.BlockChains, in api.ApplyInput) (seqcore.OnChainOutput, error) {
			if err := api.ValidateApplyInput(in); err != nil {
				return seqcore.OnChainOutput{}, err
			}
			ch, ok := chains.StellarChains()[in.ChainSelector]
			if !ok {
				return seqcore.OnChainOutput{}, fmt.Errorf("stellar chain %d not found in environment", in.ChainSelector)
			}
			fqStrkey, err := a.cachedAddr(in.ChainSelector, in.ContractType, in.Version)
			if err != nil {
				return seqcore.OnChainOutput{}, err
			}
			added, err := callersToStrkeys(in.Update.AddedCallers)
			if err != nil {
				return seqcore.OnChainOutput{}, fmt.Errorf("invalid addedCallers: %w", err)
			}
			removed, err := callersToStrkeys(in.Update.RemovedCallers)
			if err != nil {
				return seqcore.OnChainOutput{}, fmt.Errorf("invalid removedCallers: %w", err)
			}
			dep, err := stellardeployment.NewDeployerFromChain(ch, stellardeployment.WithLogger(b.Logger))
			if err != nil {
				return seqcore.OnChainOutput{}, err
			}
			deps := stellardeps.FromDeployer(dep)
			ref := datastore.AddressRef{
				Type:          datastore.ContractType(in.ContractType),
				Version:       in.Version,
				Address:       fqStrkey,
				ChainSelector: in.ChainSelector,
			}
			owner, err := ownership.ContractOwner(b.GetContext(), deps, ref)
			if err != nil {
				return seqcore.OnChainOutput{}, fmt.Errorf("read owner %s: %w", fqStrkey, err)
			}
			var wo evmcontract.WriteOutput
			switch {
			case owner == dep.SignerAddress():
				if _, err := cldfops.ExecuteOperation(b, fqops.ApplyAuthorizedCallerUpdates, deps,
					fqops.ApplyAuthorizedCallerUpdatesInput{
						ContractID: fqStrkey,
						Caller:    dep.SignerAddress(),
						Added:     added,
						Removed:   removed,
					}); err != nil {
					return seqcore.OnChainOutput{}, fmt.Errorf("apply on %s chain %d: %w", fqStrkey, in.ChainSelector, err)
				}
				wo = evmcontract.WriteOutput{
					ChainSelector: in.ChainSelector,
					ExecInfo:      &evmcontract.ExecInfo{Hash: "stellar-direct-apply-authorized-callers"},
				}
			case owner == a.governanceAddr[in.ChainSelector] && a.governanceAddr[in.ChainSelector] != "":
				data, err := mcmsutil.EncodeSorobanMCMSInvokePayload("apply_authorized_caller_updates", []xdr.ScVal{
					scval.AddressToScVal(a.governanceAddr[in.ChainSelector]),
					scval.AddressSliceToScVal(added),
					scval.AddressSliceToScVal(removed),
				})
				if err != nil {
					return seqcore.OnChainOutput{}, err
				}
				wo = evmcontract.WriteOutput{
					ChainSelector: in.ChainSelector,
					Tx: mcmstypes.Transaction{
						OperationMetadata: mcmstypes.OperationMetadata{
							ContractType: string(in.ContractType),
						},
						To:               fqStrkey,
						Data:             data,
						AdditionalFields: mcmsutil.StellarMCMSTxAdditionalFields(),
					},
				}
			default:
				return seqcore.OnChainOutput{}, fmt.Errorf(
					"fee quoter %s owner %q is neither deployer %q nor governance %q",
					fqStrkey, owner, dep.SignerAddress(), a.governanceAddr[in.ChainSelector])
			}
			batchOp, err := evmcontract.NewBatchOperationFromWrites([]evmcontract.WriteOutput{wo})
			if err != nil {
				return seqcore.OnChainOutput{}, err
			}
			return seqcore.OnChainOutput{BatchOps: []mcmstypes.BatchOperation{batchOp}}, nil
		},
	)
}

// NormalizeCaller canonicalizes a caller to 0x-hex of its 32-byte key, so a
// G… strkey and the hex form of the same account compare equal.
func (a *StellarAuthorizedCallersAdapter) NormalizeCaller(c api.Caller) (api.Caller, error) {
	return callerToHex(c)
}

func (a *StellarAuthorizedCallersAdapter) cachedAddr(
	selector uint64,
	contractType cldf.ContractType,
	version *semver.Version,
) (string, error) {
	if version == nil {
		return "", fmt.Errorf("no cached address lookup: version is nil for %q on chain %d", contractType, selector)
	}
	if contractType == "" {
		return "", fmt.Errorf("no cached address lookup: contractType is empty on chain %d", selector)
	}
	fqStrkey, ok := a.addrCache[adapterAddrCacheKey(selector, contractType, version)]
	if !ok {
		return "", fmt.Errorf("no cached address for %q v%s on chain %d; call Initialize first",
			contractType, version.String(), selector)
	}
	return fqStrkey, nil
}

func adapterAddrCacheKey(selector uint64, contractType cldf.ContractType, version *semver.Version) string {
	ver := ""
	if version != nil {
		ver = version.String()
	}
	return fmt.Sprintf("%d|%s|%s", selector, contractType, ver)
}

// decodeCaller decodes a caller in G… strkey or 0x-hex form into its 32-byte
// account key. Callers are accounts: contract strkeys are rejected.
func decodeCaller(c string) ([]byte, error) {
	switch {
	case strings.HasPrefix(c, "0x"):
		raw, err := hex.DecodeString(strings.TrimPrefix(c, "0x"))
		if err != nil || len(raw) != 32 {
			return nil, fmt.Errorf("caller %q is not a 32-byte hex key", c)
		}
		return raw, nil
	case strings.HasPrefix(c, "G"):
		raw, err := strkey.Decode(strkey.VersionByteAccountID, c)
		if err != nil || len(raw) != 32 {
			return nil, fmt.Errorf("caller %q is not a valid account strkey", c)
		}
		return raw, nil
	default:
		return nil, fmt.Errorf("caller %q is not a G… strkey or 0x-hex key", c)
	}
}

func callerToHex(c string) (string, error) {
	raw, err := decodeCaller(c)
	if err != nil {
		return "", err
	}
	return "0x" + hex.EncodeToString(raw), nil
}

func callersToStrkeys(callers []api.Caller) ([]string, error) {
	out := make([]string, len(callers))
	for i, c := range callers {
		raw, err := decodeCaller(c)
		if err != nil {
			return nil, fmt.Errorf("caller at index %d: %w", i, err)
		}
		out[i], err = strkey.Encode(strkey.VersionByteAccountID, raw)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
