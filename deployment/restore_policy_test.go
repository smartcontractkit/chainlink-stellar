package deployment

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	protocolrpc "github.com/stellar/go-stellar-sdk/protocols/rpc"
	"github.com/stellar/go-stellar-sdk/strkey"
	"github.com/stellar/go-stellar-sdk/xdr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-stellar/bindings"
)

func contractDataKey(t *testing.T, contract string, sym string) xdr.LedgerKey {
	t.Helper()
	raw, err := strkey.Decode(strkey.VersionByteContract, contract)
	require.NoError(t, err)
	var id xdr.ContractId
	copy(id[:], raw)
	s := xdr.ScSymbol(sym)
	return xdr.LedgerKey{
		Type: xdr.LedgerEntryTypeContractData,
		ContractData: &xdr.LedgerKeyContractData{
			Contract:   xdr.ScAddress{Type: xdr.ScAddressTypeScAddressTypeContract, ContractId: &id},
			Key:        xdr.ScVal{Type: xdr.ScValTypeScvSymbol, Sym: &s},
			Durability: xdr.ContractDataDurabilityPersistent,
		},
	}
}

func contractCodeKey(hash xdr.Hash) xdr.LedgerKey {
	return xdr.LedgerKey{Type: xdr.LedgerEntryTypeContractCode, ContractCode: &xdr.LedgerKeyContractCode{Hash: hash}}
}

func restorePreambleFor(t *testing.T, fee int64, keys ...xdr.LedgerKey) *protocolrpc.RestorePreamble {
	t.Helper()
	b64, err := xdr.MarshalBase64(xdr.SorobanTransactionData{
		Resources: xdr.SorobanResources{Footprint: xdr.LedgerFootprint{ReadWrite: keys}},
	})
	require.NoError(t, err)
	return &protocolrpc.RestorePreamble{TransactionDataXDR: b64, MinResourceFee: fee}
}

// invokeDataWithArchived builds invocation soroban data whose read-write
// footprint is rw, marking the entries at archived as restored in-invocation.
func invokeDataWithArchived(t *testing.T, rw []xdr.LedgerKey, archived ...uint32) string {
	t.Helper()
	data := xdr.SorobanTransactionData{
		Resources:   xdr.SorobanResources{Footprint: xdr.LedgerFootprint{ReadWrite: rw}},
		ResourceFee: 100_000,
	}
	if len(archived) > 0 {
		idx := make([]xdr.Uint32, len(archived))
		for i, a := range archived {
			idx[i] = xdr.Uint32(a)
		}
		data.Ext = xdr.SorobanTransactionDataExt{V: 1, ResourceExt: &xdr.SorobanResourcesExtV0{ArchivedSorobanEntries: idx}}
	}
	b64, err := xdr.MarshalBase64(data)
	require.NoError(t, err)
	return b64
}

// restoreOpFootprint returns the read-write footprint of req's transaction if
// it is a RestoreFootprint, and ok=false for any other transaction.
func restoreOpFootprint(t *testing.T, req protocolrpc.SimulateTransactionRequest) ([]xdr.LedgerKey, bool) {
	t.Helper()
	var env xdr.TransactionEnvelope
	require.NoError(t, xdr.SafeUnmarshalBase64(req.Transaction, &env))
	ops := env.Operations()
	if len(ops) != 1 || ops[0].Body.Type != xdr.OperationTypeRestoreFootprint {
		return nil, false
	}
	data, ok := env.V1.Tx.Ext.GetSorobanData()
	require.True(t, ok)
	return data.Resources.Footprint.ReadWrite, true
}

