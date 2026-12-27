package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
)

// witness: cmd/zcp/mate.go | []string{inventoryVerb, mateCapabilityPreviews, mateCapabilityPreviewsWake, → []string{inventoryVerb, mateCapabilityPreviewsWake,
// witness: cmd/zcp/mate.go | mateCapabilityPreviews, mateCapabilityPreviewsWake, mateCapabilityChangeRepos, → mateCapabilityPreviews, mateCapabilityChangeRepos,
// witness: cmd/zcp/mate.go | mateCapabilityChangeRepos, mateCapabilityChangeNext, → mateCapabilityChangeNext,
// witness: cmd/zcp/mate.go | mateCapabilityChangeNext, mateCapabilityPoolsSleep, → mateCapabilityChangeNext,
func TestMateStatus_GLPreviews_AdvertisesPreviews(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		body, err := json.Marshal(readMateStatus("v9.400.0", true))
		if err != nil {
			t.Fatal(err)
		}
		var answer struct {
			Capabilities []string `json:"capabilities"`
		}
		if err := json.Unmarshal(body, &answer); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"previews", "previews-wake", "change-repos", "pools-sleep"} {
			if !slices.Contains(answer.Capabilities, want) {
				t.Errorf("capabilities = %v, want %s", answer.Capabilities, want)
			}
		}
	})
}

// witness: cmd/zcp/mate.go | mateCapabilityPreviewsWake, mateCapabilityChangeRepos, → mateCapabilityPreviewsWake,
func TestMateStatus_GLChangeRepos_AdvertisesChangeRepos(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		capabilities := readMateStatus("v9.400.0", true).Capabilities
		if !slices.Contains(capabilities, "change-repos") {
			t.Errorf("capabilities = %v, want change-repos", capabilities)
		}
	})
}

// witness: cmd/zcp/mate.go | mateCapabilityChangeRepos, mateCapabilityChangeNext, → mateCapabilityChangeRepos,
func TestMateStatus_GLChangeNext_AdvertisesThatItReadsHQsNextMove(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		capabilities := readMateStatus("v9.400.0", true).Capabilities
		if !slices.Contains(capabilities, "change-repos") || !slices.Contains(capabilities, "change-next") {
			t.Errorf("capabilities = %v, want change-repos and change-next", capabilities)
		}
	})
}

// witness: cmd/zcp/mate.go | mateCapabilityStageHold}, mateCapabilityChangeNewParts) → mateCapabilityStageHold})
func TestMateStatus_GLNewParts_ListsChangeNewPartsBesideChangeNext(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		capabilities := readMateStatus("v9.400.0", true).Capabilities
		if !slices.Contains(capabilities, "change-next") || !slices.Contains(capabilities, "change-new-parts") {
			t.Errorf("capabilities = %v, want change-next and change-new-parts", capabilities)
		}
	})
}

// witness: cmd/zcp/mate.go | mateCapabilityPoolsSleep, mateCapabilityPreviewsHandover, mateCapabilityStageHold} → mateCapabilityPoolsSleep, mateCapabilityStageHold}
func TestMateStatus_GLHandover_AdvertisesTheHandover(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		if capabilities := readMateStatus("v9.400.0", true).Capabilities; !slices.Contains(capabilities, "previews-handover") {
			t.Errorf("capabilities = %v, want previews-handover", capabilities)
		}
	})
}

// The Mate server reads its previews protocol off a ladder of capabilities:
// the one of a server at the Mate floor counts these.
// witness: cmd/zcp/mate.go | mateCapabilityPoolsSleep, mateCapabilityPreviewsHandover, → mateCapabilityPreviewsHandover,
func TestMateStatus_GLLadder_ListsEveryCapabilityTheFloorsLadderCounts(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		capabilities := readMateStatus("v9.400.0", true).Capabilities
		for _, want := range []string{"previews", "previews-wake", "pools-sleep", "previews-handover", "stage-hold"} {
			if !slices.Contains(capabilities, want) {
				t.Errorf("capabilities = %v, want %s", capabilities, want)
			}
		}
	})
}

