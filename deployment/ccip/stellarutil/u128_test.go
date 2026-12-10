package stellarutil

import (
	"math/big"
	"testing"

	"github.com/stellar/go-stellar-sdk/xdr"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
)

func TestU128FromBigInt(t *testing.T) {
	maxU128 := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 128), big.NewInt(1))

	got, err := U128FromBigInt(maxU128)
	require.NoError(t, err)
	require.Equal(t, scval.U128(xdr.UInt128Parts{Hi: ^xdr.Uint64(0), Lo: ^xdr.Uint64(0)}), got)

	_, err = U128FromBigInt(new(big.Int).Add(maxU128, big.NewInt(1)))
	require.ErrorContains(t, err, "exceeds the 128-bit limit")

	_, err = U128FromBigInt(big.NewInt(-1))
	require.ErrorContains(t, err, "negative amount")
}
