package tools

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
)

// ArtifactInput is what zerops_artifact takes.
type ArtifactInput struct {
	Action string `json:"action"          jsonschema:"publish makes a link; update puts a new version at a link this Mate published, or extends it; withdraw ends one."`
	Title  string `json:"title,omitempty" jsonschema:"What it is, in a few words, shown above it. Required to publish."`
	Path   string `json:"path,omitempty"  jsonschema:"A file, or a folder with its index.html, in the project; it replaces everything at the link. Leave out in an update that only extends it. A page published with zerops_publish_page is its page.file."`
	ID     string `json:"id,omitempty"    jsonschema:"update, withdraw: the artifact's id."`
}

type publishedArtifact struct {
	Artifact hq.Artifact `json:"artifact"`
	// LeftOut is what the folder holds and the link does not: hidden files and links.
	LeftOut []string `json:"leftOut,omitempty"`
	Message string   `json:"message"`
}

// ArtifactCallTimeout bounds one call to HQ: it takes up to 20 MiB and puts
// it at the artifact service before it answers.
const ArtifactCallTimeout = 2 * time.Minute

// RegisterArtifact registers zerops_artifact in a Mate that has an HQ, and
// answers whether it did. cwd is the project a path resolves in; httpClient
// allows a call ArtifactCallTimeout.
func RegisterArtifact(srv *mcp.Server, httpClient hq.Doer, rt runtime.Info, cwd string) bool {
	if !rt.InContainer || !rt.MateEnabled {
		return false
	}
	if _, ok := openHQ(httpClient, rt); !ok {
		return false
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name: "zerops_artifact",
		Description: "Share a page, report, PDF or static website: host a file or folder at a public link, update it there, or withdraw it. " +
			"The one place to publish, never another host. Only when the person asks for a link or wants to send something out: " +
			"anyone with the link opens it without signing in, so never include secrets, personal data or a repository of the person's code. It loads only its own files and lasts 90 days. To show a page in the conversation, use zerops_publish_page.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Publish at a public link",
			DestructiveHint: boolPtr(true),
			OpenWorldHint:   boolPtr(true),
		},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in ArtifactInput) (*mcp.CallToolResult, any, error) {
		opened, ok := openHQ(httpClient, rt)
		if !ok {
			return convertError(platform.NewPlatformError(platform.ErrPrerequisiteMissing, "HQ could not be addressed, so nothing was done.", "")), nil, nil
		}
		client := opened.Bounded(5*time.Second, ArtifactCallTimeout)
		switch in.Action {
		case "publish":
			content, err := ops.ArtifactFiles(cwd, in.Path)
			if err != nil {
				return convertError(err), nil, nil
			}
			artifact, err := client.PublishArtifact(ctx, artifactUpload(client.ProjectID(), in.Title, content))
			if err != nil {
				return artifactUploadFailure(err, "nothing was published"), nil, nil
			}
			message := fmt.Sprintf("Published. Give the person the url and say anyone who has it can open it until %s.", artifact.ExpiresAt.Format("2 January 2006"))
			switch artifact.Maker() {
			case hq.MadeByThisMate:
				message += fmt.Sprintf(` For a new version at the same link use action="update" id=%q, and to end it action="withdraw".`, artifact.ID)
			case hq.MadeByAnother:
				message += " Somebody else made this link, so this Mate cannot update or withdraw it by ID. Publishing the same page again puts a new version at it; a person who develops in the application can end it."
			case hq.MakerUnknown:
				message += " HQ did not say who made this link. Do not promise to update or withdraw it."
			}
			return jsonResult(publishedArtifact{Artifact: artifact, LeftOut: content.LeftOut, Message: message}), nil, nil
		case "update":
			content := &ops.ArtifactContent{}
			if in.Path != "" {
				var err error
				if content, err = ops.ArtifactFiles(cwd, in.Path); err != nil {
					return convertError(err), nil, nil
				}
			}
			artifact, err := client.UpdateArtifact(ctx, in.ID, artifactUpload(client.ProjectID(), in.Title, content))
			if err != nil {
				return artifactUploadFailure(err, "the link may still show what it did"), nil, nil
			}
			return jsonResult(publishedArtifact{Artifact: artifact, LeftOut: content.LeftOut, Message: fmt.Sprintf(
				"Updated: the same link, open until %s.", artifact.ExpiresAt.Format("2 January 2006"))}), nil, nil
		case "withdraw":
			if err := client.Once().WithdrawArtifact(ctx, in.ID); err != nil {
				return convertError(causedError(err, platform.ErrAPIError, artifactRefusalWords(err, "the link may still open"), "")), nil, nil
			}
			return textResult("Withdrawn: the link no longer opens."), nil, nil
		}
		return convertError(platform.NewPlatformError(platform.ErrInvalidParameter, "action is publish, update or withdraw", "")), nil, nil
	})
	return true
}

// artifactUpload is content as HQ takes it. A page of the conversation says
// which one it is, so it keeps one link whether the Mate or a person gives it
// out (zeropsio/mate-hq:spec/artifacts.md).
func artifactUpload(projectID, title string, content *ops.ArtifactContent) hq.ArtifactUpload {
	upload := hq.ArtifactUpload{Title: title, Files: content.Files}
	if content.Page != nil {
		upload.Source = "page:" + projectID + ":" + content.Page.Title
		upload.Version = content.Page.Version
	}
	return upload
}

func artifactUploadFailure(err error, undone string) *mcp.CallToolResult {
	var upload *hq.UploadError
	if !errors.As(err, &upload) {
		return convertError(causedError(err, platform.ErrAPIError, artifactRefusalWords(err, undone), ""))
	}
	message := "The upload may have taken effect."
	if upload.Confirmed() {
		message = "HQ confirmed that the upload took effect, but zcp could not read the link."
	}
	message += " Do not repeat the upload. Ask the person to check Public links in the project."
	// The transport error's class would suggest retrying a write that may already be public.
	return convertError(platform.NewPlatformError(platform.ErrAPIError, message, ""))
}

// artifactRefusalWords is HQ's no in words that say what to do; undone is
// what holds after it.
func artifactRefusalWords(err error, undone string) string {
	if hq.IsUnavailable(err) {
		return "HQ or the artifact service did not answer, so " + undone + ". Try again in a moment."
	}
	var refused *hq.RefusedError
	if !errors.As(err, &refused) {
		return fmt.Sprintf("It failed (%v), so %s.", err, undone)
	}
	switch refused.Code + "/" + refused.Reason {
	case "invalid/artifact_refused":
		return "The artifact service did not take it: " + refused.Said + " So " + undone + "."
	case "invalid/title":
		return "It needs a title of 1 to 120 characters, so " + undone + "."
	case "not_found/artifacts_off":
		return "Public links are not available here, so " + undone + ". Tell the person; do not publish it anywhere else."
	case "not_found/artifact_not_found":
		return "HQ found no live link of this Mate's with that ID, so " + undone + ". Either it has ended, the ID is wrong, or somebody else made it."
	case "forbidden/mate_not_in_app":
		return "This Mate is in no application, so " + undone + "."
	case "conflict/too_many":
		return "The application has the most links allowed, so " + undone + ". Withdraw one that is no longer needed, asking the person which."
	}
	if refused.Status == http.StatusRequestEntityTooLarge {
		return "It is over 20 MB or 200 files, so " + undone + ". Publish less, or smaller pictures."
	}
	return fmt.Sprintf("HQ refused it (%v), so %s.", err, undone)
}
