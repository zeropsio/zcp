package ops

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// witness: internal/ops/lease_only_here.go | w.ignored = append(w.ignored, entry) → _ = entry
// witness: internal/ops/pool_full_person.go | suggestion += " " + held + "." → _ = held
// witness: internal/ops/lease_only_here.go | w.stashes = append(w.stashes, stash) → _ = stash
// witness: internal/ops/lease_only_here.go | if madeAgain(entry, projects, built, cached) { → if madeAgain(entry, projects, built, cached) && false {
// witness: internal/ops/lease_only_here.go | !path.IsAbs(named) && !isEnvFile(named) → !path.IsAbs(named)
func TestLeaseStatus_LPOnlyHere_NamesWhatNoBranchHolds(t *testing.T) {
	t.Parallel()
	yaml := func(lines ...string) []string {
		return strings.Split("@@ tree \n@@ yaml "+strings.Join(lines, "\n@@ yaml "), "\n")
	}
	const goes, stays, ask = "it holds no unsaved work: zerops_lease action=release lease=devpool-3", "but a release would lose ", topology.IgnoredWaysOut
	for _, tt := range []struct {
		name string
		here []string // the read's answer about what the checkouts hold
		// status, refusal and guard are what an idle lease's status, a full
		// pool's refusal and a refused release say of it; guard nil: it goes.
		status, refusal, guard []string
		banned                 string
	}{
		{name: "nothing", status: []string{goes}, refusal: []string{"nothing unsaved)"}, banned: "would lose"},
		{name: "what an install, a build or a tool writes again",
			here: append(yaml("zerops:", "  - setup: app", "    build:", "      cache: true", "      deployFiles: dist-app/~",
				"      buildCommands:", "        - echo \"window.API_URL='$API_URL'\" > config.js"),
				"!! apps/api/.pnp.cjs", "@@ code packages/ui/", "!! tmp/pids/server.pid", "!! server.log",
				"!! node_modules/", "!! packages/ui/dist/", "!! apps/web/next-env.d.ts", "!! dist-app/", "!! config.js", "!! storage/logs/app.log", "!! storage/framework/views/a.php", "!! .gradle/", "!! tsconfig.tsbuildinfo"),
			status: []string{goes}, refusal: []string{"nothing unsaved)"}, banned: "would lose"},
		{name: "uploads", here: []string{"@@ tree ", "!! node_modules/", "!! uploads/"},
			status:  []string{stays + "1 file or folder git ignores: uploads/. ", ask, "action=park"},
			refusal: []string{"idle 2 d, 1 file or folder git ignores: uploads/)"}, guard: []string{"would lose: 1 file or folder git ignores: uploads/", ask, "force=true"}, banned: "nothing unsaved"},
		{name: "many, a stash and a linked worktree", here: []string{"@@ stash stash@{0}: WIP on feat-a", "@@ tree ", "!! .env", "!! data/", "!! dev.db", "@@ tree /var/www/.crew/crew1-menu", "!! node_modules/", "!! storage/app/a.png"},
			status:  []string{"a git stash and 4 files or folders git ignores: .env, data/, dev.db and 1 more", "git stash apply"},
			refusal: []string{"a git stash and 4 files or folders git ignores: .env, data/, dev.db and 1 more"},
			guard:   []string{".env, data/, dev.db and /var/www/.crew/crew1-menu/storage/app/a.png", "git stash apply"}, banned: "nothing unsaved"},
		{name: "a changed file beside an ignored one", here: []string{"?? notes.md", "@@ tree ", "!! dev.db"},
			status: []string{"1 uncommitted or untracked file(s) (?? notes.md) and 1 file or folder git ignores: dev.db", "Commit"}, refusal: []string{"1 file or folder git ignores: dev.db"},
			guard: []string{"1 uncommitted or untracked file(s) (?? notes.md) and 1 file or folder git ignores: dev.db"}, banned: "nothing unsaved"},
		{name: "what zerops.yaml does not name whole", here: append(yaml("zerops:", "  - setup: app", "    build:", "      deployFiles: [public, ./, ./~]"), "!! public/uploads/"),
			status: []string{"git ignores: public/uploads/"}, refusal: []string{"git ignores: public/uploads/"}, guard: []string{"public/uploads/"}, banned: "nothing unsaved"},
		{name: "one checkout's zerops.yaml says nothing of another's", here: append(append(yaml("zerops:", "  - setup: app", "    build:", "      deployFiles: site/~"), "!! site/"), "@@ tree /side", "!! site/"),
			status: []string{"1 file or folder git ignores: /side/site/"}, refusal: []string{"/side/site/"}, guard: []string{"/side/site/"}, banned: "nothing unsaved"},
		{name: "an env file a build command writes", here: append(yaml("zerops:", "  - setup: app", "    build:", "      buildCommands:", "        - echo KEY=$KEY > .env"), "!! .env"),
			status: []string{"git ignores: .env", "never goes into git"}, refusal: []string{"git ignores: .env"}, guard: []string{".env", "zerops_env"}, banned: "nothing unsaved"},
		{name: "a zerops.yaml that does not parse", here: append(yaml("zerops: ["), "!! dist/", "!! data/"),
			status: []string{"1 file or folder git ignores: data/"}, refusal: []string{"1 file or folder git ignores: data/"}, guard: []string{"data/"}, banned: "dist"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fx := idleFixture(t, before(200), idleAnswer(before(48), tt.here, 0, time.Time{}, 0))
			v := statusLease(t, fx)
			if v.Idle == nil {
				t.Fatalf("devpool-3 = %+v / %+v, want it marked idle", v, v.Activity)
			}
			fx.swarm.limits = platform.SwarmPool{MaximumContainerCount: 1}
			fx.swarm.acquireErr = allReserved(causeAtMaximum)
			fx.deps.MateEnabled, fx.deps.Env = true, mateLiveEnv
			fx.deps.HQAddress = func() string { return "https://hq.example.test" }
			_, err := LeaseAcquire(context.Background(), fx.deps, testPoolHost, testRepo, "new-work")
			var full *LeasePoolFullError
			if !errors.As(err, &full) {
				t.Fatalf("acquire = %v, want the full pool's refusal", err)
			}
			if message, suggestion := full.PersonWords(); strings.Contains(message+suggestion, "git ignores") {
				t.Errorf("the person's refusal %q %q names what git ignores", message, suggestion)
			}
			guard := parseUnsavedWork(strings.Join(tt.here, "\n"))
			if guard.any() != (tt.guard != nil) {
				t.Errorf("the guard holds the copy: %v, want %v", guard.any(), tt.guard != nil)
			}
			if says := strings.Contains(full.Suggestion, topology.IgnoredWaysOut); says != (tt.guard != nil) {
				t.Errorf("the refusal's suggestion %q says the ways out: %v, want %v", full.Suggestion, says, tt.guard != nil)
			}
			var refused *platform.PlatformError
			errors.As(unsavedWorkRefusal("devpool-3", guard, true), &refused)
			for _, said := range []struct {
				by, text string
				want     []string
			}{
				{"status", v.Idle.Next, tt.status}, {"the refusal", full.Message + " " + full.Suggestion, tt.refusal},
				{"the guard", refused.Message + " " + refused.Suggestion, tt.guard},
			} {
				if said.want == nil {
					continue
				}
				for _, want := range said.want {
					if !strings.Contains(said.text, want) {
						t.Errorf("%s %q lacks %q", said.by, said.text, want)
					}
				}
				if tt.banned != "" && strings.Contains(said.text, tt.banned) {
					t.Errorf("%s %q says %q", said.by, said.text, tt.banned)
				}
			}
		})
	}
}
