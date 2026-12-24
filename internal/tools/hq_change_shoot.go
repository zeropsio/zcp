package tools

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// DraftShot is a page of the Draft describe-change pictures itself: a caller
// without a browser — a crew's lead — names the pages, and zcp takes them
// where the Draft's copy serves it (docs/spec-mate.md §10.10, *A change's
// pictures*).
type DraftShot struct {
	Path    string `json:"path"              jsonschema:"The page's path on the Draft's address, starting with /, a query allowed: /guestbook?page=2."`
	Caption string `json:"caption"           jsonschema:"What the picture shows, one line of at most 200 characters without ]: the words the description shows it with."`
	WaitFor string `json:"waitFor,omitempty" jsonschema:"Optional text the page shows once the app's own content is in (a loaded list's first entry): zcp waits up to 20 s for it before the picture, and refuses the describe when it does not appear. Without it the picture waits for the page's load and its in-frame images only."`
}

// draftShotsMax is how many pages one describe pictures: each takes the one
// browser for up to a minute.
const draftShotsMax = 4

// draftShotCaptionMax bounds a caption: it is the picture's alt text, not a
// paragraph.
const draftShotCaptionMax = 200

// draftShotsRefusal refuses a shoot no page could be pictured by: more pages
// than draftShotsMax, a path that is no path on the Draft's address, or a
// caption a picture's alt text cannot carry. Nil when every one can be taken.
func draftShotsRefusal(shots []DraftShot) *platform.PlatformError {
	if len(shots) > draftShotsMax {
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("shoot names %d pages; one describe pictures at most %d.", len(shots), draftShotsMax),
			"Name the pages that show the work best.")
	}
	for _, shot := range shots {
		if _, err := draftShotPath(shot.Path); err != nil {
			return platform.NewPlatformError(platform.ErrInvalidParameter,
				fmt.Sprintf("shoot path %q is no page of the Draft: %v.", shot.Path, err),
				`Name each page by its path on the Draft's address: shoot=[{"path":"/guestbook","caption":"…"}].`)
		}
		caption := strings.TrimSpace(shot.Caption)
		if caption == "" || utf8.RuneCountInString(caption) > draftShotCaptionMax ||
			strings.ContainsAny(caption, "]\r\n") || strings.ContainsFunc(caption, unicode.IsControl) {
			return platform.NewPlatformError(platform.ErrInvalidParameter,
				fmt.Sprintf("shoot path %q needs a caption of one line, at most %d characters, without ].", shot.Path, draftShotCaptionMax),
				"Say in a few words what the picture shows.")
		}
		if wait := shot.WaitFor; utf8.RuneCountInString(wait) > draftShotCaptionMax || strings.ContainsAny(wait, "\r\n") ||
			strings.Contains(wait, "{{") || strings.ContainsFunc(wait, unicode.IsControl) || (wait != "" && strings.TrimSpace(wait) == "") {
			return platform.NewPlatformError(platform.ErrInvalidParameter,
				fmt.Sprintf("shoot path %q has a waitFor that is no text of one line, at most %d characters, without {{.", shot.Path, draftShotCaptionMax),
				"Name a few words the page shows once its content is in, or leave waitFor out.")
		}
	}
	return nil
}

// draftShotPath is path as a reference on the Draft's address: an absolute
// path, a query allowed, never another host or scheme.
func draftShotPath(path string) (*url.URL, error) {
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") || strings.ContainsFunc(path, unicode.IsSpace) {
		return nil, fmt.Errorf("a path starts with a single / and holds no space")
	}
	ref, err := url.Parse(path)
	if err != nil {
		return nil, fmt.Errorf("it does not parse: %w", err)
	}
	return ref, nil
}

// withDraftShots is text with the pages shots names pictured at its end
// (shootDraft), and the words that tell the caller which picture each is;
// text as it is when shots names none.
func withDraftShots(ctx context.Context, deps ops.LeaseDeps, change changeTarget, workcopy descriptionCopy, shots []DraftShot, text, pictureTarget string) (string, string, error) {
	if len(shots) == 0 {
		return text, "", nil
	}
	copies := []descriptionCopy{workcopy}
	if workcopy.lease {
		copies = append(copies, draftLeases(ctx, deps, change.AppID, change.Repo, workcopy.branch, workcopy.head, workcopy.name)...)
	}
	shown, note, err := shootDraft(ctx, deps, copies, shots, pictureTarget, func(tried string) string {
		if !workcopy.lease {
			return ""
		}
		others := append(slices.Clone(copies[1:]), otherRepoLeases(deps.StateDir, change, workcopy.branch)...)
		return runsElsewhereWords(ctx, deps, others, tried)
	})
	if err != nil {
		return "", "", err
	}
	text += shown
	if refusal := describeLengthRefusal(text); refusal != nil {
		return "", "", refusal
	}
	return text, note, nil
}

