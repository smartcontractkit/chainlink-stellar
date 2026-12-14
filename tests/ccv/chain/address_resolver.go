package ccvchain

import (
	"fmt"

	"github.com/smartcontractkit/chainlink-ccv/build/devenv/chainreg"
	devenvcommon "github.com/smartcontractkit/chainlink-ccv/build/devenv/common"
	"github.com/smartcontractkit/chainlink-ccv/protocol"
	"github.com/smartcontractkit/chainlink-deployments-framework/datastore"

	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
	stellarccip "github.com/smartcontractkit/chainlink-stellar/deployment/ccip"
)

var _ chainreg.AddressResolver = AddressResolver{}

// AddressResolver implements [chainreg.AddressResolver] for Stellar chains,
// resolving tcapi test-case handles (receiver, executor, committee CCV, token)
// from the CLDF datastore. Datastore rows store raw 32-byte Soroban contract
// IDs as 0x-prefixed hex. Destination-side handles (the receiver) are returned
// in the Option B wire form — the ASCII C… strkey string bytes; source-side
// and invocation-form handles (executor, CCV, token) stay raw bytes.
type AddressResolver struct{}

// resolveRefAddress loads the datastore row for ref and decodes it to a raw address.
func resolveRefAddress(ds datastore.DataStore, chainSelector uint64, ref stellarccip.DatastoreSorobanContractRef, contractName string) (protocol.UnknownAddress, error) {
	addrRef, err := ref.LookupAddressRef(ds, chainSelector)
	if err != nil {
		return protocol.UnknownAddress{}, fmt.Errorf("failed to get %s address for chain selector %d, ContractType: %s, Qualifier: %q: %w",
			contractName, chainSelector, ref.Type, ref.Qualifier, err)
	}
	return protocol.NewUnknownAddressFromHex(addrRef.Address)
}

// resolveRefStrkeyAddress loads the datastore row for ref and returns the
// contract's ASCII strkey string bytes — the Option B destination-side wire
// form (length-checked against StellarStrkeyAddressByteLen).
func resolveRefStrkeyAddress(ds datastore.DataStore, chainSelector uint64, ref stellarccip.DatastoreSorobanContractRef, contractName string) (protocol.UnknownAddress, error) {
	addrRef, err := ref.LookupAddressRef(ds, chainSelector)
	if err != nil {
		return protocol.UnknownAddress{}, fmt.Errorf("failed to get %s address for chain selector %d, ContractType: %s, Qualifier: %q: %w",
			contractName, chainSelector, ref.Type, ref.Qualifier, err)
	}
	strkeyID, err := scval.HexToContractStrkey(addrRef.Address)
	if err != nil {
		return protocol.UnknownAddress{}, fmt.Errorf("convert %s address %s to contract strkey: %w", contractName, addrRef.Address, err)
	}
	if len(strkeyID) != stellarccip.StellarStrkeyAddressByteLen {
		return protocol.UnknownAddress{}, fmt.Errorf("%s strkey %s is %d bytes, want %d", contractName, strkeyID, len(strkeyID), stellarccip.StellarStrkeyAddressByteLen)
	}
	return protocol.UnknownAddress([]byte(strkeyID)), nil
}

// GetContractReceiver implements [chainreg.AddressResolver].
// ""/"default" resolves the original unqualified ccip_receiver example
// contract; any other qualifier resolves the receiver instance the full
// deploy records under that qualifier (deployed only when the referenced
// committees exist in the topology — otherwise lookup errors and the
// requesting test case skips via HavePrerequisites).
// Receivers are destination-side addresses: returned in the Option B wire
// form (the ASCII C… strkey string bytes), matching
// [Chain.GetEOAReceiverAddress] and [Chain.GetTokenReceiver].
func (AddressResolver) GetContractReceiver(ds datastore.DataStore, chainSelector uint64, qualifier string) (protocol.UnknownAddress, error) {
	if qualifier != "" && qualifier != "default" {
		return resolveRefStrkeyAddress(ds, chainSelector, stellarccip.CCIPReceiverDatastoreRefWithQualifier(qualifier), "ccip receiver")
	}
	return resolveRefStrkeyAddress(ds, chainSelector, stellarccip.CCIPReceiverDatastoreRef(), "ccip receiver")
}

// GetExecutor implements [chainreg.AddressResolver].
// Returns the executor proxy row for the given qualifier; only the "default"
// pool is deployed in devenv today, so other qualifiers error and the
// requesting test case skips.
func (AddressResolver) GetExecutor(ds datastore.DataStore, chainSelector uint64, qualifier string) (protocol.UnknownAddress, error) {
	return resolveRefAddress(ds, chainSelector, stellarccip.ExecutorProxyDatastoreRef(qualifier), "executor proxy")
}

// GetCommitteeCCV implements [chainreg.AddressResolver].
// Returns the committee verifier resolver (VVR) proxy row for the requested
// qualifier; absent qualifiers (e.g. "secondary") error and the test case skips.
func (AddressResolver) GetCommitteeCCV(ds datastore.DataStore, chainSelector uint64, qualifier string) (protocol.UnknownAddress, error) {
	vvr := stellarccip.VVRDatastoreRef()
	vvr.Qualifier = qualifier
	return resolveRefAddress(ds, chainSelector, vvr, "committee verifier proxy")
}

// GetToken implements [chainreg.AddressResolver].
// tcapi token-transfer combos identify pools by chain-agnostic catalog names
// (devenvcommon pool types), so map on those: lock-release pools wrap the
// single deterministic SAC test token; burn-mint pools wrap the BnM token.
// The pool qualifier is ignored (the catalog's instance qualifiers don't match
// the stellar datastore's). Anything else errors so the test case skips.
func (AddressResolver) GetToken(ds datastore.DataStore, chainSelector uint64, poolRef datastore.AddressRef) (protocol.UnknownAddress, error) {
	var tokenRef stellarccip.DatastoreSorobanContractRef
	switch string(poolRef.Type) {
	case devenvcommon.LockReleaseTokenPoolType, devenvcommon.BurnMintTokenPoolType:
		// Shared-pipeline pools — burn-mint AND lock-release — wrap their
		// own qualified BnM token (one token per pool, keyed by the pool's
		// qualifier). The bespoke siloed/legacy pools carry the native
		// types ("lock_release_token_pool"/"siloed_lock_release_token_pool")
		// and never reach this case.
		tokenRef = stellarccip.BnmTokenDatastoreRef()
		tokenRef.Qualifier = poolRef.Qualifier
	default:
		return protocol.UnknownAddress{}, fmt.Errorf("no stellar token mapped for pool type %s qualifier %q", poolRef.Type, poolRef.Qualifier)
	}
	return resolveRefAddress(ds, chainSelector, tokenRef, "token")
}