// witness: cmd/zcp/mate.go | mateCapabilityPreviewsHandover, mateCapabilityStageHold} → mateCapabilityPreviewsHandover}
func TestMateStatus_GLStage_AdvertisesTheStageHold(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		if capabilities := readMateStatus("v9.400.0", true).Capabilities; !slices.Contains(capabilities, "stage-hold") {
			t.Errorf("capabilities = %v, want stage-hold", capabilities)
		}
	})
}

// TestCLIDispatch_LeaseIsAVerb: `zcp lease …` is a CLI verb, never MCP serve
// mode — which would wait on stdin for a client that never comes.
func TestCLIDispatch_LeaseIsAVerb(t *testing.T) {
	t.Parallel()
	if _, ok := cliDispatch()["lease"]; !ok {
		t.Fatal(`"lease" is not a CLI verb: run() would fall through to serve mode and wait on stdin`)
	}
}

// TestRunLeaseCmd_BadArguments_ErrorOnStdoutExitOne: a call the verb cannot
// run answers exit 1 with its error and code as JSON under --json, before anything is
// resolved or released, and never reads stdin.
func TestRunLeaseCmd_BadArguments_ErrorOnStdoutExitOne(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"no subcommand", []string{"--json"}, "usage"},
		{"unknown subcommand", []string{"status", "--json"}, "usage"},
		{"acquire without a pool or branch", []string{"acquire", "--json"}, "usage"},
		{"no branch", []string{"release", "--json"}, "--branch"},
		{"empty branch", []string{"release", "--branch", "", "--json"}, "--branch"},
		{"holds without a path", []string{"holds", "--lease", "devpool-3", "--json"}, "usage: zcp lease holds"},
		{"holds without a lease or service", []string{"holds", "--path", "/var/www/.crew/a", "--json"}, "usage: zcp lease holds"},
		{"holds of a lease and a service", []string{"holds", "--lease", "devpool-3", "--service", "appdev", "--path", "/var/www/.crew/a", "--json"}, "usage: zcp lease holds"},
		{"force is never taken", []string{"release", "--branch", "feat-x", "--force", "--json"}, "force"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			resolved := false
			resolve := func(context.Context) (ops.LeaseDeps, error) {
				resolved = true
				return ops.LeaseDeps{}, errors.New("not reached")
			}
			code := runLeaseCmd(tt.args, &out, resolve)
			if code != 1 {
				t.Errorf("exit %d, want 1", code)
			}
			if resolved {
				t.Error("a bad call resolved the platform client")
			}
			var answer map[string]string
			// The error carries its wire code beside the words.
			if err := json.Unmarshal(out.Bytes(), &answer); err != nil || !strings.Contains(answer["error"], tt.want) || answer["code"] != platform.ErrInvalidUsage || len(answer) != 2 {
				t.Errorf("stdout = %q, want one JSON error naming %q with code %s", out.String(), tt.want, platform.ErrInvalidUsage)
			}
		})
	}
}

// witness: cmd/zcp/lease.go | holds, err := read(ctx, deps, host, *path) → holds, _ := read(ctx, deps, host, *path)
func TestRunLeaseCmd_GLLaneHolds_AnUnknownLeaseIsNoEmptyAnswer(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	code := runLeaseCmd([]string{"holds", "--lease", "devpool-3", "--path", "/var/www/.crew/crew1", "--json"}, &out,
		func(context.Context) (ops.LeaseDeps, error) { return ops.LeaseDeps{StateDir: t.TempDir()}, nil })
	if code != 1 || !strings.Contains(out.String(), `"error"`) || strings.Contains(out.String(), `"holds"`) {
		t.Errorf("exit %d, stdout %q; want 1 and the error", code, out.String())
	}
}

// TestRunLeaseCmd_ResolveFails_ErrorExitOne: a container whose platform
// client cannot be built answers exit 1 with why, as JSON.
func TestRunLeaseCmd_ResolveFails_ErrorExitOne(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	code := runLeaseCmd([]string{"release", "--branch", "feat-x", "--repo", "https://github.com/acme/app", "--json"}, &out,
		func(context.Context) (ops.LeaseDeps, error) { return ops.LeaseDeps{}, errors.New("auth: no token") })
	if code != 1 || !strings.Contains(out.String(), `"error"`) || !strings.Contains(out.String(), "no token") {
		t.Errorf("exit %d, stdout %q; want 1 and the error", code, out.String())
	}
}

