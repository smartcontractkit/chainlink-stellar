package deployment

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	protocolrpc "github.com/stellar/go-stellar-sdk/protocols/rpc"
	"github.com/stellar/go-stellar-sdk/strkey"
	"github.com/stellar/go-stellar-sdk/txnbuild"
	"github.com/stellar/go-stellar-sdk/xdr"
)

// ContractCodeLedgerKey is the ledger key of an uploaded WASM blob.
func ContractCodeLedgerKey(wasmHash xdr.Hash) xdr.LedgerKey {
	return xdr.LedgerKey{
		Type:         xdr.LedgerEntryTypeContractCode,
		ContractCode: &xdr.LedgerKeyContractCode{Hash: wasmHash},
	}
}

// ContractInstanceLedgerKey is the ledger key of a contract's instance entry.
func ContractInstanceLedgerKey(contractID string) (xdr.LedgerKey, error) {
	raw, err := strkey.Decode(strkey.VersionByteContract, contractID)
	if err != nil {
		return xdr.LedgerKey{}, fmt.Errorf("invalid contract id %q: %w", contractID, err)
	}
	var id xdr.ContractId
	copy(id[:], raw)
	return xdr.LedgerKey{
		Type: xdr.LedgerEntryTypeContractData,
		ContractData: &xdr.LedgerKeyContractData{
			Contract:   xdr.ScAddress{Type: xdr.ScAddressTypeScAddressTypeContract, ContractId: &id},
			Key:        xdr.ScVal{Type: xdr.ScValTypeScvLedgerKeyContractInstance},
			Durability: xdr.ContractDataDurabilityPersistent,
		},
	}, nil
}

// ContractWasmHash returns the WASM hash a deployed contract instance currently runs.
func (d *Deployer) ContractWasmHash(ctx context.Context, contractID string) (xdr.Hash, error) {
	key, err := ContractInstanceLedgerKey(contractID)
	if err != nil {
		return xdr.Hash{}, err
	}
	data, err := d.fetchLedgerEntry(ctx, key)
	if err != nil {
		return xdr.Hash{}, fmt.Errorf("fetch instance of %s: %w", contractID, err)
	}
	cd, ok := data.GetContractData()
	if !ok || cd.Val.Instance == nil || cd.Val.Instance.Executable.WasmHash == nil {
		return xdr.Hash{}, fmt.Errorf("contract %s is not a WASM contract instance", contractID)
	}
	return *cd.Val.Instance.Executable.WasmHash, nil
}

// ContractInstanceState reads a contract's instance ledger entry, reporting
// whether the contract exists and, when it does, the WASM hash its instance
// currently runs. A contract that was never deployed reports exists=false with
// no error.
func (d *Deployer) ContractInstanceState(ctx context.Context, contractID string) (bool, xdr.Hash, error) {
	wasmHash, err := d.ContractWasmHash(ctx, contractID)
	if errors.Is(err, ErrLedgerEntryNotFound) {
		return false, xdr.Hash{}, nil
	}
	if err != nil {
		return false, xdr.Hash{}, err
	}
	return true, wasmHash, nil
}

// ExtendTTLToMax extends the given persistent ledger entries to the network's
// maximum TTL in one ExtendFootprintTtl transaction paid by the deployer, and
// returns each entry's live-until ledger afterwards, in key order. Extending is
// permissionless: no contract auth is involved.
//
// Extending a contract instance key does not extend its code; pass
// ContractCodeLedgerKey of the instance's WASM hash as well.
//
// Archived entries are restored first when auto-restore is enabled.
//
// The fee of a maximum extension can exceed the uint32 transaction-fee cap for
// large code entries; ExtendTTLTo reaches a chosen target instead.
func (d *Deployer) ExtendTTLToMax(ctx context.Context, keys []xdr.LedgerKey) ([]uint32, error) {
	if len(keys) == 0 {
		return nil, errors.New("no ledger keys to extend")
	}
	maxTTL, err := d.MaxEntryTTL(ctx)
	if err != nil {
		return nil, err
	}
	// ExtendTo is relative to the current ledger and must stay below MaxEntryTtl.
	return d.extendTTL(ctx, keys, maxTTL-1)
}

