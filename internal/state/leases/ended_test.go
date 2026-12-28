// Tests for: internal/state/leases (leases_SENTENCES.md).
package leases

import (
	"errors"
	"io/fs"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/state"
	"github.com/zeropsio/zcp/internal/state/internal/disk"
)

func seedEnded(t *testing.T, dir state.Dir, name, data string) {
	t.Helper()
	if err := disk.Create(dir, "leases-ended/"+name, []byte(data), disk.Form{Dir: 0o700, File: 0o600}); err != nil {
		t.Fatal(err)
	}
}

// witness: internal/state/leases/ended.go | json:"acquiredAt" → json:"acquiredAt,omitempty"
func TestKeepEnded_EHBytes_TheSameAliasKeepsBothEnds(t *testing.T) {
	t.Parallel()
	dir := state.At(t.TempDir())
	held, err := Hold(dir, "pool-1")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	for _, tt := range []struct {
		end  Ended
		file string
		want string
	}{
		{
			Ended{Alias: "pool-1", Pool: "pool", State: "lost", At: time.Unix(1, 0).UTC()},
			"pool-1.1000000000.json",
			`{"alias":"pool-1","pool":"pool","branch":"","repo":"","state":"lost","at":"1970-01-01T00:00:01Z","acquiredAt":""}`,
		},
		{
			Ended{
				Alias: "pool-1", Pool: "pool", Branch: "a&b", Repo: "repo", State: "released",
				At: time.Unix(1, 9).UTC(), AcquiredAt: "second", Why: "idle", For: "next",
				Untold: []string{"a", "b"}, Hosts: []string{"web"}, StableNumber: 3,
			},
			"pool-1.1000000009.json",
			`{"alias":"pool-1","pool":"pool","branch":"a\u0026b","repo":"repo","state":"released","at":"1970-01-01T00:00:01.000000009Z","acquiredAt":"second","why":"idle","for":"next","untold":["a","b"],"hosts":["web"],"stableNumber":3}`,
		},
	} {
		if err := held.KeepEnded(func() Ended { return tt.end }, func(time.Time) bool { return false }); err != nil {
			t.Fatal(err)
		}
		name := "leases-ended/" + tt.file
		if raw, err := disk.Read(dir, name); err != nil || string(raw) != tt.want {
			t.Errorf("%s holds %s (%v), want %s", name, raw, err, tt.want)
		}
		if info, err := disk.Info(dir, name); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("%s has mode %v (%v), want 0600", name, info, err)
		}
		if got, ok := LatestEnded(dir, tt.end.Alias); !ok || !reflect.DeepEqual(got, tt.end) {
			t.Errorf("latest = %+v, %v, want %+v", got, ok, tt.end)
		}
	}
	if got := EndedList(dir); len(got) != 2 {
		t.Errorf("history = %+v, want both acquisitions", got)
	}
}

// witness: internal/state/leases/ended.go | ".ended-*.tmp" → "ended-*.tmp"
// witness: internal/state/leases/ended.go | strings.HasPrefix(entry.Name(), ".") → strings.HasPrefix(entry.Name(), ".lease-")
// witness: internal/state/leases/ended.go | platform.ValidateLeaseAlias(ended.Alias) == nil → ended.Alias != ""
func TestEndedList_EHList_OnlyVisibleReadableEndsCount(t *testing.T) {
	t.Parallel()
	dir := state.At(t.TempDir())
	if got := EndedList(dir); got != nil {
		t.Fatalf("absent history = %+v", got)
	}
	const older = `{"alias":"pool-2","branch":"first","at":"2001-01-01T00:00:00Z","unknown":1}`
	seedEnded(t, dir, strings.Replace(endedTemp, "*", "123", 1), older)
	for name, data := range map[string]string{
		"pool-9.2.json":  older,
		"another":        `{"alias":"pool-2","branch":"last","at":"2002-01-01T00:00:00Z"}`,
		"end.json.tmp.1": `{"alias":"pool-3"}`,
		"empty":          "",
		"cut":            `{"alias":"pool-4"`,
		"wrong":          `{"alias":"pool-5","untold":1}`,
		"bad-time":       `{"alias":"pool-6","at":"?"}`,
		"bad-alias":      `{"alias":"pool"}`,
		"missing-alias":  `{}`,
	} {
		seedEnded(t, dir, name, data)
	}
	if err := disk.Folder(dir, "leases-ended/unread.json", 0o700); err != nil {
		t.Fatal(err)
	}
	want := []Ended{
		{Alias: "pool-2", Branch: "last", At: time.Date(2002, 1, 1, 0, 0, 0, 0, time.UTC)},
		{Alias: "pool-2", Branch: "first", At: time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)},
		{Alias: "pool-3"},
	}
	if got := EndedList(dir); !reflect.DeepEqual(got, want) {
		t.Fatalf("history = %+v, want %+v", got, want)
	}
	if got, ok := LatestEnded(dir, "pool-2"); !ok || got.Branch != "last" {
		t.Errorf("latest = %+v, %v, want last", got, ok)
	}
	if _, ok := LatestEnded(dir, "pool-9"); ok {
		t.Error("the file name alone counted as a lease")
	}
}

