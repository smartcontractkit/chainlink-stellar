package deployment

import (
	"context"
	"errors"
	"fmt"
	"time"

	protocolrpc "github.com/stellar/go-stellar-sdk/protocols/rpc"
	"github.com/stellar/go-stellar-sdk/strkey"
	"github.com/stellar/go-stellar-sdk/txnbuild"
	"github.com/stellar/go-stellar-sdk/xdr"

	"github.com/smartcontractkit/chainlink-stellar/bindings"
	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
)

// RestorePolicy decides which archived ledger entries a transaction may
// restore at the signer's expense. Restoration is charged to the signing
// account whichever contract owns the entries, so a caller invoking code it
// does not control (e.g. a CCIP message receiver and anything it calls) uses
// this to keep that code from spending the signer's balance.
//
// With a policy on the context the Deployer collects every archived entry the
// simulation reports — both a RestorePreamble and the entries an invocation
// would restore itself (SorobanResourcesExtV0.ArchivedSorobanEntries) — and:
//   - rejects the transaction before signing if entries owned by contracts
//     outside TrustedContracts cost more than MaxUntrustedResourceFee to
//     restore;
//   - otherwise restores them in a standalone RestoreFootprint transaction
//     (subject to WithMaxResourceFee) and re-simulates, so the invocation
//     itself carries no restoration cost.
type RestorePolicy struct {
	// TrustedContracts are the strkey (C...) addresses whose archived
	// entries — instance, persistent storage, and Wasm code — the signer
	// restores as an operating cost.
	TrustedContracts []string
	// MaxUntrustedResourceFee is the highest resource fee, in stroops, the
	// signer pays to restore entries owned by any other contract. Zero
	// rejects every such restore without pricing it.
	MaxUntrustedResourceFee int64
}

type restorePolicyCtxKey struct{}

// ContextWithRestorePolicy attaches policy to ctx. Carrying it on the context
// lets it flow unchanged through the generated contract bindings.
func ContextWithRestorePolicy(ctx context.Context, policy RestorePolicy) context.Context {
	return context.WithValue(ctx, restorePolicyCtxKey{}, policy)
}

// RestorePolicyFromContext returns the RestorePolicy attached by
// ContextWithRestorePolicy, if any.
func RestorePolicyFromContext(ctx context.Context) (RestorePolicy, bool) {
	policy, ok := ctx.Value(restorePolicyCtxKey{}).(RestorePolicy)
	return policy, ok
}

// UntrustedRestoreError is returned when a transaction needs archived entries
// owned by untrusted contracts restored and the RestorePolicy refuses to pay
// for it. Nothing is signed or submitted. It matches
// bindings.ErrExternalArchivedBlocked via errors.Is.
type UntrustedRestoreError struct {
	// Owners are the untrusted contracts (strkey) owning archived entries.
	// Wasm code entries not attributable to a trusted contract are listed
	// as "wasm:<hash>".
	Owners []string
	// Entries is the number of untrusted archived entries.
	Entries int
	// ResourceFee is the simulated cost of restoring them, in stroops; zero
	// when the policy rejected them without pricing.
	ResourceFee int64
	// MaxResourceFee is the policy's MaxUntrustedResourceFee.
	MaxResourceFee int64
}

func (e *UntrustedRestoreError) Error() string {
	return fmt.Sprintf("transaction needs %d archived entries owned by untrusted contracts %v restored (resource fee %d stroops, limit %d stroops)",
		e.Entries, e.Owners, e.ResourceFee, e.MaxResourceFee)
}

func (e *UntrustedRestoreError) Unwrap() error { return bindings.ErrExternalArchivedBlocked }

