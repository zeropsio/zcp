package bundle

import (
	"fmt"
	"net/url"
	"path"
	"strings"

	"github.com/zeropsio/zcp/internal/recipe"
)

// TestMailWords is what an environment runs in place of a test mail catcher,
// said wherever a read of one is named: production needs the person's own
// mail server, which only they can name.
const TestMailWords = "A mail catcher only catches test mail and delivers none, so it never belongs in Production: the person's real mail server goes in its place. Ask the person which server sends the app's mail, and have the setup read its host, port, user and password from variables, which each environment sets for itself"

// testMailCatchers are those of devOnlyTools that catch mail.
var testMailCatchers = map[string]bool{"mailpit": true, "mailhog": true, "mailcatcher": true, "maildev": true, "smtp4dev": true}

// catchesTestMail reports whether host is a test mail catcher: by its
// hostname, or by the repository the project builds it from.
func (plan groupPlan) catchesTestMail(host string) bool {
	if testMailCatchers[toolName(host)] {
		return true
	}
	for _, u := range plan.utilities {
		if u.Hostname == host && testMailCatchers[toolName(repositoryName(u.BuildFromGit))] {
			return true
		}
	}
	return false
}

// tierGaps are reads of the tier policy names (groupTierClosure), as the layout names
// them.
func (plan groupPlan) tierGaps(policy groupTierPolicy, reads []closureGap) []recipe.Gap {
	gaps := make([]recipe.Gap, 0, len(reads))
	for _, gap := range reads {
		gaps = append(gaps, recipe.Gap{
			Path:  recipe.Tier{Index: policy.index, Title: policy.title}.ImportPath(),
			Title: policy.title, Runtime: gap.reader.hostname, Service: gap.read.host, Read: gap.String(),
			Renamed: gap.runsAs != "", TestMail: plan.catchesTestMail(gap.read.host),
		})
	}
	return gaps
}

// closureRefusal is the refusal of a recipe whose tiers hold gaps.
func closureRefusal(name string, gaps []recipe.Gap) *TierClosureError {
	refusal := &TierClosureError{Recipe: name}
	for _, gap := range gaps {
		refusal.Reads = append(refusal.Reads, fmt.Sprintf("tier %q: %s", gap.Title, gap.Read))
		refusal.Renamed, refusal.TestMail = refusal.Renamed || gap.Renamed, refusal.TestMail || gap.TestMail
	}
	return refusal
}

// repositoryName is the name of the repository at a build address, "" for
// none.
func repositoryName(buildFromGit string) string {
	parsed, err := url.Parse(strings.TrimSpace(buildFromGit))
	if err != nil || parsed.Path == "" {
		return ""
	}
	return strings.TrimSuffix(path.Base(strings.TrimSuffix(parsed.Path, "/")), ".git")
}

// toolName is a hostname or a repository's name as devOnlyTools spells a
// tool: our own recipes and guides keep its repository as recipe-<tool> or
// <tool>-app.
func toolName(name string) string {
	name = strings.TrimSuffix(strings.TrimPrefix(strings.ToLower(name), "recipe-"), "-app")
	return strings.NewReplacer("-", "", "_", "", ".", "").Replace(name)
}
