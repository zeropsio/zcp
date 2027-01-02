package tools

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/links"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/runtime"
)

// nameAsk is what opened asks, after a space, where it put a repository's work
// in a Draft: a name for each app of the branch's copy that has none
// (appsToName). The open is the last step before the handover where a changed
// page file is still work of the Draft; after it the file would be unsaved work
// on a Draft the person judges. "" for a change that stood already, outside a
// Mate, where every app has a name, and where the copy or its zerops.yaml is
// not read.
func nameAsk(ctx context.Context, deps ops.LeaseDeps, rt runtime.Info, target changeTarget, service string, opened hq.OpenedChange) string {
	if !rt.MateEnabled || (!opened.Created && !opened.Joined) {
		return ""
	}
	workcopy, err := readDescriptionCopy(ctx, deps, target, service, false)
	if err != nil {
		return ""
	}
	served := copyPages(deps.StateDir, workcopy.name, ObserveMateCheckout(ctx, deps.SSH, deps.StateDir, workcopy.name))
	if !slices.ContainsFunc(slices.Collect(maps.Values(served)), lacksName) {
		return ""
	}
	_, body, err := ops.ReadRepoConfigFile(ctx, deps.SSH, workcopy.name, workcopy.root)
	if err != nil {
		return ""
	}
	return nameAskWords(appsToName(served, body), editCheckoutPath(workcopy.name, workcopy.root))
}

// lacksName is whether a read page file names no name for a service; one
// whose lines conflict is left to zcp links check.
func lacksName(pages links.ServicePages) bool {
	return (pages.State == links.StateDescribed || pages.State == links.StateUndescribed) && pages.Name == ""
}

// appsToName are the setups of served, sorted, that people open over HTTP,
// by body, the copy's zerops.yaml (ops.SetupHTTPPorts), and whose page file
// names no name for (lacksName): a worker, a named app and a file not read
// are none of them.
func appsToName(served map[string]links.ServicePages, body string) []string {
	var setups []string
	for setup, pages := range served {
		if lacksName(pages) && len(ops.SetupHTTPPorts(body, setup, "")) > 0 {
			setups = append(setups, setup)
		}
	}
	slices.Sort(setups)
	return setups
}

// nameAskWords asks, after a space, for a name for each of setups, with the
// command that writes it in the checkout mounted at checkout; "" for none.
func nameAskWords(setups []string, checkout string) string {
	if len(setups) == 0 {
		return ""
	}
	repo := ""
	if checkout != "" {
		repo = " --repo " + checkout
	}
	return fmt.Sprintf(" %s %s %s no name, so people see %s by its service's hostname. Before you hand over, run `zcp links set name %s \"<name>\"%s`%s, and commit and push it with this work.",
		plural(setups, "Setup", "Setups"), joinedNames(setups), plural(setups, "has", "have"), plural(setups, "it", "each"),
		plural(setups, strings.Join(setups, ""), "<setup>"), repo, plural(setups, "", " for each")) +
		` A name is one or two words in the language of the people who use the app, what it is to them ("Shop", "Shop admin"); a known tool keeps its own (Mailpit, Adminer, Grafana).`
}