// ExtendTTLTo extends the given persistent ledger entries until their
// remaining TTL reaches targetTTL ledgers, in one ExtendFootprintTtl
// transaction paid by the deployer, and returns each entry's live-until ledger
// afterwards, in key order. When every entry already has at least targetTTL
// ledgers of life left, no transaction is sent. Extending is permissionless:
// no contract auth is involved.
//
// targetTTL must stay below the network's MaxEntryTtl; use ExtendTTLToMax to
// reach the maximum. A target that keeps the simulated fee (plus the fee
// buffer) under the uint32 transaction-fee cap fits in a single transaction.
//
// Archived entries are restored first when auto-restore is enabled.
func (d *Deployer) ExtendTTLTo(ctx context.Context, keys []xdr.LedgerKey, targetTTL uint32) ([]uint32, error) {
	if len(keys) == 0 {
		return nil, errors.New("no ledger keys to extend")
	}
	maxTTL, err := d.MaxEntryTTL(ctx)
	if err != nil {
		return nil, err
	}
	if targetTTL >= maxTTL {
		return nil, fmt.Errorf("target TTL %d must stay below the network maximum %d; use ExtendTTLToMax to reach it", targetTTL, maxTTL)
	}
	atTarget, err := d.entriesAtTTL(ctx, keys, targetTTL)
	if err != nil {
		return nil, err
	}
	if atTarget {
		return d.liveUntilLedgers(ctx, keys)
	}
	return d.extendTTL(ctx, keys, targetTTL)
}

// ErrExtendOverCap reports a TTL extension whose buffered fee does not fit a
// regular Soroban transaction: fees above uint32 require a fee-bump
// transaction. ExtendTTLToChunked reaches such targets in cap-sized steps.
var ErrExtendOverCap = errors.New("extend fee exceeds the uint32 transaction fee cap")

// minExtendChunk is the smallest TTL step ExtendTTLToChunked takes before
// giving up. Extend fees scale linearly in step size (ledger-distance × entry
// size), so a chunk this small only overflows the cap for entries far larger
// than any deployed WASM.
const minExtendChunk = 1 << 12

// ExtendTTLToChunked reaches targetTTL like ExtendTTLTo, but across as many
// ExtendFootprintTtl transactions as the uint32 fee cap requires. A single
// jump can price above the cap for large code entries whose TTL has decayed
// since deploy (the first run against an environment with no TTL maintenance);
// the fee is linear in ledger-distance, so covering the same distance in
// cap-sized chunks costs the same total. Whenever a step's buffered fee does
// not fit, the step is halved and retried — the cap is checked before the
// transaction is built, so a failed step submits nothing. Returns each key's
// live-until ledger, in key order, once every key has at least targetTTL
// ledgers of life left; no transaction is sent when they already do.
func (d *Deployer) ExtendTTLToChunked(ctx context.Context, keys []xdr.LedgerKey, targetTTL uint32) ([]uint32, error) {
	if len(keys) == 0 {
		return nil, errors.New("no ledger keys to extend")
	}
	maxTTL, err := d.MaxEntryTTL(ctx)
	if err != nil {
		return nil, err
	}
	if targetTTL >= maxTTL {
		return nil, fmt.Errorf("target TTL %d must stay below the network maximum %d; use ExtendTTLToMax to reach it", targetTTL, maxTTL)
	}
	for {
		liveUntil, remaining, err := d.remainingTTLs(ctx, keys)
		if err != nil {
			return nil, err
		}
		if remaining >= int64(targetTTL) {
			return liveUntil, nil
		}
		step := int64(targetTTL) - remaining
		for {
			_, err := d.extendTTL(ctx, keys, uint32(remaining+step))
			if err == nil {
				break
			}
			if !errors.Is(err, ErrExtendOverCap) {
				return nil, err
			}
			if step <= minExtendChunk {
				return nil, fmt.Errorf("extending to %d ledgers overflows the transaction fee cap even in %d-ledger chunks: %w", targetTTL, minExtendChunk, err)
			}
			step /= 2
		}
	}
}

