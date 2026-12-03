package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/zeropsio/zcp/internal/platform"
)

// browserShotTimeoutSeconds bounds one page ShootPage pictures: the wait for
// the browser, the open and the screenshot.
const browserShotTimeoutSeconds = 60

// browserShotStatusProbe answers the HTTP status of the page's own document
// (browserDocumentStatusProbe's read), or -1 when the tab shows no http(s)
// document — the browser's own error page for an address that did not answer.
var browserShotStatusProbe = []string{browserCmdEval,
	"location.protocol.startsWith('http')?((performance.getEntriesByType('navigation')[0]||{}).responseStatus||0):-1"}

// ShootPage pictures the page at url with the container's browser, as
// zerops_browser screenshot=true does, and answers the screenshot only when
// the page answered: a page the browser could not open, one whose document
// answered HTTP 4xx or 5xx, or one that gave no screenshot is an error that
// says which of these it was. A document whose status the browser cannot
// tell (0) counts as answered.
func ShootPage(ctx context.Context, url string) (*BrowserScreenshotResult, error) {
	result, err := BrowserBatch(ctx, BrowserBatchInput{
		URL:            url,
		Commands:       [][]string{browserShotStatusProbe},
		TimeoutSeconds: browserShotTimeoutSeconds,
		Screenshot:     true,
	})
	if err != nil {
		var pe *platform.PlatformError
		if errors.As(err, &pe) {
			return nil, errors.New(pe.Message)
		}
		return nil, err
	}
	if why := shotFailure(result); why != "" {
		return nil, errors.New(why)
	}
	return result.Screenshot, nil
}

// shotFailure says why a walk gives no picture of its page, "" when it does.
func shotFailure(result *BrowserBatchResult) string {
	for _, step := range result.Steps {
		if step.Success || step.Error == nil {
			continue
		}
		switch {
		case step.ErrorKind == ErrorKindServerError:
			return "the page answered " + pageStatusOf(step.Error)
		case isCommand(step.Command, browserCmdOpen) && step.ErrorKind != ErrorKindSlowPage:
			return "the browser could not open it: " + *step.Error
		case isCommand(step.Command, browserCmdEval):
			return "the browser could not read its answer: " + *step.Error
		}
	}
	for _, step := range result.Steps {
		if !step.Success || !isCommand(step.Command, browserCmdEval) {
			continue
		}
		var text string
		if json.Unmarshal(step.Result, &text) != nil {
			continue
		}
		status, err := strconv.Atoi(text)
		switch {
		case err != nil:
		case status < 0:
			return "the browser could not open it and shows its own error page"
		case status >= 400:
			return fmt.Sprintf("the page answered HTTP %d", status)
		}
	}
	if result.Screenshot == nil || len(result.Screenshot.PNG) == 0 {
		if result.Message != "" {
			return "no screenshot was taken: " + result.Message
		}
		return "no screenshot was taken"
	}
	return ""
}

// pageStatusOf names the HTTP status a server-error step's error carries.
func pageStatusOf(stepErr *string) string {
	if m := browserHTTPStatus.FindStringSubmatch(*stepErr); m != nil {
		return "HTTP " + m[1] + ", a server error"
	}
	return "a server error"
}
