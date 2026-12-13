package hq

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// A read of the Mate's state carries the wakes the file's deliveries named
// before HQ was asked that the caller had not acted on, never one named while
// HQ answered; a wake delivery patches no read, and a patch carries no wake.
// witness: internal/hq/mate_read.go | read.wakes = names.WakesAfter(acted) → _ = names
// witness: internal/hq/mate_state.go | if !acted[wake.Delivery] && !seen[wake.Delivery] { → if !seen[wake.Delivery] {
// witness: internal/hq/mate_delivered.go | case d.Type == DeliveryChangeEnded, d.Type == DeliveryWake, → case d.Type == DeliveryChangeEnded,
// witness: internal/hq/mate_delivered.go | next.wakes = nil → _ = 0
func TestMateRead_MSSeen_AReadCarriesOnlyTheWakesItSaw(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.json")
	name := func(deliveries string) {
		if err := os.WriteFile(path, []byte(`{"link":"linked","merged":[],"deliveries":[`+deliveries+`]}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	w0, w1 := `{"delivery":"w0","type":"wake","number":2}`, `{"delivery":"w1","type":"wake","number":3}`
	name(w0 + "," + w1)
	id := Identity{Origin: "https://hq.example", Key: "key", ProjectID: "project"}
	doer := mateStateDoer(func(*http.Request) (*http.Response, error) {
		// A wake delivered while HQ answers: the answer may not list its change.
		name(w0 + "," + w1 + `,{"delivery":"w2","type":"wake","number":4}`)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"mate":{` + stateFacts + `}}`)), Header: make(http.Header)}, nil
	})
	source := NewHQMateStateSource(doer, id, path)
	names := source.Named()
	read := (Identity{State: source}).ReadMateAfter(names, map[string]bool{"w0": true}, MatePartRepos, MatePartChanges)
	if err := read.Err(); err != nil {
		t.Fatalf("the read: %v", err)
	}
	if want := []MateWake{{Delivery: "w1", Number: 3}}; !reflect.DeepEqual(read.Wakes(), want) {
		t.Errorf("the read carries %v, want %v: only the wake delivered before HQ was asked and not acted on", read.Wakes(), want)
	}
	run := PreviewsRun
	if patched, ok := read.Delivered(MateDelivery{Delivery: "w2", Type: DeliveryWake, Number: 4, Previews: &run}, nil); ok {
		t.Errorf("a wake patched the read to %v: a wake is acted on only with a whole read asked after the file named it", patched.Wakes())
	}
	if merged, ok := read.Delivered(MateDelivery{Delivery: "m1", Type: DeliveryMerged, Repo: "web", Sha: "b"}, nil); !ok || len(merged.Wakes()) != 0 {
		t.Errorf("a merge patched the read to wakes %v (ok %v), want none: a wake travels with one read", merged.Wakes(), ok)
	}
	if read := (Identity{}).ReadMateAfter(names, nil, MatePartRepos); read.Cause != ErrNoIdentity {
		t.Errorf("no source: cause %v, want ErrNoIdentity", read.Cause)
	}
}

// The file's wakes come once each, oldest first, from both its wake list and
// its deliveries: 33 wakes the list of 32 holds w2 on of.
// witness: internal/hq/mate_state.go | if !delivered[wake.Delivery] { → if true {
func TestMateRead_MSSeenOrder_TheFilesWakesComeOnceOldestFirst(t *testing.T) {
	t.Parallel()
	var deliveries, wakes, want []string
	for i := 1; i <= 33; i++ {
		deliveries = append(deliveries, fmt.Sprintf(`{"delivery":"w%d","type":"wake","number":15}`, i))
		want = append(want, fmt.Sprintf("w%d", i))
		if i > 1 {
			wakes = append(wakes, fmt.Sprintf(`{"delivery":"w%d","number":15}`, i))
		}
	}
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte(`{"merged":[],"deliveries":[`+strings.Join(deliveries, ",")+`],"wake":[`+strings.Join(wakes, ",")+`]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	named := readMateStateNamed(path).WakesAfter(nil)
	got := make([]string, 0, len(named))
	for _, wake := range named {
		got = append(got, wake.Delivery)
	}
	if !slices.Equal(got, want) {
		t.Errorf("the file's wakes are %v, want %v", got, want)
	}
}
