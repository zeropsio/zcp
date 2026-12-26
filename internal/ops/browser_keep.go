package ops

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/zeropsio/zcp/internal/platform"
)

// keptBrowserPage is the one page a call asked to keep open for a later call,
// frozen in between (docs/spec-mate.md §2.6b).
type keptBrowserPage struct {
	Name     string `json:"name"`
	URL      string `json:"url"`
	TabID    string `json:"tabId"`
	TargetID string `json:"targetId"`
}

// keptPageGone refuses a call that goes on in a page no longer kept.
func keptPageGone(name string) error {
	return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		fmt.Sprintf("Page %q is not kept any more: another call opened the browser, or the browser restarted. Nothing ran.", name),
		"Call again without page: it opens url anew.")
}

func readKeptPage(path string) (keptBrowserPage, bool) {
	data, err := readBrowserFile(path)
	var kept keptBrowserPage
	if err != nil || json.Unmarshal(data, &kept) != nil || kept.Name == "" || kept.TabID == "" || kept.TargetID == "" {
		return keptBrowserPage{}, false
	}
	return kept, true
}

// keptPageAsked is the kept page a call names. Its url must be the one the page
// was opened at: who may look at an address is judged by the url a call names.
func keptPageAsked(path, name, url string) (keptBrowserPage, error) {
	kept, ok := readKeptPage(path)
	if !ok || kept.Name != name {
		return keptBrowserPage{}, keptPageGone(name)
	}
	if kept.URL != url {
		return keptBrowserPage{}, platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("Page %q was opened at another url. Nothing ran.", name),
			"Pass the url it was opened at, or call without page to open this one.")
	}
	return kept, nil
}

// resumeKeptPage makes the kept page's tab the call's own. The page is no
// longer kept from here on, so a call cut short leaves none behind.
func resumeKeptPage(ctx context.Context, run browserStepExec, path string, kept keptBrowserPage) error {
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("take the kept page: %w", err)
	}
	if err := walkBrowser(ctx, browserClearSteps, run); err != nil {
		return err
	}
	list, _, err := run(ctx, []string{browserCmdTab, browserSubcmdTabList})
	if err != nil {
		return fmt.Errorf("tab list: %w", err)
	}
	var answer struct {
		Success bool `json:"success"`
		Data    struct {
			Tabs    []browserTabEntry `json:"tabs"`
			Revived bool              `json:"revived"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(list), &answer); err != nil {
		return fmt.Errorf("tab list: %w", err)
	}
	if !slices.ContainsFunc(answer.Data.Tabs, func(t browserTabEntry) bool {
		return t.TabID == kept.TabID && t.TargetID == kept.TargetID
	}) {
		return keptPageGone(kept.Name)
	}
	answer.Success = false
	out, _, err := run(ctx, []string{browserCmdTab, kept.TabID})
	if jsonErr := json.Unmarshal([]byte(strings.TrimSpace(out)), &answer); err != nil || jsonErr != nil || !answer.Success {
		return fmt.Errorf("switch to the kept page: %w", errors.Join(err, jsonErr, keptPageGone(kept.Name)))
	}
	// Chrome had discarded the page and loaded it again.
	if answer.Data.Revived {
		return keptPageGone(kept.Name)
	}
	return nil
}

// dropKeptPage closes the page an earlier call kept, before another call opens
// its own.
func dropKeptPage(ctx context.Context, run browserStepExec, path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("drop the kept page: %w", err)
	}
	return closeCallTabs(ctx, run, "")
}

// keepCallPage closes the call's other tabs, freezes the page and records it
// for a later call; a page without a name gets one. It runs before the sign-in
// is saved, so a kept page never renews a sign-in behind the saved one.
func keepCallPage(ctx context.Context, run browserStepExec, path string, page keptBrowserPage) (string, error) {
	if page.TabID == "" || page.TargetID == "" {
		return "", errors.New("the page's tab is not known")
	}
	if page.Name == "" {
		id := make([]byte, 4)
		if _, err := rand.Read(id); err != nil {
			return "", fmt.Errorf("name the page: %w", err)
		}
		page.Name = "page-" + hex.EncodeToString(id)
	}
	if err := closeCallTabs(ctx, run, page.TabID); err != nil {
		return "", err
	}
	if err := walkBrowser(ctx, [][]string{{browserCmdTab, "keep", "frozen", page.TabID}}, run); err != nil {
		return "", err
	}
	data, err := json.Marshal(page)
	if err != nil {
		return "", fmt.Errorf("record the kept page: %w", err)
	}
	if err := writeBrowserFile(path, data); err != nil {
		return "", err
	}
	return page.Name, nil
}

// browserKeepRoom is the free memory a container needs to hold a page between
// calls. Past its brake every process in the container stalls.
const browserKeepRoom = 256 << 20

// browserMemoryLeft is free memory with the file cache the kernel gives back
// at once, read from a cgroup's memory.stat.
func browserMemoryLeft(free int64, stat string) int64 {
	for line := range strings.SplitSeq(stat, "\n") {
		if v, ok := strings.CutPrefix(line, "inactive_file "); ok {
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				return free + n
			}
		}
	}
	return free
}

func browserHasRoomToKeep() bool {
	free, ok := containerFreeRAMBytes()
	if !ok {
		return true
	}
	stat, _ := os.ReadFile("/sys/fs/cgroup/memory.stat")
	return browserMemoryLeft(free, string(stat)) >= browserKeepRoom
}

// browserNotKept says why a call's page may not be kept, "" when it may. A
// typed value could still stand in the page, where a later call that does not
// name its key would read it.
func browserNotKept(steps []BrowserStepResult, clean, typedValue, room bool) string {
	switch {
	case typedValue:
		return "this call typed an {{env:…}} value"
	case !clean:
		return "the browser was stopped as the call ended"
	case slices.ContainsFunc(steps, func(s BrowserStepResult) bool {
		return s.ErrorKind == ErrorKindServerError || strings.HasPrefix(s.Note, devsupPageNotePrefix) ||
			isCommand(s.Command, browserCmdOpen) && !s.Success && s.ErrorKind != ErrorKindSlowPage && s.ErrorKind != ErrorKindTimeout
	}):
		return "the page did not open"
	case !room:
		return "the container is short of memory"
	}
	return ""
}

// withoutOpening is a call's batch for a page that is already open: without
// zcp's own viewport, the open and the first-paint wait.
func withoutOpening(batch [][]string, caller []bool) ([][]string, []bool) {
	opened := slices.IndexFunc(batch, func(step []string) bool { return isCommand(step, browserCmdOpen) })
	keptBatch, keptCaller := batch[:0:0], caller[:0:0]
	for i, step := range batch {
		if i <= opened+1 && !caller[i] {
			continue
		}
		keptBatch, keptCaller = append(keptBatch, step), append(keptCaller, caller[i])
	}
	return keptBatch, keptCaller
}

const browserKeepFailed = "the browser could not keep the page"

func keepBrowserPage(turn BrowserTurn) (name, notKept string) {
	if turn.KeepPage == nil {
		return "", browserKeepFailed
	}
	name, err := turn.KeepPage()
	if err != nil {
		fmt.Fprintf(os.Stderr, "zerops_browser: keep the page: %v\n", err)
		return "", browserKeepFailed
	}
	return name, ""
}
