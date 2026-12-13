package release

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

func sum(b string) string {
	s := sha256.Sum256([]byte(b))
	return hex.EncodeToString(s[:])
}

func doc(extra string) []byte {
	return []byte(`{"schema":1,"repository":"zeropsio/zcp","component":"zcp","version":"9.500.0","channel":"stable",` +
		`"assets":[{"name":"zcp-linux-amd64","os":"linux","arch":"amd64","size":3,"sha256":"` + sum("zcp") + `"}]` + extra + `}`)
}

// witness: internal/release/release.go | 	case r.Channel == "": → 	case false:
func TestParse_RjsonRequired_MissingFieldIsBad(t *testing.T) {
	t.Parallel()
	for name, raw := range map[string]string{
		"channel": strings.Replace(string(doc("")), `"channel":"stable",`, "", 1),
		"sha256":  strings.Replace(string(doc("")), sum("zcp"), "", 1),
		"assets":  strings.Replace(string(doc("")), `"assets":[`, `"assets":[],"x":[`, 1),
	} {
		if _, err := Parse([]byte(raw)); !errors.Is(err, ErrBad) {
			t.Errorf("%s missing: got %v, want ErrBad", name, err)
		}
	}
}

// witness: internal/release/release.go | 	if got := hex.EncodeToString(s[:]); int64(len(body)) != a.Size || got != a.SHA256 { → 	if got := hex.EncodeToString(s[:]); int64(len(body)) != a.Size {
func TestParse_RjsonCheck_UnknownFieldsIgnoredBytesChecked(t *testing.T) {
	t.Parallel()
	r, err := Parse(doc(`,"floors":{"zcp":"9.1.0"},"future":{"x":1}`))
	if err != nil {
		t.Fatal(err)
	}
	a, ok := r.Asset("zcp-linux-amd64")
	if !ok {
		t.Fatal("asset not found")
	}
	if err := a.Check([]byte("zcp")); err != nil {
		t.Fatalf("the named bytes: %v", err)
	}
	if err := a.Check([]byte("zcq")); err == nil {
		t.Fatal("bytes of the same size and another sha256 passed")
	}
}
