package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/httpc"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
)

// zcp repo reads the code of an application's repository on HQ's main, in
// zcp's own process: a depth-1 scratch fetched with the Mate's credential
// (hq.Scratch), removed when the read ends. It is how a Mate reads code HQ
// already holds before any part, and so any dev copy, exists, so it plans the
// parts from the code rather than guessing its stack. It writes nothing.

const repoUsage = "usage: zcp repo [<repository> [<path>...]]"

// repoTimeout bounds one read end to end: the fetch of main's tip and its files.
const repoTimeout = 3 * time.Minute

// repoListMax is the most paths one listing names; a folder lists its own.
const repoListMax = 1000

// repoFileMax is the most bytes of one file printed.
const repoFileMax = 256 << 10

// repoMain is what a read needs of a repository's main: its commit's paths
// and one file's body.
type repoMain interface {
	Paths(ctx context.Context) ([]string, error)
	File(ctx context.Context, path string) (string, bool, error)
}

func runRepoCmd(args []string) int {
	if len(args) > 0 && isHelpArg(args[0]) {
		fmt.Fprintln(os.Stdout, repoUsage)
		return 0
	}
	lookup := mate.LiveLookup(mate.LiveEnvStorePath)
	if !runtime.DetectFrom(lookup).MateEnabled {
		fmt.Fprintln(os.Stderr, "zcp repo reads an application's repository in a Mate's project; this project has no Mate")
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, repoTimeout)
	defer cancel()
	id := mate.HQIdentity(lookup)
	read := id.ReadMate(hq.MatePartApp, hq.MatePartRepos)
	app, err := read.App()
	if err == nil && app == nil {
		err = errors.New("HQ names no application of this Mate")
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "zcp repo: the Mate's application was not read from HQ (%v); run it again once HQ answers\n", err)
		return 1
	}
	repos, err := read.Repos()
	if err != nil {
		fmt.Fprintf(os.Stderr, "zcp repo: the application's repositories were not read from HQ (%v); run it again once HQ answers\n", err)
		return 1
	}
	if len(args) == 0 {
		fmt.Fprint(os.Stdout, repoListText(repos))
		return 0
	}
	name, paths := args[0], args[1:]
	var held *hq.MateRepo
	for i := range repos {
		if repos[i].Name == name {
			held = &repos[i]
		}
	}
	if held == nil {
		fmt.Fprintf(os.Stderr, "zcp repo: the application has no repository %q\n%s", name, repoListText(repos))
		return 1
	}
	if held.MainHead == nil {
		fmt.Fprintf(os.Stdout, "Repository %s: main holds no commit yet, so there is no code to read.\n", name)
		return 0
	}
	// HQ's repository addresses name the Zerops organisation, which the
	// container's environment does not carry: its API key says it, as at
	// zcp serve's start.
	org, err := repoOrganisation(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "zcp repo: the Zerops organization was not read (%v); run it again once Zerops answers\n", err)
		return 1
	}
	id.OrgID = org
	client, err := hq.Open(httpc.Within(repoTimeout), id)
	if err != nil {
		fmt.Fprintf(os.Stderr, "zcp repo: %v\n", err)
		return 1
	}
	scratch, err := client.OpenScratch(ctx, *app, name)
	if err != nil {
		fmt.Fprintf(os.Stderr, "zcp repo: the repository could not be opened (%v)\n", err)
		return 1
	}
	defer scratch.Close()
	head, found, err := scratch.FetchTip(ctx, "main")
	if err == nil && !found {
		fmt.Fprintf(os.Stdout, "Repository %s: main holds no commit yet, so there is no code to read.\n", name)
		return 0
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "zcp repo: HQ did not give main of %s (%v); run it again once HQ answers\n", name, err)
		return 1
	}
	text, err := repoReadText(ctx, name, head, scratchMain{scratch: scratch, head: head}, paths)
	if err != nil {
		fmt.Fprintf(os.Stderr, "zcp repo: %v\n", err)
		return 1
	}
	fmt.Fprint(os.Stdout, text)
	return 0
}

// scratchMain is main's tip as a scratch fetched it.
type scratchMain struct {
	scratch *hq.Scratch
	head    string
}

