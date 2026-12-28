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
	return "l=$(git -c core.quotePath=false ls-files -o -- " + names + ") || exit 1; " +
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

// ParseOwnSecrets are the files OwnSecretsRead named in out, once each.
func ParseOwnSecrets(out string) []string {
	var files []string
	for line := range strings.Lines(out) {
		if f, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), ownSecretMark); ok && !slices.Contains(files, f) {
			files = append(files, f)
		}
	}
	return files
}
