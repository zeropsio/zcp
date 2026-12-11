package ops

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/topology"
)

type inventoryContentSources struct {
	landings      []inventoryLanding
	draftHeads    []string
	draftBranches map[string]bool
}

type inventoryLanding struct {
	head, merge string
}

func inventoryLandings(changes []hq.MateChange, repo string) []inventoryLanding {
	var landings []inventoryLanding
	for _, change := range changes {
		in, touches := change.In(repo)
		if !touches || change.Branch == "" || change.Branch == leaseDefaultBranch || change.State != hq.ChangeMerged {
			continue
		}
		head := cmp.Or(in.LandedHead, in.Head)
		if head != nil && topology.IsCommitID(*head) && in.MergedSha != nil && topology.IsCommitID(*in.MergedSha) {
			landings = append(landings, inventoryLanding{head: *head, merge: *in.MergedSha})
		}
	}
	return landings
}

// inventoryContentSourcesFor is the proof HQ's read gives target's content:
// its landings and open Drafts. A read that cannot name the application or
// target's changes gives no proof, so every line stays (§2.8d).
func inventoryContentSourcesFor(read hq.MateRead, target inventoryTarget) inventoryContentSources {
	app, err := read.App()
	if err != nil || app == nil || *app != target.app || target.app == "" {
		return inventoryContentSources{}
	}
	changes, err := read.Changes(target.repo)
	if err != nil {
		return inventoryContentSources{}
	}
	sources := inventoryContentSources{landings: inventoryLandings(changes, target.repo), draftBranches: make(map[string]bool)}
	for i := range changes {
		change := &changes[i]
		in, touches := change.In(target.repo)
		if !touches || change.Branch == "" || change.Branch == leaseDefaultBranch || change.State != hq.ChangeOpen {
			continue
		}
		if latest, err := read.ChangeOn(target.repo, change.Branch); err != nil || latest == nil || latest.Number != change.Number {
			continue
		}
		sources.draftBranches[change.Branch] = true
		if in.Head != nil && topology.IsCommitID(*in.Head) {
			sources.draftHeads = append(sources.draftHeads, *in.Head)
		}
	}
	slices.Sort(sources.draftHeads)
	sources.draftHeads = slices.Compact(sources.draftHeads)
	return sources
}

// Raw deltas need only trees. Patch IDs also need blobs, so a failed patch
// read leaves the existing tree evidence usable in a partial clone.
const inventoryContentScript = inventoryGitRefs + `
export LC_ALL=C GIT_OPTIONAL_LOCKS=0 GIT_NO_LAZY_FETCH=1 GIT_ALLOW_PROTOCOL=''
set -f
tree=$1
landings=$2
drafts=$3
backing=$4
lane=$5
shift 5
[ -e "$tree/.git" ] || [ -L "$tree/.git" ] || exit 0
if [ -n "$backing" ] && [ -n "$lane" ] && git -C "$tree" merge-base --is-ancestor "$backing" "$lane" 2>/dev/null; then
	printf '@@ crew-backing\n'
fi
main=$(ref_tip refs/remotes/origin/main) || exit 1
[ -n "$main" ] || exit 0
entries() {
	git -C "$tree" -c core.quotePath=true diff-tree -r --raw --no-abbrev --no-renames "$@"
}
# Keep a failed diff visible even when patch-id accepts the partial input.
patch_ids() {
	mode=$1
	shift
	{
		{ git -C "$tree" log --format=%H --no-show-signature --patch --binary --diff-merges=first-parent \
			--no-color --no-ext-diff --no-textconv --no-renames "$@" -- 2>/dev/null || printf 'incomplete\n' >&3; } |
			git -C "$tree" patch-id "$mode"
	} 3>&1 || printf 'incomplete\n'
}
patches_only=
if [ "$#" -eq 0 ]; then
	patches_only=1
	refs=$(git -C "$tree" for-each-ref --no-merged="$main" \
		--format='%(objectname) %(refname:strip=2) %(worktreepath)' refs/heads) || exit 1
	while IFS=' ' read -r head branch worktree; do
		[ -n "$branch" ] && [ "$branch" != main ] && [ -z "$worktree" ] || continue
		printf '@@ branch %s %s\n' "$branch" "$head"
		set -- "$@" "$head"
	done <<EOF
$refs
EOF
fi
forks=
raw_needed=
for head do
	fork=$(git -C "$tree" merge-base "$main" "$head" 2>/dev/null) || continue
	[ "$fork" != "$head" ] || continue
	if [ -z "$patches_only" ]; then
		delta=$(entries "$fork" "$head" 2>/dev/null) || continue
		if [ -z "$delta" ]; then
			printf '@@ held %s\n' "$head"
		else
			raw_needed=1
			printf '@@ tip %s %s\n%s\n' "$head" "$fork" "$delta"
		fi
		if [ -n "$drafts" ] && [ -n "$delta" ]; then
			count=$(git -C "$tree" rev-list --count "$fork..$head") || continue
			printf '@@ draft-source %s %s %s\n' "$head" "$fork" "$count"
			patch_ids --verbatim "$fork..$head"
		fi
		# An empty working delta still needs landing evidence for pruning.
		[ -n "$delta" ] || [ -n "$landings" ] || continue
	fi
	forks="$forks $fork"
	if [ -n "$landings" ]; then
		count=$(git -C "$tree" rev-list --count "$fork..$head") || continue
		printf '@@ tip-patches %s %s %s\n' "$head" "$fork" "$count"
		patch_ids --stable "$fork..$head"
	fi
done
[ -n "$forks" ] || exit 0
for draft in $drafts; do
	fork=$(git -C "$tree" merge-base "$main" "$draft" 2>/dev/null) || continue
	delta=$(entries "$fork" "$draft" 2>/dev/null) || continue
	[ -n "$delta" ] || continue
	printf '@@ draft-tip %s %s\n%s\n' "$draft" "$fork" "$delta"
	printf '@@ draft-patches %s %s\n' "$draft" "$fork"
	patch_ids --verbatim "$fork..$draft"
done
cut=$(git -C "$tree" merge-base --octopus "$main" $forks) || exit 1
set --
if [ -n "$raw_needed" ]; then
	printf '@@ tree\n'
	git -C "$tree" -c core.quotePath=true ls-tree -r --full-tree "$main" || exit 1
	set -- --raw --diff-merges=first-parent --no-abbrev --no-renames
fi
git -C "$tree" -c core.quotePath=true log --first-parent --format='@@ landing %H %P' "$@" "$cut..$main" || exit 1
for landing in $landings; do
	merge=${landing%:*}
	source=${landing#*:}
	base=$(ref_tip "$merge^1") || continue
	[ -n "$base" ] || continue
	printf '@@ merged-patches %s\n' "$merge"
	patch_ids --stable "$source" "^$base"
done
`

