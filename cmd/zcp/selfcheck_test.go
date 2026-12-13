package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/loader"
	"github.com/zeropsio/zcp/internal/mate"
)

func passingSelfcheck() selfcheckDeps {
	return selfcheckDeps{
		state: func() (loader.State, error) {
			var st loader.State
			st.Schema = loader.StateSchema
			st.Committed = map[string]loader.Committed{loader.ComponentMate: {Version: mate.MinimumMateVersion}}
			return st, nil
		},
		mateContract: func(string) (int, error) { return mate.SupportedContract, nil },
		envStore:     func() error { return nil },
	}
}

func selfcheckRun(d selfcheckDeps) (int, string) {
	var stderr bytes.Buffer
	code := runSelfcheckCmd([]string{"--mate"}, &stderr, d)
	return code, stderr.String()
}

// witness: cmd/zcp/selfcheck.go | 	if named := smokeMateOf(d); named != "" { → 	if named := smokeMateOf(d); false && named != "" {
func TestSelfcheck_SckSmokeMate_ChecksTheNamedMate(t *testing.T) {
	t.Parallel()
	var asked []string
	birth := passingSelfcheck()
	birth.state = func() (loader.State, error) { return loader.State{Schema: loader.StateSchema}, nil }
	birth.mateContract = func(v string) (int, error) { asked = append(asked, v); return mate.SupportedContract, nil }
	birth.smokeMate = func() string { return "0.99.5" }
	if code, out := selfcheckRun(birth); code != 0 {
		t.Fatalf("birth with the candidate named: exit %d %q, want 0", code, out)
	}
	together := passingSelfcheck()
	together.mateContract = func(v string) (int, error) {
		asked = append(asked, v)
		if v == "0.99.6" {
			return mate.SupportedContract + 1, nil
		}
		return mate.SupportedContract, nil
	}
	together.smokeMate = func() string { return "0.99.6" }
	if code, out := selfcheckRun(together); code != 1 || !strings.Contains(out, "smoked Mate 0.99.6 declares contract") {
		t.Fatalf("together step whose candidate has another contract: exit %d %q, want 1 naming 0.99.6", code, out)
	}
	if strings.Join(asked, ",") != "0.99.5,0.99.6" {
		t.Fatalf("contracts read for %v, want the named Mates 0.99.5,0.99.6", asked)
	}
}

// witness: cmd/zcp/selfcheck.go | return errors.New("the release loader does not own this container (no state.json)") → return nil
func TestSelfcheck_SckUncrossed_Fails(t *testing.T) {
	d := passingSelfcheck()
	d.state = func() (loader.State, error) { return loader.State{}, loader.ErrNotCrossed }
	if code, msg := selfcheckRun(d); code != 1 || !strings.Contains(msg, "no state.json") {
		t.Fatalf("got %d %q, want 1 naming the absent state.json", code, msg)
	}
}

// witness: cmd/zcp/selfcheck.go | if mate.BelowFloor(v) { → if false {
func TestSelfcheck_SckFloor_Fails(t *testing.T) {
	d := passingSelfcheck()
	d.state = func() (loader.State, error) {
		var st loader.State
		st.Committed = map[string]loader.Committed{loader.ComponentMate: {Version: "0.0.1"}}
		return st, nil
	}
	if code, msg := selfcheckRun(d); code != 1 || !strings.Contains(msg, mate.MinimumMateVersion) {
		t.Fatalf("got %d %q, want 1 naming the floor %s", code, msg, mate.MinimumMateVersion)
	}
}

// witness: cmd/zcp/selfcheck.go | if c != mate.SupportedContract { → if c == 0 {
func TestSelfcheck_SckContract_Fails(t *testing.T) {
	d := passingSelfcheck()
	d.mateContract = func(string) (int, error) { return mate.SupportedContract + 1, nil }
	if code, msg := selfcheckRun(d); code != 1 || !strings.Contains(msg, "contract") {
		t.Fatalf("got %d %q, want 1 naming the contract", code, msg)
	}
}

// witness: cmd/zcp/selfcheck.go | if err := d.envStore(); err != nil { → if err := d.envStore(); err != nil && false {
func TestSelfcheck_SckEnv_Fails(t *testing.T) {
	d := passingSelfcheck()
	d.envStore = func() error { return errors.New("permission denied") }
	if code, msg := selfcheckRun(d); code != 1 || !strings.Contains(msg, "permission denied") {
		t.Fatalf("got %d %q, want 1 with the store error", code, msg)
	}
}

// witness: cmd/zcp/selfcheck.go | if err := mateSelfcheck(d); err != nil { → if err := mateSelfcheck(d); err == nil {
func TestSelfcheck_SckPass_Exits0(t *testing.T) {
	if code, msg := selfcheckRun(passingSelfcheck()); code != 0 || msg != "" {
		t.Fatalf("got %d %q, want 0 and nothing on stderr", code, msg)
	}
}
