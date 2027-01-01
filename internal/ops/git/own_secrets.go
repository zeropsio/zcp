package git

import (
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/topology"
)

// ownSecretMark opens each line OwnSecretsRead prints.
const ownSecretMark = "ZCP_OWN_FILE:"

// OwnSecretsRead prints the copy's own files holding secrets, those git does
// not track, that a switch of the checkout in the shell's directory to one of
// commits, words of the shell, would lose: the commit holds something else at
// the file, or a file at a folder above it. kept is the commit whose files the
// switch leaves as they stand, "" when it writes every file. It runs in a
// command substitution, which a failed read ends with status 1.
func OwnSecretsRead(kept string, commits ...string) string {
	names := shellQuoteAll(append(topology.SecretPathspecs("glob"), strings.Fields(topology.PrivateKeyFiles)...))
	stands := ""
	if kept != "" {
		stands = "[ \"$(git rev-parse -q --verify \"" + kept + ":$p\")\" != \"$o\" ] || continue; "
	}
	// -z, or git writes a name holding a quote or a backslash as no file has it;
	// no path holds //, so it tells a failed list.
	return "l=$({ git ls-files -o -z -- " + names + " || printf '//\\000'; } | tr '\\000' '\\n'); case $l in (*//*) exit 1;; esac; " +
		"for t in " + strings.Join(commits, " ") + "; do git rev-parse -q --verify \"$t^{tree}\" >/dev/null || exit 1; gone=; " +
		"printf '%s\\n' \"$l\" | while IFS= read -r f; do [ -n \"$f\" ] || continue; " +
		// One read answers for a whole folder the commit lacks.
		"[ -z \"$gone\" ] || [ \"${f#\"$gone\"/}\" = \"$f\" ] || continue; p=${f%%/*}; " +
		"while :; do e=$(git ls-tree \"$t\" -- \"$p\" | cut -f1); [ -n \"$e\" ] || { gone=$p; continue 2; }; " +
		"[ \"$p\" != \"$f\" ] && [ \"${e#* tree }\" != \"$e\" ] || break; r=${f#\"$p\"/}; p=$p/${r%%/*}; done; " +
		"[ \"$p\" = \"$f\" ] || [ \"${e#* blob }\" != \"$e\" ] || continue; o=${e##* }; " + stands +
		"[ \"$p\" != \"$f\" ] || [ \"$(git hash-object -- \"$f\" 2>/dev/null)\" != \"$o\" ] || continue; " +
		"printf '" + ownSecretMark + "%s\\n' \"$f\"; done; done"
}

// OwnIgnoredRead prints, as OwnSecretsRead does, the copy's own files git
// ignores that a switch from commit from to commit to, words of the shell,
// would lose: git writes a file it adds over an ignored one in silence, and
// clears an ignored folder or file that stands where it needs the other. A
// file that already says the same is not one. A merge leaves what the other
// side holds as it was at the commit the two parted from, parted, as it
// stands here; a switch names none, "".
func OwnIgnoredRead(from, to, parted string) string {
	same := ""
	if parted != "" {
		same = "! git diff-tree --quiet " + parted + " \"$t\" -- \":(literal)$f\" || continue; "
	}
	name := func(file string) string {
		return "git check-ignore -q -- \"./" + file + "\"; case $? in (0) printf '" + ownSecretMark + "%s\\n' \"" + file + "\";; (1) ;; (*) exit 1;; esac; "
	}
	return "t=" + to + "; " +
		// No path holds //, so it tells a failed list.
		"l=$({ git diff-tree -r -z --name-only --no-renames --diff-filter=A " + from + " \"$t\" || printf '//\\000'; } | tr '\\000' '\\n'); " +
		"case $l in (*//*) exit 1;; esac; " +
		"printf '%s\\n' \"$l\" | while IFS= read -r f; do [ -n \"$f\" ] || continue; p=${f%%/*}; " +
		"while [ -d \"$p\" ] && [ ! -L \"$p\" ] && [ \"$p\" != \"$f\" ]; do r=${f#\"$p\"/}; p=$p/${r%%/*}; done; " +
		"[ -e \"$p\" ] || [ -L \"$p\" ] || continue; " +
		same + "if [ -d \"$p\" ] && [ ! -L \"$p\" ]; then " +
		"under=$({ git ls-files -o -z -- \":(literal)$p\" || printf '//\\000'; } | tr '\\000' '\\n'); case $under in (*//*) exit 1;; esac; " +
		"printf '%s\\n' \"$under\" | while IFS= read -r u; do [ -n \"$u\" ] || continue; " + name("$u") + "done || exit 1; continue; fi; " +
		"[ \"$p\" != \"$f\" ] || [ -L \"$f\" ] || [ \"$(git hash-object -- \"$f\")\" != \"$(git rev-parse \"$t:$f\")\" ] || continue; " +
		name("$p") + "done"
}

// ParseOwnSecrets are the files OwnSecretsRead and OwnIgnoredRead named in
// out, once each.
func ParseOwnSecrets(out string) []string {
	var files []string
	for line := range strings.Lines(out) {
		if f, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), ownSecretMark); ok && !slices.Contains(files, f) {
			files = append(files, f)
		}
	}
	return files
}
