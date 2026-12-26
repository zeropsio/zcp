package ops

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

// keepingRunner is a browser whose calls may keep their page as "page-1".
type keepingRunner struct {
	walkRunner
	ask      BrowserAsk
	kept     int
	released []bool
}

func (r *keepingRunner) Acquire(_ context.Context, ask BrowserAsk) (BrowserTurn, error) {
	r.ask = ask
	return BrowserTurn{
		KeepPage: func() (string, error) { r.kept++; return "page-1", nil },
		Release:  func(reuse bool) (string, error) { r.released = append(r.released, reuse); return "", nil },
	}, nil
}

func isRefusal(err error, code string) bool {
	var refusal *platform.PlatformError
	return errors.As(err, &refusal) && refusal.Code == code
}

// witness: internal/ops/browser.go | 		written, caller = withoutOpening(written, caller) → 		written, caller = written[:], caller[:]
// witness: internal/ops/browser_walk.go | 	if goesOn { → 	if false {
// witness: internal/ops/browser.go | 		page = "hit" → 		page = "open"
// non-parallel: swaps the package's browser runner and call log
func TestBrowserKeep_BKGoesOn_ACallGoesOnInTheKeptPageWithoutOpeningIt(t *testing.T) {
	const url = "https://example.com/game"
	runner := &keepingRunner{walkRunner: walkRunner{exec: browserOn(new([][]string))}}
	var lines []string
	defer OverrideBrowserCallLogForTest(func(l string) { lines = append(lines, l) })()
	defer OverrideBrowserRunnerForTest(runner)()
	call := func(in BrowserBatchInput) (*BrowserBatchResult, [][]string) {
		t.Helper()
		in.URL = url
		result, err := BrowserBatch(t.Context(), in)
		if err != nil {
			t.Fatalf("BrowserBatch: %v", err)
		}
		var sent [][]string
		if err := json.Unmarshal([]byte(runner.lastStdin), &sent); err != nil {
			t.Fatal(err)
		}
		return result, sent
	}

	first, sent := call(BrowserBatchInput{Keep: true})
	if first.Page != "page-1" || first.NotKept != "" || !isCommand(sent[1], browserCmdOpen) {
		t.Errorf("the first call keeps the page it opened: page=%q notKept=%q sent=%v", first.Page, first.NotKept, sent)
	}
	click := []string{"click", "#play"}
	second, sent := call(BrowserBatchInput{Page: "page-1", Commands: [][]string{click}})
	want := [][]string{click, {"errors"}, {"console"}, {"network", "requests", "--status", "400-599"}}
	if !slices.EqualFunc(sent, want, slices.Equal) {
		t.Errorf("sent = %v, want %v", sent, want)
	}
	if runner.ask.Page != "page-1" || runner.ask.URL != url || second.URL != url || second.Page != "" || second.NotKept != "" || runner.kept != 1 {
		t.Errorf("the second call: ask=%+v result=%+v kept=%d", runner.ask, second, runner.kept)
	}
	if !strings.Contains(lines[0], " page=open ") || !strings.Contains(lines[0], "handBack=warm kept") || !strings.Contains(lines[1], " page=hit ") || strings.Contains(strings.Join(lines, ""), "example.com") {
		t.Errorf("lines = %q", lines)
	}

	size := []string{"set", "viewport", "400", "800"}
	if _, sent = call(BrowserBatchInput{Page: "page-1", Screenshot: true, Commands: [][]string{size}}); !slices.Equal(sent[0], size) || !isCommand(sent[1], browserCmdScreenshot) {
		t.Errorf("a size the caller asks for stays its first command: %v", sent)
	}

	for _, in := range []BrowserBatchInput{{Keep: true, Isolation: BrowserIsolationFreshContext}, {Page: "page-1", Isolation: BrowserIsolationNewBrowser}} {
		in.URL = url
		if _, err := BrowserBatch(t.Context(), in); !isRefusal(err, platform.ErrInvalidParameter) {
			t.Errorf("isolation %q ends the browser the page lives in: err=%v", in.Isolation, err)
		}
	}

	// The walk watches the page from its first step, as it does one it opened.
	var seen [][]string
	tabs := &tabsBrowser{tabs: []string{"t1", "t2"}, active: "t2"}
	run := func(ctx context.Context, args []string) (string, string, error) {
		seen = append(seen, args)
		return tabs.run(ctx, args)
	}
	if _, _, _, err := walkBrowserSteps(t.Context(), [][]string{click}, run, true, []bool{true}); err != nil {
		t.Fatalf("walk: %v", err)
	}
	at := func(step ...string) int {
		return slices.IndexFunc(seen, func(s []string) bool { return slices.Equal(s, step) })
	}
	if watched := at("get", "cdp-url"); watched < 0 || watched > at(click...) {
		t.Errorf("the walk ran %v, want the page watched before the caller's first step", seen)
	}
}