// archivedKeys returns every archived ledger key sim reports: the
// RestorePreamble footprint plus the read-write footprint entries the
// invocation is marked to restore itself.
func archivedKeys(sim protocolrpc.SimulateTransactionResponse) ([]xdr.LedgerKey, error) {
	var keys []xdr.LedgerKey
	if sim.RestorePreamble != nil {
		var data xdr.SorobanTransactionData
		if err := xdr.SafeUnmarshalBase64(sim.RestorePreamble.TransactionDataXDR, &data); err != nil {
			return nil, fmt.Errorf("decode restore preamble soroban data: %w", err)
		}
		keys = append(keys, data.Resources.Footprint.ReadWrite...)
		keys = append(keys, data.Resources.Footprint.ReadOnly...)
	}
	if sim.TransactionDataXDR != "" {
		var data xdr.SorobanTransactionData
		if err := xdr.SafeUnmarshalBase64(sim.TransactionDataXDR, &data); err != nil {
			return nil, fmt.Errorf("decode soroban data: %w", err)
		}
		if data.Ext.V == 1 && data.Ext.ResourceExt != nil {
			rw := data.Resources.Footprint.ReadWrite
			for _, idx := range data.Ext.ResourceExt.ArchivedSorobanEntries {
				if int(idx) >= len(rw) {
					return nil, fmt.Errorf("archived entry index %d outside read-write footprint (%d entries)", idx, len(rw))
				}
				keys = append(keys, rw[idx])
			}
		}
	}
	return dedupeLedgerKeys(keys)
}

func dedupeLedgerKeys(keys []xdr.LedgerKey) ([]xdr.LedgerKey, error) {
	seen := make(map[string]struct{}, len(keys))
	out := keys[:0:0]
	for _, k := range keys {
		b, err := k.MarshalBinaryBase64()
		if err != nil {
			return nil, fmt.Errorf("marshal ledger key: %w", err)
		}
		if _, dup := seen[b]; dup {
			continue
		}
		seen[b] = struct{}{}
		out = append(out, k)
	}
	return out, nil
}

// screenArchivedKeys applies policy to the archived keys. It returns
// *UntrustedRestoreError when the untrusted part may not be restored, and a
// plain (retryable) error when the keys cannot be evaluated.
func (d *Deployer) screenArchivedKeys(ctx context.Context, policy RestorePolicy, keys []xdr.LedgerKey) error {
	trusted := make(map[xdr.ContractId]struct{}, len(policy.TrustedContracts))
	for _, c := range policy.TrustedContracts {
		raw, err := strkey.Decode(strkey.VersionByteContract, c)
		if err != nil {
			return fmt.Errorf("restore policy: decode trusted contract %q: %w", c, err)
		}
		var id xdr.ContractId
		copy(id[:], raw)
		trusted[id] = struct{}{}
	}

	var untrusted []xdr.LedgerKey
	owners := map[string]struct{}{}
	var trustedCode map[xdr.Hash]struct{}
	for _, k := range keys {
		switch k.Type {
		case xdr.LedgerEntryTypeContractData:
			cd := k.MustContractData()
			if cd.Contract.Type == xdr.ScAddressTypeScAddressTypeContract && cd.Contract.ContractId != nil {
				if _, ok := trusted[*cd.Contract.ContractId]; ok {
					continue
				}
			}
			owner, err := cd.Contract.String()
			if err != nil {
				owner = "unknown"
			}
			owners[owner] = struct{}{}
		case xdr.LedgerEntryTypeContractCode:
			if trustedCode == nil {
				var err error
				if trustedCode, err = d.trustedWasmHashes(ctx, trusted); err != nil {
					return fmt.Errorf("restore policy: %w", err)
				}
			}
			hash := k.MustContractCode().Hash
			if _, ok := trustedCode[hash]; ok {
				continue
			}
			owners[fmt.Sprintf("wasm:%x", hash[:])] = struct{}{}
		default:
			// Only contract data and code are archivable; anything else in
			// a restore set is unexpected and treated as untrusted.
			owners[k.Type.String()] = struct{}{}
		}
		untrusted = append(untrusted, k)
	}
	if len(untrusted) == 0 {
		return nil
	}

	rejection := &UntrustedRestoreError{Entries: len(untrusted), MaxResourceFee: policy.MaxUntrustedResourceFee}
	for o := range owners {
		rejection.Owners = append(rejection.Owners, o)
	}
	if policy.MaxUntrustedResourceFee <= 0 {
		return rejection
	}
	preamble, err := d.simulateRestore(ctx, untrusted)
	if err != nil {
		return fmt.Errorf("restore policy: price untrusted restore: %w", err)
	}
	if preamble.MinResourceFee > policy.MaxUntrustedResourceFee {
		rejection.ResourceFee = preamble.MinResourceFee
		return rejection
	}
	return nil
}

