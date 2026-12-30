package tools

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/links"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
)

// TryPage is one page the result's Try opens, as the agent states it with the
// change's words (docs/spec-mate.md §2.8g, *The result's Try*): a declared
// page by its key in the service's .zcp/links.jsonl, or a path for this
// result only. It is part of the description and ends with it.
type TryPage struct {
	Repo    string `json:"repo,omitempty"    jsonschema:"The repository of the service; leave it out for the described one."`
	Setup   string `json:"setup"             jsonschema:"The service's zeropsSetup: a setup of its zerops.yaml (app, api), as .zcp/links.jsonl names it; never a dev server's name."`
	Page    string `json:"page,omitempty"    jsonschema:"A page key the service's .zcp/links.jsonl declares (admin). Give page or path, not both."`
	Path    string `json:"path,omitempty"    jsonschema:"A path for this result only, starting with a single / (/hypoteka?step=2). Give page or path, not both."`
	Port    int    `json:"port,omitempty"    jsonschema:"With path, the port only where the service has several HTTP listeners."`
	Caption string `json:"caption,omitempty" jsonschema:"What a person reads on the press after the service's name: one to three words naming the page (Mortgage calculator, Sign-up), never a sentence of what it shows; needed when two pages would read alike."`
}

// tryRefusal refuses a Try by the shape zcp owns: an item with no setup,
// naming both a page and a path or neither, a port without a path, or two
// items a person could not tell apart, each in its repository (repo, the
// described one, where the agent left it out). A declared page reads apart
// by its key, a path by its caption. What HQ admits beyond that (a path's
// rule, an identity, a length) is HQ's to judge, and its refusal is relayed
// (docs/spec-mate.md §2.8g). Nil when each item has its shape.
func tryRefusal(try []TryPage, repo string) *platform.PlatformError {
	seen := map[string]bool{}
	for i, t := range try {
		key, path, setup := strings.TrimSpace(t.Page), strings.TrimSpace(t.Path), strings.TrimSpace(t.Setup)
		refuse := func(what string) *platform.PlatformError {
			return platform.NewPlatformError(platform.ErrInvalidParameter,
				fmt.Sprintf("try[%d]: %s.", i, what),
				`Name a declared page, try=[{"setup":"app","page":"admin"}], or a path for this result, try=[{"setup":"app","path":"/hypoteka","caption":"Mortgage calculator"}].`)
		}
		in := strings.TrimSpace(t.Repo)
		if in == "" {
			in = repo
		}
		switch {
		case setup == "":
			return refuse("name the service by its zeropsSetup in setup")
		case (key == "") == (path == ""):
			return refuse("give the page's key or a path, one of them")
		case t.Port != 0 && path == "":
			return refuse("a port goes with a path; a declared page carries its own")
		}
		reads := in + "/" + setup + "|" + strings.TrimSpace(t.Caption)
		if strings.TrimSpace(t.Caption) == "" && key != "" {
			reads += "|page:" + key
		}
		if seen[reads] {
			return refuse("it reads like an earlier item on the same service; give each a caption of its own")
		}
		seen[reads] = true
	}
	return nil
}

// trySetupRefusal refuses an item of the described repository whose setup
// is none of setups, the setup names its zerops.yaml declares (their owner),
// and names them; an item of another repository, or setups unread (nil),
// refuses nothing.
func trySetupRefusal(try []TryPage, repo string, setups []string) *platform.PlatformError {
	if setups == nil {
		return nil
	}
	for i, t := range try {
		in, setup := strings.TrimSpace(t.Repo), strings.TrimSpace(t.Setup)
		if in != "" && in != repo || slices.Contains(setups, setup) {
			continue
		}
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("try[%d]: setup %q is no setup of %s's zerops.yaml, which declares %s.", i, setup, repo, strings.Join(setups, ", ")),
			"Name the service by one of those setups, as its zerops.yaml and .zcp/links.jsonl do; a dev server's name is not one.")
	}
	return nil
}

// knownSetups is the setup names the copy's zerops.yaml declares, read only
// for a Try and only from a copy serving the Draft; nil when unread.
func knownSetups(ctx context.Context, ssh ops.SSHDeployer, c descriptionCopy, try []TryPage) []string {
	if len(try) == 0 || ssh == nil || !c.servesDraft() {
		return nil
	}
	file, body, err := ops.ReadRepoConfigFile(ctx, ssh, c.name, c.root)
	if err != nil || file == "" {
		return nil
	}
	doc, err := ops.ParseZeropsYmlContent([]byte(body), file)
	if err != nil {
		return nil
	}
	return doc.SetupNames()
}

