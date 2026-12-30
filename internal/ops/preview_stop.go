package ops

import (
	"context"
	"errors"
	"fmt"

	"github.com/zeropsio/zcp/internal/platform"
)

// StopPreviewVersion follows the same direct reads as the worker. Only a
// matching name can identify an earlier worker's version without a kept ID.
func StopPreviewVersion(ctx context.Context, client platform.Client, project, service, candidate, kept string, log func(version, message string)) {
	choice, err := ReadPreviewVersion(ctx, client, project, service, candidate, kept)
	if err != nil {
		log(kept, "cannot verify the preview version")
		return
	}
	id := kept
	if id == "" {
		id = choice.Version.ID
	}
	if kept == "" && choice.Action == PreviewCreate && choice.cut != "" {
		id = choice.cut
		choice, err = ReadPreviewVersion(ctx, client, project, service, candidate, id)
	}
	for attempt := range 2 {
		if err != nil || id == "" || choice.Version.ID != id {
			log(id, "no matching version confirmed")
			return
		}
		if active := choice.Service.ActiveAppVersion; active != nil && (active.ID == "" || active.ID == id) {
			log(id, "leave the active version alone")
			return
		}
		if choice.Action == PreviewFollow {
			stopPreviewProcess(ctx, client, service, choice.Process, id, log)
			return
		}
		if attempt > 0 || !choice.Version.Status.Is(platform.AppVersionStatusUploading) {
			log(id, fmt.Sprintf("observed phase %s without an eligible process", choice.Version.Status))
			return
		}
		log(id, "request deletion of waiting upload")
		err = client.DeleteAppVersion(ctx, id)
		switch {
		case err == nil:
			log(id, "Zerops deleted the waiting upload")
			return
		case platform.AppVersionRefusal(err) == platform.VersionBeingBuilt:
			log(id, "Zerops is building the upload")
		default:
			log(id, "deletion unconfirmed")
		}
		choice, err = ReadPreviewVersion(ctx, client, project, service, candidate, id)
	}
}

func stopPreviewProcess(ctx context.Context, client platform.Client, service, process, id string, log func(string, string)) {
	say := func(message string) { log(id, "process "+process+" "+message) }
	for attempt := range 2 {
		p, err := client.GetProcess(ctx, process)
		if err != nil || p == nil || p.ID != process || !touches(*p, service) || p.ActionName != actionStackBuild || p.AppVersion == nil || p.AppVersion.ID != id {
			say("ownership unconfirmed")
			return
		}
		say(fmt.Sprintf("observed %s phase %s", p.Status, p.AppVersion.Status))
		if attempt > 0 && p.Status != platform.ProcessStatusRunning || !isProcessCancelable(p.Status) || !isBuildPhaseCancelable(p.AppVersion.Status) {
			say("no cancellation available")
			return
		}
		if p.Status == platform.ProcessStatusPending {
			say("request process cancellation")
		} else {
			say("request version build cancellation")
		}
		if _, err := requestProcessCancel(ctx, client, process, p); err != nil {
			var refusal *platform.PlatformError
			if p.Status == platform.ProcessStatusPending && errors.As(err, &refusal) && refusal.APICode == "processIsAlreadyRunning" {
				say("Zerops reports the process already started")
				continue
			}
			say("cancellation request unconfirmed")
		} else {
			say("Zerops accepted the cancellation request")
		}
		break
	}
	current, err := client.GetProcess(ctx, process)
	if err != nil || current == nil || current.ID != process || current.AppVersion == nil || current.AppVersion.ID != id {
		say("outcome unknown")
		return
	}
	say(fmt.Sprintf("observed %s phase %s after the request", current.Status, current.AppVersion.Status))
}