// With heads supplied, read their content. With none, observe the unused local
// branch refs and collect only the evidence needed for pruning them.
func readInventoryContent(ctx context.Context, ssh SSHDeployer, host, root string, sources inventoryContentSources, heads []string, backing, lane string) (inventoryContentRead, error) {
	output, err := ssh.ExecSSH(ctx, host, inventoryContentCommand(root, sources, heads, backing, lane))
	if err != nil {
		return inventoryContentRead{}, fmt.Errorf("read inventory Git content: %w", err)
	}
	return inventoryContentOnMain(string(output)), nil
}

func inventoryContentCommand(root string, sources inventoryContentSources, heads []string, backing, lane string) string {
	var merged strings.Builder
	for _, landing := range sources.landings {
		merged.WriteString(landing.merge + ":" + landing.head + " ")
	}
	var cmd strings.Builder
	cmd.WriteString("/bin/sh -c " + shellQuote(inventoryContentScript) + " sh " + shellQuote(root) + " " + shellQuote(merged.String()))
	cmd.WriteString(" " + shellQuote(strings.Join(sources.draftHeads, " ")) + " " + shellQuote(backing) + " " + shellQuote(lane))
	for _, head := range heads {
		cmd.WriteString(" " + shellQuote(head))
	}
	return cmd.String()
}

type inventoryTipDelta struct {
	head, fork string
	entries    []string
}

type inventoryTipPatches struct {
	head, fork string
	ids        []string
}

type inventoryContentProof uint8

const (
	inventoryTreeHeld inventoryContentProof = iota + 1
	inventoryPatchesHeld
)

type inventoryContentRead struct {
	held        map[string]inventoryContentProof
	branches    map[string]string
	inDraft     map[string]bool
	crewBacking bool
}

