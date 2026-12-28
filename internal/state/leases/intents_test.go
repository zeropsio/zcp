package leases

import (
	"errors"
	"io/fs"
	"regexp"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/state"
	"github.com/zeropsio/zcp/internal/state/internal/disk"
)

// witness: internal/state/leases/intents.go | json.Marshal(in) → json.MarshalIndent(in, "", "  ")
func TestIntent_KYBytes_TheKeySurvivesItsWriter(t *testing.T) {
	t.Parallel()
	dir := state.At(t.TempDir())
	k := Key{Repo: "repo", Branch: "main", Pool: "pool"}
	release, err := HoldKeys(t.Context(), dir, k.Repo, k.Branch, []string{k.Pool})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 8, 1, 3, 4, 5, 6, time.FixedZone("east", 3600))
	in, err := CreateIntent(dir, k.Pool, "id<&>", k.Name(), now)
	release()
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(in.Key) || !regexp.MustCompile(`^lease-intents/[0-9a-f]{16}\.json$`).MatchString(in.name) {
		t.Fatal("unexpected key or filename format")
	}
	want := `{"pool":"pool","poolServiceId":"id\u003c\u0026\u003e","keyLock":"` + k.Name() + `","key":"` + in.Key + `","startedAt":"2026-08-01T02:04:05.000000006Z"}`
	if raw, err := disk.Read(dir, in.name); err != nil || string(raw) != want {
		t.Fatalf("unexpected intent bytes (%v)", err)
	}
	if KeysSupported {
		for path, mode := range map[string]fs.FileMode{"lease-intents": 0o700, in.name: 0o600} {
			if info, err := disk.Info(dir, path); err != nil || info.Mode().Perm() != mode {
				t.Fatalf("%s: %v (%v)", path, info, err)
			}
		}
	}
	list, err := Intents(dir, k.Pool)
	if err != nil || len(list) != 1 || list[0] != in {
		t.Fatalf("reservation did not round trip (%v)", err)
	}
	unlock, err := TryIntentKey(dir, list[0])
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if !list[0].Present() {
		t.Fatal("the intent disappeared with its writer")
	}
}

// witness: internal/state/leases/intents.go | in.Key == "" → false
func TestIntent_KYRead_OnlyReadableIntentsOfThePoolRemainEligible(t *testing.T) {
	t.Parallel()
	dir := state.At(t.TempDir())
	if list, err := Intents(dir, "pool"); list != nil || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing folder returned %d intents (%v)", len(list), err)
	}
	const older = `{"pool":"pool","key":"first","keyLock":"lease-gone.lock","extra":true}`
	form := disk.Form{Dir: 0o700, File: 0o600}
	for name, raw := range map[string]string{
		"a.json":      older,
		"left.json":   `{"pool":"pool","key":"second"}`,
		"empty.json":  "",
		"cut.json":    `{"pool":"pool","key":"partial"`,
		"type.json":   `{"pool":"pool","key":"key","startedAt":1}`,
		"other.json":  `{"pool":"else","key":"foreign"}`,
		"no-key.json": `{"pool":"pool"}`,
		"a.tmp":       older,
		"dir.json/x":  older,
	} {
		if err := disk.Create(dir, "lease-intents/"+name, []byte(raw), form); err != nil {
			t.Fatal(err)
		}
	}
	list, err := Intents(dir, "pool")
	if err != nil || len(list) != 2 || list[0].Key != "first" || list[0].StartedAt != "" || list[1].Key != "second" {
		t.Fatalf("want the two readable intents in filename order, got %d (%v)", len(list), err)
	}
	if err := disk.Folder(dir, "locks", 0o700); err != nil {
		t.Fatal(err)
	}
	in := list[0]
	unlock, err := TryIntentKey(dir, in)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err := disk.Replace(dir, "lease-intents/a.json", []byte(`{"key":42}`), disk.Form{File: 0o600, Temp: ".test-*.tmp"}); err != nil {
		t.Fatal(err)
	}
	if in.Present() {
		t.Fatal("an unreadable reservation still qualifies for replay")
	}
	if err := disk.Replace(dir, "lease-intents/a.json", []byte(older), disk.Form{File: 0o600, Temp: ".test-*.tmp"}); err != nil {
		t.Fatal(err)
	}
	if err := in.Remove(); err != nil || in.Present() || !list[1].Present() {
		t.Fatalf("removing one intent affected the wrong reservation (%v)", err)
	}
	if entries, err := disk.List(dir, "lease-intents"); err != nil || len(entries) != 8 {
		t.Fatalf("unexpected files left: %v (%v)", entries, err)
	}
}