// trustedWasmHashes resolves the Wasm hash each trusted contract executes, so
// archived code entries can be attributed. Contracts whose instance is not
// readable contribute nothing (their code then counts as untrusted).
func (d *Deployer) trustedWasmHashes(ctx context.Context, trusted map[xdr.ContractId]struct{}) (map[xdr.Hash]struct{}, error) {
	out := make(map[xdr.Hash]struct{}, len(trusted))
	for id := range trusted {
		hash, ok, err := d.contractWasmHash(ctx, id[:])
		if err != nil {
			return nil, err
		}
		if ok {
			out[hash] = struct{}{}
		}
	}
	return out, nil
}

// contractWasmHash returns the Wasm hash the contract instance executes. ok is
// false when the instance is not on ledger or is not a Wasm contract.
func (d *Deployer) contractWasmHash(ctx context.Context, contractID []byte) (xdr.Hash, bool, error) {
	addr := scval.BuildContractScAddress(contractID)
	if addr == nil {
		return xdr.Hash{}, false, errors.New("build contract address")
	}
	key := xdr.LedgerKey{
		Type: xdr.LedgerEntryTypeContractData,
		ContractData: &xdr.LedgerKeyContractData{
			Contract:   *addr,
			Key:        xdr.ScVal{Type: xdr.ScValTypeScvLedgerKeyContractInstance},
			Durability: xdr.ContractDataDurabilityPersistent,
		},
	}
	data, err := d.fetchLedgerEntry(ctx, key)
	if errors.Is(err, ErrLedgerEntryNotFound) {
		return xdr.Hash{}, false, nil
	}
	if err != nil {
		return xdr.Hash{}, false, fmt.Errorf("fetch contract instance: %w", err)
	}
	cd, ok := data.GetContractData()
	if !ok || cd.Val.Type != xdr.ScValTypeScvContractInstance || cd.Val.Instance == nil {
		return xdr.Hash{}, false, nil
	}
	exec := cd.Val.Instance.Executable
	if exec.Type != xdr.ContractExecutableTypeContractExecutableWasm || exec.WasmHash == nil {
		return xdr.Hash{}, false, nil
	}
	return *exec.WasmHash, true, nil
}

// simulateRestore simulates a RestoreFootprint of keys and returns it in
// RestorePreamble form, ready for restoreFootprint.
func (d *Deployer) simulateRestore(ctx context.Context, keys []xdr.LedgerKey) (protocolrpc.RestorePreamble, error) {
	sourceAccount, err := d.getSourceAccount(ctx)
	if err != nil {
		return protocolrpc.RestorePreamble{}, fmt.Errorf("get source account: %w", err)
	}
	tx, err := txnbuild.NewTransaction(txnbuild.TransactionParams{
		SourceAccount:        sourceAccount,
		IncrementSequenceNum: true,
		Operations: []txnbuild.Operation{&txnbuild.RestoreFootprint{
			SourceAccount: d.signer.Address(),
			Ext: xdr.TransactionExt{V: 1, SorobanData: &xdr.SorobanTransactionData{
				Resources: xdr.SorobanResources{Footprint: xdr.LedgerFootprint{ReadWrite: keys}},
			}},
		}},
		BaseFee:       txnbuild.MinBaseFee,
		Preconditions: txnbuild.Preconditions{TimeBounds: txnbuild.NewTimebounds(0, time.Now().Add(d.txnTimeBound).Unix())},
	})
	if err != nil {
		return protocolrpc.RestorePreamble{}, fmt.Errorf("build restore transaction: %w", err)
	}
	txXDR, err := tx.Base64()
	if err != nil {
		return protocolrpc.RestorePreamble{}, fmt.Errorf("encode restore transaction: %w", err)
	}
	sim, err := d.rpcClient.SimulateTransaction(ctx, protocolrpc.SimulateTransactionRequest{Transaction: txXDR})
	if err != nil {
		return protocolrpc.RestorePreamble{}, fmt.Errorf("simulate restore: %w", err)
	}
	if sim.Error != "" {
		return protocolrpc.RestorePreamble{}, fmt.Errorf("simulate restore: %s", sim.Error)
	}
	if sim.TransactionDataXDR == "" {
		return protocolrpc.RestorePreamble{}, errors.New("simulate restore: no transaction data")
	}
	return protocolrpc.RestorePreamble{TransactionDataXDR: sim.TransactionDataXDR, MinResourceFee: sim.MinResourceFee}, nil
}
