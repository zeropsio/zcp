package topology

import "strings"

// IsCommitID reports whether s is a whole git commit id: 40 (SHA-1) or 64
// (SHA-256) lowercase hex digits, as git prints it.
func IsCommitID(s string) bool {
	return (len(s) == 40 || len(s) == 64) && strings.Trim(s, "0123456789abcdef") == ""
}

// IsCommitRef reports whether s names a commit as git prints one: its whole
// id or an abbreviation of at least 7 lowercase hex digits.
func IsCommitRef(s string) bool {
	return len(s) >= 7 && len(s) <= 64 && strings.Trim(s, "0123456789abcdef") == ""
}

// NamesCommit reports whether ref, a whole id or git's abbreviation, names
// the whole commit id head.
func NamesCommit(head, ref string) bool {
	return IsCommitRef(ref) && strings.HasPrefix(head, ref)
}