// SimulateExtendTTL previews ExtendTTLTo without submitting anything. It
// returns the simulated minimum resource fee, or atTarget=true when every
// entry already has at least targetTTL ledgers of life left (fee 0).
func (d *Deployer) SimulateExtendTTL(ctx context.Context, keys []xdr.LedgerKey, targetTTL uint32) (fee int64, atTarget bool, err error) {
	if len(keys) == 0 {
		return 0, false, errors.New("no ledger keys to extend")
	}
	maxTTL, err := d.MaxEntryTTL(ctx)
	if err != nil {
		return 0, false, err
	}
	if targetTTL >= maxTTL {
		return 0, false, fmt.Errorf("target TTL %d must stay below the network maximum %d", targetTTL, maxTTL)
	}
	atTarget, err = d.entriesAtTTL(ctx, keys, targetTTL)
	if err != nil {
		return 0, false, err
	}
	if atTarget {
		return 0, true, nil
	}
	_, sim, err := d.simulateExtend(ctx, keys, targetTTL, time.Now().Add(d.txnTimeBound))
	if err != nil {
		return 0, false, err
	}
	if sim.RestorePreamble != nil {
		return 0, false, errors.New("ledger entries are archived; restore them before extending")
	}
	return sim.MinResourceFee, false, nil
}

// extendTTL submits one ExtendFootprintTtl transaction that extends keys to
// extendTo ledgers from the current ledger, restoring archived entries first
// when auto-restore is enabled, and returns each key's live-until ledger.
func (d *Deployer) extendTTL(ctx context.Context, keys []xdr.LedgerKey, extendTo uint32) ([]uint32, error) {
	// This is a write path: hold the submission lock for the whole cycle
	// (sequence fetch inside simulateExtend through confirmation), like every
	// other write on this account.
	d.submitMu.Lock()
	defer d.submitMu.Unlock()

	deadline := time.Now().Add(d.txnTimeBound)
	seq, sim, err := d.simulateExtend(ctx, keys, extendTo, deadline)
	if err != nil {
		return nil, err
	}
	if sim.RestorePreamble != nil {
		if !d.autoRestore {
			return nil, errors.New("ledger entries are archived and auto-restore is disabled; restore them before extending")
		}
		if err := d.restoreFootprint(ctx, *sim.RestorePreamble); err != nil {
			return nil, fmt.Errorf("failed to restore archived ledger entries: %w", err)
		}
		deadline = time.Now().Add(d.txnTimeBound)
		if seq, sim, err = d.simulateExtend(ctx, keys, extendTo, deadline); err != nil {
			return nil, err
		}
		if sim.RestorePreamble != nil {
			return nil, errors.New("simulation after restore still requires another restore: unexpected second RestorePreamble")
		}
	}

	var sorobanData xdr.SorobanTransactionData
	if err := xdr.SafeUnmarshalBase64(sim.TransactionDataXDR, &sorobanData); err != nil {
		return nil, fmt.Errorf("failed to decode extend soroban data: %w", err)
	}
	sorobanData.ResourceFee += xdr.Int64(d.resourceFeeBump(sim.MinResourceFee))
	// A regular Soroban transaction cannot declare a fee above uint32; only
	// fee-bump transactions get the int64 range. Reject the extension here
	// with the remedy instead of failing opaquely at submit time.
	if int64(sorobanData.ResourceFee)+int64(txnbuild.MinBaseFee) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: extend fee %d stroops; lower the target TTL, extend fewer entries per transaction, or use ExtendTTLToChunked",
			ErrExtendOverCap, int64(sorobanData.ResourceFee)+int64(txnbuild.MinBaseFee))
	}
	tx, err := d.buildExtendTransaction(seq, extendTo, sorobanData, deadline)
	if err != nil {
		return nil, err
	}

	_, txHash, err := d.signSubmitAndWait(ctx, tx, deadline, "extend ")
	if err != nil {
		return nil, fmt.Errorf("extend transaction failed: %w", err)
	}
	d.logSubmittedTx(txHash, "op", "extend TTL")
	return d.liveUntilLedgers(ctx, keys)
}

