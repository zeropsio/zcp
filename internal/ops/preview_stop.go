package ops

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

func StopPreviewVersion(ctx context.Context, client platform.Client, project, service, candidate, kept string, log func(version, message string)) {
	id, process := kept, ""
	seen := make(map[string]bool)
	say := func(message string) {
		if process != "" {
			message = "process " + process + " " + message
		}
		if !seen[message] {
			seen[message] = true
			log(id, message)
		}
	}
	deadline, bounded := ctx.Deadline()
	for ; ctx.Err() == nil && (!bounded || time.Now().Before(deadline)); sleepCtx(ctx, 5*time.Second) {
		var choice PreviewVersion
		var err error
		if process == "" {
			choice, err = ReadPreviewVersion(ctx, client, project, service, candidate, id)
		} else {
			choice.Service, err = readPreviewService(ctx, client, project, service)
		}
		if err != nil {
			if errors.Is(err, ErrForeignPreview) || IsServiceGone(err) {
				say("no matching preview service")
				return
			}
			say("cannot verify the preview version")
			continue
		}
		if id == "" {
			id = choice.Version.ID
			if choice.Action == PreviewCreate && choice.cut != "" {
				id = choice.cut
				continue
			}
		}
		if active := choice.Service.ActiveAppVersion; active != nil && (active.ID == "" || active.ID == id) {
			say("leave the active version alone")
			return
		}
		if process == "" {
			if id == "" || choice.Version.ID != id {
				say("no matching version confirmed")
				return
			}
			if choice.Action != PreviewFollow {
				if !isBuildPhaseCancelable(choice.Version.Status) {
					say(fmt.Sprintf("observed phase %s without an eligible process", choice.Version.Status))
					return
				}
				if !choice.Version.Status.Is(platform.AppVersionStatusUploading) {
					say("the build's process is not listed yet")
					continue
				}
				say("request deletion of waiting upload")
				err = client.DeleteAppVersion(ctx, id)
				switch {
				case err == nil:
					say("Zerops deleted the waiting upload")
					return
				case platform.AppVersionRefusal(err) == platform.VersionBeingBuilt:
					say("Zerops is building the upload")
				default:
					say("deletion unconfirmed")
				}
				continue
			}
			process = choice.Process
		}
		done := stopPreviewProcess(ctx, client, service, process, id, say)
		if done {
			return
		}
	}
	say("outcome unknown")
}

func stopPreviewProcess(ctx context.Context, client platform.Client, service, process, id string, say func(string)) bool {
	p, err := client.GetProcess(ctx, process)
	if err != nil || p == nil {
		say("cannot verify the process")
		return false
	}
	if p.ID != process || !touches(*p, service) || p.ActionName != actionStackBuild || p.AppVersion == nil || p.AppVersion.ID != id {
		say("ownership unconfirmed")
		return true
	}
	say(fmt.Sprintf("observed %s phase %s", p.Status, p.AppVersion.Status))
	if !IsProcessLive(p.Status) || !isBuildPhaseCancelable(p.AppVersion.Status) {
		say("no cancellation available")
		return true
	}
	if !isProcessCancelable(p.Status) {
		return false
	}
	if p.Status == platform.ProcessStatusPending {
		say("request process cancellation")
	} else {
		say("request version build cancellation")
	}
	if _, err := requestProcessCancel(ctx, client, process, p); err != nil {
		say("cancellation request unconfirmed")
	} else {
		say("Zerops accepted the cancellation request")
	}
	return false
}
