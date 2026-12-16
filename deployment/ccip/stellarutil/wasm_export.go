package stellarutil

import (
	"errors"
	"fmt"
	"os"
)

const (
	wasmExportSectionID = 7
	wasmFuncExportKind  = 0x00
)

// wasmHeader is the magic and version prefix of every wasm binary.
const wasmHeader = "\x00asm\x01\x00\x00\x00"

// EnsureWasmExport errors unless the wasm at path exports fnName as a
// function. Soroban contract entrypoints are plain-named function exports,
// so this verifies a candidate wasm keeps an entrypoint before the
// deployment tooling installs it.
func EnsureWasmExport(path, fnName string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	has, err := wasmHasFuncExport(b, fnName)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if !has {
		return fmt.Errorf("%s: no %q function export", path, fnName)
	}
	return nil
}

// wasmHasFuncExport scans a wasm's export section. Each export is a name, a
// kind byte and one uleb index; other sections are skipped by size.
func wasmHasFuncExport(b []byte, fnName string) (bool, error) {
	if len(b) < len(wasmHeader) || string(b[:len(wasmHeader)]) != wasmHeader {
		return false, errors.New("not a wasm binary")
	}
	pos := len(wasmHeader)
	for pos < len(b) {
		id := b[pos]
		pos++
		size, err := readUleb(b, &pos)
		if err != nil {
			return false, err
		}
		if size > uint32(len(b)-pos) {
			return false, errors.New("truncated wasm section")
		}
		if id == wasmExportSectionID {
			return scanWasmExports(b[pos:pos+int(size)], fnName)
		}
		pos += int(size)
	}
	return false, nil
}

func scanWasmExports(section []byte, fnName string) (bool, error) {
	pos := 0
	count, err := readUleb(section, &pos)
	if err != nil {
		return false, err
	}
	for i := uint32(0); i < count; i++ {
		nameLen, err := readUleb(section, &pos)
		if err != nil {
			return false, err
		}
		if nameLen > uint32(len(section)-pos) {
			return false, errors.New("truncated export name")
		}
		name := string(section[pos : pos+int(nameLen)])
		pos += int(nameLen)
		if pos >= len(section) {
			return false, errors.New("truncated export descriptor")
		}
		kind := section[pos]
		pos++
		if _, err := readUleb(section, &pos); err != nil {
			return false, err
		}
		if kind == wasmFuncExportKind && name == fnName {
			return true, nil
		}
	}
	return false, nil
}

// readUleb decodes an unsigned LEB128 u32, advancing pos.
func readUleb(b []byte, pos *int) (uint32, error) {
	var result, shift uint32
	for i := 0; i < 5; i++ {
		if *pos >= len(b) {
			return 0, errors.New("truncated uleb128")
		}
		c := b[*pos]
		*pos++
		result |= uint32(c&0x7f) << shift
		if c&0x80 == 0 {
			return result, nil
		}
		shift += 7
	}
	return 0, errors.New("overlong uleb128")
}