// entriesAtTTL reports whether every key's entry has at least ttl ledgers of
// life left, relative to the latest closed ledger.
func (d *Deployer) entriesAtTTL(ctx context.Context, keys []xdr.LedgerKey, ttl uint32) (bool, error) {
	_, remaining, err := d.remainingTTLs(ctx, keys)
	if err != nil {
		return false, err
	}
	return remaining >= int64(ttl), nil
}

// remainingTTLs reports each key's live-until ledger, in key order, and the
// fewest ledgers of life left among them relative to the latest closed ledger
// (0 for entries at or past their expiry).
func (d *Deployer) remainingTTLs(ctx context.Context, keys []xdr.LedgerKey) ([]uint32, int64, error) {
	latest, err := d.rpcClient.GetLatestLedger(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to get latest ledger: %w", err)
	}
	liveUntil, err := d.liveUntilLedgers(ctx, keys)
	if err != nil {
		return nil, 0, err
	}
	remaining := int64(liveUntil[0]) - int64(latest.Sequence)
	for _, lu := range liveUntil[1:] {
		if r := int64(lu) - int64(latest.Sequence); r < remaining {
			remaining = r
		}
	}
	if remaining < 0 {
		remaining = 0
	}
	return liveUntil, remaining, nil
}

// simulateExtend simulates a draft ExtendFootprintTtl transaction with keys as
// its read-only footprint, returning the source sequence it was built on and
// the simulation (which carries the real resources and fee).
func (d *Deployer) simulateExtend(ctx context.Context, keys []xdr.LedgerKey, extendTo uint32, deadline time.Time) (int64, protocolrpc.SimulateTransactionResponse, error) {
	var none protocolrpc.SimulateTransactionResponse
	source, err := d.getSourceAccount(ctx)
	if err != nil {
		return 0, none, fmt.Errorf("failed to get source account: %w", err)
	}
	draft, err := d.buildExtendTransaction(source.Sequence, extendTo, xdr.SorobanTransactionData{
		Resources: xdr.SorobanResources{Footprint: xdr.LedgerFootprint{ReadOnly: keys}},
	}, deadline)
	if err != nil {
		return 0, none, err
	}
	draftXDR, err := draft.Base64()
	if err != nil {
		return 0, none, fmt.Errorf("failed to get extend transaction XDR: %w", err)
	}
	sim, err := d.rpcClient.SimulateTransaction(ctx, protocolrpc.SimulateTransactionRequest{Transaction: draftXDR})
	if err != nil {
		return 0, none, fmt.Errorf("extend simulation failed: %w", err)
	}
	if sim.Error != "" {
		return 0, none, fmt.Errorf("extend simulation error: %s", sim.Error)
	}
	return source.Sequence, sim, nil
}

