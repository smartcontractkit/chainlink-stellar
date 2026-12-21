package common

import (
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/smartcontractkit/chainlink-ccv/protocol"
	"github.com/stellar/go-stellar-sdk/strkey"
)

// ToUnknownAddress decodes a Stellar account (G…) or contract (C…) strkey into
// protocol.UnknownAddress (raw 32-byte contract ID or Ed25519 public key), matching
// bindings/scval.RawBytesFromAddressScVal for Soroban Address values.
func ToUnknownAddress(addr string) (protocol.UnknownAddress, error) {
	if len(addr) == 0 {
		return nil, fmt.Errorf("empty stellar address")
	}
	switch addr[0] {
	case 'C':
		raw, err := strkey.Decode(strkey.VersionByteContract, addr)
		if err != nil {
			return nil, fmt.Errorf("decode contract strkey: %w", err)
		}
		return protocol.UnknownAddress(raw), nil
	case 'G':
		raw, err := strkey.Decode(strkey.VersionByteAccountID, addr)
		if err != nil {
			return nil, fmt.Errorf("decode account strkey: %w", err)
		}
		return protocol.UnknownAddress(raw), nil
	default:
		return nil, fmt.Errorf("unsupported stellar strkey prefix %q (want G or C)", addr[:1])
	}
}

// DecodeContractID decodes a contract address in C… strkey or 0x-hex form into
// its raw 32-byte contract ID. Account (G…) strkeys are rejected: a contract
// ID is never an account.
func DecodeContractID(id string) ([]byte, error) {
	switch {
	case strings.HasPrefix(id, "0x"):
		raw, err := hex.DecodeString(strings.TrimPrefix(id, "0x"))
		if err != nil {
			return nil, fmt.Errorf("decode hex contract id %q: %w", id, err)
		}
		if len(raw) != 32 {
			return nil, fmt.Errorf("hex contract id %q: want 32 bytes, got %d", id, len(raw))
		}
		return raw, nil
	case strings.HasPrefix(id, "C"):
		raw, err := strkey.Decode(strkey.VersionByteContract, id)
		if err != nil {
			return nil, fmt.Errorf("decode contract strkey: %w", err)
		}
		if len(raw) != 32 {
			return nil, fmt.Errorf("contract strkey %q: want 32 bytes, got %d", id, len(raw))
		}
		return raw, nil
	default:
		return nil, fmt.Errorf("unsupported stellar contract id %q (want C… strkey or 0x-hex)", id)
	}
}

// NormalizeContractID decodes a contract address in C… strkey or 0x-hex form
// and re-encodes it as a C… strkey, so config entries accept either spelling.
func NormalizeContractID(id string) (string, error) {
	raw, err := DecodeContractID(id)
	if err != nil {
		return "", err
	}
	return strkey.Encode(strkey.VersionByteContract, raw)
}
