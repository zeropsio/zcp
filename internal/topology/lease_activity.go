package topology

import (
	"fmt"
	"path"
	"strings"
)

// IgnoredMark is git's own mark for a path it ignores, which leads such a path
// in LeaseUnsaved.Files.
const IgnoredMark = "!! "

// IgnoredWaysOut is what an agent does with an ignored file or folder that
// keeps a copy and that a program makes again.
const IgnoredWaysOut = "if generated, delete it, or name its path under build.cache in zerops.yaml, where every later copy then goes by itself"

// KeptBounds is what a Mate's release saves of a copy's ignored files, so that
// the words for a copy they keep do not ask to save the small ones by hand.
const KeptBounds = "In a Mate a release saves ignored files of up to 20 MB each and 200 MB in all for up to fourteen days"

// KeptBeforeDelete is what a Mate's deletion, replacement or shrink does first
// for ignored files of a copy it takes.
const KeptBeforeDelete = "its ignored files of up to 20 MB each and 200 MB in all are saved first, for up to fourteen days"

// KeptDir is the folder on zcp's own container for what an agent takes out of
// a copy. It stands beside the copies' mounts, so it outlives them and a
// restart, not a redeploy of zcp; no service's hostname holds a hyphen, so
// none is mounted over it.
const KeptDir = CodeMountRoot + "/kept-files"

// KeepOutCommand copies a path of host's /var/www, given in place of <path>
// without a leading /var/www/, into KeptDir. cp backs up what it finds there.
func KeepOutCommand(host string) string {
	return fmt.Sprintf("mkdir -p %[1]s/%[3]s && cd %[2]s/%[3]s && cp -a --parents --backup=numbered <path> %[1]s/%[3]s/", KeptDir, CodeMountRoot, host)
}

// KeepOut is how an agent keeps an ignored file of alias's copy that nothing
// makes again.
func KeepOut(alias string) string {
	return fmt.Sprintf("What a person put there, copy out here: `%s`, <path> without a leading /var/www/. That folder outlives the copy. Then delete it in the copy and tell the person where it is; ask them only when you cannot tell", KeepOutCommand(alias))
}

// KeepOutFiles is how an agent takes files, paths in host's checkout at dir,
// out of the way of a switch: the finished command, then what is left to do.
func KeepOutFiles(host, dir string, files []string) string {
	quoted := make([]string, 0, len(files))
	for _, f := range files {
		quoted = append(quoted, "'"+strings.ReplaceAll(path.Join("/", strings.TrimPrefix(dir, CodeMountRoot), f)[1:], "'", `'\''`)+"'")
	}
	all := strings.Join(quoted, " ")
	return fmt.Sprintf("Move it out here: `%s && rm -- %s`. That folder outlives the copy. Tell the person where it is, and set the values the app needs with zerops_env",
		strings.Replace(KeepOutCommand(host), "<path>", "-- "+all, 1), all)
}

// ChangeVersion identifies the Accepted version of a change in its repository.
type ChangeVersion struct {
	Number  int `json:"number"`
	Version int `json:"version"`
}

// LeaseStart records where a branch started and the candidates it left out.
// A nil base means main.
type LeaseStart struct {
	Base    *ChangeVersion `json:"base,omitempty"`
	Without []int          `json:"without"`
	// Combine is the open changes of the Mate the branch was cut to carry
	// as one Draft, declared at its open (absent: none).
	Combine []int `json:"combine,omitempty"`
}

// LeaseActivity is what zcp observed of a held dev-pool lease: the facts an
// idle label is drawn from (docs/spec-workflows.md §8 DP-21). Times are RFC
// 3339 UTC. A fact zcp did not read is absent — never a zero a reader could
// take for "nothing happened" — and Note says why it is missing.
type LeaseActivity struct {
	// LastChangeAt is the checkout's last change: the newest of the time
	// .git/logs/HEAD was last written (a commit, a checkout, a reset) and the
	// modification time of any modified or untracked file git does not
	// ignore. A deleted tracked file and a rename (which keeps the file's
	// mtime) do not move it.
	LastChangeAt string `json:"lastChangeAt,omitempty"`
	// PreviewLastConnAt is when the lease's preview forward last took a
	// connection, as its supervisor reports it; absent until one does.
	PreviewLastConnAt string `json:"previewLastConnAt,omitempty"`
	// PreviewOpenConns is how many connections the preview forward holds
	// open; nil (absent) when the supervisor did not report it, so a 0 is
	// always an observed zero.
	PreviewOpenConns *int `json:"previewOpenConns,omitempty"`
	// AcquiredAt is when zcp took the lease.
	AcquiredAt string `json:"acquiredAt,omitempty"`
	// ReadAt is when zcp read these facts (its own clock).
	ReadAt string `json:"readAt,omitempty"`
	// Note says what could not be read, and why.
	Note string `json:"note,omitempty"`
}

// LeaseUnsaved is what releasing a held lease would lose, as the release
// guard reads it (docs/spec-workflows.md §8 DP-4): what only
// the lease's checkouts hold. A copy that holds nothing reads as zeros; an
// unread one has no LeaseUnsaved at all.
type LeaseUnsaved struct {
	// Files are the first changed files (`git status --porcelain` lines), then
	// the first ignored ones ("!! <path>"), as many of each as a refusal names.
	Files []string `json:"files,omitempty"`
	// FileCount is how many changed and ignored files there are.
	FileCount int `json:"fileCount"`
	// Ignored is how many of FileCount git ignores and nothing makes again.
	Ignored int `json:"ignored,omitempty"`
	// UnpushedCommits is how many commits are on no remote branch, stashes
	// included.
	UnpushedCommits int `json:"unpushedCommits"`
	// Stashes is how many of UnpushedCommits are stashes.
	Stashes int `json:"stashes,omitempty"`
}

// ChangedFiles is how many files are uncommitted or untracked.
func (u *LeaseUnsaved) ChangedFiles() int { return u.FileCount - u.Ignored }

// Commits is how many commits are on no remote branch, stashes left out.
func (u *LeaseUnsaved) Commits() int { return u.UnpushedCommits - u.Stashes }

// Any reports whether a release would lose anything.
func (u *LeaseUnsaved) Any() bool { return u.FileCount > 0 || u.UnpushedCommits > 0 }

// IgnoredNames names the first shown of the ignored files and counts the rest.
func (u *LeaseUnsaved) IgnoredNames(shown int) []string {
	var names []string
	for _, line := range u.Files {
		if name, ok := strings.CutPrefix(line, IgnoredMark); ok && len(names) < shown {
			names = append(names, name)
		}
	}
	if more := u.Ignored - len(names); more > 0 {
		names = append(names, fmt.Sprintf("%d more", more))
	}
	return names
}

// Add counts what v holds into u.
func (u *LeaseUnsaved) Add(v *LeaseUnsaved) {
	u.Files = append(u.Files, v.Files...)
	u.FileCount += v.FileCount
	u.Ignored += v.Ignored
	u.UnpushedCommits += v.UnpushedCommits
	u.Stashes += v.Stashes
}

// BranchRef compares a checkout's head to its own branch on origin. A
// missing remote object leaves its history unknown until a pull fetches it.
type BranchRef struct {
	Head           string
	Published      bool
	Ahead, Behind  int
	HistoryUnknown bool
}
