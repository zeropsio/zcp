package ops

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/ops/lease_only_here.go | o.ignored = append(o.ignored, entry) → _ = entry
// witness: internal/ops/lease_only_here.go | parts = append(parts, ignoredNotChecked) → _ = parts
func TestLeaseStatus_LPOnlyHere_NamesWhatNoBranchHolds(t *testing.T) {
	t.Parallel()
	const release = "zerops_lease action=release lease=devpool-3"
	for _, tt := range []struct {
		name string
		here string // the read's only-here part
		// status and refusal are what an idle lease's status and a full pool's
		// refusal say of it.
		status, refusal []string
		banned          string
	}{
		{name: "nothing", here: onlyHerePart(0),
			status: []string{release + " branch=feat-a frees its container"}, refusal: []string{"nothing unsaved)"}, banned: "deletes for good"},
		{name: "what an install or a build writes again", here: onlyHerePart(0, "!! node_modules/", "!! packages/ui/dist/", "!! apps/web/next-env.d.ts", "!! dist-app/", "!! config.js",
			"@@zcp-file zerops.yaml", "zerops:", "  - setup: app", "    build:", "      cache: true", "      deployFiles: dist-app/~",
			"      buildCommands:", "        - echo \"window.API_URL='$API_URL'\" > config.js"),
			status: []string{release + " branch=feat-a frees its container"}, refusal: []string{"nothing unsaved)"}, banned: "deletes for good"},
		{name: "uploads", here: onlyHerePart(0, "!! node_modules/", "!! uploads/", "@@zcp-file -"),
			status:  []string{"deletes for good what only this copy holds: 1 file or folder git ignores: uploads/. Ask the person before " + release, "action=park"},
			refusal: []string{"idle 2 d, 1 file or folder git ignores: uploads/)", "deletes for good what only this copy holds: 1 file or folder git ignores: uploads/."}, banned: "nothing unsaved"},
		{name: "many, and a stash", here: onlyHerePart(0, "refs/stash", "!! .env", "!! data/", "!! dev.db", "!! storage/app/a.png", "!! storage/app/b.png"),
			status:  []string{"a git stash and 5 files or folders git ignores: .env, data/, dev.db and 2 more"},
			refusal: []string{"a git stash and 5 files or folders git ignores: .env, data/, dev.db and 2 more"}, banned: "nothing unsaved"},
		{name: "what zerops.yaml does not name whole", here: onlyHerePart(0, "!! public/uploads/", "@@zcp-file zerops.yaml", "zerops:", "  - setup: app", "    build:", "      deployFiles: [public, ./, ./~]"),
			status: []string{"git ignores: public/uploads/"}, refusal: []string{"git ignores: public/uploads/"}, banned: "nothing unsaved"},
		{name: "a zerops.yaml that does not parse", here: onlyHerePart(0, "!! dist/", "!! data/", "@@zcp-file zerops.yaml", "zerops: ["),
			status: []string{"1 file or folder git ignores: data/"}, refusal: []string{"1 file or folder git ignores: data/"}, banned: "dist"},
		{name: "the read failed", here: onlyHerePart(128),
			status: []string{"zcp could not check the copy for files git ignores and stashes", "Ask the person before " + release}, refusal: []string{"nothing unsaved, files git ignores not checked)", "zcp could not check the copy for files git ignores and stashes"}},
		{name: "the answer was cut", here: "@@zcp-lease only-here\n!! node_modules/\n",
			status: []string{"zcp could not check the copy"}, refusal: []string{"files git ignores not checked"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			answer := strings.Replace(idleAnswer(before(48), nil, 0, time.Time{}, 0), onlyHerePart(0), tt.here, 1)
			fx := idleFixture(t, before(200), answer)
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
			message, suggestion := full.PersonWords()
			agent, person := full.Message+" "+full.Suggestion, message+" "+suggestion
			for _, said := range []struct {
				by, text string
				want     []string
			}{{"status", v.Idle.Next, tt.status}, {"the refusal", agent, tt.refusal}, {"the person's refusal", person, tt.refusal}} {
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