// witness: internal/ops/browser_keep.go | 	if !ok || kept.Name != name { → 	if !ok {
// witness: internal/ops/browser_keep.go | 	if kept.URL != url { → 	if false {
// witness: internal/ops/browser_keep.go | t.TabID == kept.TabID && t.TargetID == kept.TargetID → t.TabID == kept.TabID
// witness: internal/ops/browser_keep.go | 	return !answer.Data.Revived, nil → 	return true, nil
func TestBrowserKeep_BKGone_APageNoLongerKeptIsRefused(t *testing.T) {
	const url = "https://example.com/game"
	kept := keptBrowserPage{Name: "page-1", URL: url, TabID: "t2", TargetID: "Tt2"}
	path := filepath.Join(t.TempDir(), "page.json")
	if _, err := keptPageAsked(path, "page-1", url); !isRefusal(err, platform.ErrPrerequisiteMissing) {
		t.Errorf("no page is kept: err=%v", err)
	}
	var seen [][]string
	keep := func() {
		t.Helper()
		if _, err := keepCallPage(t.Context(), browserOn(new([][]string), "t2 "+url), path, kept); err != nil {
			t.Fatalf("keepCallPage: %v", err)
		}
	}
	keep()
	if _, err := keptPageAsked(path, "page-2", url); !isRefusal(err, platform.ErrPrerequisiteMissing) {
		t.Errorf("another page's name: err=%v", err)
	}
	if _, err := keptPageAsked(path, "page-1", "https://example.com/other"); !isRefusal(err, platform.ErrInvalidParameter) {
		t.Errorf("another url: err=%v", err)
	}
	if got, err := keptPageAsked(path, "page-1", url); err != nil || got != kept {
		t.Errorf("the kept page = %+v, %v", got, err)
	}

	const address = "https://example.com/taken-for-a-name"
	if _, err := keptPageAsked(path, address, url); err == nil || strings.Contains(err.Error(), address) {
		t.Errorf("the refusal reaches the log, which names no address: %v", err)
	}
	none := filepath.Join(t.TempDir(), "zcp-signin.json")
	if there, err := resumeKeptPage(t.Context(), browserOn(&seen, "t2 "+url), path, none, kept); !there || err != nil {
		t.Fatalf("resumeKeptPage = %v, %v", there, err)
	}
	want := append(slices.Clone(browserClearSteps), []string{"tab", "list"}, []string{"tab", "t2"})
	if !slices.EqualFunc(seen, want, slices.Equal) {
		t.Errorf("resume ran %v, want %v", seen, want)
	}
	if _, ok := readKeptPage(path); ok {
		t.Error("a page a call goes on in is no longer kept")
	}

	for name, run := range map[string]browserStepExec{
		"its tab closed": browserOn(new([][]string)),
		"another target in its tab": func(ctx context.Context, args []string) (string, string, error) {
			out, stderr, err := browserOn(new([][]string), "t2 "+url)(ctx, args)
			return strings.ReplaceAll(out, "Tt2", "other"), stderr, err
		},
		"Chrome loaded it again": func(ctx context.Context, args []string) (string, string, error) {
			if slices.Equal(args, []string{"tab", "t2"}) {
				return `{"success":true,"data":{"tabId":"t2","revived":true},"error":null}`, "", nil
			}
			return browserOn(new([][]string), "t2 "+url)(ctx, args)
		},
	} {
		keep()
		if there, err := resumeKeptPage(t.Context(), run, path, none, kept); there || err != nil {
			t.Errorf("%s: there=%v err=%v", name, there, err)
		}
	}
}

