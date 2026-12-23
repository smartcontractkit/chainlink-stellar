package ccvsourcereader

import (
	"strings"
	"testing"
)

func TestJSONStreamReadNumberRejectsNonNumbers(t *testing.T) {
	for _, tc := range []string{`null`, `"123"`, `"abc"`} {
		s := newJSONStream(strings.NewReader(tc), 1024)
		got, err := s.readNumber()
		if err == nil {
			t.Errorf("readNumber(%s) succeeded with %q, want error", tc, got)
		}
	}
}
