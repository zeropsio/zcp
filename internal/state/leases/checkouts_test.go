package leases

import (
	"errors"
	"io/fs"
	"reflect"
	"slices"
	"testing"

	"github.com/zeropsio/zcp/internal/state"
	"github.com/zeropsio/zcp/internal/state/internal/disk"
)

// witness: internal/state/leases/checkouts.go | Temp: ".checkout-*.tmp" → Temp: ""
// witness: internal/state/leases/checkouts.go | json:"pools" → json:"pools,omitempty"
func TestKeepCheckout_CVCheckout_OtherWritersKeepTheirOwnFiles(t *testing.T) {
	t.Parallel()
	dir := state.At(t.TempDir())
	const name = "start-checkouts/app.json"
	const old = `{"repository":"app","appId":"id","pools":null,"path":"app-code","pid":7}`
	if err := disk.Create(dir, name+".tmp", []byte(old), disk.Form{Dir: 0o700, File: 0o600}); err != nil {
		t.Fatal(err)
	}
	c := Checkout{Repository: "app", AppID: "id", Path: "app-code", PID: 7}
	for _, tt := range []struct {
		pools          []string
		serving, start string
		want           string
	}{
		{nil, "", "", old},
		{[]string{}, "", "", `{"repository":"app","appId":"id","pools":[],"path":"app-code","pid":7}`},
		{[]string{"web"}, "a&b", "start", `{"repository":"app","appId":"id","pools":["web"],"path":"app-code","serving":"a\u0026b","pid":7,"start":"start"}`},
	} {
		c.Pools, c.Serving, c.Start = tt.pools, tt.serving, tt.start
		if err := KeepCheckout(dir, c); err != nil {
			t.Fatal(err)
		}
		if raw, err := disk.Read(dir, name); err != nil || string(raw) != tt.want {
			t.Errorf("checkout = %s (%v), want %s", raw, err, tt.want)
		}
	}
	if info, err := disk.Info(dir, name); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("checkout file = %v (%v), want mode 0600", info, err)
	}
	if err := RemoveCheckout(dir, c.Repository); err != nil {
		t.Fatal(err)
	}
	if _, err := disk.Read(dir, name); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("checkout remains (%v)", err)
	}
	if raw, err := disk.Read(dir, name+".tmp"); err != nil || string(raw) != old {
		t.Errorf("another writer's temporary file holds %s (%v), want %s", raw, err, old)
	}
}

// witness: internal/state/leases/checkouts.go | if !eligible(c) { → if !eligible(c) && !stale(c) {
// witness: internal/state/leases/checkouts.go | disk.Remove(dir, name) → RemoveCheckout(dir, c.Repository)
func TestFirstCheckout_CVPool_OnlyMatchingCheckoutsCanGoStale(t *testing.T) {
	t.Parallel()
	dir := state.At(t.TempDir())
	eligible := func(c Checkout) bool { return slices.Contains(c.Pools, "web") }
	stale := func(c Checkout) bool {
		if !eligible(c) {
			t.Errorf("inspected another pool's checkout %+v", c)
		}
		return c.Path == ""
	}
	if _, found, _ := FirstCheckout(dir, eligible, stale); found {
		t.Fatal("found a checkout without a folder")
	}
	const folder = "start-checkouts/"
	const gone = "d.json"
	files := map[string]string{
		".checkout-1.tmp": `{"pools":["web"],"path":"unfinished"}`,
		"a.json":          "",
		"b.json":          `{"pools":["web"]`,
		"c.json":          `{"pools":["web"],"pid":"7"}`,
		"ca.json":         `{"repository":"api","pools":["api"]}`,
		gone:              `{"repository":"z","pools":["web"]}`,
		"e.json":          `{"repository":"app","appId":"id","pools":["web"],"path":"app-code","pid":7,"extra":true}`,
		"z.json":          `{"repository":"z","pools":["web"],"path":"z-code"}`,
	}
	for name, raw := range files {
		if err := disk.Create(dir, folder+name, []byte(raw), disk.Form{Dir: 0o700, File: 0o600}); err != nil {
			t.Fatal(err)
		}
	}
	got, found, _ := FirstCheckout(dir, eligible, stale)
	want := Checkout{Repository: "app", AppID: "id", Pools: []string{"web"}, Path: "app-code", PID: 7}
	if !found || !reflect.DeepEqual(got, want) {
		t.Errorf("first checkout = %+v, %v, want %+v", got, found, want)
	}
	if _, err := disk.Read(dir, folder+gone); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("stale checkout remains (%v)", err)
	}
	delete(files, gone)
	for name, want := range files {
		if raw, err := disk.Read(dir, folder+name); err != nil || string(raw) != want {
			t.Errorf("%s holds %s (%v), want %s", name, raw, err, want)
		}
	}
}
