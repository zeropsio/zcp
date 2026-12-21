package tools

import (
	"context"

	"github.com/zeropsio/zcp/internal/hq"
)

// KeepStandupOnRecipeMerge runs standup, the stand-up (docs/spec-mate.md
// §2.8b B-2), each time the recipe repository's main moves in the Mate's
// state as stateRead hands it over: HQ's `merged` of `group` patches the
// read, and a whole read names the new main too. A merged Draft that adds
// parts brings their tier entries there, and the stand-up imports and builds
// the stages the project lacks; every Mate of the application reads the same
// main, so each one imports the parts. A first main is a move too: a
// recipe repository HQ made has none until its first recipe lands. The
// first read only says where main is, since the stand-up at the service's
// start covers it, unless a read failed before it: a move may have come
// unread then. A read that failed moves nothing. A move while standup runs
// is the next read's, which runs it again. A move of a code repository's main
// while the recipe repository has one runs it too: a stage whose first build
// failed has no code until a build from main succeeds, and the stand-up,
// whose verdict the person reads, is what builds it again; with every stage
// built the stand-up's first look finds nothing to do (one service list).
// A move of the commit HQ names for a code repository's stage (an Update, or
// a held stage let follow main again) runs it too: the stand-up builds a stage
// still without code at that commit (stageTargetOf), never past it.
func KeepStandupOnRecipeMerge(ctx context.Context, stateRead <-chan hq.MateRead, standup func()) {
	var main string
	var code map[string]string
	started := false
	for {
		select {
		case <-ctx.Done():
			return
		case read, open := <-stateRead:
			if !open {
				return
			}
			moved, known := recipeMainOf(read)
			first := !started
			started = true
			if !known {
				continue
			}
			was := main
			main = moved
			codeMoved := false
			if mains, ok := codeTargetsOf(read); ok && len(mains) > 0 {
				codeMoved = code != nil && codeMainsMoved(code, mains)
				code = mains
			}
			if !first && moved != "" && (moved != was || codeMoved) {
				standup()
			}
		}
	}
}

// codeTargetsOf is codeMainsOf with, beside each code repository's main, the
// commit HQ names for its stage (hq.MateRepo.Stage): a push, an Update and a
// held stage let follow main again each move it.
func codeTargetsOf(read hq.MateRead) (map[string]string, bool) {
	mains, ok := codeMainsOf(read)
	if !ok {
		return nil, false
	}
	repos, _ := read.Repos()
	for _, repo := range repos {
		if main, ok := mains[repo.Name]; ok {
			mains[repo.Name] = main + " " + repo.Stage()
		}
	}
	return mains, true
}

// recipeMainOf is the recipe repository's main in read, "" while it has
// none; known is false for a read that failed.
func recipeMainOf(read hq.MateRead) (main string, known bool) {
	repo, err := read.Repo(hq.RecipeRepo)
	if err != nil {
		return "", false
	}
	if repo == nil || repo.MainHead == nil {
		return "", true
	}
	return *repo.MainHead, true
}
