package git

import (
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/topology"
)

// ownSecretMark opens each line OwnSecretsRead prints.
const ownSecretMark = "ZCP_OWN_FILE:"

// OwnSecretsRead prints the files holding secrets that a switch of the checkout
// in the shell's directory to one of commits, words of the shell, would lose:
// git does not track them there, and writes over an ignored file in silence.
// One the commit holds with the same content is not printed. It runs in a
// command substitution, which a failed read ends with status 1.
func OwnSecretsRead(commits ...string) string {
	names := append(topology.SecretPathspecs("glob"), strings.Fields(topology.PrivateKeyFiles)...)
	return "for t in " + strings.Join(commits, " ") + "; do " +
		"l=$(GIT_OPTIONAL_LOCKS=0 git -c core.quotePath=false diff --cached --no-ext-diff --no-renames --diff-filter=D --name-only \"$t\" -- " + shellQuoteAll(names) + ") || exit 1; " +
		"printf '%s\\n' \"$l\" | while IFS= read -r f; do [ -n \"$f\" ] || continue; p=$f; " +
		// The nearest path that stands on the disk: a file may stand where the
		// commit has a folder.
		"while [ ! -e \"$p\" ] && [ ! -L \"$p\" ]; do [ \"${p%/*}\" != \"$p\" ] || continue 2; p=${p%/*}; done; " +
		"if [ \"$p\" != \"$f\" ]; then [ ! -d \"$p\" ] || [ -L \"$p\" ] || continue; " +
		"else [ \"$(git rev-parse \"$t:$f\")\" != \"$(git hash-object -- \"$f\" 2>/dev/null)\" ] || continue; fi; " +
		"[ -z \"$(git ls-files -o -- \"$p\" 2>/dev/null)\" ] || printf '" + ownSecretMark + "%s\\n' \"$p\"; done; done"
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
