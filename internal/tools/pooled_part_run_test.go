package tools

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
)

// TestPooledPlan_PPRun_ABirthOutlivesItsCall: a birth past the call's budget
// answers that it runs; another plan is not started beside it; the same plan
// again collects how it ended, and the birth ran once.
// witness: internal/tools/pooled_part_run.go | if run.key == key { → if false {
func TestPooledPlan_PPRun_ABirthOutlivesItsCall(t *testing.T) {
	t.Parallel()
	runs := &pooledRuns{budget: 10 * time.Millisecond}
	release := make(chan struct{})
	var births atomic.Int32
	birth := func(_ context.Context, progress *standupProgress) (standupResponse, error) {
		births.Add(1)
		progress.say("building weatherstage")
		<-release
		return standupResponse{StandUp: standupDevelopment}, nil
	}
	run, ok := runs.start(t.Context(), "weather", nil, nil, birth)
	if !ok {
		t.Fatal("the first plan was not started")
	}
	if _, ended, _ := runs.wait(t.Context(), run); ended {
		t.Fatal("a birth past the call's budget answered as ended")
	}
	if _, ok := runs.start(t.Context(), "todo", nil, nil, birth); ok {
		t.Fatal("another plan's birth started beside the running one")
	}
	close(release)
	<-run.done
	again, ok := runs.start(t.Context(), "weather", nil, nil, birth)
	if !ok {
		t.Fatal("the same plan again was refused")
	}
	stood, ended, err := runs.wait(t.Context(), again)
	if !ended || err != nil || stood.StandUp != standupDevelopment {
		t.Fatalf("the same plan again did not collect the birth's end: ended=%v err=%v stood=%q", ended, err, stood.StandUp)
	}
	if n := births.Load(); n != 1 {
		t.Errorf("the birth ran %d times, want 1", n)
	}
}

// importTimesOutOnce is a platform whose first import is not answered in time.
type importTimesOutOnce struct {
	*platform.Mock
	imports atomic.Int32
}

func (c *importTimesOutOnce) ImportServices(ctx context.Context, projectID, yamlContent string) (*platform.ImportResult, error) {
	if c.imports.Add(1) == 1 {
		return nil, platform.NewPlatformError(platform.ErrAPITimeout, "API request timed out", "Retry the operation")
	}
	return c.Mock.ImportServices(ctx, projectID, yamlContent)
}

// TestPooledPlan_PPImportTimeout_AnUnansweredImportIsMadeAgain: the parts'
// import the platform did not answer in time (Hugo) is made once more, and
// the birth goes on.
// witness: internal/tools/pooled_part.go | pe.Code == platform.ErrAPITimeout → false
func TestPooledPlan_PPImportTimeout_AnUnansweredImportIsMadeAgain(t *testing.T) {
	t.Parallel()
	client := &importTimesOutOnce{Mock: platform.NewMock().WithImportResult(&platform.ImportResult{})}
	birth := pooledBirth{d: standupDeps{batch: batchDeployer{client: client, projectID: "p1", rtInfo: runtime.Info{ServiceName: "zcp"}}}}
	if err := birth.importParts(t.Context(), pooledPartsFromPlan(pooledParts("weather")), nil); err != nil {
		t.Fatalf("import: %v", err)
	}
	if n := client.imports.Load(); n != 2 {
		t.Errorf("imports = %d, want 2", n)
	}
}
