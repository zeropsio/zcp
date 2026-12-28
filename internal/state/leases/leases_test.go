// Tests for: internal/state/leases (leases_SENTENCES.md).
package leases

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/state"
	"github.com/zeropsio/zcp/internal/topology"
)

// recorded is a folder of records v9.830.0 wrote with its own code.
func recorded(t *testing.T) (folder string, dir state.Dir) {
	t.Helper()
	folder = t.TempDir()
	if err := os.CopyFS(folder, os.DirFS("testdata/v9.830.0")); err != nil {
		t.Fatal(err)
	}
	return folder, state.At(folder)
}

func seed(t *testing.T, folder, name, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(folder, "leases"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "leases", name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// witness: internal/state/leases/record.go | json:"startHead,omitempty" → json:"startHead"
// witness: internal/state/leases/record.go | Calls []string `json:"calls,omitempty"` → Calls []string `json:"-"`
// witness: internal/state/leases/leases.go | json.MarshalIndent(rec, "", "  ") → json.MarshalIndent(rec, "", "\t")
func TestHeld_LESame_AnEarlierRecordIsWrittenAgainAsItWas(t *testing.T) {
	t.Parallel()
	folder, dir := recorded(t)
	recs, err := All(dir)
	if err != nil || len(recs) != 4 {
		t.Fatalf("All = %+v, %v, want the four records", recs, err)
	}
	for _, rec := range recs {
		path := filepath.Join(folder, "leases", rec.Alias()+".json")
		was, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		held, err := Hold(dir, rec.Alias())
		if err != nil {
			t.Fatal(err)
		}
		rec.CanDrop = true
		if err := held.Write(rec); err != nil {
			t.Fatal(err)
		}
		if again, _, err := held.Read(); err != nil || again.CanDrop {
			t.Errorf("%s read again may be dropped: %v (%v), want what only the call that took it knows left out", rec.Alias(), again.CanDrop, err)
		}
		held.Release()
		if is, err := os.ReadFile(path); err != nil || string(is) != string(was) {
			t.Errorf("%s written again is %s (%v), want %s", rec.Alias(), is, err, was)
		}
	}
	whole := recs[1]
	for field := range reflect.TypeFor[Record]().NumField() {
		f := reflect.TypeFor[Record]().Field(field)
		if slices.Contains([]string{"HolderID", "CanDrop", "StartRefused", "Caller", "TakenOverAt"}, f.Name) {
			continue // the other records have them
		}
		if reflect.ValueOf(whole).Field(field).IsZero() {
			t.Errorf("%s of the whole record reads empty", f.Name)
		}
	}
}

// witness: internal/state/leases/record.go | json:"containerHostname → json:"hostname
func TestRead_LEOlder_ARecordWithoutTheLaterFields(t *testing.T) {
	t.Parallel()
	folder := t.TempDir()
	seed(t, folder, "devpool-3.json", `{"poolHostname":"devpool","poolServiceId":"svc","containerId":"c-3","containerNumber":3,
		"containerHostname":"node-id-3.runtime.devpool.zerops","lease":"secret","branch":"feat","acquiredAt":"2026-10-01T10:00:00Z",
		"parked":true,"checkoutPending":"x","notAnswering":{"since":1},"devServers":[1,2]}`)
	got, found, err := Read(state.At(folder), "devpool-3")
	want := Record{
		PoolHostname: "devpool", PoolServiceID: "svc", ContainerID: "c-3", ContainerNumber: 3,
		ContainerHostname: "node-id-3.runtime.devpool.zerops", Lease: "secret", Branch: "feat", AcquiredAt: "2026-10-01T10:00:00Z",
	}
	if err != nil || !found || !reflect.DeepEqual(got, want) {
		t.Errorf("Read = %+v, %v, %v, want %+v", got, found, err, want)
	}
}

// witness: internal/state/leases/leases.go | err = rec.isOf(alias) → err = nil
// witness: internal/state/leases/leases.go | if (found || err != nil) && !yield(rec, err) { → if found && !yield(rec, err) {
// witness: internal/state/leases/record.go | case platform.ValidateLeaseAlias(alias) != nil: → case platform.ValidateLeaseAlias(alias) == nil && alias == "":
func TestAll_LEUnread_ToldWithItsFileAndNeverMissing(t *testing.T) {
	t.Parallel()
	folder, dir := recorded(t)
	seed(t, folder, "devpool-5.json", "{")
	seed(t, folder, "devpool-6.json", `{"poolHostname":"devpool","containerNumber":7}`)
	seed(t, folder, "Not_An-Alias.json", "{}")
	seed(t, folder, "Dev_Pool-8.json", `{"poolHostname":"Dev_Pool","containerNumber":8}`)
	seed(t, folder, ".lease-123.tmp", "{")
	if err := os.MkdirAll(filepath.Join(folder, "leases", "pools"), 0o700); err != nil {
		t.Fatal(err)
	}
	var unread []string
	read := 0
	for _, err := range each(dir) {
		if err == nil {
			read++
			continue
		}
		var u *UnreadError
		if !errors.As(err, &u) || u.Err == nil || u.Folder != filepath.Join(folder, "leases") || !strings.Contains(u.Error(), u.Path) {
			t.Fatalf("unread = %+v, want why, and where it lies", err)
		}
		unread = append(unread, filepath.Base(u.Path))
	}
	if want := []string{"Dev_Pool-8.json", "Not_An-Alias.json", "devpool-5.json", "devpool-6.json"}; !slices.Equal(unread, want) || read != 4 {
		t.Errorf("unread %v beside %d records, want %v beside 4", unread, read, want)
	}
	recs, err := All(dir)
	if u := (*UnreadError)(nil); !errors.As(err, &u) || filepath.Base(u.Path) != unread[0] || recs != nil {
		t.Errorf("All = %v, %v, want the first unread one and no record", recs, err)
	}
	for alias, wantUnread := range map[string]bool{"devpool-5": true, "devpool-6": true, "devpool-7": false} {
		_, found, err := Read(dir, alias)
		if found || errors.As(err, new(*UnreadError)) != wantUnread {
			t.Errorf("Read(%s) = %v, %v, want unread %v", alias, found, err, wantUnread)
		}
	}
	if recs, err := All(state.At(filepath.Join(folder, "none"))); err != nil || len(recs) != 0 {
		t.Errorf("a folder never made holds %+v, %v, want nothing", recs, err)
	}
}

// witness: internal/state/leases/leases.go | Task: r.Task, Start → Task: r.Lease, Start
// witness: internal/state/leases/leases.go | card.Start = nil → card.Task = ""
func TestCards_LECard_NeverTheSecret(t *testing.T) {
	t.Parallel()
	folder, dir := recorded(t)
	seed(t, folder, "devpool-5.json", "{")
	cards := Cards(dir)
	told := fmt.Sprintf("%+v", cards)
	if strings.Contains(told, "secret") {
		t.Errorf("the cards hold a secret: %s", told)
	}
	if len(cards) != 4 || cards[2].Start != nil {
		t.Fatalf("cards = %s, want four, the refused start left out", told)
	}
	want := Card{
		Alias: "devpool-2", Pool: "devpool", ContainerHostname: "node-id-2.runtime.devpool.zerops",
		Branch: "feat/a<b>&c", Repo: "https://git.example.com/app/web", HQ: &hq.RepoRef{AppID: "app-1", Repo: "web"}, Task: "task-1",
		Start:      &topology.LeaseStart{Base: &topology.ChangeVersion{Number: 7, Version: 3}, Without: []int{8}, Combine: []int{7, 9}},
		AcquiredAt: "2026-12-01T10:00:00.123456789Z",
	}
	if !reflect.DeepEqual(cards[1], want) {
		t.Errorf("card = %+v, want %+v", cards[1], want)
	}
}

// witness: internal/state/leases/leases.go | errors.Join(h.holds(), rec.isOf(h.alias)) → errors.Join(h.holds(), rec.isOf(rec.Alias()))
// witness: internal/state/leases/leases.go | if h.release == nil { → if h.alias == "" {
// witness: internal/state/leases/leases.go | case platform.ValidateLeaseAlias(alias) != nil: → case platform.ValidateLeaseAlias(alias) == nil && alias == "":
func TestHold_LEOwn_ItsOwnAliasOnly(t *testing.T) {
	t.Parallel()
	folder, dir := recorded(t)
	held, err := Hold(dir, "devpool-1")
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := Read(dir, "devpool-2")
	if err != nil {
		t.Fatal(err)
	}
	if err := held.Write(other); err == nil {
		t.Error("the hold of devpool-1 wrote a record of devpool-2")
	}
	if err := errors.Join(held.Remove(), held.Remove()); err != nil {
		t.Errorf("Remove = %v, want none, also of a record already gone", err)
	}
	if _, found, err := held.Read(); found || err != nil {
		t.Errorf("after the removal Read = %v, %v, want no record", found, err)
	}
	held.Release()
	held.Release()
	own := Record{PoolHostname: "devpool", ContainerNumber: 1}
	if _, _, err := held.Read(); err == nil || held.Write(own) == nil || held.Remove() == nil {
		t.Error("a released hold still reads, writes or removes")
	}
	if _, found, err := Read(dir, "devpool-1"); found || err != nil {
		t.Errorf("after the release devpool-1 = %v, %v, want no record", found, err)
	}
	if _, found, err := Read(dir, "devpool-2"); !found || err != nil {
		t.Errorf("devpool-2 = %v, %v, want it left", found, err)
	}
	for _, alias := range []string{"../x-1", "Dev-1", "devpool", ""} {
		if held, err := Hold(dir, alias); err == nil {
			held.Release()
			t.Errorf("Hold(%q) holds", alias)
		}
	}
	if _, err := os.Stat(filepath.Join(folder, "x-1.lock")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a lock lies outside its folder: %v", err)
	}
}