// instanceEntryFn answers GetLedgerEntries with a Wasm instance executing wasmHash.
func instanceEntryFn(t *testing.T, wasmHash xdr.Hash) func(context.Context, protocolrpc.GetLedgerEntriesRequest) (protocolrpc.GetLedgerEntriesResponse, error) {
	t.Helper()
	return func(context.Context, protocolrpc.GetLedgerEntriesRequest) (protocolrpc.GetLedgerEntriesResponse, error) {
		h := wasmHash
		var id xdr.ContractId
		b64, err := xdr.MarshalBase64(xdr.LedgerEntryData{
			Type: xdr.LedgerEntryTypeContractData,
			ContractData: &xdr.ContractDataEntry{
				Contract:   xdr.ScAddress{Type: xdr.ScAddressTypeScAddressTypeContract, ContractId: &id},
				Key:        xdr.ScVal{Type: xdr.ScValTypeScvLedgerKeyContractInstance},
				Durability: xdr.ContractDataDurabilityPersistent,
				Val: xdr.ScVal{
					Type: xdr.ScValTypeScvContractInstance,
					Instance: &xdr.ScContractInstance{
						Executable: xdr.ContractExecutable{Type: xdr.ContractExecutableTypeContractExecutableWasm, WasmHash: &h},
					},
				},
			},
		})
		require.NoError(t, err)
		return protocolrpc.GetLedgerEntriesResponse{Entries: []protocolrpc.LedgerEntryResult{{DataXDR: b64}}}, nil
	}
}

func TestArchivedKeys(t *testing.T) {
	a, b, c := randomContractID(t), randomContractID(t), randomContractID(t)
	ka, kb, kc := contractDataKey(t, a, "k"), contractDataKey(t, b, "k"), contractDataKey(t, c, "k")

	t.Run("none", func(t *testing.T) {
		keys, err := archivedKeys(protocolrpc.SimulateTransactionResponse{TransactionDataXDR: invokeDataWithArchived(t, []xdr.LedgerKey{ka})})
		require.NoError(t, err)
		assert.Empty(t, keys)
	})
	t.Run("in-invocation entries and preamble, deduplicated", func(t *testing.T) {
		keys, err := archivedKeys(protocolrpc.SimulateTransactionResponse{
			TransactionDataXDR: invokeDataWithArchived(t, []xdr.LedgerKey{ka, kb, kc}, 0, 2),
			RestorePreamble:    restorePreambleFor(t, 1, kc),
		})
		require.NoError(t, err)
		assert.ElementsMatch(t, []xdr.LedgerKey{ka, kc}, keys)
	})
	t.Run("index outside footprint", func(t *testing.T) {
		_, err := archivedKeys(protocolrpc.SimulateTransactionResponse{TransactionDataXDR: invokeDataWithArchived(t, []xdr.LedgerKey{ka}, 1)})
		require.Error(t, err)
	})
}

