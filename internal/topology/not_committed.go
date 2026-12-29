package topology

import (
	"slices"
	"strings"
)

// EnvFiles are the env files with a person's own values. .env.production is not
// among them, since some apps commit it on purpose.
var EnvFiles = []string{"**/.env", "**/.env.local", "**/.env.*.local"}

// keyFiles hold a private key by their name.
var keyFiles = []string{
	"**/id_rsa", "**/id_dsa", "**/id_ecdsa", "**/id_ed25519",
	"**/server.key", "**/tls.key", "**/private.key", "**/privkey.pem",
}

// A key under another name is known by its head; a certificate has none.
const (
	PrivateKeyHead  = "-----BEGIN [A-Z ]*PRIVATE KEY-----"
	PrivateKeyFiles = "*.pem *.key"
)

// envFolder is a folder named .env.
const envFolder = "**/.env/**"

// InstalledIgnore is what an install makes, as a line of a git exclude file.
const InstalledIgnore = "**/node_modules"

// SecretPathspecs are the files that hold secrets by their name, as git takes
// them, with magic such as "glob".
func SecretPathspecs(magic string) []string {
	return append(pathspecs(magic, append([]string{envFolder}, EnvFiles...)), KeyPathspecs(magic)...)
}

// KeyPathspecs are the files that hold a private key by their name.
func KeyPathspecs(magic string) []string { return pathspecs(magic, keyFiles) }

// InstalledPathspec is what an install makes, as git takes it.
func InstalledPathspec(magic string) string { return ":(" + magic + ")" + InstalledIgnore + "/**" }

// NewSecretDiff is the git command that lists what the index adds to HEAD, which
// takes one of NewSecretFiles after it.
const NewSecretDiff = "diff --cached --no-ext-diff --no-textconv --diff-filter=A"

// NewSecretFiles are the ends of NewSecretDiff that list the new files no commit
// takes: private keys and, with env, env files. A file git tracks that moved is
// no new one: a .env that keeps half of its lines and its name, any other only as
// it was, since a new key can share most lines with the one it replaces.
func NewSecretFiles(env bool) [][]string {
	var diffs [][]string
	if env {
		for _, file := range slices.Concat(EnvFiles, []string{envFolder}) {
			move := "-M"
			if strings.Contains(strings.TrimPrefix(file, "**/"), "*") {
				move = "-M100%"
			}
			diffs = append(diffs, []string{move, "--", ":(glob)" + file})
		}
	}
	named := KeyPathspecs("glob")
	return append(diffs, append([]string{"-M100%", "--"}, named...),
		append(append([]string{"-M100%", "--text", "-G" + PrivateKeyHead, "--"}, strings.Fields(PrivateKeyFiles)...), named...))
}

// UnstageNewSecrets takes the files that no commit takes and base does not hold
// out of the index git runs in. An empty base is the commit the index is on.
func UnstageNewSecrets(base string, git func(stdin string, args ...string) (string, error)) error {
	against := strings.Fields(NewSecretDiff + " --name-only -z " + base)
	for _, diff := range NewSecretFiles(true) {
		files, err := git("", slices.Concat(against, diff)...)
		if err != nil {
			return err
		}
		if files == "" {
			continue
		}
		if _, err := git(files, "update-index", "-z", "--force-remove", "--stdin"); err != nil {
			return err
		}
	}
	return nil
}

func pathspecs(magic string, globs []string) []string {
	specs := make([]string, 0, len(globs))
	for _, glob := range globs {
		specs = append(specs, ":("+magic+")"+glob)
	}
	return specs
}
