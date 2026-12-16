package ccip

import (
	"fmt"

	"github.com/Masterminds/semver/v3"
	"github.com/ethereum/go-ethereum/common/hexutil"
	chainsel "github.com/smartcontractkit/chain-selectors"
	ccvadapters "github.com/smartcontractkit/chainlink-ccip/deployment/v2_0_0/adapters"
	"github.com/smartcontractkit/chainlink-deployments-framework/datastore"
	offrampbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/offramp"
	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
)

// StellarAddressByteLen is the length (bytes) of the RAW Stellar contract/account
// key: the source-side and datastore form (message sender, source pool/token,
// datastore 0x-hex storage). Destination-side lane-config addresses are strkeys
// — see StellarStrkeyAddressByteLen.
const StellarAddressByteLen = 32

// StellarStrkeyAddressByteLen is the wire length of a Stellar destination
// address: the ASCII strkey string (`C…`/`G…`, Option B —
// docs/token-receiver-encoding-options.md). Lane-config receivers,
// token receivers, dest tokens, and the OffRamp bytes in a remote OnRamp's
// DestChainConfig (which must match its `addressBytesLength`) use this form.
const StellarStrkeyAddressByteLen = 56

// AddressBytesLength returns the expected RAW byte length for a chain
// selector's native address as stored in the datastore: the Stellar raw key
// (32), or the family's registered chain-family adapter length (EVM 20,
// Solana 32, ...). Stellar is special-cased because its adapter's
// GetAddressBytesLength is the 56-byte destination strkey form — see
// StellarStrkeyAddressByteLen.
func AddressBytesLength(selector uint64) (uint32, error) {
	family, err := chainsel.GetSelectorFamily(selector)
	if err != nil {
		return 0, fmt.Errorf("get selector family for %d: %w", selector, err)
	}
	if family == chainsel.FamilyStellar {
		return StellarAddressByteLen, nil
	}
	// Non-EVM families resolve their native length through the shared
	// chain-family registry (Solana 32, ...); EVM falls back to 20 where its
	// adapter package is not linked in. Mirrors remoteFamilyAddressBytesLength
	// in deployment/adapters, which cannot be used here (import cycle).
	if fam, ok := ccvadapters.GetChainFamilyRegistry().GetChainFamily(family); ok {
		return uint32(fam.GetAddressBytesLength()), nil
	}
	// EVM resolves even where the EVM family adapter package is not linked in
	// (its registration lives in the ccip EVM adapters package init).
	if family == chainsel.FamilyEVM {
		return 20, nil
	}
	return 0, fmt.Errorf("no chain-family adapter registered for family %q; cannot resolve its native address length", family)
}

// LookupAddressRef loads an address ref from the datastore.
func LookupAddressRef(ds datastore.DataStore, selector uint64, contractType datastore.ContractType, version *semver.Version, qualifier string) (datastore.AddressRef, error) {
	ref, err := ds.Addresses().Get(datastore.NewAddressRefKey(selector, contractType, version, qualifier))
	if err != nil {
		return datastore.AddressRef{}, err
	}
	return ref, nil
}

// LookupStellarContractStrkey resolves a datastore entry to a Soroban contract strkey.
func LookupStellarContractStrkey(ds datastore.DataStore, selector uint64, contractType datastore.ContractType, version *semver.Version, qualifier string) (string, error) {
	ref, err := LookupAddressRef(ds, selector, contractType, version, qualifier)
	if err != nil {
		return "", err
	}
	contractID, err := scval.HexToContractStrkey(ref.Address)
	if err != nil {
		return "", fmt.Errorf("convert %s address %s to contract strkey: %w", contractType, ref.Address, err)
	}
	return contractID, nil
}

// AddressBytesHex decodes a datastore address to raw bytes and validates its
// length for the family: 0x-hex for EVM and Stellar, the registered
// chain-family adapter's decode otherwise (e.g. Solana base58).
func AddressBytesHex(ref datastore.AddressRef, selector uint64) ([]byte, error) {
	family, err := chainsel.GetSelectorFamily(selector)
	if err != nil {
		return nil, fmt.Errorf("get selector family for %d: %w", selector, err)
	}
	if family != chainsel.FamilyEVM && family != chainsel.FamilyStellar {
		fam, ok := ccvadapters.GetChainFamilyRegistry().GetChainFamily(family)
		if !ok {
			return nil, fmt.Errorf("no chain-family adapter registered for family %q; cannot decode address %s", family, ref.Address)
		}
		raw, err := fam.AddressRefToBytes(ref)
		if err != nil {
			return nil, fmt.Errorf("decode address %s: %w", ref.Address, err)
		}
		if want := int(fam.GetAddressBytesLength()); len(raw) != want {
			return nil, fmt.Errorf("address %s has %d bytes, expected %d for selector %d", ref.Address, len(raw), want, selector)
		}
		return raw, nil
	}
	raw, err := hexutil.Decode(ref.Address)
	if err != nil {
		return nil, fmt.Errorf("decode address %s: %w", ref.Address, err)
	}
	expectedLen, err := AddressBytesLength(selector)
	if err != nil {
		return nil, err
	}
	if len(raw) != int(expectedLen) {
		return nil, fmt.Errorf("address %s has %d bytes, expected %d for selector %d", ref.Address, len(raw), expectedLen, selector)
	}
	return raw, nil
}

