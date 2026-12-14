package deployment

import (
	"context"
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
