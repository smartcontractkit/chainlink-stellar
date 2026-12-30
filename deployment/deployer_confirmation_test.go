package deployment

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/creachadair/jrpc2"
	protocolrpc "github.com/stellar/go-stellar-sdk/protocols/rpc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLimitDiagnosticEvents(t *testing.T) {
	events := []string{"event-0", "event-1", "event-2", "event-3", "event-4"}
	assert.Equal(t, []string{"event-2", "event-3", "event-4"}, limitDiagnosticEvents(events))
	assert.Equal(t, events[:defaultMaxDiagnosticEvents], limitDiagnosticEvents(events[:defaultMaxDiagnosticEvents]))
	assert.Empty(t, limitDiagnosticEvents(nil))
}

func TestSimulationErrorLimitsDiagnosticEvents(t *testing.T) {
	mock := &mockRPC{
		SimulateTransactionFn: func(_ context.Context, _ protocolrpc.SimulateTransactionRequest) (protocolrpc.SimulateTransactionResponse, error) {
			return protocolrpc.SimulateTransactionResponse{
				Error:     "contract failed",
				EventsXDR: []string{"event-0", "event-1", "event-2", "event-3", "event-4"},
			}, nil
		},
	}
	d := newTestDeployer(t, mock)
	src, err := d.getSourceAccount(context.Background())
	require.NoError(t, err)

	_, _, err = d.buildSimulateAndSubmitOnce(context.Background(), src, testInvokeOp(d.signer.Address()), 1, false)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "event-0")
	assert.NotContains(t, err.Error(), "event-1")
	assert.Contains(t, err.Error(), "event-2")
	assert.Contains(t, err.Error(), "event-3")
	assert.Contains(t, err.Error(), "event-4")
}

func TestTypedTransactionErrorsLimitDiagnosticEvents(t *testing.T) {
	diagnostics := []string{"event-0", "event-1", "event-2", "event-3", "event-4"}
	errs := map[string]error{
		"resource limit": &resourceLimitExceededError{diagnostics: diagnostics},
		"bad sequence":   &badSeqRejectedError{diagnostics: diagnostics},
	}
	for name, err := range errs {
		t.Run(name, func(t *testing.T) {
			message := err.Error()
			assert.NotContains(t, message, "event-0")
			assert.NotContains(t, message, "event-1")
			assert.Contains(t, message, "event-2")
			assert.Contains(t, message, "event-3")
			assert.Contains(t, message, "event-4")
		})
	}
}

func TestIsNonRetryableTransactionQueryError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "temporary transport error", err: errors.New("temporary network failure"), want: false},
		{name: "temporary internal error", err: &jrpc2.Error{Code: jrpc2.InternalError, Message: "database temporarily unavailable"}, want: false},
		{name: "rate limit remains retryable", err: errors.New("rate limit exceeded"), want: false},
		{name: "XDR length limit", err: &jrpc2.Error{Code: jrpc2.InternalError, Message: "xdr_to_json() failed: couldn't read TransactionMeta: length limit exceeded"}, want: true},
		{name: "XDR depth limit", err: &jrpc2.Error{Code: jrpc2.InternalError, Message: "xdr_to_json() failed: depth limit exceeded"}, want: true},
		{name: "response size budget", err: errors.New("response exceeds configured size budget"), want: true},
		{name: "typed RPC response limit", err: fmt.Errorf("get transaction: %w", &http.MaxBytesError{Limit: 32 << 20}), want: true},
		{name: "RPC response limit flattened into internal error", err: &jrpc2.Error{Code: jrpc2.InternalError, Message: "http: request body too large"}, want: true},
		{name: "HTTP 413", err: errors.New("unexpected HTTP status 413 Request Entity Too Large"), want: true},
		{name: "invalid params", err: &jrpc2.Error{Code: jrpc2.InvalidParams, Message: "invalid hash"}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isNonRetryableTransactionQueryError(tt.err))
		})
	}
}

