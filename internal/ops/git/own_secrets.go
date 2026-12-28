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
// One the commit holds with the same content is not printed. kept is the commit
// whose files the switch leaves as they stand, "" when it writes every file.
// It runs in a command substitution, which a failed read ends with status 1.
func OwnSecretsRead(kept string, commits ...string) string {
	names := shellQuoteAll(append(topology.SecretPathspecs("glob"), strings.Fields(topology.PrivateKeyFiles)...))
	const added = "$(GIT_OPTIONAL_LOCKS=0 git -c core.quotePath=false diff --cached --no-ext-diff --no-renames --ignore-submodules=all --diff-filter=D --name-only \"$t\""
	leaves := ""
	if kept != "" {
		leaves = "[ \"$(git rev-parse -q --verify \"" + kept + ":$f\")\" != \"$(git rev-parse \"$t:$f\")\" ] || continue; "
	}
	return "for t in " + strings.Join(commits, " ") + "; do " +
		"l=" + added + " -- " + names + ") && a=" + added + ") || exit 1; " +
		"printf '%s\\n' \"$l\" | while IFS= read -r f; do [ -n \"$f\" ] || continue; " + leaves + "p=$f; " +
		// The nearest path that stands on the disk: a file may stand where the
		// commit has a folder.
		"while [ ! -e \"$p\" ] && [ ! -L \"$p\" ]; do [ \"${p%/*}\" != \"$p\" ] || continue 2; p=${p%/*}; done; " +
		"if [ \"$p\" != \"$f\" ]; then [ ! -d \"$p\" ] || [ -L \"$p\" ] || continue; " +
		"else [ \"$(git rev-parse \"$t:$f\")\" != \"$(git hash-object -- \"$f\" 2>/dev/null)\" ] || continue; fi; " +
		"[ -z \"$(git ls-files -o -- \"$p\" 2>/dev/null)\" ] || printf '" + ownSecretMark + "%s\\n' \"$p\"; done; " +
		// Git removes a folder whole where the commit has a file.
		"printf '%s\\n' \"$a\" | while IFS= read -r f; do [ -d \"$f\" ] && [ ! -L \"$f\" ] || continue; " +
		"(cd \"$f\" && git -c core.quotePath=false ls-files -o -- " + names + ") | " +
		"while IFS= read -r p; do printf '" + ownSecretMark + "%s/%s\\n' \"$f\" \"$p\"; done; " +
		"done; " + "done"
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
