package ops

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/zeropsio/zcp/internal/topology"
)

const inventoryGitRefs = `
ref_tip() {
	git -C "$tree" rev-parse --verify --quiet "$1" || [ "$?" -eq 1 ]
}
ahead() {
	if [ -z "$1" ] || [ "$1" = "$2" ]; then echo 0
	else git -C "$tree" rev-list --count "$1" ${2:+^"$2"}
	fi
}
branch_base() {
	base=$(ref_tip "refs/remotes/origin/$1") || return 1
	printf '%s' "${base:-$main}"
}
`

// Worktree paths and the facts sent back over SSH are NUL-delimited. The
// marker after worktree list travels through xargs so a failed list cannot
// look like a successful empty section.
const inventoryWorktreeScript = inventoryGitRefs + `
main=$1
common=$2
shift 2
for field do
	case "$field" in
		'@@ branches') printf '@@ branches\000';;
		'worktree '*)
			tree=${field#worktree }
			[ -e "$tree/.git" ] || [ -L "$tree/.git" ] || continue
			actual=$(git -C "$tree" rev-parse --path-format=absolute --git-common-dir) || exit 1
			[ "$actual" = "$common" ] || continue
			status=$(git -C "$tree" -c core.fsmonitor=false status --porcelain=v2 --branch --untracked-files=all --no-renames) || exit 1
			facts=$(printf '%s\n' "$status" | awk '
				/^# branch.oid / {head=$3}
				/^# branch.head / {branch=$3}
				/^[12u?] / {unsaved++}
				END {if (head == "" || branch == "") exit 1; print branch, head, unsaved+0}
			') || exit 1
			IFS=' ' read -r branch head unsaved <<EOF
$facts
EOF
			[ "$head" != '(initial)' ] || head=
			if [ "$branch" = '(detached)' ]; then
				branch=HEAD
				unpushed=$(git -C "$tree" rev-list --count "$head" --not --remotes=origin) || exit 1
			else
				base=$(branch_base "$branch") || exit 1
				unpushed=$(ahead "$head" "$base") || exit 1
			fi
			printf '%s\000' "$tree" "$branch" "$head" "$unsaved" "$unpushed";;
	esac
done
`

const inventoryGitScript = inventoryGitRefs + `
export LC_ALL=C GIT_OPTIONAL_LOCKS=0 GIT_NO_LAZY_FETCH=1 GIT_ALLOW_PROTOCOL=''
tree=$1
printf '@@ inventory\000'
if [ -e "$tree/.git" ] || [ -L "$tree/.git" ]; then
	common=$(git -C "$tree" rev-parse --path-format=absolute --git-common-dir) || exit 1
	main=$(ref_tip refs/remotes/origin/main) || exit 1
	(git -C "$tree" worktree list --porcelain -z && printf '@@ branches\000') |
		xargs -0 /bin/sh -c "$2" sh "$main" "$common" || exit 1
	branches=$(git -C "$tree" for-each-ref --format='%(objectname) %(refname:strip=2)' \
		${main:+--no-merged="$main"} refs/heads) || exit 1
	tracked=$(git -C "$tree" for-each-ref --format='%(objectname) %(refname:strip=3)' refs/remotes/origin) || exit 1
	branches=$(printf '%s\n@@\n%s\n' "$tracked" "$branches" | awk -v main="$main" '
		/^@@$/ { localrefs=1; next }
		!localrefs { tracking[$2]=$1; next }
		NF { print $1, $2, ($2 in tracking ? tracking[$2] : main) }
	') || exit 1
	while IFS=' ' read -r head branch base; do
		[ -n "$branch" ] || continue
		unpushed=$(ahead "$head" "$base") || exit 1
		printf '%s\000' "$branch" "$head" "$unpushed" 1
	done <<EOF
$branches
EOF
else
	printf '@@ branches\000'
fi
printf '@@ done\000'
`

type inventoryGitRead struct {
	checkouts []inventoryCheckout
	branches  []inventoryBranch
}

