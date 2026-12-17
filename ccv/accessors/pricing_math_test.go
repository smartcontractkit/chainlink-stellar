package accessors

import (
	"math/big"
	"testing"

	"github.com/smartcontractkit/chainlink-ccv/protocol"
	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestU128Conversions(t *testing.T) {
	roundTrip := func(t *testing.T, v *big.Int) {
		t.Helper()
		u, err := scval.U128FromBigInt(v)
		require.NoError(t, err)
		assert.Equal(t, v, scval.U128ToBigInt(u), "value %s", v.String())
	}

	t.Run("round trips", func(t *testing.T) {
		for _, v := range []*big.Int{
			big.NewInt(0),
			big.NewInt(1),
			new(big.Int).SetUint64(0xFFFFFFFFFFFFFFFF),   // 2^64-1
			new(big.Int).Lsh(big.NewInt(1), 64),          // 2^64
			new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 128), big.NewInt(1)), // 2^128-1
			new(big.Int).Lsh(big.NewInt(1), 127),
		} {
			roundTrip(t, v)
		}
	})

	t.Run("limbs match the stellarutil layout", func(t *testing.T) {
		// 1e29 = {Hi: 5421010862, Lo: 7886392056514347008} (full-deploy seed).
		v := new(big.Int).Exp(big.NewInt(10), big.NewInt(29), nil)
		u, err := scval.U128FromBigInt(v)
		require.NoError(t, err)
		assert.EqualValues(t, 5421010862, u.Hi)
		assert.EqualValues(t, 7886392056514347008, u.Lo)
	})

	t.Run("negative rejected", func(t *testing.T) {
		_, err := scval.U128FromBigInt(big.NewInt(-1))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "negative")
	})

	t.Run("overflow rejected", func(t *testing.T) {
		_, err := scval.U128FromBigInt(new(big.Int).Lsh(big.NewInt(1), 128))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "128-bit limit")
	})

	t.Run("nil is zero", func(t *testing.T) {
		u, err := scval.U128FromBigInt(nil)
		require.NoError(t, err)
		assert.EqualValues(t, 0, u.Hi)
		assert.EqualValues(t, 0, u.Lo)
	})
}

func TestTokenPriceScaling(t *testing.T) {
	t.Run("on-chain 1e29 at 7 decimals is $1 per whole token", func(t *testing.T) {
		onChain := new(big.Int).Exp(big.NewInt(10), big.NewInt(29), nil)
		got := onChainTokenPriceToUSDPerWholeToken(onChain, 7)
		assert.Equal(t, big.NewInt(1e18), (*big.Int)(got))
	})

	t.Run("write direction: $1 at 7 decimals is 1e29 on-chain", func(t *testing.T) {
		got := usdPerWholeTokenToOnChain(big.NewInt(1e18), 7)
		assert.Equal(t, new(big.Int).Exp(big.NewInt(10), big.NewInt(29), nil), got)
	})

	t.Run("round trips for common decimals", func(t *testing.T) {
		for _, p := range []*big.Int{
			big.NewInt(1e18),          // $1
			new(big.Int).Mul(big.NewInt(15), big.NewInt(1e18)), // $15 (LINK-ish)
			big.NewInt(2),             // sub-atom precision
		} {
			for _, decimals := range []uint8{6, 7, 18} {
				onChain := usdPerWholeTokenToOnChain(p, decimals)
				back := onChainTokenPriceToUSDPerWholeToken(onChain, decimals)
				assert.Equal(t, p, (*big.Int)(back), "price %s decimals %d", p, decimals)
			}
		}
	})

	t.Run("truncates for decimals above 18", func(t *testing.T) {
		// 1 × 1e18 / 1e20 = 0: a 20-decimal token's smallest unit is worth
		// less than the on-chain price quantum.
		got := usdPerWholeTokenToOnChain(big.NewInt(1), 20)
		assert.Zero(t, got.Sign())
	})
}

// TestUSDPerWholeTokenTypeCasts guards the protocol type aliases: the scaling
// helpers must return the protocol wrapper types, not bare big.Ints.
func TestUSDPerWholeTokenTypeCasts(t *testing.T) {
	got := onChainTokenPriceToUSDPerWholeToken(new(big.Int).Exp(big.NewInt(10), big.NewInt(29), nil), 7)
	var _ *protocol.USDPerWholeToken = got
	assert.NotNil(t, got)
}
