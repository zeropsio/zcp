package tools

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/topology"
)

var errPreviewWithdrawn = errors.New("Preview build left the actionable list")

func (r *previewRun) withdraw(ctx context.Context, cause error) {
	p := r.report
	if !errors.Is(context.Cause(ctx), errPreviewWithdrawn) && !previewFinishBlocked(cause) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	end, found, err := hqIdentity(r.d.rt).ReadMateBuild(ctx, p.buildID)
	if err != nil || !found || end.Number != r.work.build.Number || end.TakeID == "" || end.TakeID != p.last.TakeID {
		p.event("", "", "HQ did not confirm withdrawal of this take")
		return
	}
	switch end.State {
	case hq.PreviewBuildStopped, hq.PreviewBuildVoid:
	case hq.PreviewBuildUnavailable:
		if end.Reason != "no_report" {
			return
		}
	default:
		return
	}
	p.event("", "", "HQ confirmed withdrawal "+strings.TrimSpace(string(end.State)+" "+end.Reason))
	view := readPreviewView(ctx, r.d, r.work)
	if view.err != nil && len(view.previews) == 0 {
		p.event("", "", "cannot verify preview ownership")
		return
	}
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
	for _, part := range r.parts {
		b := part.binding
		name := b.part.Part
		id := p.kept[name]
		svc := view.of(b.part)
		if svc == nil || part.svc != nil && part.svc.ID != svc.Service.ID {
			p.event(name, id, "no matching preview service")
			continue
		}
		if b.part.Role == topology.PreviewCaller && b.main == "" {
			p.event(name, id, "caller source unknown")
			continue
		}
		candidate := r.candidate(b)
		if b.unconfirmedMain && id != "" {
			choice, err := ops.ReadPreviewVersion(ctx, r.d.client, r.d.rt.ProjectID, svc.Service.ID, candidate, id)
			if err != nil || !choice.Confirms(ctx, candidate) {
				p.event(name, id, "caller source unconfirmed")
				continue
			}
		}
		stop := func(version string) {
			ops.StopPreviewVersion(ctx, r.d.client, r.d.rt.ProjectID, svc.Service.ID, candidate, version,
				func(v, message string) { p.event(name, v, message) })
		}
		if part.upload != "" && part.upload != id {
			stop(part.upload)
		}
		if id != "" || part.upload == "" && p.resumed {
			stop(id)
		}
	}
}
