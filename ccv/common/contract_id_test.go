package common

import (
	"encoding/hex"
	"testing"

	"github.com/stellar/go-stellar-sdk/strkey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testContractID() ([]byte, string, string) {
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = byte(i + 1)
	}
	strkeyForm, err := strkey.Encode(strkey.VersionByteContract, raw)
	if err != nil {
		panic(err)
	}
	return raw, strkeyForm, "0x" + hex.EncodeToString(raw)
}

func TestDecodeContractID(t *testing.T) {
	raw, strkeyForm, hexForm := testContractID()

	t.Run("strkey form", func(t *testing.T) {
		got, err := DecodeContractID(strkeyForm)
		require.NoError(t, err)
		assert.Equal(t, raw, got)
	})

	t.Run("hex form yields the same bytes", func(t *testing.T) {
		got, err := DecodeContractID(hexForm)
		require.NoError(t, err)
		assert.Equal(t, raw, got)
	})

	t.Run("rejects account strkey", func(t *testing.T) {
		g, err := strkey.Encode(strkey.VersionByteAccountID, raw)
		require.NoError(t, err)
		_, err = DecodeContractID(g)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unsupported stellar contract id")
	})

	t.Run("rejects corrupted strkey checksum", func(t *testing.T) {
		corrupted := strkeyForm[:len(strkeyForm)-1] + "A"
		if corrupted == strkeyForm {
			corrupted = strkeyForm[:len(strkeyForm)-1] + "B"
		}
		_, err := DecodeContractID(corrupted)
		require.Error(t, err)
	})

	t.Run("rejects invalid hex", func(t *testing.T) {
		_, err := DecodeContractID("0xZZZZ")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "decode hex contract id")
	})

	t.Run("rejects wrong-length hex", func(t *testing.T) {
		_, err := DecodeContractID("0x0102")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "want 32 bytes")
	})

	t.Run("rejects empty and garbage", func(t *testing.T) {
		for _, id := range []string{"", "not-an-address"} {
			_, err := DecodeContractID(id)
			require.Error(t, err, "id %q", id)
		}
	})
}

func TestNormalizeContractID(t *testing.T) {
	_, strkeyForm, hexForm := testContractID()

	t.Run("strkey passes through unchanged", func(t *testing.T) {
		got, err := NormalizeContractID(strkeyForm)
		require.NoError(t, err)
		assert.Equal(t, strkeyForm, got)
	})

	t.Run("hex normalizes to the strkey form", func(t *testing.T) {
		got, err := NormalizeContractID(hexForm)
		require.NoError(t, err)
		assert.Equal(t, strkeyForm, got)
	})

	t.Run("invalid id errors", func(t *testing.T) {
		_, err := NormalizeContractID("0xZZ")
		require.Error(t, err)
	})
}
