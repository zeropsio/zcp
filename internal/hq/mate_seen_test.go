package hq

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// A read of the Mate's state carries the file's wakes as they stood before
// HQ was asked, never one named while HQ answered; a wake delivery patches no
// read, and a patch keeps the wakes of the read it patched.
// witness: internal/hq/mate_read.go | read.wakes = names.Wakes() → _ = names
// witness: internal/hq/mate_delivered.go | d.Type != DeliveryMerged && d.Type != DeliveryStage && d.Type != DeliveryBuild, → d.Type != DeliveryMerged && d.Type != DeliveryStage && d.Type != DeliveryBuild && d.Type != DeliveryWake,
func TestMateRead_MSSeen_AReadCarriesTheWakesTheFileStoodWith(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.json")
	name := func(wakes string) {
		if err := os.WriteFile(path, []byte(`{"link":"linked","merged":[],"wake":[`+wakes+`]}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	w0, w1 := `{"delivery":"w0","number":2}`, `{"delivery":"w1","number":3}`
	name(w0 + "," + w1)
	id := Identity{Origin: "https://hq.example", Key: "key", ProjectID: "project"}
	doer := mateStateDoer(func(*http.Request) (*http.Response, error) {
		// A wake delivered while HQ answers: the answer may not list its change.
		name(w0 + "," + w1 + `,{"delivery":"w2","number":4}`)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"mate":{` + stateFacts + `}}`)), Header: make(http.Header)}, nil
	})
	source := NewHQMateStateSource(doer, id, path)
	names := source.Named()
	read := (Identity{State: source}).ReadMateAfter(names, MatePartRepos, MatePartChanges)
	if err := read.Err(); err != nil {
		t.Fatalf("the read: %v", err)
	}
	want := []MateWake{{Delivery: "w0", Number: 2}, {Delivery: "w1", Number: 3}}
	if !reflect.DeepEqual(read.Wakes(), want) {
		t.Errorf("the read carries %v, want %v: the file's wakes before HQ was asked", read.Wakes(), want)
	}
	if patched, ok := read.Delivered(MateDelivery{Delivery: "w2", Type: DeliveryWake}, nil); ok {
		t.Errorf("a wake patched the read to %v: a wake is worked only on a whole read asked after the file named it", patched.Wakes())
	}
	if merged, ok := read.Delivered(MateDelivery{Delivery: "m1", Type: DeliveryMerged, Repo: "web", Sha: "b"}, nil); !ok || !reflect.DeepEqual(merged.Wakes(), want) {
		t.Errorf("a merge patched the read to wakes %v (ok %v), want %v: a patch keeps its read's wakes", merged.Wakes(), ok, want)
	}
	if read := (Identity{}).ReadMateAfter(names, MatePartRepos); read.Cause != ErrNoIdentity {
		t.Errorf("no source: cause %v, want ErrNoIdentity", read.Cause)
	}
}
