package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

// browserShotTimeoutSeconds bounds one page ShootPage pictures: the open and
// the screenshot.
const browserShotTimeoutSeconds = 60

// browserShotStatusProbe answers the HTTP status of the page's own document
// (browserDocumentProbe's status), or -1 when the tab shows no http(s)
// document — the browser's own error page for an address that did not answer.
var browserShotStatusProbe = []string{browserCmdEval,
	"location.protocol.startsWith('http')?((performance.getEntriesByType('navigation')[0]||{}).responseStatus||0):-1"}

// browserShotImagesWait waits, before the picture, until the page's document
// has loaded and every image in the frame has loaded or failed, at most 10 s:
// a picture taken at commit shows the empty boxes of images still on their
// way. Images below the frame are not waited for; the screenshot shows the
// frame. It answers true when they came and false at the bound, never an
// error, so the walk's later steps (the status probe) still run.
var browserShotImagesWait = []string{browserCmdEval,
	"new Promise(done=>{const end=Date.now()+10000;const seen=()=>document.readyState==='complete'&&" +
		"[...document.images].every(i=>{const r=i.getBoundingClientRect();" +
		"return i.complete||r.width===0||r.bottom<=0||r.top>=innerHeight||r.right<=0||r.left>=innerWidth});" +
		"const tick=()=>{let ok=false;try{ok=seen()}catch(e){}if(ok||Date.now()>=end){done(ok)}else{setTimeout(tick,100)}};tick()})"}

// browserShotWaitForTimeout bounds the wait for the text a caller names as
// the app's own result (ShootPage's waitFor).
const browserShotWaitForTimeout = 20 * time.Second

// PageShot is the picture ShootPage took and Awaited, the words saying what
// it waited for before it: the page's load, its in-frame images, and the
// text the caller named or that the app's own content went unchecked.
type PageShot struct {
	*BrowserScreenshotResult
	Awaited string
}

// ShootPage pictures the page at url with the container's browser, as
// zerops_browser screenshot=true does, and answers the screenshot only when
// the page answered: a page the browser could not open, one whose document
// answered HTTP 4xx or 5xx, or one that gave no screenshot is an error that
// says which of these it was. A document whose status the browser cannot
// tell (0) counts as answered. Before the picture it waits for the page's
// load and in-frame images (browserShotImagesWait), and with waitFor for that
// text on the page: a page that does not show it in
// browserShotWaitForTimeout is an error, since its picture would not show
// what the caller named.
func ShootPage(ctx context.Context, url, waitFor string) (*PageShot, error) {
	// The status is read last, on the document the waits ended on: a page
	// that answered 200 and then went to an error page is pictured as that.
	var commands [][]string
	var named []string
	if waitFor != "" {
		named = []string{"wait", "--text", waitFor, "--timeout", strconv.Itoa(int(browserShotWaitForTimeout / time.Millisecond))}
		commands = append(commands, named)
	}
	commands = append(commands, browserShotImagesWait)
	result, err := browserBatch(ctx, BrowserBatchInput{
		URL:            url,
		Commands:       commands,
		TimeoutSeconds: browserShotTimeoutSeconds,
		Screenshot:     true,
	}, browserShotStatusProbe)
	if err != nil {
		var pe *platform.PlatformError
		if errors.As(err, &pe) {
			return nil, errors.New(pe.Message)
		}
		return nil, err
	}
	imagesSeen := false
	for _, step := range result.Steps {
		if why := unansweredStep(step); why != "" {
			return nil, errors.New(why)
		}
		switch {
		case named != nil && slices.Equal(step.Command, named) && step.ErrorKind == ErrorKindPageNotLoaded && step.Error != nil:
			return nil, errors.New(joinBrowserNote(*step.Error, step.Note))
		case named != nil && slices.Equal(step.Command, named) && !step.Success:
			if why := shotDocumentFailure(result); why != "" {
				return nil, errors.New(why)
			}
			return nil, fmt.Errorf("it did not show %q within %s", waitFor, browserShotWaitForTimeout)
		case slices.Equal(step.Command, browserShotImagesWait):
			imagesSeen = step.Success && string(step.Result) == `"true"` // evalValuesAsText: the value as JSON text
		}
	}
	if why := shotFailure(result); why != "" {
		return nil, errors.New(why)
	}
	awaited := "the page's load and its in-frame images"
	if !imagesSeen {
		awaited = "the page's load and in-frame images, unconfirmed after 10 s"
	}
	if named != nil {
		awaited += fmt.Sprintf(" and %q", waitFor)
	} else {
		awaited += "; the app's own content unchecked"
	}
	return &PageShot{BrowserScreenshotResult: result.Screenshot, Awaited: awaited}, nil
}

// unansweredStep says how a step shows that the page did not answer, "" when
// it does not.
func unansweredStep(step BrowserStepResult) string {
	switch {
	case step.Success || step.Error == nil:
		return ""
	case step.ErrorKind == ErrorKindServerError:
		return "the page answered " + pageStatusOf(step.Error)
	case isCommand(step.Command, browserCmdOpen) && step.ErrorKind != ErrorKindSlowPage:
		return "the browser could not open it: " + *step.Error
	}
	return ""
}

// shotFailure says why a walk whose page answered every step gives no picture
// of it, "" when it does.
func shotFailure(result *BrowserBatchResult) string {
	for _, step := range result.Steps {
		if !step.Success && step.Error != nil && isCommand(step.Command, browserCmdEval) {
			return "the browser could not read its answer: " + *step.Error
		}
	}
	if why := shotDocumentFailure(result); why != "" {
		return why
	}
	if result.Screenshot == nil || len(result.Screenshot.PNG) == 0 {
		if result.Message != "" {
			return "no screenshot was taken: " + result.Message
		}
		return "no screenshot was taken"
	}
	return ""
}

func shotDocumentFailure(result *BrowserBatchResult) string {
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
	return ""
}

// pageStatusOf names the HTTP status a server-error step's error carries.
func pageStatusOf(stepErr *string) string {
	if m := browserHTTPStatus.FindStringSubmatch(*stepErr); m != nil {
		return "HTTP " + m[1] + ", a server error"
	}
	return "a server error"
}
