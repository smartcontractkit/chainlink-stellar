package accessors

import (
	"math/big"

	"github.com/smartcontractkit/chainlink-ccv/protocol"
)

// usdPrecision is the on-chain USD precision of FeeQuoter prices
// (contracts/common/helpers/src/fee_math.rs: USD × 1e18).
const usdPrecision = 18

// onChainTokenPriceToUSDPerWholeToken converts an on-chain FeeQuoter token
// price (USD × 1e18 per 1e18 smallest units) into USD per whole token (1e18):
// v × 10^decimals / 1e18. Inverse of usdPerWholeTokenToOnChain.
// u128 values widen via scval.U128ToBigInt.
func onChainTokenPriceToUSDPerWholeToken(v *big.Int, decimals uint8) *protocol.USDPerWholeToken {
	p := new(big.Int).Mul(v, pow10(int(decimals)))
	p.Div(p, pow10(usdPrecision))
	return (*protocol.USDPerWholeToken)(p)
}

// usdPerWholeTokenToOnChain scales a USD-per-whole-token price (1e18) into the
// on-chain FeeQuoter form (USD × 1e18 per 1e18 smallest units):
// p × 1e18 / 10^decimals, truncating (EVM pricereader parity). Values above
// 2^128-1 are rejected by scval.U128FromBigInt at the call site.
func usdPerWholeTokenToOnChain(p *big.Int, decimals uint8) *big.Int {
	v := new(big.Int).Mul(p, pow10(usdPrecision))
	v.Div(v, pow10(int(decimals)))
	return v
}

func pow10(n int) *big.Int {
	return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil)
}
