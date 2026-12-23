package deployment

import (
	"context"
	"errors"
	"testing"

	"github.com/stellar/go-stellar-sdk/keypair"
	protocolrpc "github.com/stellar/go-stellar-sdk/protocols/rpc"
	"github.com/stellar/go-stellar-sdk/xdr"
	"github.com/stretchr/testify/require"
)

func TestSendNativePaymentUsesStroopsAndClassicSubmission(t *testing.T) {
	const stroops = int64(12_345_678)
	destination := keypair.MustRandom().Address()

	var submittedAmount xdr.Int64
	mock := &mockRPC{
		SendTransactionFn: func(_ context.Context, req protocolrpc.SendTransactionRequest) (protocolrpc.SendTransactionResponse, error) {
			var env xdr.TransactionEnvelope
			require.NoError(t, xdr.SafeUnmarshalBase64(req.Transaction, &env))

			ops := env.Operations()
			require.Len(t, ops, 1)
			payment := ops[0].Body.PaymentOp
			require.NotNil(t, payment)
			require.Equal(t, xdr.AssetTypeAssetTypeNative, payment.Asset.Type)
			submittedAmount = payment.Amount

			return protocolrpc.SendTransactionResponse{}, errors.New("stop after capture")
		},
	}

	err := newTestDeployer(t, mock).SendNativePayment(context.Background(), destination, stroops)
	require.ErrorContains(t, err, "stop after capture")
	require.Equal(t, xdr.Int64(stroops), submittedAmount)
}
