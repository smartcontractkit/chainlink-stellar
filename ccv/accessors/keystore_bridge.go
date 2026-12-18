package accessors

import (
	"context"
	"errors"
	"fmt"
	"github.com/smartcontractkit/chainlink-common/keystore"
	"github.com/smartcontractkit/chainlink-common/pkg/types/core"
)

var _ core.Keystore = (*keystoreBridge)(nil)

// keystoreBridge adapts the key-name keystore.Keystore that SetKeystore
// receives to the address-based core.Keystore the relayer TXM needs.
type keystoreBridge struct {
	ks      keystore.Keystore
	keyName string
	address string // precomputed G… of the key's Ed25519 public key
}

func newKeystoreBridge(ks keystore.Keystore, keyName, address string) *keystoreBridge {
	return &keystoreBridge{ks: ks, keyName: keyName, address: address}
}

func (b *keystoreBridge) Accounts(context.Context) ([]string, error) {
	return []string{b.address}, nil
}

// Sign signs the raw hash by key name (the raw-hash path of
// keystoreTxSigner.sign): the TXM hashes the tx envelope itself.
// A keystore that ignores ctx must not block the TXM past the sign timeout.
func (b *keystoreBridge) Sign(ctx context.Context, account string, data []byte) ([]byte, error) {
	if account != b.address {
		return nil, fmt.Errorf("keystore bridge: account %q is not the pricer key %q", account, b.address)
	}
	ctx, cancel := context.WithTimeout(ctx, DefaultKeystoreSignTimeout)
	defer cancel()
	resp, err := signWithTimeout(ctx, b.ks, b.keyName, data)
	if err != nil {
		return nil, err
	}
	return resp.Signature, nil
}

func (b *keystoreBridge) Decrypt(context.Context, string, []byte) ([]byte, error) {
	return nil, errors.New("keystore bridge: decrypt is not supported")
}