// CanonicalSourceOnRampBytes returns the remote OnRamp bytes the local OffRamp
// whitelists in its source chain config, in the form the source OnRamp actually
// writes into its messages (the OffRamp matches them by hashing those message
// bytes): left-padded 32 bytes for EVM, the 40-byte Address::to_xdr envelope
// for Stellar, the family's raw bytes otherwise. Non-EVM/non-Stellar remotes
// should resolve through the family adapter's GetOnRampAddress instead —
// see remoteSourceOnRampBytes (e.g. Solana's message form is router-derived).
func CanonicalSourceOnRampBytes(ref datastore.AddressRef, selector uint64) ([]byte, error) {
	raw, err := AddressBytesHex(ref, selector)
	if err != nil {
		return nil, err
	}

	family, err := chainsel.GetSelectorFamily(selector)
	if err != nil {
		return nil, fmt.Errorf("get selector family for %d: %w", selector, err)
	}
	switch family {
	case chainsel.FamilyEVM:
		padded := make([]byte, 32)
		copy(padded[len(padded)-len(raw):], raw)
		return padded, nil
	case chainsel.FamilyStellar:
		return scval.ContractAddressWireBytes(raw)
	default:
		return raw, nil
	}
}

// remoteSourceOnRampBytes resolves the OnRamp wire bytes a remote's OffRamp
// entry whitelists: the remote family adapter's GetOnRampAddress — the form
// that family's OnRamp writes into its messages (e.g. Solana's router-derived
// address) — for non-EVM/non-Stellar families; the local path otherwise.
func remoteSourceOnRampBytes(ds datastore.DataStore, remoteSelector uint64) ([]byte, error) {
	family, err := chainsel.GetSelectorFamily(remoteSelector)
	if err != nil {
		return nil, fmt.Errorf("get selector family for %d: %w", remoteSelector, err)
	}
	if family != chainsel.FamilyEVM && family != chainsel.FamilyStellar {
		fam, ok := ccvadapters.GetChainFamilyRegistry().GetChainFamily(family)
		if !ok {
			return nil, fmt.Errorf("no chain-family adapter registered for family %q; cannot resolve its onramp wire bytes", family)
		}
		return fam.GetOnRampAddress(ds, remoteSelector)
	}
	onRampRef, err := OnRampDatastoreRef().LookupAddressRef(ds, remoteSelector)
	if err != nil {
		return nil, fmt.Errorf("lookup remote onramp for %d: %w", remoteSelector, err)
	}
	return CanonicalSourceOnRampBytes(onRampRef, remoteSelector)
}

// BuildOffRampSourceConfigs builds datastore-backed OffRamp source configs.
// The remote chain's OnRamp must already be deployed and recorded: the
// OffRamp rejects an all-zero onramp entry with `ZeroAddressNotAllowed`
// (#808, EVM `OffRamp.applySourceChainConfigUpdates` parity), so there is
// deliberately no zero-address placeholder mode here — lane wiring fails
// loudly when a remote OnRamp is not yet in the datastore.
func BuildOffRampSourceConfigs(
	ds datastore.DataStore,
	remoteSelectors []uint64,
	vvrContractID string,
	routerContractID string,
) ([]offrampbindings.SourceChainConfigArgs, error) {
	configs := make([]offrampbindings.SourceChainConfigArgs, 0, len(remoteSelectors))
	for _, rs := range remoteSelectors {
		onRampBytes, err := remoteSourceOnRampBytes(ds, rs)
		if err != nil {
			return nil, fmt.Errorf("resolve remote onramp bytes for %d: %w", rs, err)
		}

		configs = append(configs, offrampbindings.SourceChainConfigArgs{
			SourceChainSelector: rs,
			IsEnabled:           true,
			DefaultCcvs:         []string{vvrContractID},
			LaneMandatedCcvs:    []string{},
			OnRamps:             [][]byte{onRampBytes},
			Router:              routerContractID,
		})
	}
	return configs, nil
}
