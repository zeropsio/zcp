package loader

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func store(t *testing.T) Store {
	t.Helper()
	s := Store{Dir: t.TempDir()}
	if err := os.MkdirAll(s.InboxPath(), 0o755); err != nil {
		t.Fatal(err)
	}
	return s
}

// witness: internal/loader/loader.go | return State{}, ErrNotCrossed → return State{Schema: StateSchema}, nil
func TestReadState_LdrAbsent_NotCrossed(t *testing.T) {
	t.Parallel()
	if _, err := store(t).ReadState(); !errors.Is(err, ErrNotCrossed) {
		t.Fatalf("absent state.json: got %v, want ErrNotCrossed", err)
	}
}

// witness: internal/loader/loader.go | if st.Schema != StateSchema { → if st.Schema > StateSchema {
func TestReadState_LdrUnread_ErrorNotAbsent(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{
		"garbled":    `{"schema":1,`,
		"schema 2":   `{"schema":2,"committed":{}}`,
		"schema 0":   `{"committed":{"mate":{"version":"0.16.700"}}}`,
		"not object": `[]`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := store(t)
			if err := os.WriteFile(s.StatePath(), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := s.ReadState()
			if err == nil || errors.Is(err, ErrNotCrossed) {
				t.Fatalf("got %v, want a read error", err)
			}
		})
	}
}

// witness: internal/loader/request.go | if err := os.Rename(tmp.Name(), s.requestPath(r.ID)); err != nil { → if err := os.Rename(tmp.Name(), filepath.Join(s.InboxPath(), r.ID)); err != nil {
func TestSubmit_LdrWhole_OneFileByID(t *testing.T) {
	t.Parallel()
	s := store(t)
	r, err := Update("4b1e", map[string]string{"zcp": ""})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Submit(r); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(s.InboxPath())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "4b1e.json" {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("inbox holds %v, want only 4b1e.json", names)
	}
}

// witness: internal/loader/request.go | 		return true, nil → 		return false, nil
func TestAccepted_LdrAccept_GoneFromInbox(t *testing.T) {
	t.Parallel()
	s := store(t)
	if err := s.Submit(Restart("r1")); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.Accepted("r1"); err != nil || ok {
		t.Fatalf("while in the inbox: accepted=%v err=%v, want false", ok, err)
	}
	if err := os.Remove(filepath.Join(s.InboxPath(), "r1.json")); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.Accepted("r1"); err != nil || !ok {
		t.Fatalf("once taken: accepted=%v err=%v, want true", ok, err)
	}
}

// witness: internal/loader/request.go | 	case len(failed) > 0: → 	case len(failed) > 1:
func TestVerdict_LdrVerdict_ByReceipt(t *testing.T) {
	t.Parallel()
	o := func(state string) Outcome { return Outcome{State: state, Version: "1.0.0"} }
	cases := []struct {
		name     string
		receipts []Receipt
		code     int
		done     bool
	}{
		{"not received", nil, ExitUndecided, false},
		{"not done", []Receipt{{ID: "x", Done: false, Outcomes: map[string]Outcome{"mate": o(OutcomeWaiting)}}}, ExitUndecided, false},
		{"all committed", []Receipt{{ID: "x", Done: true, Outcomes: map[string]Outcome{"mate": o(OutcomeCommitted), "zcp": o(OutcomeCommitted)}}}, ExitCommitted, true},
		{"one failed", []Receipt{{ID: "x", Done: true, Outcomes: map[string]Outcome{"mate": o(OutcomeCommitted), "zcp": o(OutcomeFailed)}}}, ExitFailed, true},
		{"left waiting", []Receipt{{ID: "x", Done: true, Outcomes: map[string]Outcome{"mate": o(OutcomeWaiting)}}}, ExitUndecided, true},
		{"another id", []Receipt{{ID: "y", Done: true, Outcomes: map[string]Outcome{"mate": o(OutcomeCommitted)}}}, ExitUndecided, false},
	}
	for _, c := range cases {
		code, line, done := Verdict(State{Schema: 1, Receipts: c.receipts}, "x")
		if code != c.code || done != c.done {
			t.Errorf("%s: got %d done=%v (%s), want %d done=%v", c.name, code, done, line, c.code, c.done)
		}
	}
}

