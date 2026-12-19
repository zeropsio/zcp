package tools

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/links"
	"github.com/zeropsio/zcp/internal/platform"
)

// TryPage is one page the result's Try opens, as the agent states it with the
// change's words (docs/spec-mate.md §2.8g, *The result's Try*): a declared
// page by its key in the service's .zcp/links.jsonl, or a path for this
// result only. It is part of the description and ends with it.
type TryPage struct {
	Repo    string `json:"repo,omitempty"    jsonschema:"The repository of the service; leave it out for the described one."`
	Setup   string `json:"setup"             jsonschema:"The service's zeropsSetup name, as .zcp/links.jsonl names it (web, api)."`
	Page    string `json:"page,omitempty"    jsonschema:"A page key the service's .zcp/links.jsonl declares (admin). Give page or path, not both."`
	Path    string `json:"path,omitempty"    jsonschema:"A path for this result only, starting with a single / (/hypoteka?step=2). Give page or path, not both."`
	Port    int    `json:"port,omitempty"    jsonschema:"With path, the port only where the service has several HTTP listeners."`
	Caption string `json:"caption,omitempty" jsonschema:"What a person reads on the press, a few words (Mortgage calculator); needed when two pages would read alike."`
}

// repoIdentity is HQ's rule for a repository identity: a letter or digit,
// then up to 127 letters, digits, _ or -. HQ refuses a whole edit whose Try
// names another, so zcp refuses it first.
var repoIdentity = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

// tryRefusal refuses a Try no card could open: a repository outside HQ's
// identity rule, a setup, key, path, port or caption outside the page file's
// rules (links.Validate), an item naming both a page and a path or neither,
// a port without a path, or two items a person could not tell apart, each in
// its repository (repo, the described one, where the agent left it out). A
// declared page reads by its own label, so only a path needs a caption to
// differ. Nil when each can be carried; it runs before HQ is asked anything.
func tryRefusal(try []TryPage, repo string) *platform.PlatformError {
	seen := map[string]bool{}
	for i, t := range try {
		key, path := strings.TrimSpace(t.Page), strings.TrimSpace(t.Path)
		refuse := func(what string) *platform.PlatformError {
			return platform.NewPlatformError(platform.ErrInvalidParameter,
				fmt.Sprintf("try[%d]: %s.", i, what),
				`Name a declared page, try=[{"setup":"web","page":"admin"}], or a path for this result, try=[{"setup":"web","path":"/hypoteka","caption":"Mortgage calculator"}].`)
		}
		in := strings.TrimSpace(t.Repo)
		if in == "" {
			in = repo
		}
		switch {
		case !repoIdentity.MatchString(in):
			return refuse(fmt.Sprintf("repo %q is no repository identity: a letter or digit, then letters, digits, _ or -", t.Repo))
		case (key == "") == (path == ""):
			return refuse("give the page's key or a path, one of them")
		case t.Port != 0 && path == "":
			return refuse("a port goes with a path; a declared page carries its own")
		}
		line := links.Line{Service: strings.TrimSpace(t.Setup), Kind: links.KindPage, Key: key, Label: strings.TrimSpace(t.Caption), Purpose: "app", Path: path, Port: t.Port}
		if key == "" {
			line.Key = "try"
		} else {
			line.Path = "/"
		}
		if err := links.Validate(line); err != nil {
			return refuse(err.Error())
		}
		reads := in + "/" + line.Service + "|" + line.Label
		if line.Label == "" && key != "" {
			reads += "|page:" + key
		}
		if seen[reads] {
			return refuse("it reads like an earlier item on the same service; give each a caption of its own")
		}
		seen[reads] = true
	}
	return nil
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

// tryAnswer is the Try HQ answered it keeps in the description's revision
// and words, the words saying so after them.
func tryAnswer(answer hq.Change, sent []hq.TryItem, words string) ([]hq.TryItem, string) {
	var held *[]hq.TryItem
	if answer.Revision != nil {
		held = answer.Revision.Try
	}
	if held == nil {
		return nil, words + tryWords(nil, sent)
	}
	return *held, words + tryWords(held, sent)
}

// tryWords is what describe's answer says of the result's Try as HQ answered
// it: from an HQ that keeps no Try, that the card opens the services' usual
// pages; else the pages it opens, ending with this description.
func tryWords(held *[]hq.TryItem, sent []hq.TryItem) string {
	switch {
	case held == nil && len(sent) > 0:
		return "This HQ keeps no Try yet, so the card opens each service's usual page; the Try was not kept. "
	case held == nil || len(*held) == 0:
		return ""
	}
	pages := make([]string, 0, len(*held))
	for _, t := range *held {
		what := t.Page
		if what == "" {
			what = t.Path
		}
		if t.Caption != "" {
			what = t.Caption + " (" + what + ")"
		}
		pages = append(pages, what+" on "+t.Setup)
	}
	return "The card's Try opens " + strings.Join(pages, ", ") + "; it ends with this description. "
}
