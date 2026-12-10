package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/runtime"
)

// witness: cmd/zcp/inventory.go | json:"readAt" → json:"observedAt"
func TestInventory_INWire_EmitsTheContractTwoFixture(t *testing.T) {
	t.Parallel()
	fixture, err := os.ReadFile("../../internal/tools/testdata/mate-contract/inventory.json")
	if err != nil {
		t.Fatal(err)
	}
	started := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name    string
		result  ops.Inventory
		readErr error
		want    []byte
		exit    int
	}{
		{
			name: "partial answer",
			result: ops.Inventory{
				Hosts: []ops.InventoryHost{{Host: "devpool-1", Answered: true}, {Host: "devpool-2"}, {Host: "webdev", Answered: true}},
				Lines: []ops.InventoryLine{
					{Repo: "app", Host: "devpool-1", Branch: "layout", Head: "1111111111111111111111111111111111111111", Kind: "lease",
						Alias: "devpool-1", Unsaved: 2, Unpushed: 1, Address: "https://devpool-4001.example.test"},
					{Repo: "app", Host: "webdev", Branch: "navigation", Head: "2222222222222222222222222222222222222222", Kind: "worktree",
						Path: "/tmp/wt-navigation", Unsaved: 1},
					{Repo: "app", Host: "webdev", Branch: "search", Head: "3333333333333333333333333333333333333333", Kind: "branch", Unpushed: 3},
				},
			},
			want: fixture,
		},
		{
			name: "nothing could be read", readErr: errors.New("inventory: no host answered"),
			want: []byte(`{"error":"inventory: no host answered"}`), exit: 1,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var body bytes.Buffer
			code := writeInventory(&body, started, func(ctx context.Context) (ops.Inventory, error) {
				if deadline, ok := ctx.Deadline(); !ok || !deadline.Equal(started.Add(3*time.Second)) {
					t.Errorf("deadline = %s, want three seconds after the read began", deadline)
				}
				return tt.result, tt.readErr
			})
			if code != tt.exit || bytes.Count(body.Bytes(), []byte("\n")) != 1 {
				t.Fatalf("exit = %d, stdout = %q", code, body.String())
			}
			var got, want any
			if err := json.Unmarshal(body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(tt.want, &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("stdout = %s, want %s", body.Bytes(), tt.want)
			}
		})
	}
}

// witness: cmd/zcp/inventory.go | if err := read.Err(); err != nil && !hq.IsUnavailable(err) { → if err := read.Err(); err != nil {
func TestInventory_INState_ReportsAnUnreadStateButNotAnUnavailableHQ(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		status int
		body   string
		mate   bool
		failed bool
	}{
		{name: "undecodable answer", status: http.StatusOK, body: "invalid json", mate: true, failed: true},
		{name: "HQ refuses", status: http.StatusForbidden, body: `{"code":"forbidden"}`, mate: true, failed: true},
		{name: "HQ unavailable", status: http.StatusServiceUnavailable, body: `{"code":"unavailable"}`, mate: true},
		{name: "Mate disabled", status: http.StatusOK, body: "invalid json"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			rt := runtime.Info{StateDir: dir, MateEnabled: tt.mate}
			identity := hq.Identity{Origin: "https://hq.example.test", Key: "project-key", ProjectID: "project"}
			identity.State = hq.NewHQMateStateSource(stateAnswer{status: tt.status, body: tt.body}, identity, filepath.Join(dir, "state.json"))
			inventory, err := readProjectInventory(t.Context(), rt, identity)
			if tt.failed {
				if err == nil || hq.IsUnavailable(err) {
					t.Fatalf("inventory error = %v, want the state read failure", err)
				}
				t.Logf("inventory reported %v", err)
			} else if err != nil || len(inventory.Hosts) != 0 || len(inventory.Lines) != 0 {
				t.Fatalf("inventory = %+v, error = %v, want an empty project inventory", inventory, err)
			}
		})
	}
}

// stateAnswer is an HQ answering every request with one status and body.
type stateAnswer struct {
	status int
	body   string
}

func (a stateAnswer) Do(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: a.status, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(a.body))}, nil
}

// witness: cmd/zcp/mate.go | []string{inventoryVerb, mateCapabilityPreviews, mateCapabilityPreviewsWake, mateCapabilityChangeNumbers} → []string{mateCapabilityPreviews, mateCapabilityPreviewsWake, mateCapabilityChangeNumbers}
func TestMateStatus_INCapability_AdvertisesInventory(t *testing.T) {
	t.Parallel()
	for _, version := range []string{"dev", "v9.400.0"} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				body, err := json.Marshal(readMateStatus(version, true))
				if err != nil {
					t.Fatal(err)
				}
				var answer struct {
					Contract     int      `json:"contract"`
					Capabilities []string `json:"capabilities"`
				}
				if err := json.Unmarshal(body, &answer); err != nil {
					t.Fatal(err)
				}
				if answer.Contract != 2 || !slices.Contains(answer.Capabilities, "inventory") {
					t.Fatalf("contract = %d, capabilities = %v, want inventory under contract 2", answer.Contract, answer.Capabilities)
				}
			})
		})
	}
}