// witness: cmd/zcp/lease.go | fs.StringVar(&pool, "pool", "", → fs.StringVar(&pool, "pools", "",
func TestRunLeaseCmd_Acquire_DispatchesSinglePool(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name     string
		args     []string
		wantExit int
	}{
		{"main refused by acquire", []string{"--pool", "devpool", "--branch", "main"}, 3},
		{"pool required", []string{"--branch", "main"}, 1},
		{"branch required", []string{"--pool", "devpool"}, 1},
		{"several pools", []string{"--pools", "devpool,webpool", "--branch", "main"}, 1},
		{"from", []string{"--pool", "devpool", "--branch", "main", "--from", "feature"}, 1},
		{"force", []string{"--pool", "devpool", "--branch", "main", "--force"}, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			args := append([]string{"acquire", "--json"}, tt.args...)
			exit := runLeaseCmd(args, &out, func(context.Context) (ops.LeaseDeps, error) {
				return ops.LeaseDeps{}, nil // main is refused before any platform read.
			})
			var a struct {
				Refused *struct {
					Code string `json:"code"`
				} `json:"refused"`
				Code string `json:"code"`
			}
			if err := json.Unmarshal(out.Bytes(), &a); err != nil || exit != tt.wantExit {
				t.Fatalf("exit %d, stdout %q, want %d and one JSON answer", exit, out.String(), tt.wantExit)
			}
			if exit == 3 && (a.Refused == nil || a.Refused.Code != platform.ErrInvalidParameter) ||
				exit == 1 && a.Code != platform.ErrInvalidUsage {
				t.Fatalf("unexpected answer %s", out.String())
			}
		})
	}
}

// witness: cmd/zcp/lease.go | fs.String("task", "", → fs.String("task-id", "",
func TestRunLeaseTask_GLTellTask_AnswersBindingOrRefusal(t *testing.T) {
	t.Parallel()
	const acquiredAt = "2026-10-23T18:00:00Z"
	const leaseID = "devpool-3/" + acquiredAt
	stateDir := t.TempDir()
	dir := filepath.Join(stateDir, "leases")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "devpool-3.json"), []byte(`{"poolHostname":"devpool","containerNumber":3,"repo":"https://github.com/example/app","branch":"feat-x","acquiredAt":"`+acquiredAt+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	bind := func(ctx context.Context, id, task string) (ops.LeaseTaskResult, error) {
		return ops.BindLeaseTask(ctx, stateDir, id, task, nil)
	}
	for _, tt := range []struct {
		id, task, refused string
		exit              int
	}{
		{leaseID, "task-1", "", 0},
		{leaseID, "task-2", "task_differs", 3},
		{"devpool-9/" + acquiredAt, "task-1", "lease_not_found", 3},
	} {
		var out bytes.Buffer
		exit := runLeaseTaskCmd([]string{"--lease-id", tt.id, "--task", tt.task, "--json"}, &out, bind)
		if exit != tt.exit {
			t.Fatalf("lease %s task %s: exit %d, want %d, stdout %s", tt.id, tt.task, exit, tt.exit, out.String())
		}
		if tt.refused == "" {
			var bound ops.LeaseTaskResult
			if err := json.Unmarshal(out.Bytes(), &bound); err != nil || bound.LeaseID != tt.id || bound.Task != tt.task || bound.Opened != nil || bound.Error != "" {
				t.Fatalf("binding = %s, want lease %s and task %s", &out, tt.id, tt.task)
			}
			continue
		}
		var refusal struct {
			Refused ops.LeaseTaskRefusalError `json:"refused"`
		}
		if err := json.Unmarshal(out.Bytes(), &refusal); err != nil || refusal.Refused.Code != tt.refused || refusal.Refused.Message == "" {
			t.Fatalf("refusal = %s, want %s with a message", &out, tt.refused)
		}
	}
}
