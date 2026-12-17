package accessors

import (
	"encoding/hex"
	"testing"

	"github.com/smartcontractkit/chainlink-ccv/protocol"
	"github.com/stellar/go-stellar-sdk/strkey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func parserTestAddress() (raw []byte, strkeyForm, hexForm string) {
	raw = make([]byte, 32)
	for i := range raw {
		raw[i] = byte(255 - i)
	}
	strkeyForm, err := strkey.Encode(strkey.VersionByteContract, raw)
	if err != nil {
		panic(err)
	}
	return raw, strkeyForm, "0x" + hex.EncodeToString(raw)
}

func TestCCIPAPIParserGetter(t *testing.T) {
	a := &accessor{}
	parser, err := a.CCIPAPIParser()
	require.NoError(t, err)
	assert.Same(t, a, parser) // the accessor itself implements the parser
}

func TestDecodeAddress(t *testing.T) {
	raw, strkeyForm, hexForm := parserTestAddress()
	a := &accessor{}

	t.Run("strkey form decodes to the canonical bytes", func(t *testing.T) {
		got, err := a.DecodeAddress(strkeyForm)
		require.NoError(t, err)
		assert.Equal(t, protocol.UnknownAddress(raw), got)
		// The map-key format FQState and the CCIP API workload cache share.
		assert.Equal(t, hexForm, got.String())
	})

	t.Run("hex form decodes to the same bytes as the strkey form", func(t *testing.T) {
		fromStrkey, err := a.DecodeAddress(strkeyForm)
		require.NoError(t, err)
		fromHex, err := a.DecodeAddress(hexForm)
		require.NoError(t, err)
		assert.Equal(t, fromStrkey, fromHex)
		assert.Equal(t, fromStrkey.String(), fromHex.String())
	})

	t.Run("rejects account strkey", func(t *testing.T) {
		g, err := strkey.Encode(strkey.VersionByteAccountID, raw)
		require.NoError(t, err)
		_, err = a.DecodeAddress(g)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unsupported stellar contract id")
	})

	t.Run("rejects invalid and wrong-length hex", func(t *testing.T) {
		for _, addr := range []string{"0xZZZZ", "0x0102"} {
			_, err := a.DecodeAddress(addr)
			require.Error(t, err, "address %q", addr)
		}
	})

	t.Run("rejects empty and garbage", func(t *testing.T) {
		for _, addr := range []string{"", "not-an-address", "CAQCMV7N"} {
			_, err := a.DecodeAddress(addr)
			require.Error(t, err, "address %q", addr)
		}
	})

	t.Run("rejects corrupted strkey checksum", func(t *testing.T) {
		corrupted := strkeyForm[:len(strkeyForm)-1] + "A"
		if corrupted == strkeyForm {
			corrupted = strkeyForm[:len(strkeyForm)-1] + "B"
		}
		_, err := a.DecodeAddress(corrupted)
		require.Error(t, err)
	})
}