func TestScreenArchivedKeys(t *testing.T) {
	trusted := randomContractID(t)
	other := randomContractID(t)
	trustedWasm, otherWasm := xdr.Hash{0x01}, xdr.Hash{0x02}

	noLookup := func(t *testing.T) func(context.Context, protocolrpc.GetLedgerEntriesRequest) (protocolrpc.GetLedgerEntriesResponse, error) {
		return func(context.Context, protocolrpc.GetLedgerEntriesRequest) (protocolrpc.GetLedgerEntriesResponse, error) {
			t.Fatal("unexpected ledger lookup")
			return protocolrpc.GetLedgerEntriesResponse{}, nil
		}
	}

	cases := []struct {
		name       string
		maxFee     int64
		keys       func(t *testing.T) []xdr.LedgerKey
		ledgerFn   func(t *testing.T) func(context.Context, protocolrpc.GetLedgerEntriesRequest) (protocolrpc.GetLedgerEntriesResponse, error)
		restoreFee int64 // simulated untrusted restore fee; 0 means simulation must not happen
		wantReject bool
		wantErr    bool
	}{
		{
			name:     "trusted storage",
			keys:     func(t *testing.T) []xdr.LedgerKey { return []xdr.LedgerKey{contractDataKey(t, trusted, "k")} },
			ledgerFn: noLookup,
		},
		{
			name: "untrusted storage rejected unpriced at zero limit",
			keys: func(t *testing.T) []xdr.LedgerKey {
				return []xdr.LedgerKey{contractDataKey(t, trusted, "k"), contractDataKey(t, other, "k")}
			},
			ledgerFn:   noLookup,
			wantReject: true,
		},
		{
			name:       "untrusted storage within limit",
			maxFee:     10_000,
			keys:       func(t *testing.T) []xdr.LedgerKey { return []xdr.LedgerKey{contractDataKey(t, other, "k")} },
			restoreFee: 10_000,
		},
		{
			name:       "untrusted storage above limit",
			maxFee:     10_000,
			keys:       func(t *testing.T) []xdr.LedgerKey { return []xdr.LedgerKey{contractDataKey(t, other, "k")} },
			restoreFee: 10_001,
			wantReject: true,
		},
		{
			name: "trusted contract's wasm",
			keys: func(t *testing.T) []xdr.LedgerKey { return []xdr.LedgerKey{contractCodeKey(trustedWasm)} },
			ledgerFn: func(t *testing.T) func(context.Context, protocolrpc.GetLedgerEntriesRequest) (protocolrpc.GetLedgerEntriesResponse, error) {
				return instanceEntryFn(t, trustedWasm)
			},
		},
		{
			name: "other wasm",
			keys: func(t *testing.T) []xdr.LedgerKey { return []xdr.LedgerKey{contractCodeKey(otherWasm)} },
			ledgerFn: func(t *testing.T) func(context.Context, protocolrpc.GetLedgerEntriesRequest) (protocolrpc.GetLedgerEntriesResponse, error) {
				return instanceEntryFn(t, trustedWasm)
			},
			wantReject: true,
		},
		{
			name: "wasm lookup failure stays retryable",
			keys: func(t *testing.T) []xdr.LedgerKey { return []xdr.LedgerKey{contractCodeKey(trustedWasm)} },
			ledgerFn: func(t *testing.T) func(context.Context, protocolrpc.GetLedgerEntriesRequest) (protocolrpc.GetLedgerEntriesResponse, error) {
				return func(context.Context, protocolrpc.GetLedgerEntriesRequest) (protocolrpc.GetLedgerEntriesResponse, error) {
					return protocolrpc.GetLedgerEntriesResponse{}, errors.New("rpc down")
				}
			},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var sims atomic.Int32
			m := &mockRPC{
				SimulateTransactionFn: func(_ context.Context, req protocolrpc.SimulateTransactionRequest) (protocolrpc.SimulateTransactionResponse, error) {
					sims.Add(1)
					_, ok := restoreOpFootprint(t, req)
					require.True(t, ok, "only restore transactions are simulated")
					return protocolrpc.SimulateTransactionResponse{TransactionDataXDR: testSorobanDataB64(t), MinResourceFee: tc.restoreFee}, nil
				},
			}
			d := newTestDeployer(t, m)
			if tc.ledgerFn != nil {
				m.GetLedgerEntriesFn = tc.ledgerFn(t)
			}
			if tc.restoreFee > 0 {
				// Pricing needs the source account.
				seq := testInitialSeq
				m.GetLedgerEntriesFn = mockAccountLedgerEntry(t, d.signer.Address(), &seq)
			}

			policy := RestorePolicy{TrustedContracts: []string{trusted}, MaxUntrustedResourceFee: tc.maxFee}
			err := d.screenArchivedKeys(context.Background(), policy, tc.keys(t))

			var rej *UntrustedRestoreError
			switch {
			case tc.wantReject:
				require.ErrorAs(t, err, &rej)
				assert.ErrorIs(t, err, bindings.ErrExternalArchivedBlocked)
			case tc.wantErr:
				require.Error(t, err)
				assert.NotErrorIs(t, err, bindings.ErrExternalArchivedBlocked)
			default:
				require.NoError(t, err)
			}
			if tc.restoreFee == 0 {
				assert.Zero(t, sims.Load(), "a zero limit rejects without pricing")
			}
		})
	}
}

