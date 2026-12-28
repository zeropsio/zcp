package leases

import (
	"errors"
	"io/fs"
	"slices"
	"testing"

	"github.com/zeropsio/zcp/internal/state"
	"github.com/zeropsio/zcp/internal/state/internal/disk"
)

// witness: internal/state/leases/conversations.go | c.Reused, c.At = false, kept.At → c.Reused = false
// witness: internal/state/leases/conversations.go | kept.AcquiredAt == c.AcquiredAt && → true &&
// witness: internal/state/leases/conversations.go | Temp: ".conversation-*.tmp" → Temp: ""
func TestRecordConversation_CVReuse_OnlyTheSameLeaseKeepsItsAcquirer(t *testing.T) {
	t.Parallel()
	dir := state.At(t.TempDir())
	const name = "lease-sessions/dev-1/31.json"
	const old = `{"acquiredAt":"one","pid":31,"at":"first","reused":false}`
	form := disk.Form{Dir: 0o700, File: 0o600}
	for _, path := range []string{name, name + ".tmp"} {
		if err := disk.Create(dir, path, []byte(old), form); err != nil {
			t.Fatal(err)
		}
	}
	c := Conversation{AcquiredAt: "one", PID: 31, Start: "start", At: "later", Reused: true, Serving: "a&b"}
	for _, tt := range []struct {
		lease string
		want  string
	}{
		{"one", `{"acquiredAt":"one","pid":31,"start":"start","at":"first","reused":false,"serving":"a\u0026b"}`},
		{"two", `{"acquiredAt":"two","pid":31,"start":"start","at":"later","reused":true,"serving":"a\u0026b"}`},
	} {
		c.AcquiredAt = tt.lease
		if err := RecordConversation(dir, "dev-1", c); err != nil {
			t.Fatal(err)
		}
		if raw, err := disk.Read(dir, name); err != nil || string(raw) != tt.want {
			t.Errorf("lease %s wrote %s (%v), want %s", tt.lease, raw, err, tt.want)
		}
	}
	if raw, err := disk.Read(dir, name+".tmp"); err != nil || string(raw) != old {
		t.Errorf("another writer's temporary file holds %s (%v), want %s", raw, err, old)
	}
}

// witness: internal/state/leases/conversations.go | return a.PID - b.PID → return b.PID - a.PID
// witness: internal/state/leases/conversations.go | return at != acquiredAt → return at == acquiredAt
func TestConversations_CVHolding_OnlyReadableHoldingsAreListedAndRemoved(t *testing.T) {
	t.Parallel()
	dir := state.At(t.TempDir())
	const folder = "lease-sessions/dev-2/"
	if got, _ := Conversations(dir, "dev-2"); got != nil {
		t.Fatalf("missing folder lists %+v", got)
	}
	form := disk.Form{Dir: 0o700, File: 0o600}
	left := map[string]string{
		"empty.json":          "",
		"cut.json":            `{"pid":4`,
		"type.json":           `{"pid":4,"reused":"no"}`,
		"zero.json":           `{"pid":0}`,
		"negative.json":       `{"pid":-1}`,
		"null.json":           "null",
		".conversation-1.tmp": `{"pid":7}`,
	}
	for name, raw := range left {
		if err := disk.Create(dir, folder+name, []byte(raw), form); err != nil {
			t.Fatal(err)
		}
	}
	for name, raw := range map[string]string{
		"1.json": `{"acquiredAt":"old","pid":12,"at":"first","extra":true}`,
		"9.json": `{"acquiredAt":"new","pid":2,"reused":true}`,
	} {
		if err := disk.Create(dir, folder+name, []byte(raw), form); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want ...Conversation) {
		t.Helper()
		if got, _ := Conversations(dir, "dev-2"); !slices.Equal(got, want) {
			t.Errorf("conversations = %+v, want %+v", got, want)
		}
	}
	other := Conversation{AcquiredAt: "new", PID: 2, Reused: true}
	check(other, Conversation{AcquiredAt: "old", PID: 12, At: "first"})
	c := Conversation{AcquiredAt: "new", PID: 3}
	if ready, _ := PrepareConversations(dir, "dev-2", c.AcquiredAt); !ready {
		t.Fatal("a broken neighbor blocked recording")
	}
	if err := RecordConversation(dir, "dev-2", c); err != nil {
		t.Fatal(err)
	}
	check(other, c)
	_ = ForgetConversations(dir, "dev-2", "new")
	check()
	for name, want := range left {
		if got, err := disk.Read(dir, folder+name); err != nil || string(got) != want {
			t.Errorf("%s holds %s (%v), want %s", name, got, err, want)
		}
	}
	if _, err := PrepareConversations(dir, "dev-3", c.AcquiredAt); err != nil {
		t.Fatal(err)
	}
	if err := RecordConversation(dir, "dev-3", c); err != nil {
		t.Fatal(err)
	}
	for path, mode := range map[string]fs.FileMode{"lease-sessions/dev-3": 0o700, "lease-sessions/dev-3/3.json": 0o600} {
		if info, err := disk.Info(dir, path); err != nil || info.Mode().Perm() != mode {
			t.Errorf("%s = %v (%v), want mode %v", path, info, err, mode)
		}
	}
	if err := ForgetConversations(dir, "dev-3", "new"); err != nil {
		t.Fatal(err)
	}
	if _, err := disk.Info(dir, "lease-sessions/dev-3"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("empty conversation folder remains (%v)", err)
	}
}
