package stellarutil

import (
	"fmt"
	"math"
	"math/big"

	"github.com/stellar/go-stellar-sdk/xdr"

	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
)

// U128FromBigInt converts v to a Soroban u128, rejecting negative values and
// values above 2^128-1. A nil v is zero.
func U128FromBigInt(v *big.Int) (scval.U128, error) {
	if v == nil {
		return scval.U128{}, nil
	}
	if v.Sign() < 0 {
		return scval.U128{}, fmt.Errorf("negative amount %s", v.String())
	}
	if v.BitLen() > 128 {
		return scval.U128{}, fmt.Errorf("amount %s exceeds the 128-bit limit", v.String())
	}
	lo := new(big.Int).And(v, new(big.Int).SetUint64(math.MaxUint64))
	hi := new(big.Int).Rsh(v, 64)
	return scval.U128(xdr.UInt128Parts{Hi: xdr.Uint64(hi.Uint64()), Lo: xdr.Uint64(lo.Uint64())}), nil
}
