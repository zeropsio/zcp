// Tests for: internal/state/leases (leases_SENTENCES.md).
package leases

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"reflect"
	"testing"

	"github.com/zeropsio/zcp/internal/state"
	"github.com/zeropsio/zcp/internal/state/internal/disk"
	"github.com/zeropsio/zcp/internal/topology"
)

// witness: internal/state/leases/placements.go | key[:16] → key[:8]
func TestPlacement_EHBranch_OnlyTheNamedBranchLosesItsStartAtOpen(t *testing.T) {
	t.Parallel()
	dir := state.At(t.TempDir())
	key := sha256.Sum256([]byte("app\x00Web\x00topic/one"))
	name := fmt.Sprintf("lease-placements/%x.json", key[:16])
	const whole = `{"base":{"number":7,"version":3},"without":[2],"combine":[7,9]}`
	if err := disk.Create(dir, name, []byte(whole), disk.Form{Dir: 0o700, File: 0o600}); err != nil {
		t.Fatal(err)
	}
	start := topology.LeaseStart{Base: &topology.ChangeVersion{Number: 7, Version: 3}, Without: []int{2}, Combine: []int{7, 9}}
	if got, found, err := Placement(dir, "app", "Web", "topic/one"); err != nil || !found || !reflect.DeepEqual(got, start) {
		t.Fatalf("placement = %+v, %v, %v, want %+v", got, found, err, start)
	}
	for _, tt := range []struct {
		start topology.LeaseStart
		want  string
	}{
		{topology.LeaseStart{}, `{"without":null}`},
		{topology.LeaseStart{Without: []int{}}, `{"without":[]}`},
		{start, whole},
	} {
		if err := KeepPlacement(dir, "app", "Web", "topic/one", tt.start); err != nil {
			t.Fatal(err)
		}
		if got, err := disk.Read(dir, name); err != nil || string(got) != tt.want {
			t.Errorf("%s holds %s (%v), want %s", name, got, err, tt.want)
		}
	}
	if info, err := disk.Info(dir, name); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("placement = %v, %v, want mode 0600", info, err)
	}
	if err := KeepPlacement(dir, "app", "web", "topic/one", start); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := ForgetPlacement(dir, "app", "Web", "topic/one"); err != nil {
			t.Fatal(err)
		}
	}
	if _, found, err := Placement(dir, "app", "Web", "topic/one"); err != nil || found {
		t.Errorf("forgotten placement = %v, %v", found, err)
	}
	if _, found, err := Placement(dir, "app", "web", "topic/one"); err != nil || !found {
		t.Errorf("other repository's placement = %v, %v", found, err)
	}
}

// witness: internal/state/leases/placements.go | return start, err == nil, err → return start, true, nil
func TestPlacement_EHUnread_ABrokenPlacementStopsOpening(t *testing.T) {
	t.Parallel()
	dir := state.At(t.TempDir())
	name := placementFile("app", "repo", "topic")
	if _, found, err := Placement(dir, "app", "repo", "topic"); found || err != nil {
		t.Fatalf("missing placement = %v, %v", found, err)
	}
	for _, tt := range []struct {
		data  string
		found bool
	}{
		{"", false}, {`{"base":`, false}, {`{"without":"two"}`, false},
		{"null", true}, {"{}", true}, {`{"unknown":1}`, true},
	} {
		if err := disk.Create(dir, name, []byte(tt.data), disk.Form{Dir: 0o700, File: 0o600}); err != nil {
			t.Fatal(err)
		}
		got, found, err := Placement(dir, "app", "repo", "topic")
		if found != tt.found || (err == nil) != tt.found || !reflect.DeepEqual(got, topology.LeaseStart{}) {
			t.Errorf("placement of %q = %+v, %v, %v", tt.data, got, found, err)
		}
		if !tt.found && !errors.As(err, new(*json.SyntaxError)) && !errors.As(err, new(*json.UnmarshalTypeError)) {
			t.Errorf("placement of %q lost the decode error: %v", tt.data, err)
		}
		if err := ForgetPlacement(dir, "app", "repo", "topic"); err != nil {
			t.Fatal(err)
		}
	}
	if err := disk.Folder(dir, name, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, found, err := Placement(dir, "app", "repo", "topic"); found || !errors.As(err, new(*fs.PathError)) {
		t.Errorf("directory at placement = %v, %v, want a read error", found, err)
	}
}
