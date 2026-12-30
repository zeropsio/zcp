// Package recipe composes the on-disk shape a Zerops recipe is published in.
//
// A recipe is not one document. It is a directory of environment tiers —
// `0 — AI Agent`, `3 — Stage`, `4 — Small Production` — each holding the
// whole-project `import.yaml` that creates that tier and a README describing
// it, under a top-level README that introduces the app. All 55 recipes in
// `zeropsio/recipes` are shaped this way: 306 import.yaml files, one per tier
// (surveyed 2026-09-06).
//
// # Why zcp is the one that can write it
//
// A tier is a **decision**, not an observation. Which services exist at all,
// `mode: HA` against a single node, `minContainers: 2`, autoscaling bounds —
// none of it is derivable from a running project, because you can read what
// production *is* and never what a production *should be* for an app that has
// none yet. Something has to author it, and zcp is the only party that sees
// the application: the client reads service shapes off the platform and has no
// idea what the app needs.
//
// zcp already composes the two hard tiers. `bundle.BuildExport` produces the
// source-shaped import, and `bundle.BuildLaunch` applies the production
// transforms — HA promotion, shared cpuMode, minContainers, pipeline-first
// `startWithoutCode`. This package is the missing half: it turns composed
// tiers into the files a recipe is made of, so what an agent builds can be
// stored, re-created, or published without a second format being invented for
// it.
//
// # Why the layout and not a private shape
//
// The published layout is already the thing Zerops reads. Emitting it means a
// Mate's app can become a recipe with no conversion, and the `#ZEROPS_EXTRACT#`
// markers keep the human-facing text where the recipe pages already look for
// it. A private JSON blob would have to be translated to get there, and
// translations rot.
//
// No I/O here: this composes bytes and returns them. Where they are written —
// the working tree, a store, a git host — is the caller's, and is the one part
// of this that is still an open question.
package recipe

import (
	"fmt"
	"sort"
	"strings"
)

// introStart and introEnd bracket the text the recipe pages lift out of a
// README. Both must be present and in order or the extraction takes nothing.
const (
	introStart = "<!-- #ZEROPS_EXTRACT_START:intro# -->"
	introEnd   = "<!-- #ZEROPS_EXTRACT_END:intro# -->"
)

// Tier is one environment a recipe can create.
type Tier struct {
	// Index orders the directories: `0 — AI Agent` before `1 — Remote (CDE)`.
	// Published recipes number from zero and the number is part of the name.
	Index int
	// Title is the tier's human name — "Small Production". The directory is
	// "<Index> — <Title>", em dash included, exactly as published.
	Title string
	// Slug addresses the tier in a deploy link: `?environment=small-production`.
	Slug string
	// ImportYAML is the whole-project document that creates this tier,
	// composed upstream (bundle.BuildExport / bundle.BuildLaunch).
	ImportYAML string
	// Summary is one sentence, lifted into the recipe page for this tier.
	Summary string
	// Hostnames maps a service of the Mate's project to the hostname this
	// tier runs it under, for each one it renames (a pair's stage `appstage`
	// → `app`). A service it does not list keeps its own name, or is absent.
	// Composed upstream with ImportYAML; no file carries it.
	Hostnames map[string]string
	// LeftOut maps each part of the Mate's — by the service that runs it in
	// the Mate's project, its stage — that this tier leaves out by zcp's own
	// rule, never the person's choice, to why. An environment made from the
	// tier comes up without it. Composed upstream with ImportYAML; no file
	// carries it.
	LeftOut map[string]string
	// ToSet are the values an environment made from the tier lacks until a
	// person sets them, in the order the tier writes them; none for a tier
	// whose values are the Mate's own. Composed upstream with ImportYAML; the
	// tier's header says them too.
	ToSet     []Unset
	EditUnset func(body string) string
	// Links are the variables the tier writes empty and asks nobody for: each
	// holds the public address of Names, which only the Mate runs. Composed
	// upstream with ImportYAML; no file carries it.
	Links []Unset
	// Without is a value of the tier as the rule of ToSet and Links leaves it
	// in a tier that also runs the services runs: rest, or "" with the service
	// it names, public for one of Links. It judges the tier main already
	// holds, which was written before the rule.
	Without func(value string, runs []string) (rest, names string, public bool)
}

// Unset is a value a tier leaves for a person to set: its key, the variable's
// owner as the tier's header names it (`runtime "api"`) and the hostname the
// tier runs that service under — both "" for the project's own. Names is the
// service of the Mate's project its value names and the tier does not run, ""
// for a secret, and Beside the keys set beside it, as a sentence lists them.
// Given says that the tier on main gives it a value, so only an environment
// that holds it empty lacks one.
type Unset struct {
	Owner, Host, Key, Names, Beside string
	Given                           bool
}

// ImportPath is the tier's import file, relative to the recipe root.
func (t Tier) ImportPath() string { return t.dirName() + "/import.yaml" }

// File is one composed file, path relative to the recipe root.
type File struct {
	Path string
	Body string
}

// Layout describes the recipe as a whole.
type Layout struct {
	// Name is the recipe's identity in a deploy link and its page URL.
	Name string
	// Title heads the top-level README — "Laravel Minimal".
	Title string
	// Intro is the paragraph the recipe page lifts from that README.
	Intro string
	Tiers []Tier
	// HeldBack are the tiers the composer does not propose, and why: each
	// carries a runtime that reads a service zcp's own rule leaves out of
	// it. main keeps its own of each. Composed upstream; no file carries it.
	HeldBack []HeldTier
	// Gaps are the reads of a service their tier does not carry, of a layout
	// composed to name them (bundle.GroupRecipeInputs.NameGaps); any other
	// is refused, or holds its tier back. No file carries them.
	Gaps []Gap
	// DevOnly are the values no tier's stage gets, since each names an address
	// only this Mate has. Composed upstream; no file carries it.
	DevOnly []DevValue
}