// otherRepoLeases is the leases of the change's branch in the app's other
// repositories, none when the records do not read.
func otherRepoLeases(stateDir string, change changeTarget, branch string) []descriptionCopy {
	leases, err := ops.LeaseBranches(stateDir)
	if err != nil {
		return nil
	}
	var others []descriptionCopy
	for _, lease := range leases {
		if ref, placed := copyRepo(nil, &lease); placed && ref.AppID == change.AppID && ref.Repo != change.Repo && lease.Branch == branch {
			others = append(others, descriptionCopy{name: lease.Alias, root: ops.LeaseWorkDir, branch: lease.Branch, lease: true, pool: lease.Pool, acquiredAt: lease.AcquiredAt})
		}
	}
	return others
}

// runsElsewhereWords names those of the change's other copies whose dev server
// runs with an address other than tried, and the call that pictures each. ""
// for none.
func runsElsewhereWords(ctx context.Context, deps ops.LeaseDeps, others []descriptionCopy, tried string) string {
	var calls []string
	for _, one := range others {
		urls := runningDraftURLs(readDraftServers(ctx, deps, []descriptionCopy{one}))
		if len(urls) > 0 && !slices.Contains(urls, tried) {
			calls = append(calls, fmt.Sprintf("service=%q (%s)", one.name, urls[0]))
		}
	}
	if len(calls) == 0 {
		return ""
	}
	return " The change also runs in another copy: to picture its pages, call again with " + strings.Join(calls, " or ") + "."
}

// draftLeases is the leases of branch in the app's repo beside the addressed
// one whose checkout is the described head, clean, on that branch: a
// sibling's server pictures the Draft only then, since one a commit behind
// would pin an older page to the new head.
func draftLeases(ctx context.Context, deps ops.LeaseDeps, appID, repo, branch, head, addressed string) []descriptionCopy {
	if deps.SSH == nil || head == "" {
		return nil
	}
	leases, err := ops.LeaseBranches(deps.StateDir)
	if err != nil {
		return nil
	}
	var same []descriptionCopy
	for _, lease := range leases {
		ref, placed := copyRepo(nil, &lease)
		if !placed || ref.AppID != appID || ref.Repo != repo || lease.Branch != branch || lease.Alias == addressed {
			continue
		}
		at, on, dirty, err := ops.ReadEditHead(ctx, deps.SSH, lease.Alias, ops.LeaseWorkDir)
		if err != nil || dirty || on != branch || at != head {
			continue
		}
		same = append(same, descriptionCopy{name: lease.Alias, root: ops.LeaseWorkDir, branch: branch, head: at, lease: true, pool: lease.Pool, acquiredAt: lease.AcquiredAt})
	}
	return same
}

// draftStartWait bounds the wait for a Draft's dev server that is starting:
// the minute zcp gives one page (ops.ShootPage).
var draftStartWait = 60 * time.Second

// shootDraft pictures each page shots names on the first running dev server
// with an address of the copies — the addressed copy first, then the other
// leases of its branch, so a describe addressed to a worker's lease pictures
// the web lease beside it (a customer's was refused, 2026-12-18) — keeps each as one
// of the Mate's pictures, as a screenshot the caller took, and answers the
// markdown that shows them, in the order asked, and the words that tell the
// caller which picture each is and what zcp waited for before it. With no
// server running, one starting is waited for (awaitDraftStart). A page that
// does not answer refuses the describe naming it and why; so does a copy
// that serves no Draft, naming the pictures kept for pictureTarget instead.
// Both refusals end with elsewhere's words, given the address that was tried.
func shootDraft(ctx context.Context, deps ops.LeaseDeps, copies []descriptionCopy, shots []DraftShot, pictureTarget string, elsewhere func(tried string) string) (string, string, error) {
	workcopy := copies[0]
	noCopy := func(why string) error {
		return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("zcp could not take pictures of the Draft on branch %q: %s. Nothing was written. %s",
				workcopy.branch, why, keptPicturesSentence(deps.StateDir, pictureTarget)),
			"Describe it with the pictures it already shows, ![what it shows](shot-N), or once a copy serves the Draft, pass shoot again."+elsewhere(""))
	}
	if !workcopy.servesDraft() {
		return "", "", noCopy(fmt.Sprintf("%s holds %q", workcopy.name, workcopy.checkout))
	}
	urls := runningDraftURLs(readDraftServers(ctx, deps, copies))
	started := ""
	if len(urls) == 0 {
		var why string
		urls, started, why = awaitDraftStart(ctx, deps, copies)
		if why == "" && len(urls) == 0 {
			names := make([]string, 0, len(copies))
			for _, c := range copies {
				names = append(names, c.name)
			}
			why = fmt.Sprintf("no dev server of %s runs with an address", strings.Join(names, " or "))
		}
		if len(urls) == 0 {
			return "", "", noCopy(why)
		}
	}
	base, err := url.Parse(urls[0])
	if err != nil {
		return "", "", fmt.Errorf("read the Draft's address %q: %w", urls[0], err)
	}
	var shown strings.Builder
	var ids []string
	for _, shot := range shots {
		ref, err := draftShotPath(shot.Path)
		if err != nil {
			return "", "", fmt.Errorf("shoot path %q: %w", shot.Path, err)
		}
		page := base.ResolveReference(ref).String()
		taken, err := ops.ShootPage(ctx, page, strings.TrimSpace(shot.WaitFor))
		if err != nil {
			return "", "", platform.NewPlatformError(platform.ErrPrerequisiteMissing,
				fmt.Sprintf("%s did not answer on the Draft's address %s, asked for service=%q: %v. Nothing was written.", shot.Path, base, workcopy.name, err),
				"Name a page the Draft serves, or fix the page and describe again."+elsewhere(urls[0]))
		}
		pic, err := workflow.KeepPicture(deps.StateDir, taken.PNG, taken.Width, taken.Height)
		if err != nil {
			return "", "", fmt.Errorf("keep the picture of %s: %w", shot.Path, err)
		}
		fmt.Fprintf(&shown, "\n\n![%s](%s)", strings.TrimSpace(shot.Caption), pic.ID)
		ids = append(ids, fmt.Sprintf("%s as %s (after %s)", shot.Path, pic.ID, taken.Awaited))
	}
	return shown.String(), started + "zcp pictured " + strings.Join(ids, ", ") + " and shows them at the end of the description. ", nil
}