func TestBuildAndSubmitTransaction_OversizedConfirmationResponseDoesNotRetry(t *testing.T) {
	tests := []struct {
		name    string
		pollErr error
	}{
		{
			name: "XDR conversion limit",
			pollErr: &jrpc2.Error{
				Code:    jrpc2.InternalError,
				Message: "xdr_to_json() failed: couldn't read TransactionMeta: length limit exceeded",
			},
		},
		{
			name: "RPC response body limit",
			pollErr: &jrpc2.Error{
				Code:    jrpc2.InternalError,
				Message: "http: request body too large",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var sends atomic.Int32
			var polls atomic.Int32
			mock := &mockRPC{
				SimulateTransactionFn: func(_ context.Context, _ protocolrpc.SimulateTransactionRequest) (protocolrpc.SimulateTransactionResponse, error) {
					return protocolrpc.SimulateTransactionResponse{
						TransactionDataXDR: testSorobanDataB64(t),
						MinResourceFee:     100000,
					}, nil
				},
				SendTransactionFn: func(_ context.Context, _ protocolrpc.SendTransactionRequest) (protocolrpc.SendTransactionResponse, error) {
					sends.Add(1)
					return protocolrpc.SendTransactionResponse{Status: "PENDING", Hash: "hash-1"}, nil
				},
				GetTransactionFn: func(_ context.Context, req protocolrpc.GetTransactionRequest) (protocolrpc.GetTransactionResponse, error) {
					polls.Add(1)
					assert.Equal(t, protocolrpc.FormatBase64, req.Format)
					return protocolrpc.GetTransactionResponse{}, tt.pollErr
				},
			}
			d := newTestDeployer(t, mock)
			src, err := d.getSourceAccount(context.Background())
			require.NoError(t, err)

			_, _, err = d.buildAndSubmitTransaction(context.Background(), src, testInvokeOp(d.signer.Address()))
			var confirmationErr *transactionConfirmationError
			require.ErrorAs(t, err, &confirmationErr)
			assert.ErrorContains(t, err, "hash-1")
			assert.ErrorIs(t, err, ErrTransactionResultUnreadable)
			assert.EqualValues(t, 1, sends.Load(), "an accepted transaction with an unreadable response must not be resubmitted")
			assert.EqualValues(t, 1, polls.Load())
		})
	}
}

func TestBuildAndSubmitTransaction_TransientConfirmationErrorRecovers(t *testing.T) {
	var sends atomic.Int32
	var polls atomic.Int32
	mock := &mockRPC{
		SimulateTransactionFn: func(_ context.Context, _ protocolrpc.SimulateTransactionRequest) (protocolrpc.SimulateTransactionResponse, error) {
			return protocolrpc.SimulateTransactionResponse{
				TransactionDataXDR: testSorobanDataB64(t),
				MinResourceFee:     100000,
			}, nil
		},
		SendTransactionFn: func(_ context.Context, _ protocolrpc.SendTransactionRequest) (protocolrpc.SendTransactionResponse, error) {
			sends.Add(1)
			return protocolrpc.SendTransactionResponse{Status: "PENDING", Hash: "hash-1"}, nil
		},
		GetTransactionFn: func(_ context.Context, _ protocolrpc.GetTransactionRequest) (protocolrpc.GetTransactionResponse, error) {
			if polls.Add(1) == 1 {
				return protocolrpc.GetTransactionResponse{}, errors.New("temporary network failure")
			}
			return successGetTxResponse(t), nil
		},
	}
	d := newTestDeployer(t, mock)
	src, err := d.getSourceAccount(context.Background())
	require.NoError(t, err)

	meta, _, err := d.buildAndSubmitTransaction(context.Background(), src, testInvokeOp(d.signer.Address()))
	require.NoError(t, err)
	require.NotNil(t, meta)
	assert.EqualValues(t, 1, sends.Load())
	assert.EqualValues(t, 2, polls.Load())
}

func TestWaitForTransaction_DeadlineWithoutStatusIsNotRetryable(t *testing.T) {
	d := newTestDeployer(t, &mockRPC{})

	_, err := d.waitForTransaction(context.Background(), "hash-1", time.Now().Add(5*time.Millisecond))
	var confirmationErr *transactionConfirmationError
	require.ErrorAs(t, err, &confirmationErr)
	assert.ErrorContains(t, err, "no transaction status was observed")
}

func TestBuildAndSubmitTransaction_FailedLastPollDoesNotRetryAtDeadline(t *testing.T) {
	var sends atomic.Int32
	mock := &mockRPC{
		SimulateTransactionFn: func(_ context.Context, _ protocolrpc.SimulateTransactionRequest) (protocolrpc.SimulateTransactionResponse, error) {
			return protocolrpc.SimulateTransactionResponse{
				TransactionDataXDR: testSorobanDataB64(t),
				MinResourceFee:     100000,
			}, nil
		},
		SendTransactionFn: func(_ context.Context, _ protocolrpc.SendTransactionRequest) (protocolrpc.SendTransactionResponse, error) {
			sends.Add(1)
			return protocolrpc.SendTransactionResponse{Status: "PENDING", Hash: "hash-1"}, nil
		},
		GetTransactionFn: func(_ context.Context, _ protocolrpc.GetTransactionRequest) (protocolrpc.GetTransactionResponse, error) {
			return protocolrpc.GetTransactionResponse{}, errors.New("temporary network failure")
		},
	}
	d := newTestDeployer(t, mock)
	shortenTxnTimeBound(t, d)
	src, err := d.getSourceAccount(context.Background())
	require.NoError(t, err)

	_, _, err = d.buildAndSubmitTransaction(context.Background(), src, testInvokeOp(d.signer.Address()))
	var confirmationErr *transactionConfirmationError
	require.ErrorAs(t, err, &confirmationErr)
	assert.ErrorContains(t, err, "last confirmation poll failed")
	assert.NotErrorIs(t, err, ErrTransactionResultUnreadable, "an RPC outage is transient")
	assert.EqualValues(t, 1, sends.Load(), "a timeout after a failed poll has unknown inclusion and must not be resubmitted")
}
