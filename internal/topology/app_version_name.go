package topology

import "strings"

// AppVersionPrefix starts the name of every app version zcp creates: a
// commit deploy's, named by its whole commit, and a Review build's
// candidate's, named by a key that is never a commit id.
const AppVersionPrefix = "zcp "

// AppVersionCommit is the one decision whether an app version's name is a
// commit deploy's: AppVersionPrefix and a whole commit id. It answers that
// commit, and "" for every other name: a Review build's candidate and every
// version zcp did not commit-deploy (docs/spec-mate.md §1.7).
func AppVersionCommit(name string) string {
	commit, ok := strings.CutPrefix(name, AppVersionPrefix)
	if !ok || !IsCommitID(commit) {
		return ""
	}
	return commit
}

// shortCommitLen is how much of a commit a deploy's version name carries
// after its label (`<branch> <7 hex>`, the zcli push naming of a deploy from a
// checkout, never `-dirty`).
const shortCommitLen = 7

// VersionBuiltFrom reports whether an app version named name was built from
// commit, whatever deploy named it: a commit deploy's `zcp <commit>`, a bare
// whole commit, or a checkout deploy's `<label> <first 7 of commit>` (a clean
// tree at that commit; a `-dirty` one carries more than the commit). A short
// name says only the commit's first seven characters, the deploy's own
// record of it; any other name says nothing, and is no commit.
func VersionBuiltFrom(name, commit string) bool {
	if !IsCommitID(commit) || name == "" {
		return false
	}
	if c := AppVersionCommit(name); c != "" {
		return c == commit
	}
	if IsCommitID(name) {
		return name == commit
	}
	label, short, ok := strings.Cut(name, " ")
	if !ok || label == "" || len(short) != shortCommitLen {
		return false
	}
	return strings.HasPrefix(commit, short)
}
