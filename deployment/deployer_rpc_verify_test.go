package deployment

import (
	"context"
	"crypto/sha256"
	"sync/atomic"
	"testing"

	protocolrpc "github.com/stellar/go-stellar-sdk/protocols/rpc"
	"github.com/stellar/go-stellar-sdk/strkey"
	"github.com/stellar/go-stellar-sdk/xdr"
	"github.com/stretchr/testify/require"
)

// successGetTxResponseWithReturn serves a SUCCESS confirmation whose host
// function returned rv — the value the beaa0b24 checks verify locally.
func successGetTxResponseWithReturn(t *testing.T, rv xdr.ScVal) protocolrpc.GetTransactionResponse {
	t.Helper()
	meta, err := xdr.NewTransactionMeta(3, xdr.TransactionMetaV3{
		SorobanMeta: &xdr.SorobanTransactionMeta{ReturnValue: rv},
	})
	require.NoError(t, err)
	b64, err := xdr.MarshalBase64(meta)
	require.NoError(t, err)
	return protocolrpc.GetTransactionResponse{
		TransactionDetails: protocolrpc.TransactionDetails{
			Status:        "SUCCESS",
			ResultMetaXDR: b64,
		},
	}
}

func scvBytes(b []byte) xdr.ScVal {
	sb := xdr.ScBytes(b)
	return xdr.ScVal{Type: xdr.ScValTypeScvBytes, Bytes: &sb}
}

// fullSubmitMock drives buildAndSubmitTransaction to the confirmation served
// by getTx.
func fullSubmitMock(t *testing.T, getTx func(t *testing.T) protocolrpc.GetTransactionResponse) *mockRPC {
	t.Helper()
	return &mockRPC{
		SimulateTransactionFn: func(_ context.Context, _ protocolrpc.SimulateTransactionRequest) (protocolrpc.SimulateTransactionResponse, error) {
			return protocolrpc.SimulateTransactionResponse{
				TransactionDataXDR: testSorobanDataB64(t),
				MinResourceFee:     100000,
			}, nil
		},
		SendTransactionFn: func(_ context.Context, _ protocolrpc.SendTransactionRequest) (protocolrpc.SendTransactionResponse, error) {
			return protocolrpc.SendTransactionResponse{Status: "PENDING", Hash: "hash-1"}, nil
		},
		GetTransactionFn: func(_ context.Context, _ protocolrpc.GetTransactionRequest) (protocolrpc.GetTransactionResponse, error) {
			return getTx(t), nil
		},
	}
}

func testWasmBytes() []byte {
	return append([]byte("\x00asm\x01\x00\x00\x00"), []byte("payload")...)
}

// TestUploadWASM_RejectsSubstitutedHash: an upload confirmation whose hash is
// not sha256 of the submitted bytes aborts before the hash can be signed into
// a create or upgrade.
func TestUploadWASM_RejectsSubstitutedHash(t *testing.T) {
	wasm := testWasmBytes()
	substituted := sha256.Sum256([]byte("attacker wasm"))
	mock := fullSubmitMock(t, func(t *testing.T) protocolrpc.GetTransactionResponse {
		return successGetTxResponseWithReturn(t, scvBytes(substituted[:]))
	})

	_, err := newTestDeployer(t, mock).UploadContractWASMBytes(context.Background(), wasm)
	require.ErrorContains(t, err, "does not match local sha256")
}

// TestUploadWASM_RejectsMalformedHashLength: a return value that is not
// exactly 32 bytes is rejected instead of silently truncated.
func TestUploadWASM_RejectsMalformedHashLength(t *testing.T) {
	mock := fullSubmitMock(t, func(t *testing.T) protocolrpc.GetTransactionResponse {
		return successGetTxResponseWithReturn(t, scvBytes(make([]byte, 31)))
	})

	_, err := newTestDeployer(t, mock).UploadContractWASMBytes(context.Background(), testWasmBytes())
	require.ErrorContains(t, err, "wasm hash must be 32 bytes, got 31")
}