// awaitDraftStart waits for the first copy, in the copies' order, whose dev
// server with an address is starting under a supervisor whose `ctl version`
// lists wait: the supervisor's own wait (ops.WaitDevServer), within
// draftStartWait. Then the copy is checked again — its lease, branch and
// head — and its servers read again. It answers the running addresses and
// the words saying what was awaited, or why none when a server was waited
// for and its copy moved or the server did not come; all empty when no
// copy's server was starting on a supervisor that can be waited on (an
// older one is never sent a verb it lacks).
func awaitDraftStart(ctx context.Context, deps ops.LeaseDeps, copies []descriptionCopy) ([]string, string, string) {
	if deps.SSH == nil {
		return nil, "", ""
	}
	for _, one := range copies {
		if !one.servesDraft() || one.head == "" {
			continue
		}
		rctx, cancel := context.WithTimeout(ctx, draftServersReadBudget)
		ds, servers := readCopyDevServers(rctx, deps, one)
		cancel()
		if urls := runningDraftURLs(servers); len(urls) > 0 {
			return urls, "", "" // it came between the first read and this one
		}
		if ds == nil || !ds.Supervisor.Supports(devsup.CapabilityWait) {
			continue
		}
		at := slices.IndexFunc(servers, func(s topology.DevServerState) bool {
			return s.Status == string(devsup.StatusStarting) && s.URL != ""
		})
		if at < 0 {
			continue
		}
		name := servers[at].Name
		began := time.Now()
		if err := ops.WaitDevServer(ctx, deps.SSH, ds, name, int(draftStartWait/time.Second)); err != nil {
			return nil, "", fmt.Sprintf("%s's dev server %s was starting and the wait for it got no answer", one.name, name)
		}
		if !one.stillAt(ctx, deps.SSH) {
			return nil, "", fmt.Sprintf("%s's dev server %s started, but the copy no longer holds %s at the described head", one.name, name, one.branch)
		}
		rctx, cancel = context.WithTimeout(ctx, draftServersReadBudget)
		ds, servers = readCopyDevServers(rctx, deps, one)
		cancel()
		if ds == nil {
			return nil, "", fmt.Sprintf("%s's dev server %s started, but the copy could not be read again", one.name, name)
		}
		// Only the server waited for is pictured: another of the copy's
		// servers that came meanwhile (an API beside the web) is not the page.
		state := string(devsup.StatusStarting)
		if i := slices.IndexFunc(servers, func(s topology.DevServerState) bool { return s.Name == name }); i >= 0 {
			if urls := runningDraftURLs(servers[i : i+1]); len(urls) > 0 {
				waited := time.Since(began).Round(time.Second)
				return urls, fmt.Sprintf("zcp waited %s for %s's dev server %s to start. ", waited, one.name, name), ""
			}
			state = servers[i].Status
		}
		return nil, "", fmt.Sprintf("%s's dev server %s is still %s after the wait of up to %s, so no picture is confirmed", one.name, name, state, draftStartWait)
	}
	return nil, "", ""
}