// Trusted entries the invocation would restore itself are restored in a
// standalone transaction first, so the invocation carries no restore cost.
func TestBuildAndSubmitTransaction_PolicyRestoresTrustedFirst(t *testing.T) {
	trusted := randomContractID(t)
	key := contractDataKey(t, trusted, "k")

	var invokeSims, restoreSims, sends atomic.Int32
	var restored []xdr.LedgerKey
	seq := testInitialSeq
	m := &mockRPC{
		SimulateTransactionFn: func(_ context.Context, req protocolrpc.SimulateTransactionRequest) (protocolrpc.SimulateTransactionResponse, error) {
			if fp, ok := restoreOpFootprint(t, req); ok {
				restoreSims.Add(1)
				restored = fp
				return protocolrpc.SimulateTransactionResponse{TransactionDataXDR: testSorobanDataB64(t), MinResourceFee: 20_000}, nil
			}
			if invokeSims.Add(1) == 1 {
				return protocolrpc.SimulateTransactionResponse{TransactionDataXDR: invokeDataWithArchived(t, []xdr.LedgerKey{key}, 0), MinResourceFee: 100_000}, nil
			}
			return protocolrpc.SimulateTransactionResponse{TransactionDataXDR: invokeDataWithArchived(t, []xdr.LedgerKey{key}), MinResourceFee: 100_000}, nil
		},
		SendTransactionFn: func(context.Context, protocolrpc.SendTransactionRequest) (protocolrpc.SendTransactionResponse, error) {
			sends.Add(1)
			return protocolrpc.SendTransactionResponse{Status: "PENDING", Hash: "h"}, nil
		},
		GetTransactionFn: func(context.Context, protocolrpc.GetTransactionRequest) (protocolrpc.GetTransactionResponse, error) {
			seq++
			return successGetTxResponse(t), nil
		},
	}
	d := newTestDeployer(t, m)
	m.GetLedgerEntriesFn = mockAccountLedgerEntry(t, d.signer.Address(), &seq)
	src, err := d.getSourceAccount(context.Background())
	require.NoError(t, err)

	ctx := ContextWithRestorePolicy(context.Background(), RestorePolicy{TrustedContracts: []string{trusted}})
	_, _, err = d.buildAndSubmitTransaction(ctx, src, testInvokeOp(d.signer.Address()))
	require.NoError(t, err)

	assert.EqualValues(t, 1, restoreSims.Load())
	assert.Equal(t, []xdr.LedgerKey{key}, restored)
	assert.EqualValues(t, 2, invokeSims.Load(), "re-simulated after restore")
	assert.EqualValues(t, 2, sends.Load(), "restore, then invoke")
}

func TestBuildAndSubmitTransaction_PolicyRejectsUntrusted(t *testing.T) {
	trusted, other := randomContractID(t), randomContractID(t)
	rw := []xdr.LedgerKey{contractDataKey(t, trusted, "k"), contractDataKey(t, other, "k")}

	cases := map[string]protocolrpc.SimulateTransactionResponse{
		"in-invocation restore": {TransactionDataXDR: invokeDataWithArchived(t, rw, 0, 1), MinResourceFee: 100_000},
		"restore preamble": {
			TransactionDataXDR: invokeDataWithArchived(t, rw),
			MinResourceFee:     100_000,
			RestorePreamble:    restorePreambleFor(t, 50_000, rw[1]),
		},
	}
	for name, resp := range cases {
		t.Run(name, func(t *testing.T) {
			var sims, sends atomic.Int32
			m := &mockRPC{
				SimulateTransactionFn: func(context.Context, protocolrpc.SimulateTransactionRequest) (protocolrpc.SimulateTransactionResponse, error) {
					sims.Add(1)
					return resp, nil
				},
				SendTransactionFn: func(context.Context, protocolrpc.SendTransactionRequest) (protocolrpc.SendTransactionResponse, error) {
					sends.Add(1)
					return protocolrpc.SendTransactionResponse{Status: "PENDING", Hash: "h"}, nil
				},
			}
			d := newTestDeployer(t, m)
			src, err := d.getSourceAccount(context.Background())
			require.NoError(t, err)

			ctx := ContextWithRestorePolicy(context.Background(), RestorePolicy{TrustedContracts: []string{trusted}})
			_, _, err = d.buildAndSubmitTransaction(ctx, src, testInvokeOp(d.signer.Address()))

			var rej *UntrustedRestoreError
			require.ErrorAs(t, err, &rej)
			assert.Equal(t, []string{other}, rej.Owners)
			assert.EqualValues(t, 1, sims.Load(), "rejection is terminal, not retried")
			assert.Zero(t, sends.Load(), "nothing may be submitted")
		})
	}
}

