package stellarutil

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// appendUleb appends v in unsigned LEB128 encoding.
func appendUleb(b []byte, v uint32) []byte {
	for {
		c := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			c |= 0x80
		}
		b = append(b, c)
		if v == 0 {
			return b
		}
	}
}

// writeWasmFixture writes a wasm binary whose export section lists fnNames
// as function exports.
func writeWasmFixture(t *testing.T, fnNames ...string) string {
	t.Helper()
	var body []byte
	body = appendUleb(body, uint32(len(fnNames)))
	for i, name := range fnNames {
		body = appendUleb(body, uint32(len(name)))
		body = append(body, name...)
		body = append(body, wasmFuncExportKind)
		body = appendUleb(body, uint32(i))
	}
	b := append([]byte(wasmHeader), wasmExportSectionID)
	b = appendUleb(b, uint32(len(body)))
	b = append(b, body...)
	path := filepath.Join(t.TempDir(), "fixture.wasm")
	require.NoError(t, os.WriteFile(path, b, 0o644))
	return path
}

func TestEnsureWasmExport_acceptsWasmWithExport(t *testing.T) {
	t.Parallel()
	require.NoError(t, EnsureWasmExport(writeWasmFixture(t, "owner", "upgrade"), "upgrade"))
}

func TestEnsureWasmExport_rejectsMissingExport(t *testing.T) {
	t.Parallel()
	err := EnsureWasmExport(writeWasmFixture(t, "owner"), "upgrade")
	require.ErrorContains(t, err, `no "upgrade" function export`)
}

func TestEnsureWasmExport_ignoresNonFunctionExports(t *testing.T) {
	t.Parallel()
	// "upgrade" exported as kind 2 (memory), not as a function.
	body := appendUleb(nil, 1)
	body = appendUleb(body, uint32(len("upgrade")))
	body = append(body, "upgrade"...)
	body = append(body, 0x02, 0x00)
	b := append([]byte(wasmHeader), wasmExportSectionID)
	b = appendUleb(b, uint32(len(body)))
	b = append(b, body...)
	path := filepath.Join(t.TempDir(), "memory-export.wasm")
	require.NoError(t, os.WriteFile(path, b, 0o644))

	require.ErrorContains(t, EnsureWasmExport(path, "upgrade"), `no "upgrade" function export`)
}

func TestEnsureWasmExport_rejectsNonWasmBytes(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "garbage.wasm")
	require.NoError(t, os.WriteFile(path, []byte("not a wasm"), 0o644))
	require.ErrorContains(t, EnsureWasmExport(path, "upgrade"), "not a wasm binary")
}

func TestEnsureWasmExport_rejectsMissingFile(t *testing.T) {
	t.Parallel()
	require.Error(t, EnsureWasmExport(filepath.Join(t.TempDir(), "absent.wasm"), "upgrade"))
}