// witness: internal/ops/browser_keep.go | 	if err := recordBrowserOrigins(presencePath, answer.Data.Tabs[at].URL); err != nil { → 	if err := recordBrowserOrigins(presencePath); err != nil {
func TestBrowserKeep_BKSignOut_ASignOutInAKeptPageSticks(t *testing.T) {
	newFakeChrome().dialedBy(t)
	dir := readyStateDir(t)
	writeKept(t, dir)
	presence := presenceIn(t, browserPresence{CookiesHeld: true})
	path := filepath.Join(t.TempDir(), "page.json")
	const left, landed = "t2 http://127.0.0.1:18731/account", "t2 https://login.example.test/authorize"
	kept := keptBrowserPage{Name: "page-1", URL: "https://example.com/", TabID: "t2", TargetID: "Tt2"}
	if _, err := keepCallPage(t.Context(), browserOn(new([][]string), left), path, kept); err != nil {
		t.Fatal(err)
	}
	if there, err := resumeKeptPage(t.Context(), browserOn(new([][]string), left), path, presence, kept); !there || err != nil {
		t.Fatalf("resumeKeptPage = %v, %v", there, err)
	}
	if err := saveBrowserSignIn(t.Context(), browserOn(new([][]string), landed), dir, presence, "t2", time.Now()); err != nil {
		t.Fatalf("saveBrowserSignIn: %v", err)
	}
	if state := keptState(t, dir); strings.Contains(state, "18731") {
		t.Errorf("a site signed out of in a kept page must not come back: %s", state)
	}
}

// witness: internal/ops/browser.go | envUse.redactor != nil, browserHasRoomToKeep() → false, browserHasRoomToKeep()
// witness: internal/ops/browser_keep.go | 	case !clean: → 	case false:
// witness: internal/ops/browser_keep.go | 				current -= n → 				current -= 0 * n
// witness: internal/ops/browser_walk.go | 				last.ErrorKind = ErrorKindServerError → 				last.ErrorKind = ""
// non-parallel: swaps the package's browser runner
func TestBrowserKeep_BKNotKept_APageThatMayNotBeKeptSaysWhy(t *testing.T) {
	runner := &keepingRunner{walkRunner: walkRunner{exec: browserOn(new([][]string))}}
	defer OverrideBrowserRunnerForTest(runner)()
	result, err := BrowserBatch(t.Context(), BrowserBatchInput{
		URL: "https://example.com/sign-in", Keep: true, InMate: true, EnvStorePath: envStoreOf(t, map[string]string{"TEST_PASSWORD": "correct-horse"}),
		Commands: [][]string{{"fill", "#password", "{{env:TEST_PASSWORD}}"}},
	})
	if err != nil {
		t.Fatalf("BrowserBatch: %v", err)
	}
	if runner.kept != 0 || result.Page != "" || !strings.Contains(result.NotKept, "{{env:") || !slices.Equal(runner.released, []bool{true}) {
		t.Errorf("a page a secret was typed into: kept=%d page=%q notKept=%q released=%v", runner.kept, result.Page, result.NotKept, runner.released)
	}

	open := BrowserStepResult{Command: []string{"open", "https://example.com"}, Success: true}
	failed := func(kind string) BrowserStepResult {
		return BrowserStepResult{Command: open.Command, ErrorKind: kind}
	}
	for _, tc := range []struct {
		name        string
		step        BrowserStepResult
		clean, room bool
		kept        bool
	}{
		{"a clean visit", open, true, true, true},
		{"a page still loading", failed(ErrorKindTimeout), true, true, true},
		{"an unclean end", open, false, true, false},
		{"an address nothing answers", failed(ErrorKindOther), true, true, false},
		{"a page whose module is lost", BrowserStepResult{Command: []string{"wait", "#app"}, ErrorKind: ErrorKindPageNotLoaded}, true, true, false},
		{"a server error", BrowserStepResult{Command: []string{"click", "a"}, ErrorKind: ErrorKindServerError}, true, true, false},
		{"the dev server's status page", BrowserStepResult{Command: browserPaintWait, Success: true, Note: devsupPageNotePrefix + "hold"}, true, true, false},
		{"little memory", open, true, false, false},
	} {
		if why := browserNotKept([]BrowserStepResult{tc.step}, tc.clean, false, tc.room); (why == "") != tc.kept {
			t.Errorf("%s: notKept = %q, want kept %v", tc.name, why, tc.kept)
		}
	}
	broken := func(_ context.Context, args []string) (string, string, error) {
		if slices.Equal(args, browserDocumentProbe) {
			return `{"success":true,"data":{"origin":"u","result":{"status":502,"mark":"","says":""}},"error":null}`, "", nil
		}
		return `{"success":true,"data":{"ok":true},"error":null}`, "", nil
	}
	stdout, _, _, err := runBrowserSteps(t.Context(), [][]string{open.Command, browserPaintWait, {"screenshot", "/tmp/shot.png"}}, broken)
	var steps []BrowserStepResult
	if err != nil || json.Unmarshal([]byte(stdout), &steps) != nil {
		t.Fatalf("walk: %v %s", err, stdout)
	}
	if browserNotKept(steps, true, false, true) == "" {
		t.Errorf("a server's error page is no page to come back to, with no command of the caller's either: %s", stdout)
	}
	// 100 over its brake, with 300 of cache: 200 are left once that is given back.
	if left := browserMemoryLeft(1000, 0, 1100, "anon 7\ninactive_file 300\nactive_file 9\n"); left != 200 {
		t.Errorf("memory left = %d, want what stands below the brake without the cache", left)
	}
}

