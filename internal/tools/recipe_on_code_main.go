package tools

import (
	"context"
	"slices"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/schema"
	"github.com/zeropsio/zcp/internal/workflow"
)

// KeepRecipeOnCodeMain runs the unasked recipe pass (groupRecipeUnasked) in
// the Mate's own service when a code repository's main moves while the
// recipe repository has no main, a dev pool's stage is not in the project
// yet or the last pass left a part out until its setup is on main
// (leaveOutWaiting), and at the first read in any of them (docs/spec-mate.md §2.8b B-2,
// B-10). A Draft that brings a part while the recipe repository has no tier
// carries only the part's setups, and the recipe's proposal composes the part
// from main once it merges; that proposal only adds, so HQ lands it by
// itself, KeepStandupOnRecipeMerge stands the stage up from main, and
// keepMainsOnMain follows every later push. Without this the proposal waited
// for the next agent session's start, and a project whose merge came with
// none ran no main at all (2026-12-20). A Draft planned once the recipe
// repository has its tiers carries its own tier edits; one planned before,
// merged after, carries setups alone, and the pass proposes its part then.
// env is the container's live env store; a container that is no Mate
// returns at once. Each pass's line goes to log.
func KeepRecipeOnCodeMain(ctx context.Context, env func() func(string) string, stateRead <-chan hq.MateRead, log func(string)) {
	rt := runtime.DetectFrom(env())
	if !rt.InContainer || !rt.MateEnabled {
		return
	}
	deps := liveDevGitDeps(env, log)
	var schemas *schema.Cache
	wake := time.NewTicker(recipeOnCodeMainAgain)
	defer wake.Stop()
	keepRecipeOnCodeMain(ctx, stateRead, wake.C, func(recipeHasMain bool, read hq.MateRead) bool {
		d, ok := deps(ctx)
		if !ok {
			return true
		}
		if recipeHasMain && !recipeSetupWaiting(d.stateDir, read) && !recipeAwaitsStage(ctx, d) {
			return true
		}
		if schemas == nil {
			schemas = schema.NewCache(schema.DefaultCacheTTL, mate.ResolveAPIHost(env()("ZCP_API_HOST")), d.client.ActiveServiceTypeVersions)
		}
		passCtx, cancel := context.WithTimeout(ctx, recipeOnCodeMainWithin)
		defer cancel()
		outcome := groupRecipeUnaskedOutcome(passCtx, d.client, d.httpClient, d.rt, d.stateDir, schemas)
		if outcome.Line != "" {
			log("the group's recipe: " + outcome.Line)
		}
		return !outcome.declined
	})
}

// recipeOnCodeMainWithin bounds one pass: a pass that hangs on HQ or the
// platform must not hold the next move's.
const recipeOnCodeMainWithin = 5 * time.Minute

// recipeOnCodeMainAgain is how often the pass is tried again while the
// recipe repository has no main and no code main moves, on a quiet Mate too:
// a pass may stop on a pair not wired yet or an HQ that did not answer. A
// pass that found the proposal declined ends the wakes until a code main
// moves: a person's no is not asked again every ten minutes.
const recipeOnCodeMainAgain = 10 * time.Minute

// keepRecipeOnCodeMain runs pass on each read from stateRead where a code
// repository has a main: the first, and each later one where a code
// repository's main moved; and on each wake while the last read named code
// mains and no recipe main. pass is told whether the recipe repository has a
// main, and decides whether a stage awaits it; it answers whether a wake
// should try again, false once a person declined the proposal. A read that
// failed or names no code main moves nothing. pass runs on this goroutine, so
// moves during a pass come as the next read.
func keepRecipeOnCodeMain(ctx context.Context, stateRead <-chan hq.MateRead, wake <-chan time.Time, pass func(recipeHasMain bool, read hq.MateRead) bool) {
	var (
		mains      map[string]string
		recipeMain string
		again      = true
	)
	for {
		select {
		case <-ctx.Done():
			return
		case <-wake:
			if mains != nil && recipeMain == "" && again {
				again = pass(false, hq.MateRead{})
			}
		case read, open := <-stateRead:
			if !open {
				return
			}
			main, known := recipeMainOf(read)
			code, ok := codeMainsOf(read)
			if !known || !ok || len(code) == 0 {
				continue
			}
			was := mains
			mains, recipeMain = code, main
			if was == nil || codeMainsMoved(was, code) {
				again = pass(recipeMain != "", read)
			}
		}
	}
}

// recipeAwaitsStage reports whether a wired dev pool of this Mate's records
// has a stage the project does not run: a part main may have brought, whose
// stage only the recipe's proposal and its stand-up make. Records or services
// that cannot be read await nothing.
func recipeAwaitsStage(ctx context.Context, d devGitDeps) bool {
	metas, err := workflow.ListServiceMetas(d.stateDir)
	if err != nil {
		return false
	}
	services, err := ops.ListProjectServicesDirect(ctx, d.client, d.rt.ProjectID)
	if err != nil {
		return false
	}
	for _, m := range metas {
		if m == nil || m.DevPool == nil || !hqPairWired(m) {
			continue
		}
		for _, stage := range m.Stages {
			if stage.Hostname != "" && !slices.ContainsFunc(services, func(svc platform.ServiceStack) bool { return svc.Name == stage.Hostname }) {
				return true
			}
		}
	}
	return false
}

// codeMainsOf is each code repository's main in read, by repository; ok is
// false for a read that failed.
func codeMainsOf(read hq.MateRead) (map[string]string, bool) {
	repos, err := read.Repos()
	if err != nil {
		return nil, false
	}
	mains := map[string]string{}
	for _, repo := range repos {
		if repo.Name != hq.RecipeRepo && repo.MainHead != nil && *repo.MainHead != "" {
			mains[repo.Name] = *repo.MainHead
		}
	}
	return mains, true
}

// codeMainsMoved says whether a code repository's main in now is not where
// it was.
func codeMainsMoved(was, now map[string]string) bool {
	for repo, main := range now {
		if was[repo] != main {
			return true
		}
	}
	return false
}

// recipeSetupWaiting says whether the last pass for the Mate's application
// left a part out until its setup is on main. A record that names no
// application counts too: the pass it asks for writes one that does.
func recipeSetupWaiting(stateDir string, read hq.MateRead) bool {
	app, err := read.App()
	if err != nil || app == nil {
		return false
	}
	record := storedRecipeRecord(stateDir)
	if record.AppID != "" {
		record = record.forApp(app)
	}
	return len(record.Waiting) > 0
}
