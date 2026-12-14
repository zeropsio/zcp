package main

import (
	"errors"
	"testing"

	"github.com/zeropsio/zcp/internal/runtime"
)

// R-ID: review 12-14 (birth refuses without the Mate's identity)
// witness: cmd/zcp/init_identity.go | 		return false, fmt.Errorf("the Mate's identity: %w; the loader is not installed", err) → 		return birth()
func TestBirthWithIdentity_BirthIdentityWrite_NoBirth(t *testing.T) {
	t.Parallel()
	born := false
	_, err := birthWithIdentity(runtime.Info{ProjectID: "p1"},
		func(runtime.Info) error { return errors.New("disk full") },
		func() (bool, error) { born = true; return true, nil })
	if err == nil || born {
		t.Fatalf("err %v born %v, want an error and no birth", err, born)
	}
}

// R-ID: review 12-14 (birth refuses without the Mate's identity)
// witness: cmd/zcp/init_identity.go | 		return false, fmt.Errorf("no project id: the Mate's identity cannot be written, the loader is not installed") → 		return birth()
func TestBirthWithIdentity_BirthIdentityProject_NoBirth(t *testing.T) {
	t.Parallel()
	born := false
	_, err := birthWithIdentity(runtime.Info{},
		func(runtime.Info) error { return nil },
		func() (bool, error) { born = true; return true, nil })
	if err == nil || born {
		t.Fatalf("err %v born %v, want an error and no birth", err, born)
	}
}
