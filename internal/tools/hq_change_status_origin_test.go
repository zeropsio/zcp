// Tests for: tools/hq_change_status.go — status reads the Mate's state HQ answers.
package tools

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/workflow"
)

// witness: internal/tools/hq_change_status.go | parts := []hq.MatePart{hq.MatePartChanges, hq.MatePartRepos, hq.MatePartInventoryBranches} → parts := []hq.MatePart{hq.MatePartChanges, hq.MatePartInventoryBranches}
// witness: internal/tools/hq_change_status.go | parts := []hq.MatePart{hq.MatePartChanges, hq.MatePartRepos, hq.MatePartInventoryBranches} → parts := []hq.MatePart{hq.MatePartChanges, hq.MatePartRepos}
// witness: internal/tools/lease.go | return mateChangesRead(rt) → return func() hq.MateRead { return hqIdentity(rt).ReadMate(hq.MatePartChanges) }
func TestStatusHQChanges_ReadsTheHQTheInstalledMateDeclares(t *testing.T) {
	// non-parallel: HOME and the identity's variables are process-wide.
	t.Setenv("HOME", t.TempDir())
	t.Setenv(hq.EnvProjectID, labMate)
	requests := 0
	mate := `{"rev":2,"projectId":"p-mate","appId":"app-1","repos":[],"chief":null,"changes":[{"number":2,"repos":[{"repo":"appsdev","mergedSha":"5a0d9c1"}],"state":"merged","branch":"pool-previews"}]}`
	srv := httptest.NewServer(hqtest.StateRoute(mate, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.WriteHeader(http.StatusInternalServerError)
	})))
	t.Cleanup(srv.Close)
	t.Setenv(hq.EnvOrigin, srv.URL)
	t.Setenv(hq.EnvKey, "the-project-key")
	stateDir := t.TempDir()
	if err := workflow.RecordHQChange(stateDir, workflow.HQChange{AppID: labApp, Repos: []string{"appsdev"}, Number: 2, Branch: "pool-previews"}); err != nil {
		t.Fatal(err)
	}
	changes, asLastRead, problems, standing, state := statusHQChanges(runtime.Info{InContainer: true, MateEnabled: true}, stateDir, time.Now(), mateStatusRead(runtime.Info{InContainer: true, MateEnabled: true}, true), true)
	if asLastRead || len(problems) != 0 || standing != "" || state == nil || len(changes) != 1 || len(changes[0].Changes) != 1 || !changes[0].Changes[0].Merged {
		t.Errorf("changes = %+v, last read = %v, standing %q, want appsdev #2 merged and no standing note", changes, asLastRead, standing)
	}
	if requests != 0 {
		t.Errorf("status asked HQ %d times beyond the state read, want none", requests)
	}

	// A turn's where answer reads the changes alone (mateChangesRead), and
	// the words of a change whose branch on GitHub diverged name the
	// repository's GitHub origin: that read asks for the repositories too.
	diverged := `{"rev":2,"projectId":"p-mate","appId":"` + labApp + `","repos":[{"name":"code","origin":{"url":"https://github.com/acme/code","mode":"github"}}],"chief":null,"inventoryBranches":[{"repo":"code","branch":"finished","state":"merged","head":null}],"changes":[` + hqtest.Change(t, "state.change.diverged") + `]}`
	divergedHQ := httptest.NewServer(hqtest.StateRoute(diverged, http.NotFoundHandler()))
	t.Cleanup(divergedHQ.Close)
	t.Setenv(hq.EnvOrigin, divergedHQ.URL)
	wired := t.TempDir()
	writeWiredPair(t, wired, "codedev", "code")
	rt := runtime.Info{InContainer: true, MateEnabled: true}
	open, asLastRead, _, _, read := statusHQChanges(rt, wired, time.Now(), mateChangesRead(rt), false)
	if asLastRead {
		t.Error("a changes read answered as last read")
	}
	if words := strings.Join(askedWords(wired, read, open, workflow.WhereFacts{}, ""), "\n"); !strings.Contains(words, "fetch https://github.com/acme/code +refs/heads/mate/7-work") {
		t.Errorf("a changes read says %q, want the fetch from GitHub by address", words)
	}
	leased, err := leaseHQState(rt)().State()
	if err != nil {
		t.Fatal(err)
	}
	for reader, state := range map[string]*hq.MateState{"where": read, "lease status": &leased} {
		if finished, err := state.InventoryBranch("code", "finished"); err != nil || finished == nil {
			t.Errorf("%s has HQ's answer for a reported branch = %v, %v, want merged", reader, finished, err)
		}
	}
}
