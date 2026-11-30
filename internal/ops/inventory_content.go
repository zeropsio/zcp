package ops

import (
	"context"
	"slices"
	"strings"
)

// Raw deltas use object IDs and modes. Even a blobless checkout can prove
// that main holds a branch's edits or received that exact change in a squash.
const inventoryContentScript = inventoryGitRefs + `
export LC_ALL=C GIT_OPTIONAL_LOCKS=0 GIT_NO_LAZY_FETCH=1 GIT_ALLOW_PROTOCOL=''
set -f
tree=$1
shift
main=$(ref_tip refs/remotes/origin/main) || exit 1
[ -n "$main" ] || exit 0
entries() {
	git -C "$tree" -c core.quotePath=true diff-tree -r --raw --no-abbrev --no-renames "$@"
}
forks=
for head do
	fork=$(git -C "$tree" merge-base "$main" "$head" 2>/dev/null) || continue
	[ "$fork" != "$head" ] || continue
	delta=$(entries "$fork" "$head" 2>/dev/null) || continue
	if [ -z "$delta" ]; then
		printf '@@ held %s\n' "$head"
		continue
	fi
	forks="$forks $fork"
	printf '@@ tip %s %s\n%s\n' "$head" "$fork" "$delta"
done
[ -n "$forks" ] || exit 0
printf '@@ tree\n'
git -C "$tree" -c core.quotePath=true ls-tree -r --full-tree "$main" || exit 1
cut=$(git -C "$tree" merge-base --octopus "$main" $forks) || exit 1
git -C "$tree" -c core.quotePath=true log --first-parent --diff-merges=first-parent \
	--format='@@ landing %H %P' --raw --no-abbrev --no-renames "$cut..$main"
`

func readInventoryContent(ctx context.Context, ssh SSHDeployer, host, root string, facts inventoryGitRead) map[string]bool {
	heads := make(map[string]bool)
	for _, copy := range facts.checkouts {
		if copy.branch != leaseDefaultBranch && copy.head != "" {
			heads[copy.head] = true
		}
	}
	for _, branch := range facts.branches {
		if branch.name != leaseDefaultBranch && branch.offMain != 0 {
			heads[branch.head] = true
		}
	}
	if len(heads) == 0 {
		return nil
	}
	var cmd strings.Builder
	cmd.WriteString("/bin/sh -c " + shellQuote(inventoryContentScript) + " sh " + shellQuote(root))
	for head := range heads {
		cmd.WriteString(" " + shellQuote(head))
	}
	output, err := ssh.ExecSSH(ctx, host, cmd.String())
	if err != nil {
		return nil
	}
	return inventoryContentOnMain(string(output))
}

type inventoryTipDelta struct {
	head, fork string
	entries    []string
}

// The log is newest first. A squash can cover the branch only after its
// fork, so an old match cannot hide a new attempt to make the same change.
func inventoryContentOnMain(output string) map[string]bool {
	held := make(map[string]bool)
	forkAt := make(map[string]int)
	var tips []inventoryTipDelta
	var history []map[string]bool
	var current map[string]inventoryTreeEntry
	for block := range strings.SplitSeq("\n"+output, "\n@@ ") {
		first, raw, _ := strings.Cut(block, "\n")
		fields := strings.Fields(first)
		switch {
		case len(fields) == 2 && fields[0] == "held":
			held[fields[1]] = true
		case len(fields) == 3 && fields[0] == "tip" && strings.HasPrefix(raw, ":"):
			tips = append(tips, inventoryTipDelta{fields[1], fields[2], strings.Split(strings.TrimRight(raw, "\n"), "\n")})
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
			held[tip.head] = true
		}
	}
	return held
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
