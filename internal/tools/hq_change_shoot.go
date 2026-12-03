package tools

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/workflow"
)

// DraftShot is a page of the Draft describe-change pictures itself: a caller
// without a browser — a crew's lead — names the pages, and zcp takes them
// where the Draft's copy serves it (docs/spec-mate.md §10.10, *A change's
// pictures*).
type DraftShot struct {
	Path    string `json:"path"    jsonschema:"The page's path on the Draft's address, starting with /, a query allowed: /guestbook?page=2."`
	Caption string `json:"caption" jsonschema:"What the picture shows, one line of at most 200 characters without ]: the words the description shows it with."`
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
func withDraftShots(ctx context.Context, deps ops.LeaseDeps, workcopy descriptionCopy, shots []DraftShot, text, pictureTarget string) (string, string, error) {
	if len(shots) == 0 {
		return text, "", nil
	}
	shown, ids, err := shootDraft(ctx, deps, workcopy, shots, pictureTarget)
	if err != nil {
		return "", "", err
	}
	text += shown
	if refusal := describeLengthRefusal(text); refusal != nil {
		return "", "", refusal
	}
	return text, "zcp pictured " + strings.Join(ids, ", ") + " and shows them at the end of the description. ", nil
}

// shootDraft pictures each page shots names on the addressed copy's first
// running dev server — the copy that serves the Draft — keeps each as one
// of the Mate's pictures, as a screenshot the caller took, and answers the
// markdown that shows them, in the order asked. A page that does not answer
// refuses the describe naming it and why; so does a copy that serves no
// Draft, naming the pictures kept for pictureTarget instead.
func shootDraft(ctx context.Context, deps ops.LeaseDeps, workcopy descriptionCopy, shots []DraftShot, pictureTarget string) (string, []string, error) {
	noCopy := func(why string) error {
		return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("No copy serves the Draft on %q, so its pages cannot be pictured: %s. Nothing was written. %s",
				workcopy.branch, why, keptPicturesSentence(deps.StateDir, pictureTarget)),
			"Describe it with the pictures it already shows, ![what it shows](shot-N), or once a copy serves the Draft, pass shoot again.")
	}
	if workcopy.checkout != "" {
		return "", nil, noCopy(fmt.Sprintf("%s holds %q", workcopy.name, workcopy.checkout))
	}
	urls := runningDraftURLs(readDraftServers(ctx, deps, []descriptionCopy{workcopy}))
	if len(urls) == 0 {
		return "", nil, noCopy(fmt.Sprintf("no dev server of %s runs with an address", workcopy.name))
	}
	base, err := url.Parse(urls[0])
	if err != nil {
		return "", nil, fmt.Errorf("read the Draft's address %q: %w", urls[0], err)
	}
	var shown strings.Builder
	var ids []string
	for _, shot := range shots {
		ref, err := draftShotPath(shot.Path)
		if err != nil {
			return "", nil, fmt.Errorf("shoot path %q: %w", shot.Path, err)
		}
		page := base.ResolveReference(ref).String()
		taken, err := ops.ShootPage(ctx, page)
		if err != nil {
			return "", nil, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
				fmt.Sprintf("%s did not answer on the Draft's address %s: %v. Nothing was written.", shot.Path, base, err),
				"Name a page the Draft serves, or fix the page and describe again.")
		}
		pic, err := workflow.KeepPicture(deps.StateDir, taken.PNG, taken.Width, taken.Height)
		if err != nil {
			return "", nil, fmt.Errorf("keep the picture of %s: %w", shot.Path, err)
		}
		fmt.Fprintf(&shown, "\n\n![%s](%s)", strings.TrimSpace(shot.Caption), pic.ID)
		ids = append(ids, shot.Path+" as "+pic.ID)
	}
	return shown.String(), ids, nil
}
