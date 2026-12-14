package main

import (
	"bytes"
	"errors"
	"io/fs"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/loader"
)

func passingSelfcheck() selfcheckDeps {
	return selfcheckDeps{
		state: func() (loader.State, error) {
			var st loader.State
			st.Schema = loader.StateSchema
			return st, nil
		},
		envStore: func() error { return nil },
	}
}

func selfcheckRun(d selfcheckDeps) (int, string) {
	var stderr bytes.Buffer
	code := runSelfcheckCmd([]string{"--mate"}, &stderr, d)
	return code, stderr.String()
}

// witness: cmd/zcp/selfcheck.go | return errors.New("the release loader does not own this container (no state.json)") → return nil
func TestSelfcheck_SckUncrossed_Fails(t *testing.T) {
	d := passingSelfcheck()
	d.state = func() (loader.State, error) { return loader.State{}, loader.ErrNotCrossed }
	if code, msg := selfcheckRun(d); code != 1 || !strings.Contains(msg, "no state.json") {
		t.Fatalf("got %d %q, want 1 naming the absent state.json", code, msg)
	}
}

// witness: cmd/zcp/selfcheck.go | if err := d.envStore(); err != nil { → if err := d.envStore(); err != nil && false {
func TestSelfcheck_SckEnv_Fails(t *testing.T) {
	d := passingSelfcheck()
	d.envStore = func() error { return errors.New("permission denied") }
	if code, msg := selfcheckRun(d); code != 75 || !strings.Contains(msg, "permission denied") {
		t.Fatalf("got %d %q, want 75 with the store error", code, msg)
	}
}

// witness: cmd/zcp/selfcheck.go | if err := mateSelfcheck(d); err != nil { → if err := mateSelfcheck(d); err == nil {
func TestSelfcheck_SckPass_Exits0(t *testing.T) {
	if code, msg := selfcheckRun(passingSelfcheck()); code != 0 || msg != "" {
		t.Fatalf("got %d %q, want 0 and nothing on stderr", code, msg)
	}
}

// R-ID: review 12-13 (an environment's read failure is not a bad release)
// witness: cmd/zcp/selfcheck.go | 			return 75 → 			return 1
func TestSelfcheck_SckUnreadable_Exits75(t *testing.T) {
	d := passingSelfcheck()
	d.envStore = func() error { return &fs.PathError{Op: "open", Path: "/run/mate/env", Err: fs.ErrPermission} }
	if code, _ := selfcheckRun(d); code != 75 {
		t.Fatalf("got %d, want 75 (EX_TEMPFAIL) for a file that does not read", code)
	}
}

// R-ID: review 12-14 (a live store that does not decode is the environment's)
// witness: cmd/zcp/selfcheck.go | 		if pe := (*fs.PathError)(nil); errors.As(err, &pe) || errors.Is(err, errLiveEnv) { → 		if pe := (*fs.PathError)(nil); errors.As(err, &pe) {
func TestSelfcheck_SckUndecodable_Exits75(t *testing.T) {
	d := passingSelfcheck()
	d.envStore = func() error { return errors.New("live env store: unexpected end of JSON input") }
	if code, _ := selfcheckRun(d); code != 75 {
		t.Fatalf("got %d, want 75 (EX_TEMPFAIL) for a store that does not decode", code)
	}
}
