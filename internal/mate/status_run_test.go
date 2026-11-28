package mate

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// witness: internal/mate/status.go | json:"runs,omitempty" → json:"runs"
func TestStatus_MSRuns_StandupWritesPreserveTheRunSnapshot(t *testing.T) {
	t.Parallel()
	fixture, err := os.ReadFile("../tools/testdata/mate-contract/status.version-runs.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		seed []byte
	}{
		{name: "published runs", seed: fixture},
		{name: "cleared runs", seed: []byte(`{"version":1,"runs":[]}`)},
		{name: "absent runs", seed: []byte(`{"version":1}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var want map[string]any
			if err := json.Unmarshal(tc.seed, &want); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "status.json")
			if err := os.WriteFile(path, tc.seed, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := UpdateStandup(path, func(s *StandupStatus) { s.State = StandupRunning }); err != nil {
				t.Fatal(err)
			}
			written, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]any
			if err := json.Unmarshal(written, &got); err != nil {
				t.Fatal(err)
			}
			const key = "runs"
			gotRuns, gotKey := got[key]
			wantRuns, wantKey := want[key]
			if gotKey != wantKey || !reflect.DeepEqual(gotRuns, wantRuns) {
				t.Fatalf("runs = %v (present %t), want %v (present %t)", gotRuns, gotKey, wantRuns, wantKey)
			}
		})
	}
}