// A leased crew workspace has a backing checkout and the builder's Git
// worktree in the same repository. The copy carrying the work represents both
// only while it contains the backing checkout's entire history.
func (r inventoryGitRead) crewBacking(target inventoryTarget) (backing, lane string) {
	if target.lease == nil || target.lease.HolderID == "" {
		return "", ""
	}
	handle, ok := strings.CutPrefix(target.lease.Branch, "crewtree/")
	if !ok || handle == "" {
		return "", ""
	}
	for _, copy := range r.checkouts {
		switch {
		case copy.path == target.root && copy.branch == target.lease.Branch:
			backing = copy.head
		case copy.path == path.Join(target.root, ".crew", handle) && copy.branch == "crew/"+handle:
			lane = copy.head
		}
	}
	return backing, lane
}

func readInventoryGit(ctx context.Context, ssh SSHDeployer, host, root string) (inventoryGitRead, error) {
	cmd := "/bin/sh -c " + shellQuote(inventoryGitScript) + " sh " + shellQuote(root) + " " + shellQuote(inventoryWorktreeScript)
	output, err := ssh.ExecSSH(ctx, host, cmd)
	if err != nil {
		return inventoryGitRead{}, fmt.Errorf("read inventory Git facts: %w", err)
	}
	facts, err := parseInventoryGit(string(output))
	if err != nil {
		return inventoryGitRead{}, fmt.Errorf("parse inventory Git facts: %w", err)
	}
	return facts, nil
}

func (r inventoryGitRead) contentHeads() []string {
	heads := make(map[string]bool)
	for _, copy := range r.checkouts {
		if copy.branch != leaseDefaultBranch && copy.head != "" {
			heads[copy.head] = true
		}
	}
	for _, branch := range r.branches {
		if branch.name != leaseDefaultBranch && branch.offMain != 0 {
			heads[branch.head] = true
		}
	}
	return slices.Sorted(maps.Keys(heads))
}

func parseInventoryGit(output string) (inventoryGitRead, error) {
	fields := strings.Split(output, "\x00")
	end := len(fields) - 2
	if end < 2 || fields[0] != "@@ inventory" || fields[end] != "@@ done" || fields[end+1] != "" {
		return inventoryGitRead{}, errors.New("incomplete inventory Git read")
	}
	facts := fields[1:end]
	separator := slices.Index(facts, "@@ branches")
	if separator < 0 {
		return inventoryGitRead{}, errors.New("incomplete inventory worktree list")
	}

	var read inventoryGitRead
	files := facts[:separator]
	if len(files)%5 != 0 {
		return read, errors.New("incomplete inventory checkout")
	}
	for i := 0; i < len(files); i += 5 {
		tree, branch, head := files[i], files[i+1], files[i+2]
		unsaved, unsavedErr := strconv.Atoi(files[i+3])
		unpushed, unpushedErr := strconv.Atoi(files[i+4])
		if !path.IsAbs(tree) || branch == "" || (head != "" && !topology.IsCommitID(head)) ||
			unsavedErr != nil || unpushedErr != nil || unsaved < 0 || unpushed < 0 {
			return inventoryGitRead{}, errors.New("invalid inventory checkout")
		}
		read.checkouts = append(read.checkouts, inventoryCheckout{tree, branch, head, unsaved, unpushed})
	}
	refs := facts[separator+1:]
	if len(refs)%4 != 0 {
		return inventoryGitRead{}, errors.New("incomplete inventory branch")
	}
	for i := 0; i < len(refs); i += 4 {
		branch, head := refs[i], refs[i+1]
		unpushed, unpushedErr := strconv.Atoi(refs[i+2])
		offMain, offMainErr := strconv.Atoi(refs[i+3])
		if branch == "" || !topology.IsCommitID(head) || unpushedErr != nil || offMainErr != nil || unpushed < 0 || offMain < 0 {
			return inventoryGitRead{}, errors.New("invalid inventory branch")
		}
		read.branches = append(read.branches, inventoryBranch{branch, head, unpushed, offMain})
	}
	return read, nil
}
