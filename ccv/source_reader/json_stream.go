package ccvsourcereader

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
)

const (
	maxJSONDepth       = 1000
	maxJSONNameBytes   = 4 << 10
	maxJSONStringBytes = 1 << 20
	maxJSONNumberBytes = 128
)

// jsonStream is a small, validating JSON stream reader. Unlike decoding into
// json.RawMessage or using a token decoder, skipValue can discard a string of
// any size without retaining it. That matters for LedgerCloseMeta, whose
// base64 representation can be tens or hundreds of MiB.
//
// Bytes outside values explicitly skipped with skipMetadata count towards the
// response cap. The bufio.Reader bounds read-ahead, so an uncapped wire response
// does not imply an uncapped allocation.
type jsonStream struct {
	r        *bufio.Reader
	max      int64
	retained int64
	offset   int64
	discard  int
}

func newJSONStream(r io.Reader, maxResponseBytes int64) *jsonStream {
	return &jsonStream{r: bufio.NewReaderSize(r, 64<<10), max: maxResponseBytes}
}

func (s *jsonStream) readByte() (byte, error) {
	b, err := s.r.ReadByte()
	if err != nil {
		return 0, err
	}
	s.offset++
	if s.discard == 0 {
		s.retained++
		if s.retained > s.max {
			return 0, &http.MaxBytesError{Limit: s.max}
		}
	}
	return b, nil
}

func (s *jsonStream) peekByte() (byte, error) {
	b, err := s.r.Peek(1)
	if err != nil {
		return 0, err
	}
	return b[0], nil
}

func (s *jsonStream) skipWhitespace() error {
	for {
		b, err := s.peekByte()
		if err != nil {
			return err
		}
		switch b {
		case ' ', '\t', '\r', '\n':
			if _, err := s.readByte(); err != nil {
				return err
			}
		default:
			return nil
		}
	}
}

func (s *jsonStream) peek() (byte, error) {
	if err := s.skipWhitespace(); err != nil {
		return 0, err
	}
	return s.peekByte()
}

func (s *jsonStream) expect(want byte) error {
	if err := s.skipWhitespace(); err != nil {
		return err
	}
	got, err := s.readByte()
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("invalid JSON at byte %d: expected %q, got %q", s.offset, want, got)
	}
	return nil
}

// consume consumes want if it is the next non-whitespace byte.
func (s *jsonStream) consume(want byte) (bool, error) {
	b, err := s.peek()
	if err != nil {
		return false, err
	}
	if b != want {
		return false, nil
	}
	_, err = s.readByte()
	return err == nil, err
}

// nextObjectKey reads the next key and its colon. done reports the closing
// brace. first must be true immediately after the opening brace.
func (s *jsonStream) nextObjectKey(first bool) (key string, done bool, err error) {
	closed, err := s.consume('}')
	if err != nil {
		return "", false, err
	}
	if closed {
		return "", true, nil
	}
	if !first {
		if err := s.expect(','); err != nil {
			return "", false, err
		}
	}
	key, err = s.readString(maxJSONNameBytes)
	if err != nil {
		return "", false, err
	}
	if err := s.expect(':'); err != nil {
		return "", false, err
	}
	return key, false, nil
}