// witness: internal/ops/browser_warm.go | 		if tab.TabID == keep { → 		if false {
// witness: internal/ops/browser_keep.go | 	return closeCallTabs(ctx, run, "") → 	return nil
// witness: internal/ops/browser_warm.go | 	if err := closeCallTabs(ctx, run, keptTab); err != nil { → 	if err := closeCallTabs(ctx, run, ""); err != nil {
func TestBrowserKeep_BKOne_OneFrozenPageStaysOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "page.json")
	tabs := []string{"t2 https://example.com/", "t3 https://example.com/popup"}
	page := keptBrowserPage{URL: "https://example.com/", TabID: "t2", TargetID: "Tt2"}
	var seen [][]string
	name, err := keepCallPage(t.Context(), browserOn(&seen, tabs...), path, page)
	if err != nil || !strings.HasPrefix(name, "page-") {
		t.Fatalf("keepCallPage = %q, %v", name, err)
	}
	want := [][]string{{"tab", "list"}, {"tab", "t1"}, {"tab", "close", "t3"}, {"tab", "keep", "frozen", "t2"}}
	if !slices.EqualFunc(seen, want, slices.Equal) {
		t.Errorf("keeping ran %v, want %v", seen, want)
	}
	page.Name = name
	if again, err := keepCallPage(t.Context(), browserOn(new([][]string), tabs...), path, page); err != nil || again != name {
		t.Errorf("a page kept again keeps its name: %q, %v", again, err)
	}

	closed := func(seen [][]string) bool {
		return slices.ContainsFunc(seen, func(s []string) bool { return slices.Equal(s, []string{"tab", "close", "t2"}) })
	}
	seen = nil
	if _, err := handBackBrowser(t.Context(), browserOn(&seen, tabs...), "", "", "t2", "t2", func(context.Context) error { return nil }); err != nil || closed(seen) {
		t.Errorf("the hand-back leaves the kept tab: err=%v ran %v", err, seen)
	}
	seen = nil
	if err := dropKeptPage(t.Context(), browserOn(&seen, tabs...), path); err != nil || !closed(seen) {
		t.Errorf("the next opening closes the kept page: err=%v ran %v", err, seen)
	}
	seen = nil
	if err := dropKeptPage(t.Context(), browserOn(&seen, tabs...), path); err != nil || len(seen) != 0 {
		t.Errorf("no page is kept: err=%v ran %v", err, seen)
	}

	refused := func(ctx context.Context, args []string) (string, string, error) {
		if slices.Contains(args, "keep") {
			return `{"success":false,"data":null,"error":"Unknown tab subcommand"}`, "", errors.New("exit status 1")
		}
		return browserOn(new([][]string), tabs...)(ctx, args)
	}
	if _, err := keepCallPage(t.Context(), refused, path, page); err == nil {
		t.Error("an agent-browser that cannot freeze a tab keeps no page")
	}
	if _, ok := readKeptPage(path); ok {
		t.Error("a page that was not frozen is not recorded")
	}
}
