package tools

import (
	"errors"
	"slices"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/workflow"
)

// ownPreview reports whether preview is proven application app's: only such
// a preview is opened to the internet, published or woken (docs/spec-mate.md
// §2.8e). Its mark names app. A mark that names no application, which an
// earlier zcp wrote, proves it by the version it runs: changes, the change
// ledger, kept app's change of its number before that version was made.
func ownPreview(changes []workflow.HQChange, app string, preview ops.PreviewService) bool {
	if preview.Mark.App != "" || app == "" {
		return app != "" && preview.Mark.App == app
	}
	active := preview.Service.ActiveAppVersion
	if active == nil {
		return false
	}
	made, err := time.Parse(time.RFC3339, active.Created)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(changes, func(c workflow.HQChange) bool {
		recorded, err := time.Parse(time.RFC3339, c.RecordedAt)
		return err == nil && c.AppID == app && c.Number == preview.Mark.Number && !recorded.After(made)
	})
}

// errPlacedNowhere is an answer of HQ that names no application. HQ answers
// it of an absent Mate too, so it is no word that the Mate left its own.
var errPlacedNowhere = errors.New("HQ names no application of this Mate")

// placedIn is the application read places the Mate in.
func placedIn(read hq.MateRead) (string, error) {
	app, err := read.App()
	switch {
	case err != nil:
		return "", err
	case app == nil || *app == "":
		return "", errPlacedNowhere
	}
	return *app, nil
}
