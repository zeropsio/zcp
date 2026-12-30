package tools

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/workflow"
)

// OR-ASKHELD — An origin ask the person was put to is held as zcp's open ask
// for its repository; an answer that the address already is that
// repository's origin ends it, and so does a withdrawal: of the repository
// named, or without one, of every ask naming the address.
// witness: internal/tools/origin.go | return workflow.RecordHQOriginAsk(stateDir, workflow.HQOriginAsk{URL: req.URL, Repo: req.Repo, Ref: req.Ref}) → return workflow.RecordHQOriginAsk(stateDir, workflow.HQOriginAsk{URL: req.URL, Repo: "other-" + req.Repo, Ref: req.Ref})
func TestOriginAsk_ORAskHeld_HeldUntilAnsweredOrWithdrawn(t *testing.T) {
	t.Parallel()
	const later, web = "https://github.com/acme/later", "https://github.com/acme/web"
	open := func(t *testing.T, stateDir, repo string) bool {
		t.Helper()
		_, ok, err := workflow.ReadHQOriginAsk(stateDir, repo)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	ask := func(t *testing.T, stateDir, url, repo string) {
		t.Helper()
		if err := keepOriginAsk(stateDir, originAnswer{Requested: &originRequested{Origin: ops.OriginRequest{URL: url, Repo: repo}}}); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("asked, then connected to it", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		ask(t, dir, later, "app")
		if !open(t, dir, "app") {
			t.Fatal("the ask was not held")
		}
		other := originAnswer{Connected: &originConnected{Origin: ops.OriginRequest{URL: later, Repo: "app"}, Repo: "docs"}}
		if err := keepOriginAsk(dir, other); err != nil || !open(t, dir, "app") {
			t.Fatalf("an address held by another repository ended the ask (%v)", err)
		}
		mine := originAnswer{Connected: &originConnected{Origin: ops.OriginRequest{URL: later, Repo: "app"}, Repo: "app"}}
		if err := keepOriginAsk(dir, mine); err != nil || open(t, dir, "app") {
			t.Fatalf("connected left the ask open (%v)", err)
		}
	})
	t.Run("withdrawn after replacement", func(t *testing.T) {
		dir := t.TempDir()
		ask(t, dir, web, "app")
		ask(t, dir, later, "app")
		if err := endOriginAsks(dir, ops.OriginWithdrawal{URL: web, Repo: "app"}); err != nil {
			t.Fatal(err)
		}
		if got, held, err := workflow.ReadHQOriginAsk(dir, "app"); err != nil || !held || got.URL != later {
			t.Errorf("withdrawing the old address lost the newer ask: %+v (%v)", got, err)
		}
	})
	duplicate := func(t *testing.T, dir string) {
		t.Helper()
		// Older Mates could record two asks for the same address.
		ask(t, dir, later, "app")
		if err := os.WriteFile(filepath.Join(dir, "hq", "origin-asks", "docs.json"), []byte(`{"url":"`+later+`.git","repo":"docs"}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("withdrawn by repository", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		duplicate(t, dir)
		if err := endOriginAsks(dir, ops.OriginWithdrawal{URL: later, Repo: "app"}); err != nil {
			t.Fatal(err)
		}
		if open(t, dir, "app") || !open(t, dir, "docs") {
			t.Error("a withdrawal of app's ask did not end app's alone")
		}
	})
	t.Run("withdrawn by address", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		duplicate(t, dir)
		ask(t, dir, web, "web")
		if err := endOriginAsks(dir, ops.OriginWithdrawal{URL: later}); err != nil {
			t.Fatal(err)
		}
		if open(t, dir, "app") || open(t, dir, "docs") || !open(t, dir, "web") {
			t.Error("a withdrawal by address did not end exactly the asks naming it")
		}
	})
}
