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
// is the next read's, which runs it again.
func KeepStandupOnRecipeMerge(ctx context.Context, stateRead <-chan hq.MateRead, standup func()) {
	var main string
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
			if !first && moved != "" && moved != was {
				standup()
			}
		}
	}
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
