package tools

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// previewNoReport is HQ's reason of a check whose Mate went silent.
const previewNoReport = "no_report"

var errPreviewWithdrawn = errors.New("preview build left the actionable list")

func (r *previewRun) withdraw(ctx context.Context, cause error) {
	p := r.report
	if !errors.Is(context.Cause(ctx), errPreviewWithdrawn) && !previewFinishBlocked(cause) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	identity := hqIdentity(r.d.rt)
	end, found, err := identity.ReadMateBuild(ctx, p.buildID)
	if err != nil {
		p.event("", "", "HQ did not confirm withdrawal of this take")
		for err != nil && pauseFor(ctx, 5*time.Second) {
			end, found, err = identity.ReadMateBuild(ctx, p.buildID)
		}
		if err != nil {
			p.event("", "", "withdrawal outcome unknown")
			return
		}
	}
	if !found || end.Number != r.work.build.Number || end.TakeID == "" || end.TakeID != p.last.TakeID {
		return
	}
	unreported := end.State == hq.PreviewBuildUnavailable && end.Reason == previewNoReport
	if end.State != hq.PreviewBuildStopped && end.State != hq.PreviewBuildVoid && !unreported {
		return
	}
	p.event("", "", "HQ confirmed withdrawal "+strings.TrimSpace(string(end.State)+" "+end.Reason))
	if len(r.parts) == 0 {
		for _, taken := range r.work.build.Parts {
			b := previewBinding{part: taken.PreviewPart, main: taken.Main}
			if b.part.Role == topology.PreviewCaller && b.main == "" {
				repo, _ := repoOf(r.repos, b.part.Repo)
				b.main = repo.Main
			}
			r.parts = append(r.parts, previewPart{binding: b})
		}
	}
	var workers sync.WaitGroup
	var journal sync.Mutex
	for _, part := range r.parts {
		workers.Go(func() {
			name := part.binding.part.Part
			r.withdrawPart(ctx, part, p.kept[name], func(id, message string) {
				journal.Lock()
				defer journal.Unlock()
				p.event(name, id, message)
			})
		})
	}
	workers.Wait()
}

func (r *previewRun) withdrawPart(ctx context.Context, part previewPart, id string, log func(string, string)) {
	b := part.binding
	var service string
	for attempt := 0; ; attempt++ {
		view := previewView{change: r.work.build, app: r.work.app}
		if part.svc == nil {
			view = readPreviewView(ctx, r.d, r.work)
		} else {
			view.previews, view.err = ops.ReadPreviewMarks(ctx, r.d.client, []platform.ServiceStack{*part.svc})
		}
		if svc := view.of(b.part); svc != nil {
			service = svc.Service.ID
			break
		}
		if view.err == nil || part.svc != nil && ops.IsServiceGone(view.err) {
			log(id, "no matching preview service")
			return
		}
		if attempt == 0 {
			log(id, "cannot verify preview ownership")
		}
		if !pauseFor(ctx, 5*time.Second) {
			log(id, "outcome unknown")
			return
		}
	}
	if b.part.Role == topology.PreviewCaller && b.main == "" {
		log(id, "caller source unknown")
		return
	}
	candidate := r.candidate(b)
	if b.unconfirmedMain && id != "" {
		for {
			choice, err := ops.ReadPreviewVersion(ctx, r.d.client, r.d.rt.ProjectID, service, candidate, id)
			var confirmed bool
			if err == nil {
				confirmed, err = choice.Confirms(ctx, candidate)
			}
			if err == nil || errors.Is(err, ops.ErrForeignPreview) || ops.IsServiceGone(err) {
				if !confirmed {
					log(id, "caller source unconfirmed")
					return
				}
				break
			}
			if !pauseFor(ctx, 5*time.Second) {
				log(id, "outcome unknown")
				return
			}
		}
	}
	stop := func(version string) {
		ops.StopPreviewVersion(ctx, r.d.client, r.d.rt.ProjectID, service, candidate, version, log)
	}
	if part.upload != "" && part.upload != id {
		stop(part.upload)
	}
	if id != "" || part.upload == "" && r.report.resumed {
		stop(id)
	}
}
