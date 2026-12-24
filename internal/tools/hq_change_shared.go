package tools

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
)

const (
	sharedChangesShown = 3
	sharedFilesShown   = 5
)

// describeParts are the parts of the Mate's state a description reads, with
// what sharedFilesWords compares when it hands the change over.
func describeParts(handover bool) []hq.MatePart {
	parts := []hq.MatePart{hq.MatePartChanges, hq.MatePartRepos}
	if handover {
		parts = append(parts, hq.MatePartStartCandidates)
	}
	return parts
}

// sharedFilesWords names the accepted changes of other Mates that change a
// file change number changes too, from the copies it hands over: the later
// Merge of the two is where they meet. "" where none is known; a change
// number already carries is none, and a read that failed says nothing.
func sharedFilesWords(ctx context.Context, deps ops.LeaseDeps, state hq.MateState, number int, copies map[string]descriptionCopy) string {
	carried := []int{number}
	if own, err := state.Change(number); err == nil && own != nil {
		for _, h := range own.Holds {
			carried = append(carried, h.Number)
		}
	}
	var lines []string
	for repo, held := range copies {
		candidates, err := state.StartCandidates(repo)
		if err != nil {
			continue
		}
		candidates = slices.DeleteFunc(slices.Clone(candidates), func(c hq.StartCandidate) bool {
			return len(c.Files) == 0 || c.MateProjectID == state.ProjectID() || slices.Contains(carried, c.Number)
		})
		if len(candidates) == 0 || deps.SSH == nil {
			continue
		}
		files, err := ops.BranchFiles(ctx, deps, held.name, held.root, held.head)
		if err != nil {
			continue
		}
		for _, c := range candidates {
			var shared []string
			for _, f := range files {
				if slices.Contains(c.Files, f) {
					shared = append(shared, f)
				}
			}
			if len(shared) > 0 {
				lines = append(lines, fmt.Sprintf("#%d (%s) in %s of %s", c.Number, c.Title, listedUpTo(shared, sharedFilesShown), repo))
			}
		}
	}
	if len(lines) == 0 {
		return ""
	}
	slices.Sort(lines)
	return fmt.Sprintf(" Accepted changes of other Mates change the same files: %s. Tell the person in one sentence: whichever is merged second has to fit the first.",
		listedUpTo(lines, sharedChangesShown))
}

// listedUpTo is the first shown of items, and how many more there are.
func listedUpTo(items []string, shown int) string {
	if len(items) <= shown {
		return strings.Join(items, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(items[:shown], ", "), len(items)-shown)
}
