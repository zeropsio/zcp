package tools

import (
	"context"

	"github.com/zeropsio/zcp/internal/hq"
)

// KeepStandupOnRecipeMerge runs one stand-up at a time on permission or a
// change of recipe, code main or stage target. Boot covers the first read
// unless it failed, in which case a move may have gone unheard.
func KeepStandupOnRecipeMerge(ctx context.Context, stateRead <-chan hq.MateRead, allowed <-chan struct{}, standup func()) {
	var main string
	var code map[string]string
	started := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-allowed:
			standup()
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
