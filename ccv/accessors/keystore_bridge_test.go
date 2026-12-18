package accessors

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/smartcontractkit/chainlink-common/keystore"
	"github.com/stellar/go-stellar-sdk/strkey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// bridgeKeystore mocks keystore.Keystore: the embedded nil interface panics
// only if a method the bridge never calls is invoked.
type bridgeKeystore struct {
	keystore.Keystore
	sign func(ctx context.Context, req keystore.SignRequest) (keystore.SignResponse, error)
}

func (m *bridgeKeystore) Sign(ctx context.Context, req keystore.SignRequest) (keystore.SignResponse, error) {
	return m.sign(ctx, req)
}

func TestKeystoreBridge(t *testing.T) {
	addr := testStrkey(t, strkey.VersionByteAccountID, 1)
	data := []byte("hash")
	calls := 0
	ks := &bridgeKeystore{sign: func(_ context.Context, req keystore.SignRequest) (keystore.SignResponse, error) {
		calls++
		assert.Equal(t, "pricer/stellar_key", req.KeyName)
		assert.Equal(t, data, req.Data)
		return keystore.SignResponse{Signature: []byte("sig")}, nil
	}}
	b := newKeystoreBridge(ks, "pricer/stellar_key", addr)

	accounts, err := b.Accounts(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []string{addr}, accounts)

	sig, err := b.Sign(context.Background(), addr, data)
	require.NoError(t, err)
	assert.Equal(t, []byte("sig"), sig)
	require.Equal(t, 1, calls)

	t.Run("rejects a foreign account", func(t *testing.T) {
		other := testStrkey(t, strkey.VersionByteAccountID, 2)
		_, err := b.Sign(context.Background(), other, data)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not the pricer key")
	})

	t.Run("sign error propagates", func(t *testing.T) {
		failing := &bridgeKeystore{sign: func(context.Context, keystore.SignRequest) (keystore.SignResponse, error) {
			return keystore.SignResponse{}, errors.New("boom")
		}}
		fb := newKeystoreBridge(failing, "pricer/stellar_key", addr)
		_, err := fb.Sign(context.Background(), addr, data)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "boom")
	})

	t.Run("keystore that ignores ctx is bounded by the sign timeout", func(t *testing.T) {
		hanging := &bridgeKeystore{sign: func(context.Context, keystore.SignRequest) (keystore.SignResponse, error) {
			<-make(chan struct{}) // blocks forever
			return keystore.SignResponse{}, nil // unreachable
		}}
		hb := newKeystoreBridge(hanging, "pricer/stellar_key", addr)
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()

		start := time.Now()
		_, err := hb.Sign(ctx, addr, data)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Less(t, time.Since(start), 2*time.Second, "Sign must not block on the hung keystore")
	})

	t.Run("decrypt is not supported", func(t *testing.T) {
		_, err := b.Decrypt(context.Background(), addr, []byte("x"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "decrypt is not supported")
	})
}