// witness: internal/state/leases/ended.go | if expired(old.At) { → if old.Alias == h.alias && expired(old.At) {
func TestKeepEnded_EHPrune_AFailedWriteStillPrunesEveryAliasInOrder(t *testing.T) {
	t.Parallel()
	dir := state.At(t.TempDir())
	seedEnded(t, dir, "pool-2.1000000000.json", `{"alias":"pool-2","at":"1970-01-01T00:00:01Z"}`)
	seedEnded(t, dir, "different", `{"alias":"pool-3","at":"1970-01-01T00:00:02Z"}`)
	seedEnded(t, dir, "pool-4.3000000000.json", `{"alias":"pool-4","at":"1970-01-01T00:00:03Z"}`)
	if err := disk.Folder(dir, "leases-ended/pool-1.4000000000.json", 0o700); err != nil {
		t.Fatal(err)
	}
	held, err := Hold(dir, "pool-1")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	var seen []int64
	err = held.KeepEnded(func() Ended {
		return Ended{Alias: "pool-1", At: time.Unix(4, 0).UTC()}
	}, func(at time.Time) bool {
		seen = append(seen, at.Unix())
		return at.Unix() < 3
	})
	if err == nil || !slices.Equal(seen, []int64{3, 2, 1}) {
		t.Fatalf("prune saw %v (%v), want 3, 2, 1 after the failed write", seen, err)
	}
	if _, err := disk.Info(dir, "leases-ended/pool-2.1000000000.json"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the expired lease remains: %v", err)
	}
	if got := EndedList(dir); len(got) != 2 || got[0].Alias != "pool-4" || got[1].Alias != "pool-3" {
		t.Errorf("history = %+v, want the retained and the differently named files", got)
	}
	if changed, err := ChangeEnded(dir, "pool-3", "", func(e *Ended) bool {
		e.Why = "idle"
		return true
	}); err != nil || !changed {
		t.Fatalf("change = %v, %v", changed, err)
	}
	if _, err := disk.Info(dir, "leases-ended/pool-3.2000000000.json"); err != nil {
		t.Errorf("no rewrite under the recorded alias and time: %v", err)
	}
}

// witness: internal/state/leases/ended.go | return true, held.writeEnded(ended) → err = held.writeEnded(ended); return err == nil, err
func TestChangeEnded_EHEdit_AFailedRewriteStillCountsAsAnEdit(t *testing.T) {
	t.Parallel()
	dir := state.At(t.TempDir())
	seedEnded(t, dir, "other-name", `{"alias":"pool-1","acquiredAt":"ours","at":"1970-01-01T00:00:01Z"}`)
	if err := disk.Folder(dir, "leases-ended/pool-1.1000000000.json", 0o700); err != nil {
		t.Fatal(err)
	}
	for _, accept := range []bool{false, true} {
		changed, err := ChangeEnded(dir, "pool-1", "ours", func(e *Ended) bool {
			e.Why = "idle"
			return accept
		})
		if changed != accept || (err != nil) != accept {
			t.Errorf("callback returned %v, change = %v, %v", accept, changed, err)
		}
	}
}

// witness: internal/state/leases/ended.go | held, err := Hold(dir, alias) → held, err := Hold(dir, alias+"0")
// witness: internal/state/leases/ended.go | ended.Alias == alias && ended.AcquiredAt == acquiredAt → ended.Alias == alias
func TestChangeEnded_EHHold_AnEditWaitsForTheDropAndRereadsItsLease(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dir := state.At(t.TempDir())
		seedEnded(t, dir, "another", `{"alias":"pool-1","acquiredAt":"other","at":"2020-01-01T00:00:00Z"}`)
		held, err := Hold(dir, "pool-1")
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan bool, 1)
		go func() {
			changed, err := ChangeEnded(dir, "pool-1", "ours", func(e *Ended) bool {
				e.Untold = []string{"one"}
				return true
			})
			done <- changed && err == nil
		}()
		synctest.Wait()
		err = held.KeepEnded(func() Ended {
			return Ended{Alias: "pool-1", AcquiredAt: "ours", At: time.Unix(1, 0).UTC(), Why: "idle"}
		}, func(time.Time) bool { return false })
		held.Release()
		if !<-done || err != nil {
			t.Fatalf("the edit missed the drop (%v)", err)
		}
		got := EndedList(dir)
		if len(got) != 2 || got[0].Untold != nil || got[1].Why != "idle" || !slices.Equal(got[1].Untold, []string{"one"}) {
			t.Errorf("history = %+v, want the reason and the conversation on our lease alone", got)
		}
	})
}