// witness: internal/loader/request.go | 		return ExitCommitted, "held: " + strings.Join(held, "; "), true → 		return ExitUndecided, "held: " + strings.Join(held, "; "), true
func TestVerdict_LdrHeld_Success(t *testing.T) {
	t.Parallel()
	st := State{Schema: 1, Receipts: []Receipt{{ID: "h", Kind: KindHoldLocal, Done: true, Outcomes: map[string]Outcome{"mate": {State: OutcomeHeld, Why: "server stopped for local work"}}}}}
	code, line, done := Verdict(st, "h")
	if code != ExitCommitted || !done || line != "held: server stopped for local work" {
		t.Fatalf("got %d done=%v %q, want 0 done held: server stopped for local work", code, done, line)
	}
}

// witness: internal/loader/request.go | 	if d < 0 || d > PinMax { → 	if d < 0 {
func TestPin_LdrPin_DefaultAndBound(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	r, err := Pin("p", "bench push", now, 0)
	if err != nil || r.Until != "2026-12-14T10:00:00Z" {
		t.Fatalf("default pin: until %q err %v, want 24 h", r.Until, err)
	}
	if _, err := Pin("p", "bench push", now, 8*24*time.Hour); err == nil {
		t.Fatal("an 8 day pin was accepted")
	}
}

// witness: internal/loader/request.go | 	if d <= 0 || d > HoldLocalMax { → 	if d <= 0 {
func TestHoldLocal_LdrHoldLocal_Bound(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	if _, err := HoldLocal("h", "maintenance", now, time.Hour); err == nil {
		t.Fatal("a one hour local hold was accepted")
	}
	if _, err := HoldLocal("h", "maintenance", now, 30*time.Minute); err != nil {
		t.Fatalf("a 30 minute hold: %v", err)
	}
}

// witness: internal/loader/loader.go | if pkg.Mate.Contract == 0 { → if pkg.Mate.Contract < 0 {
func TestMateContract_LdrContract_ReadsPackage(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	dir := filepath.Join(s.Dir, "versions", "mate", "0.16.700", "package")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(body string) {
		if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"version":"0.16.700","mate":{"contract":2}}`)
	if c, err := s.MateContract("0.16.700"); err != nil || c != 2 {
		t.Fatalf("got %d %v, want 2", c, err)
	}
	write(`{"version":"0.16.700"}`)
	if c, err := s.MateContract("0.16.700"); err == nil {
		t.Fatalf("a package declaring no contract read as %d", c)
	}
}

// stateSample is a state.json the loader's run wrote on a test Mate, with one answered request added.
const stateSample = `{
 "schema": 1,
 "phase": "idle",
 "committed": {"mate": {"version": "0.16.607", "sha256": "ab"}, "zcp": {"version": "v9.440.0", "sha256": "cd"}},
 "zcpGeneration": 3,
 "policy": "unknown",
 "lastAsk": "2026-12-13T10:13:23.618317524Z",
 "lastAskError": "hq: no answer: http 404",
 "requests": [{"id": "r1", "kind": "update", "targets": ["zcp"], "at": "2026-12-13T10:14:00Z", "done": true,
   "outcome": {"zcp": {"state": "failed", "why": "smoke failed", "version": "v9.441.0", "at": "2026-12-13T10:15:00Z"}}}],
 "pin": null
}`

// witness: internal/loader/loader.go | 	Receipts     []Receipt           `json:"requests"` // newest last → 	Receipts     []Receipt           `json:"receipts"` // newest last
func TestDecodeState_LdrC2_ReadsTheLoadersProjection(t *testing.T) {
	t.Parallel()
	st, err := decodeState([]byte(stateSample))
	if err != nil {
		t.Fatal(err)
	}
	if st.Policy != "unknown" || st.ZCPGeneration != 3 || st.Committed[ComponentZCP].Version != "v9.440.0" || st.Pin != nil {
		t.Errorf("state %+v", st)
	}
	code, line, done := Verdict(st, "r1")
	if code != ExitFailed || !done || line != "failed: zcp v9.441.0: smoke failed" {
		t.Errorf("verdict %d done=%v %q, want the failed receipt", code, done, line)
	}
}