// The log is newest first. A squash can cover the branch only after its
// fork, so an old match cannot hide a new attempt to make the same change.
func inventoryContentOnMain(output string) inventoryContentRead {
	read := inventoryContentRead{held: make(map[string]inventoryContentProof), branches: make(map[string]string)}
	forkAt := make(map[string]int)
	var tips []inventoryTipDelta
	var tipPatches []inventoryTipPatches
	var draftTips []inventoryTipDelta
	var draftSources, draftPatches []inventoryTipPatches
	mergedPatches := make(map[string][]string)
	var history []map[string]bool
	var current map[string]inventoryTreeEntry
	for block := range strings.SplitSeq("\n"+output, "\n@@ ") {
		first, raw, _ := strings.Cut(block, "\n")
		fields := strings.Fields(first)
		switch {
		case first == "crew-backing":
			read.crewBacking = true
		case len(fields) == 2 && fields[0] == "held":
			read.held[fields[1]] = inventoryTreeHeld
		case len(fields) == 3 && fields[0] == "branch" && topology.IsCommitID(fields[2]):
			read.branches[fields[1]] = fields[2]
		case len(fields) == 3 && fields[0] == "tip" && strings.HasPrefix(raw, ":"):
			tips = append(tips, inventoryTipDelta{fields[1], fields[2], strings.Split(strings.TrimRight(raw, "\n"), "\n")})
		case len(fields) == 3 && fields[0] == "draft-tip" && strings.HasPrefix(raw, ":"):
			draftTips = append(draftTips, inventoryTipDelta{fields[1], fields[2], strings.Split(strings.TrimRight(raw, "\n"), "\n")})
		case len(fields) == 3 && fields[0] == "draft-patches":
			draftPatches = append(draftPatches, inventoryTipPatches{fields[1], fields[2], readInventoryPatchIDs(raw)})
		case len(fields) == 4 && fields[0] == "draft-source":
			count, _ := strconv.Atoi(fields[3])
			if ids := readInventoryPatchIDs(raw); count > 0 && len(ids) == count {
				draftSources = append(draftSources, inventoryTipPatches{fields[1], fields[2], ids})
			}
		case len(fields) == 4 && fields[0] == "tip-patches":
			count, _ := strconv.Atoi(fields[3])
			ids := readInventoryPatchIDs(raw)
			if count > 0 && len(ids) == count {
				tipPatches = append(tipPatches, inventoryTipPatches{fields[1], fields[2], ids})
			}
		case len(fields) == 2 && fields[0] == "merged-patches":
			mergedPatches[fields[1]] = append(mergedPatches[fields[1]], readInventoryPatchIDs(raw)...)
		case first == "tree":
			current = readInventoryTree(raw)
		case len(fields) >= 3 && fields[0] == "landing":
			forkAt[fields[1]] = len(history)
			forkAt[fields[2]] = len(history) + 1
			entries := make(map[string]bool)
			for line := range strings.SplitSeq(raw, "\n") {
				if strings.HasPrefix(line, ":") {
					entries[line] = true
				}
			}
			history = append(history, entries)
		}
	}
	for _, tip := range tips {
		fork, found := forkAt[tip.fork]
		if inventoryTreeHolds(current, tip.entries) || found && slices.ContainsFunc(history[:fork], func(landing map[string]bool) bool {
			return !slices.ContainsFunc(tip.entries, func(entry string) bool { return !landing[entry] })
		}) {
			read.held[tip.head] = inventoryTreeHeld
		}
	}
	patchAt := make(map[string]int)
	for landing, patches := range mergedPatches {
		if at, found := forkAt[landing]; found {
			for _, patch := range patches {
				if previous, exists := patchAt[patch]; !exists || at < previous {
					patchAt[patch] = at
				}
			}
		}
	}
	for _, tip := range tipPatches {
		fork, found := forkAt[tip.fork]
		if found && !slices.ContainsFunc(tip.ids, func(patch string) bool {
			at, exists := patchAt[patch]
			return !exists || at >= fork
		}) {
			read.held[tip.head] = inventoryPatchesHeld
		}
	}
	read.inDraft = inventoryDraftCoverage(tips, draftTips, draftSources, draftPatches)
	return read
}

// Each piece must be proved in one HQ Draft from the same fork. Verbatim
// patch IDs preserve whitespace, and an incomplete source proves nothing.
func inventoryDraftCoverage(tips, drafts []inventoryTipDelta, sources, patches []inventoryTipPatches) map[string]bool {
	if len(drafts) == 0 {
		return nil
	}
	covered := make(map[string]bool)
	for _, draft := range drafts {
		for _, tip := range tips {
			if tip.fork == draft.fork && !slices.ContainsFunc(tip.entries, func(entry string) bool { return !slices.Contains(draft.entries, entry) }) {
				covered[tip.head] = true
			}
		}
	}
	for _, draft := range patches {
		for _, tip := range sources {
			if tip.fork == draft.fork && !slices.ContainsFunc(tip.ids, func(id string) bool { return !slices.Contains(draft.ids, id) }) {
				covered[tip.head] = true
			}
		}
	}
	return covered
}

func readInventoryPatchIDs(raw string) []string {
	var ids []string
	for line := range strings.SplitSeq(strings.TrimSpace(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || !topology.IsCommitID(fields[0]) || !topology.IsCommitID(fields[1]) {
			return nil
		}
		ids = append(ids, fields[0])
	}
	return ids
}

type inventoryTreeEntry struct {
	mode, hash string
}

func readInventoryTree(raw string) map[string]inventoryTreeEntry {
	tree := make(map[string]inventoryTreeEntry)
	for line := range strings.SplitSeq(raw, "\n") {
		fields, path, _ := strings.Cut(line, "\t")
		parts := strings.Fields(fields)
		if len(parts) == 3 {
			tree[path] = inventoryTreeEntry{parts[0], parts[2]}
		}
	}
	return tree
}

func inventoryTreeHolds(tree map[string]inventoryTreeEntry, changes []string) bool {
	if tree == nil {
		return false
	}
	for _, line := range changes {
		fields, path, _ := strings.Cut(line, "\t")
		delta := strings.Fields(fields)
		if len(delta) != 5 {
			return false
		}
		entry := tree[path]
		if delta[1] == "000000" && entry.mode == "" {
			continue
		}
		if entry != (inventoryTreeEntry{delta[1], delta[3]}) {
			return false
		}
	}
	return true
}