// nextArrayElement prepares the next array value. ok is false at the closing
// bracket. first must be true immediately after the opening bracket.
func (s *jsonStream) nextArrayElement(first bool) (ok bool, err error) {
	closed, err := s.consume(']')
	if err != nil {
		return false, err
	}
	if closed {
		return false, nil
	}
	if !first {
		if err := s.expect(','); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (s *jsonStream) readString(limit int) (string, error) {
	if err := s.skipWhitespace(); err != nil {
		return "", err
	}
	opening, err := s.readByte()
	if err != nil {
		return "", err
	}
	if opening != '"' {
		return "", fmt.Errorf("invalid JSON at byte %d: expected string", s.offset)
	}

	raw := make([]byte, 0, 64)
	raw = append(raw, opening)
	for {
		b, err := s.readByte()
		if err != nil {
			return "", err
		}
		raw = append(raw, b)
		if len(raw) > limit {
			return "", fmt.Errorf("JSON string exceeds %d bytes", limit)
		}
		switch b {
		case '"':
			var out string
			if err := json.Unmarshal(raw, &out); err != nil {
				return "", fmt.Errorf("invalid JSON string: %w", err)
			}
			return out, nil
		case '\\':
			escaped, err := s.readByte()
			if err != nil {
				return "", err
			}
			raw = append(raw, escaped)
			if escaped == 'u' {
				for range 4 {
					hex, err := s.readByte()
					if err != nil {
						return "", err
					}
					raw = append(raw, hex)
				}
			}
		default:
			if b < 0x20 {
				return "", fmt.Errorf("invalid control byte in JSON string at byte %d", s.offset)
			}
		}
	}
}

// skipString validates and discards a string without retaining its contents.
func (s *jsonStream) skipString() error {
	if err := s.skipWhitespace(); err != nil {
		return err
	}
	opening, err := s.readByte()
	if err != nil {
		return err
	}
	if opening != '"' {
		return fmt.Errorf("invalid JSON at byte %d: expected string", s.offset)
	}
	for {
		b, err := s.readByte()
		if err != nil {
			return err
		}
		switch b {
		case '"':
			return nil
		case '\\':
			escaped, err := s.readByte()
			if err != nil {
				return err
			}
			switch escaped {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
			case 'u':
				for range 4 {
					hex, err := s.readByte()
					if err != nil {
						return err
					}
					if !isHex(hex) {
						return fmt.Errorf("invalid unicode escape in JSON string at byte %d", s.offset)
					}
				}
			default:
				return fmt.Errorf("invalid escape in JSON string at byte %d", s.offset)
			}
		default:
			if b < 0x20 {
				return fmt.Errorf("invalid control byte in JSON string at byte %d", s.offset)
			}
		}
	}
}

func isHex(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'f' || b >= 'A' && b <= 'F'
}

func (s *jsonStream) readNumber() (json.Number, error) {
	if err := s.skipWhitespace(); err != nil {
		return "", err
	}
	raw := make([]byte, 0, 16)
	for {
		b, err := s.peekByte()
		if err != nil {
			if err == io.EOF && len(raw) > 0 {
				break
			}
			return "", err
		}
		switch b {
		case ' ', '\t', '\r', '\n', ',', ']', '}':
			goto complete
		}
		b, err = s.readByte()
		if err != nil {
			return "", err
		}
		raw = append(raw, b)
		if len(raw) > maxJSONNumberBytes {
			return "", fmt.Errorf("JSON number exceeds %d bytes", maxJSONNumberBytes)
		}
	}

complete:
	if len(raw) == 0 || (raw[0] != '-' && (raw[0] < '0' || raw[0] > '9')) {
		return "", fmt.Errorf("invalid JSON at byte %d: expected number", s.offset+1)
	}
	var number json.Number
	if err := json.Unmarshal(raw, &number); err != nil {
		return "", fmt.Errorf("invalid JSON number: %w", err)
	}
	return number, nil
}

func (s *jsonStream) readUint32() (uint32, error) {
	number, err := s.readNumber()
	if err != nil {
		return 0, err
	}
	value, err := strconv.ParseUint(number.String(), 10, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid uint32 %q: %w", number, err)
	}
	return uint32(value), nil
}

func (s *jsonStream) readInt64() (int64, error) {
	number, err := s.readNumber()
	if err != nil {
		return 0, err
	}
	value, err := strconv.ParseInt(number.String(), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid int64 %q: %w", number, err)
	}
	return value, nil
}

func (s *jsonStream) readStringInt64() (int64, error) {
	value, err := s.readString(maxJSONNumberBytes)
	if err != nil {
		return 0, err
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid string-encoded int64 %q: %w", value, err)
	}
	return parsed, nil
}

func (s *jsonStream) expectLiteral(literal string) error {
	if err := s.skipWhitespace(); err != nil {
		return err
	}
	for i := range len(literal) {
		b, err := s.readByte()
		if err != nil {
			return err
		}
		if b != literal[i] {
			return fmt.Errorf("invalid JSON literal at byte %d", s.offset)
		}
	}
	return nil
}

// skipValue validates and discards one complete JSON value.
func (s *jsonStream) skipValue(depth int) error {
	if depth > maxJSONDepth {
		return fmt.Errorf("JSON value exceeds maximum depth %d", maxJSONDepth)
	}
	b, err := s.peek()
	if err != nil {
		return err
	}
	switch b {
	case '"':
		return s.skipString()
	case '{':
		return s.skipObject(depth + 1)
	case '[':
		return s.skipArray(depth + 1)
	case 'n':
		return s.expectLiteral("null")
	case 't':
		return s.expectLiteral("true")
	case 'f':
		return s.expectLiteral("false")
	default:
		return s.skipNumber()
	}
}

func (s *jsonStream) skipObject(depth int) error {
	if err := s.expect('{'); err != nil {
		return err
	}
	first := true
	for {
		closed, err := s.consume('}')
		if err != nil {
			return err
		}
		if closed {
			return nil
		}
		if !first {
			if err := s.expect(','); err != nil {
				return err
			}
		}
		first = false
		if err := s.skipString(); err != nil {
			return err
		}
		if err := s.expect(':'); err != nil {
			return err
		}
		if err := s.skipValue(depth); err != nil {
			return err
		}
	}
}

func (s *jsonStream) skipArray(depth int) error {
	if err := s.expect('['); err != nil {
		return err
	}
	first := true
	for {
		closed, err := s.consume(']')
		if err != nil {
			return err
		}
		if closed {
			return nil
		}
		if !first {
			if err := s.expect(','); err != nil {
				return err
			}
		}
		first = false
		if err := s.skipValue(depth); err != nil {
			return err
		}
	}
}

// skipMetadata skips a value without charging its bytes to the retained
// response budget. Only ledger metadata fields may use this path.
func (s *jsonStream) skipMetadata() error {
	s.discard++
	defer func() { s.discard-- }()
	return s.skipValue(0)
}

func (s *jsonStream) skipNumber() error {
	if err := s.skipWhitespace(); err != nil {
		return err
	}
	if b, err := s.peekByte(); err != nil {
		return err
	} else if b == '-' {
		if _, err := s.readByte(); err != nil {
			return err
		}
	}

	b, err := s.peekByte()
	if err != nil {
		return err
	}
	switch {
	case b == '0':
		if _, err := s.readByte(); err != nil {
			return err
		}
	case b >= '1' && b <= '9':
		if err := s.skipDigits(); err != nil {
			return err
		}
	default:
		return fmt.Errorf("invalid JSON number at byte %d", s.offset+1)
	}

	if b, err := s.peekByte(); err == nil && b == '.' {
		if _, err := s.readByte(); err != nil {
			return err
		}
		if err := s.skipDigits(); err != nil {
			return err
		}
	} else if err != nil && err != io.EOF {
		return err
	}

	if b, err := s.peekByte(); err == nil && (b == 'e' || b == 'E') {
		if _, err := s.readByte(); err != nil {
			return err
		}
		if b, err := s.peekByte(); err != nil {
			return err
		} else if b == '+' || b == '-' {
			if _, err := s.readByte(); err != nil {
				return err
			}
		}
		if err := s.skipDigits(); err != nil {
			return err
		}
	} else if err != nil && err != io.EOF {
		return err
	}
	return nil
}

func (s *jsonStream) skipDigits() error {
	count := 0
	for {
		b, err := s.peekByte()
		if err != nil {
			if err == io.EOF && count > 0 {
				return nil
			}
			return err
		}
		if b < '0' || b > '9' {
			if count == 0 {
				return fmt.Errorf("invalid JSON number at byte %d: expected digit", s.offset+1)
			}
			return nil
		}
		if _, err := s.readByte(); err != nil {
			return err
		}
		count++
	}
}

func (s *jsonStream) finish() error {
	if err := s.skipWhitespace(); err != nil {
		if err == io.EOF {
			return nil
		}
		return err
	}
	return fmt.Errorf("invalid JSON: trailing data at byte %d", s.offset+1)
}