// openableTry is try with each declared page of the described repository as
// the path its .zcp/links.jsonl gives it, captioned with the words given, else
// the page's label unless the service's name alone says it (its usual page, at
// the root). It keeps the page's port only where a dev server of the copy has
// that port, since a card leaves out an item whose port the opened run does
// not listen on. Only a dev copy's run carries its pages (§1.0a), so an item by
// key alone would have nothing to open on the Preview, where the person tries
// the result. The file
// is read once, only for a key and only from a copy serving the Draft at the
// described head; a page it does not give stays by its key.
func openableTry(ctx context.Context, ssh ops.SSHDeployer, c descriptionCopy, try []TryPage, repo string) []TryPage {
	declared := func(t TryPage) bool {
		in := strings.TrimSpace(t.Repo)
		return strings.TrimSpace(t.Page) != "" && (in == "" || in == repo)
	}
	if !slices.ContainsFunc(try, declared) || ssh == nil || !c.servesDraft() {
		return try
	}
	checkout, _, err := ops.ReadCopyCheckout(ctx, ssh, c.name, c.root, time.Now())
	if err != nil || checkout.Links == nil || checkout.Commit != c.head {
		return try
	}
	file := links.Parse([]byte(*checkout.Links))
	ports := sync.OnceValue(func() []int { return devPorts(ctx, ssh, c) })
	out := slices.Clone(try)
	for i, t := range out {
		if !declared(t) {
			continue
		}
		pages := links.Project(file, strings.TrimSpace(t.Setup))
		at := slices.IndexFunc(pages.Pages, func(p links.Page) bool { return p.Key == strings.TrimSpace(t.Page) })
		if at < 0 {
			continue
		}
		page := pages.Pages[at]
		home := page.Path == "/" && pages.Usual != nil && pages.Usual.Page == page.Key
		out[i].Page, out[i].Path = "", page.Path
		if page.Port != 0 && slices.Contains(ports(), page.Port) {
			out[i].Port = page.Port
		}
		if strings.TrimSpace(t.Caption) == "" && !home {
			out[i].Caption = page.Label
		}
	}
	return out
}

// devPorts are the ports of c's declared dev servers, none for a copy that
// does not answer within draftServersReadBudget.
func devPorts(ctx context.Context, ssh ops.SSHDeployer, c descriptionCopy) []int {
	ctx, cancel := context.WithTimeout(ctx, draftServersReadBudget)
	defer cancel()
	ds, err := ops.ReadDevServers(ctx, ssh, c.name, c.root)
	if err != nil {
		return nil
	}
	ds.Service = c.pool
	var ports []int
	for _, server := range ds.Servers() {
		ports = append(ports, server.Port)
	}
	return ports
}

// tryItems is try on the wire, each item in its repository, the described
// one where the agent left it out; [] for none, since a Try ends with the
// description it was given with.
func tryItems(try []TryPage, repo string) []hq.TryItem {
	items := make([]hq.TryItem, 0, len(try))
	for _, t := range try {
		item := hq.TryItem{Repo: strings.TrimSpace(t.Repo), Setup: strings.TrimSpace(t.Setup), Page: strings.TrimSpace(t.Page),
			Path: strings.TrimSpace(t.Path), Port: t.Port, Caption: strings.TrimSpace(t.Caption)}
		if item.Repo == "" {
			item.Repo = repo
		}
		items = append(items, item)
	}
	return items
}

func descriptionTry(answer hq.Change) []hq.TryItem {
	if answer.Revision != nil {
		return answer.Revision.Try
	}
	if answer.AcceptedVersion != nil {
		return answer.AcceptedVersion.Try
	}
	return nil
}

func tryAnswer(answer hq.Change, words string) ([]hq.TryItem, string) {
	held := descriptionTry(answer)
	return held, words + tryWords(held)
}

// tryWords is what describe's answer says of held, the result's Try as HQ
// keeps it: the pages it opens, ending with this description; "" for none.
func tryWords(held []hq.TryItem) string {
	if len(held) == 0 {
		return ""
	}
	pages := make([]string, 0, len(held))
	for _, t := range held {
		what := t.Page
		if what == "" {
			what = t.Path
		}
		if t.Caption != "" {
			what = t.Caption + " (" + what + ")"
		}
		pages = append(pages, what+" on "+t.Setup)
	}
	return "HQ keeps this description's Try: " + strings.Join(pages, ", ") + "; it ends with this description. "
}