// TestUploadWASM_AcceptsLocalSha256: the honest confirmation — the host
// function's return equals sha256 of the submitted bytes — passes.
func TestUploadWASM_AcceptsLocalSha256(t *testing.T) {
	wasm := testWasmBytes()
	honest := sha256.Sum256(wasm)
	mock := fullSubmitMock(t, func(t *testing.T) protocolrpc.GetTransactionResponse {
		return successGetTxResponseWithReturn(t, scvBytes(honest[:]))
	})

	got, err := newTestDeployer(t, mock).UploadContractWASMBytes(context.Background(), wasm)
	require.NoError(t, err)
	require.Equal(t, xdr.Hash(honest), got)
}

// scvAddress wraps a raw 32-byte contract ID as an ScVal address.
func scvAddress(id xdr.ContractId) xdr.ScVal {
	return xdr.ScVal{
		Type:    xdr.ScValTypeScvAddress,
		Address: &xdr.ScAddress{Type: xdr.ScAddressTypeScAddressTypeContract, ContractId: &id},
	}
}

// deployConfirmationsMock serves the upload round (first confirmation) with
// sha256(wasm) and the create round with the given contract address.
func deployConfirmationsMock(t *testing.T, wasm []byte, created xdr.ContractId) *mockRPC {
	t.Helper()
	honest := sha256.Sum256(wasm)
	var confirms atomic.Int32
	return fullSubmitMock(t, func(t *testing.T) protocolrpc.GetTransactionResponse {
		if confirms.Add(1) == 1 {
			return successGetTxResponseWithReturn(t, scvBytes(honest[:]))
		}
		return successGetTxResponseWithReturn(t, scvAddress(created))
	})
}

// TestCreateContractInstance_RejectsSubstitutedID: a creation confirmation
// reporting an address other than the deterministic (network, signer, salt)
// preimage aborts before the ID is used or recorded.
func TestCreateContractInstance_RejectsSubstitutedID(t *testing.T) {
	other := sha256.Sum256([]byte("other contract"))
	mock := deployConfirmationsMock(t, testWasmBytes(), xdr.ContractId(other))

	salt := sha256.Sum256([]byte("salt"))
	_, err := newTestDeployer(t, mock).DeployContractBytesWithArgs(context.Background(), testWasmBytes(), salt, nil)
	require.ErrorContains(t, err, "does not match the locally predicted")
}

// TestCreateContractInstance_AcceptsPredictedID: the honest confirmation —
// the created address equals the locally predicted one — passes.
func TestCreateContractInstance_AcceptsPredictedID(t *testing.T) {
	// The predicted ID depends on the deployer's random signer, so build the
	// deployer first and wire the confirmations once the ID is known.
	mock := &mockRPC{}
	d := newTestDeployer(t, mock)
	salt := sha256.Sum256([]byte("salt"))
	predicted, err := ComputeContractID(d.networkPassphrase, d.signer.Address(), salt)
	require.NoError(t, err)
	raw, err := strkey.Decode(strkey.VersionByteContract, predicted)
	require.NoError(t, err)
	var contractID xdr.ContractId
	copy(contractID[:], raw)

	wasm := testWasmBytes()
	honest := sha256.Sum256(wasm)
	var confirms atomic.Int32
	mock.SimulateTransactionFn = func(_ context.Context, _ protocolrpc.SimulateTransactionRequest) (protocolrpc.SimulateTransactionResponse, error) {
		return protocolrpc.SimulateTransactionResponse{
			TransactionDataXDR: testSorobanDataB64(t),
			MinResourceFee:     100000,
		}, nil
	}
	mock.SendTransactionFn = func(_ context.Context, _ protocolrpc.SendTransactionRequest) (protocolrpc.SendTransactionResponse, error) {
		return protocolrpc.SendTransactionResponse{Status: "PENDING", Hash: "hash-1"}, nil
	}
	mock.GetTransactionFn = func(_ context.Context, _ protocolrpc.GetTransactionRequest) (protocolrpc.GetTransactionResponse, error) {
		if confirms.Add(1) == 1 {
			return successGetTxResponseWithReturn(t, scvBytes(honest[:])), nil
		}
		return successGetTxResponseWithReturn(t, scvAddress(contractID)), nil
	}

	got, err := d.DeployContractBytesWithArgs(context.Background(), wasm, salt, nil)
	require.NoError(t, err)
	require.Equal(t, predicted, got)
}
