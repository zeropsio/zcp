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
// main, so each one imports the parts. The first read only says where main
// is: the stand-up at the service's start covers it. A move while standup
// runs is the next read's, which runs it again.
func KeepStandupOnRecipeMerge(ctx context.Context, stateRead <-chan hq.MateRead, standup func()) {
	var main string
	for {
		select {
		case <-ctx.Done():
			return
		case read, open := <-stateRead:
			if !open {
				return
			}
			moved, known := recipeMainOf(read)
			if !known {
				continue
			}
			was := main
			main = moved
			if was != "" && moved != was {
				standup()
			}
		}
	}
}

// recipeMainOf is the recipe repository's main in read; known is false for
// a read that failed or names none.
func recipeMainOf(read hq.MateRead) (main string, known bool) {
	repo, err := read.Repo(hq.RecipeRepo)
	if err != nil || repo == nil || repo.MainHead == nil || *repo.MainHead == "" {
		return "", false
	}
	return *repo.MainHead, true
}