func TestBuildAndSubmitTransaction_PolicyStillArchivedAfterRestore(t *testing.T) {
	trusted := randomContractID(t)
	key := contractDataKey(t, trusted, "k")
	seq := testInitialSeq
	m := &mockRPC{
		SimulateTransactionFn: func(_ context.Context, req protocolrpc.SimulateTransactionRequest) (protocolrpc.SimulateTransactionResponse, error) {
			if _, ok := restoreOpFootprint(t, req); ok {
				return protocolrpc.SimulateTransactionResponse{TransactionDataXDR: testSorobanDataB64(t), MinResourceFee: 20_000}, nil
			}
			return protocolrpc.SimulateTransactionResponse{TransactionDataXDR: invokeDataWithArchived(t, []xdr.LedgerKey{key}, 0), MinResourceFee: 100_000}, nil
		},
		SendTransactionFn: func(context.Context, protocolrpc.SendTransactionRequest) (protocolrpc.SendTransactionResponse, error) {
			return protocolrpc.SendTransactionResponse{Status: "PENDING", Hash: "h"}, nil
		},
		GetTransactionFn: func(context.Context, protocolrpc.GetTransactionRequest) (protocolrpc.GetTransactionResponse, error) {
			seq++
			return successGetTxResponse(t), nil
		},
	}
	d := newTestDeployer(t, m)
	m.GetLedgerEntriesFn = mockAccountLedgerEntry(t, d.signer.Address(), &seq)
	src, err := d.getSourceAccount(context.Background())
	require.NoError(t, err)

	ctx := ContextWithRestorePolicy(context.Background(), RestorePolicy{TrustedContracts: []string{trusted}})
	_, _, err = d.buildAndSubmitTransaction(ctx, src, testInvokeOp(d.signer.Address()))
	require.ErrorContains(t, err, "still reports 1 archived entries")
	assert.NotErrorIs(t, err, bindings.ErrExternalArchivedBlocked)
}

func TestSimulateContract_PolicyRejectsUntrustedPreamble(t *testing.T) {
	other := randomContractID(t)
	var sends atomic.Int32
	m := &mockRPC{
		SimulateTransactionFn: func(context.Context, protocolrpc.SimulateTransactionRequest) (protocolrpc.SimulateTransactionResponse, error) {
			return protocolrpc.SimulateTransactionResponse{RestorePreamble: restorePreambleFor(t, 50_000, contractDataKey(t, other, "k"))}, nil
		},
		SendTransactionFn: func(context.Context, protocolrpc.SendTransactionRequest) (protocolrpc.SendTransactionResponse, error) {
			sends.Add(1)
			return protocolrpc.SendTransactionResponse{Status: "PENDING", Hash: "h"}, nil
		},
	}
	d := newTestDeployer(t, m)

	ctx := ContextWithRestorePolicy(context.Background(), RestorePolicy{TrustedContracts: []string{randomContractID(t)}})
	_, err := d.SimulateContract(ctx, randomContractID(t), "get_value", nil)
	assert.ErrorIs(t, err, bindings.ErrExternalArchivedBlocked)
	assert.Zero(t, sends.Load())
}
