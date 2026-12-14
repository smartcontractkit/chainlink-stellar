package deployment

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	protocolrpc "github.com/stellar/go-stellar-sdk/protocols/rpc"
	"github.com/stellar/go-stellar-sdk/xdr"
	"github.com/stretchr/testify/require"
)

// trappedResultXDR is the txFAILED shape a ledger produces when execution
// touches a key outside the declared footprint.
func trappedResultXDR(t *testing.T) string {
	t.Helper()
	b64, err := xdr.MarshalBase64(xdr.TransactionResult{
		FeeCharged: 100,
		Result: xdr.TransactionResultResult{
			Code: xdr.TransactionResultCodeTxFailed,
			Results: &[]xdr.OperationResult{
				{
					Code: xdr.OperationResultCodeOpInner,
					Tr: &xdr.OperationResultTr{
						Type: xdr.OperationTypeInvokeHostFunction,
						InvokeHostFunctionResult: &xdr.InvokeHostFunctionResult{
							Code: xdr.InvokeHostFunctionResultCodeInvokeHostFunctionTrapped,
						},
					},
				},
			},
		},
	})
	require.NoError(t, err)
	return b64
}

func TestWaitForTransaction_IncludedFailureIsTransactionFailed(t *testing.T) {
	t.Parallel()

	mock := &mockRPC{
		GetTransactionFn: func(_ context.Context, _ protocolrpc.GetTransactionRequest) (protocolrpc.GetTransactionResponse, error) {
			return protocolrpc.GetTransactionResponse{
				TransactionDetails: protocolrpc.TransactionDetails{
					Status:    "FAILED",
					ResultXDR: trappedResultXDR(t),
				},
			}, nil
		},
	}
	d := newTestDeployer(t, mock)

	_, err := d.waitForTransaction(context.Background(), "hash", time.Now().Add(time.Minute))
	require.ErrorIs(t, err, ErrTransactionFailed)
}

func TestResourceLimitExceededError_IsTransactionFailed(t *testing.T) {
	t.Parallel()

	err := &resourceLimitExceededError{hash: "hash", resultXDR: "xdr"}
	require.ErrorIs(t, err, ErrTransactionFailed)
}

// A paid resource-limit failure followed by a free simulation failure must
// still surface as ErrTransactionFailed, or the transmitter's per-message
// count never sees the paid attempt.
func TestBuildAndSubmitTransaction_PaidFailureSurvivesSimulationError(t *testing.T) {
	t.Parallel()

	var sims atomic.Int32
	seq := testInitialSeq
	mock := &mockRPC{
		SimulateTransactionFn: func(_ context.Context, _ protocolrpc.SimulateTransactionRequest) (protocolrpc.SimulateTransactionResponse, error) {
			if sims.Add(1) > 1 {
				return protocolrpc.SimulateTransactionResponse{}, errors.New("rpc unavailable")
			}
			dataXDR, err := xdr.MarshalBase64(xdr.SorobanTransactionData{
				Resources:   xdr.SorobanResources{Instructions: 22_000_000},
				ResourceFee: 1_000_000,
			})
			require.NoError(t, err)
			return protocolrpc.SimulateTransactionResponse{
				TransactionDataXDR: dataXDR,
				MinResourceFee:     1_000_000,
			}, nil
		},
		SendTransactionFn: func(_ context.Context, _ protocolrpc.SendTransactionRequest) (protocolrpc.SendTransactionResponse, error) {
			return protocolrpc.SendTransactionResponse{Status: "PENDING", Hash: "hash-1"}, nil
		},
		GetTransactionFn: func(_ context.Context, _ protocolrpc.GetTransactionRequest) (protocolrpc.GetTransactionResponse, error) {
			return protocolrpc.GetTransactionResponse{
				TransactionDetails: protocolrpc.TransactionDetails{
					Status:    "FAILED",
					ResultXDR: resourceLimitExceededResultXDRs[0],
				},
			}, nil
		},
		GetLedgerEntriesFn: func(_ context.Context, req protocolrpc.GetLedgerEntriesRequest) (protocolrpc.GetLedgerEntriesResponse, error) {
			return networkCapsLedgerEntries(t, req, &seq), nil
		},
	}

	d := newTestDeployer(t, mock)
	op := testInvokeOp(d.signer.Address())
	src, err := d.getSourceAccount(context.Background())
	require.NoError(t, err)

	_, _, err = d.buildAndSubmitTransaction(context.Background(), src, op)
	require.Error(t, err)
	require.ErrorIs(t, err, ErrTransactionFailed)
	require.Contains(t, err.Error(), "simulation failed")
}

// The retry's account fetch is a different exit from a failed simulation;
// it must carry the paid failure too.
func TestBuildAndSubmitTransaction_PaidFailureSurvivesAccountFetchError(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	seq := testInitialSeq
	mock := &mockRPC{
		SimulateTransactionFn: func(_ context.Context, _ protocolrpc.SimulateTransactionRequest) (protocolrpc.SimulateTransactionResponse, error) {
			dataXDR, err := xdr.MarshalBase64(xdr.SorobanTransactionData{
				Resources:   xdr.SorobanResources{Instructions: 22_000_000},
				ResourceFee: 1_000_000,
			})
			require.NoError(t, err)
			return protocolrpc.SimulateTransactionResponse{
				TransactionDataXDR: dataXDR,
				MinResourceFee:     1_000_000,
			}, nil
		},
		SendTransactionFn: func(_ context.Context, _ protocolrpc.SendTransactionRequest) (protocolrpc.SendTransactionResponse, error) {
			return protocolrpc.SendTransactionResponse{Status: "PENDING", Hash: "hash-1"}, nil
		},
		GetTransactionFn: func(_ context.Context, _ protocolrpc.GetTransactionRequest) (protocolrpc.GetTransactionResponse, error) {
			cancel()
			return protocolrpc.GetTransactionResponse{
				TransactionDetails: protocolrpc.TransactionDetails{
					Status:    "FAILED",
					ResultXDR: resourceLimitExceededResultXDRs[0],
				},
			}, nil
		},
		GetLedgerEntriesFn: func(c context.Context, req protocolrpc.GetLedgerEntriesRequest) (protocolrpc.GetLedgerEntriesResponse, error) {
			if err := c.Err(); err != nil {
				return protocolrpc.GetLedgerEntriesResponse{}, err
			}
			return networkCapsLedgerEntries(t, req, &seq), nil
		},
	}

	d := newTestDeployer(t, mock)
	op := testInvokeOp(d.signer.Address())
	src, err := d.getSourceAccount(ctx)
	require.NoError(t, err)

	_, _, err = d.buildAndSubmitTransaction(ctx, src, op)
	require.Error(t, err)
	require.ErrorIs(t, err, ErrTransactionFailed)
	require.Contains(t, err.Error(), "failed to get source account for retry")
}