func (m scratchMain) Paths(ctx context.Context) ([]string, error) {
	return m.scratch.Paths(ctx, m.head) //nolint:wrapcheck // the scratch's error names its git step
}

func (m scratchMain) File(ctx context.Context, path string) (string, bool, error) {
	return m.scratch.File(ctx, m.head, path) //nolint:wrapcheck // the scratch's error names its git step
}

// repoListText names the application's repositories and what main holds of
// each, with the call that reads one.
func repoListText(repos []hq.MateRepo) string {
	if len(repos) == 0 {
		return "The application has no repository yet.\n"
	}
	var b strings.Builder
	b.WriteString("The application's repositories:\n")
	for _, repo := range repos {
		main := "main holds no commit yet"
		if repo.MainHead != nil {
			main = "main at " + shortCommit(*repo.MainHead)
		}
		origin := ""
		if repo.Origin != nil && !repo.Origin.Stopped() {
			origin = ", from " + repo.Origin.URL
		}
		fmt.Fprintf(&b, "  %s: %s%s\n", repo.Name, main, origin)
	}
	b.WriteString("Read one with zcp repo <repository> (its files) and zcp repo <repository> <path>... (a file or a folder).\n")
	return b.String()
}

// repoReadText is a read of main at head: its files when no path is asked,
// else each asked path in turn, a file's body or a folder's files.
func repoReadText(ctx context.Context, name, head string, main repoMain, asked []string) (string, error) {
	paths, err := main.Paths(ctx)
	if err != nil {
		return "", fmt.Errorf("list main of %s: %w", name, err)
	}
	sort.Strings(paths)
	var b strings.Builder
	if len(asked) == 0 {
		fmt.Fprintf(&b, "Repository %s, main at %s: %d files.\n", name, shortCommit(head), len(paths))
		writePaths(&b, paths)
		if len(paths) > 0 {
			b.WriteString("Read a file or a folder with zcp repo " + name + " <path>...\n")
		}
		return b.String(), nil
	}
	for _, path := range asked {
		path = strings.Trim(path, "/")
		body, found, err := main.File(ctx, path)
		if err != nil {
			return "", fmt.Errorf("read %s of %s: %w", path, name, err)
		}
		switch {
		case found && strings.IndexByte(body, 0) >= 0:
			fmt.Fprintf(&b, "== %s (main at %s): a binary file of %d bytes, not printed\n", path, shortCommit(head), len(body))
		case found:
			fmt.Fprintf(&b, "== %s (main at %s)\n", path, shortCommit(head))
			if len(body) > repoFileMax {
				fmt.Fprintf(&b, "%s\n== cut at %d of its %d bytes\n", body[:repoFileMax], repoFileMax, len(body))
				continue
			}
			b.WriteString(body)
			if !strings.HasSuffix(body, "\n") {
				b.WriteString("\n")
			}
		default:
			var under []string
			for _, p := range paths {
				if path == "" || strings.HasPrefix(p, path+"/") {
					under = append(under, p)
				}
			}
			if len(under) == 0 {
				fmt.Fprintf(&b, "== %s: main at %s holds no such file or folder\n", path, shortCommit(head))
				continue
			}
			fmt.Fprintf(&b, "== %s/ (main at %s): %d files\n", path, shortCommit(head), len(under))
			writePaths(&b, under)
		}
	}
	return b.String(), nil
}

func writePaths(w io.Writer, paths []string) {
	for i, p := range paths {
		if i == repoListMax {
			fmt.Fprintf(w, "... and %d more: name a folder to list it\n", len(paths)-repoListMax)
			return
		}
		fmt.Fprintln(w, p)
	}
}

func shortCommit(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// repoOrganisation is the Zerops organisation the container's API key
// belongs to (auth.Resolve's ClientID), the first segment of HQ's
// repository addresses.
func repoOrganisation(ctx context.Context) (string, error) {
	creds, err := auth.ResolveCredentials()
	if err != nil {
		return "", err
	}
	client, err := platform.NewKeyedZeropsClient(creds.Key, creds.APIHost)
	if err != nil {
		return "", err
	}
	info, err := auth.Resolve(ctx, client)
	if err != nil {
		return "", err
	}
	if info.ClientID == "" {
		return "", errors.New("the API key names no organization")
	}
	return info.ClientID, nil
}