func (d *Deployer) buildExtendTransaction(seq int64, extendTo uint32, data xdr.SorobanTransactionData, deadline time.Time) (*txnbuild.Transaction, error) {
	tx, err := txnbuild.NewTransaction(txnbuild.TransactionParams{
		SourceAccount:        &txnbuild.SimpleAccount{AccountID: d.signer.Address(), Sequence: seq},
		IncrementSequenceNum: true,
		Operations: []txnbuild.Operation{&txnbuild.ExtendFootprintTtl{
			ExtendTo:      extendTo,
			SourceAccount: d.signer.Address(),
			Ext:           xdr.TransactionExt{V: 1, SorobanData: &data},
		}},
		// Same rule as assembleTransaction: the resource fee is paid via
		// SorobanData.ResourceFee; BaseFee stays at the inclusion minimum.
		BaseFee:       txnbuild.MinBaseFee,
		Preconditions: txnbuild.Preconditions{TimeBounds: txnbuild.NewTimebounds(0, deadline.Unix())},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to build extend transaction: %w", err)
	}
	return tx, nil
}

// MaxEntryTTL reads the network's maximum entry TTL from its state archival settings.
func (d *Deployer) MaxEntryTTL(ctx context.Context) (uint32, error) {
	data, err := d.fetchLedgerEntry(ctx, xdr.LedgerKey{
		Type:          xdr.LedgerEntryTypeConfigSetting,
		ConfigSetting: &xdr.LedgerKeyConfigSetting{ConfigSettingId: xdr.ConfigSettingIdConfigSettingStateArchival},
	})
	if err != nil {
		return 0, fmt.Errorf("fetch state archival settings: %w", err)
	}
	cs, ok := data.GetConfigSetting()
	if !ok || cs.StateArchivalSettings == nil {
		return 0, errors.New("state archival settings missing from config setting entry")
	}
	return uint32(cs.StateArchivalSettings.MaxEntryTtl), nil
}

func (d *Deployer) liveUntilLedgers(ctx context.Context, keys []xdr.LedgerKey) ([]uint32, error) {
	keyXDRs := make([]string, len(keys))
	for i, k := range keys {
		s, err := k.MarshalBinaryBase64()
		if err != nil {
			return nil, fmt.Errorf("failed to marshal ledger key: %w", err)
		}
		keyXDRs[i] = s
	}
	resp, err := d.rpcClient.GetLedgerEntries(ctx, protocolrpc.GetLedgerEntriesRequest{Keys: keyXDRs})
	if err != nil {
		return nil, fmt.Errorf("read back TTLs: %w", err)
	}
	byKey := make(map[string]uint32, len(resp.Entries))
	for _, e := range resp.Entries {
		if e.LiveUntilLedgerSeq != nil {
			byKey[e.KeyXDR] = *e.LiveUntilLedgerSeq
		}
	}
	out := make([]uint32, len(keys))
	for i, k := range keyXDRs {
		ttl, ok := byKey[k]
		if !ok {
			return nil, fmt.Errorf("ledger entry %s not found after extend", k)
		}
		out[i] = ttl
	}
	return out, nil
}

// ErrLedgerEntryNotFound reports a ledger key with no live entry on chain.
var ErrLedgerEntryNotFound = errors.New("ledger entry not found")

func (d *Deployer) fetchLedgerEntry(ctx context.Context, key xdr.LedgerKey) (xdr.LedgerEntryData, error) {
	keyXDR, err := key.MarshalBinaryBase64()
	if err != nil {
		return xdr.LedgerEntryData{}, fmt.Errorf("failed to marshal ledger key: %w", err)
	}
	resp, err := d.rpcClient.GetLedgerEntries(ctx, protocolrpc.GetLedgerEntriesRequest{Keys: []string{keyXDR}})
	if err != nil {
		return xdr.LedgerEntryData{}, err
	}
	if len(resp.Entries) == 0 {
		return xdr.LedgerEntryData{}, ErrLedgerEntryNotFound
	}
	entryXDR, ok := getLedgerEntryXDR(resp.Entries[0])
	if !ok {
		return xdr.LedgerEntryData{}, errors.New("ledger entry has no data")
	}
	var data xdr.LedgerEntryData
	if err := xdr.SafeUnmarshalBase64(entryXDR, &data); err != nil {
		return xdr.LedgerEntryData{}, fmt.Errorf("failed to decode ledger entry: %w", err)
	}
	return data, nil
}
