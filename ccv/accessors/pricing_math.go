package accessors

import (
	"fmt"
	"math"
	"math/big"

	"github.com/smartcontractkit/chainlink-ccv/protocol"
	"github.com/stellar/go-stellar-sdk/xdr"

	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
)

// usdPrecision is the on-chain USD precision of FeeQuoter prices
// (contracts/common/helpers/src/fee_math.rs: USD × 1e18).
const usdPrecision = 18

// u128ToBigInt converts a Soroban u128 (Hi/Lo limbs) to a big.Int.
func u128ToBigInt(v scval.U128) *big.Int {
	hi := new(big.Int).SetUint64(uint64(v.Hi))
	lo := new(big.Int).SetUint64(uint64(v.Lo))
	return hi.Lsh(hi, 64).Or(hi, lo)
}

// u128FromBigInt converts a non-negative big.Int below 2^128 into Soroban u128
// limbs, mirroring deployment/ccip/stellarutil.U128FromBigInt. A nil v is zero.
func u128FromBigInt(v *big.Int) (scval.U128, error) {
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

// onChainTokenPriceToUSDPerWholeToken converts an on-chain FeeQuoter token
// price (USD × 1e18 per 1e18 smallest units) into USD per whole token (1e18):
// v × 10^decimals / 1e18. Inverse of usdPerWholeTokenToOnChain.
func onChainTokenPriceToUSDPerWholeToken(v *big.Int, decimals uint8) *protocol.USDPerWholeToken {
	p := new(big.Int).Mul(v, pow10(int(decimals)))
	p.Div(p, pow10(usdPrecision))
	return (*protocol.USDPerWholeToken)(p)
}

// usdPerWholeTokenToOnChain scales a USD-per-whole-token price (1e18) into the
// on-chain FeeQuoter form (USD × 1e18 per 1e18 smallest units):
// p × 1e18 / 10^decimals, truncating (EVM pricereader parity).
func usdPerWholeTokenToOnChain(p *big.Int, decimals uint8) *big.Int {
	v := new(big.Int).Mul(p, pow10(usdPrecision))
	v.Div(v, pow10(int(decimals)))
	return v
}

func pow10(n int) *big.Int {
	return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil)
}