// DevValue is a variable the dev half Dev holds and its stage Stage lacks,
// whose value names Address, a service only this Mate runs.
type DevValue struct {
	Dev, Stage, Key, Address string
}

// Gap is a runtime of a tier whose setup reads a service the tier does not
// carry: the tier's import file and title, the runtime and the service by
// hostname, the read in the composer's words, whether the tier runs that
// service under another name, and whether it only catches test mail. OwnNames
// is a tier that runs each part under its name in this project.
type Gap struct {
	Path, Title, Runtime, Service, Read string
	Renamed, TestMail, OwnNames         bool
}

// HeldTier is a tier the composer does not propose (Layout.HeldBack): its
// human name and why, in the composer's words.
type HeldTier struct {
	Title string
	Why   string
}

// dirName is the directory a tier lives in, which is also how it is ordered
// on disk and in the listing: the number is part of the name.
func (t Tier) dirName() string {
	return fmt.Sprintf("%d — %s", t.Index, t.Title)
}

// Build composes every file of the recipe, sorted by path so the same input
// always produces the same bytes — a recipe that rewrites itself on each pass
// makes a diff that says nothing.
func Build(layout Layout) ([]File, error) {
	if strings.TrimSpace(layout.Name) == "" {
		return nil, fmt.Errorf("recipe: Name required")
	}
	if len(layout.Tiers) == 0 {
		return nil, fmt.Errorf("recipe %q: at least one tier required", layout.Name)
	}

	seen := make(map[string]struct{}, len(layout.Tiers))
	for _, tier := range layout.Tiers {
		if strings.TrimSpace(tier.Title) == "" || strings.TrimSpace(tier.Slug) == "" {
			return nil, fmt.Errorf("recipe %q: every tier needs a Title and a Slug", layout.Name)
		}
		if strings.TrimSpace(tier.ImportYAML) == "" {
			return nil, fmt.Errorf("recipe %q: tier %q has no import yaml", layout.Name, tier.Title)
		}
		if _, dup := seen[tier.dirName()]; dup {
			return nil, fmt.Errorf("recipe %q: two tiers named %q", layout.Name, tier.dirName())
		}
		seen[tier.dirName()] = struct{}{}
	}

	tiers := append([]Tier(nil), layout.Tiers...)
	sort.SliceStable(tiers, func(i, j int) bool { return tiers[i].Index < tiers[j].Index })

	files := []File{{Path: "README.md", Body: rootReadme(layout, tiers)}}
	for _, tier := range tiers {
		files = append(files,
			File{Path: tier.ImportPath(), Body: ensureTrailingNewline(tier.ImportYAML)},
			File{Path: tier.dirName() + "/README.md", Body: tierReadme(layout, tier)},
		)
	}
	sort.SliceStable(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, nil
}

func deployURL(recipeName, slug string) string {
	return fmt.Sprintf("https://app.zerops.io/recipes/%s?environment=%s", recipeName, slug)
}

func rootReadme(layout Layout, tiers []Tier) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", firstNonEmpty(layout.Title, layout.Name))
	writeIntro(&b, firstNonEmpty(layout.Intro, "An application running on [Zerops](https://zerops.io)."))
	b.WriteString("\n")
	for _, tier := range tiers {
		fmt.Fprintf(&b, "- **%s** — [[deploy]](%s)\n", tier.Title, deployURL(layout.Name, tier.Slug))
	}
	return b.String()
}

func tierReadme(layout Layout, tier Tier) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s — %s Environment\n\n", firstNonEmpty(layout.Title, layout.Name), tier.Title)
	fmt.Fprintf(&b, "This is the %s environment for [%s (info + deploy)](%s).\n\n",
		strings.ToLower(tier.Title), firstNonEmpty(layout.Title, layout.Name),
		deployURL(layout.Name, tier.Slug))
	writeIntro(&b, firstNonEmpty(tier.Summary, fmt.Sprintf("**%s** environment.", tier.Title)))
	return b.String()
}

// writeIntro brackets a paragraph in the markers the recipe pages extract on.
func writeIntro(b *strings.Builder, text string) {
	fmt.Fprintf(b, "%s\n%s\n%s\n", introStart, strings.TrimSpace(text), introEnd)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func ensureTrailingNewline(body string) string {
	if strings.HasSuffix(body, "\n") {
		return body
	}
	return body + "\n"
}

// Missing returns the files of a composed recipe that a repository holding
// carried (paths relative to the recipe root) does not have yet, in the
// order given.
//
// A tier is the unit: a tier directory the repository has any file in is the
// repository's whole, and none of the recipe's files for it are returned — a
// tier there was written by a person or merged from an earlier proposal, and
// composing over it replaced a group's hand-written tiers once (2026-09-26).
// The directory's full name is its identity, the way the recipe's readers
// open `4 — Small Production/import.yaml` by path. A top-level file is
// returned only when its own path is not carried.
func Missing(files []File, carried []string) []File {
	carriedPaths := make(map[string]bool, len(carried))
	carriedDirs := map[string]bool{}
	for _, path := range carried {
		carriedPaths[path] = true
		if dir, _, nested := strings.Cut(path, "/"); nested {
			carriedDirs[dir] = true
		}
	}
	var missing []File
	for _, file := range files {
		if dir, _, nested := strings.Cut(file.Path, "/"); nested {
			if carriedDirs[dir] {
				continue
			}
		} else if carriedPaths[file.Path] {
			continue
		}
		missing = append(missing, file)
	}
	return missing
}
