package tools

import (
	"context"
	"fmt"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
)

func previewKept(parts []hq.PreviewBuildPart) map[string]string {
	kept := map[string]string{}
	for _, part := range parts {
		if part.AppVersionID != "" {
			kept[part.Part] = part.AppVersionID
		}
	}
	return kept
}

func (p *previewReport) event(part, id, action string) {
	if p.log == nil {
		return
	}
	origin := "fresh"
	if p.resumed {
		origin = "inherited"
	}
	line := fmt.Sprintf("Preview build %s take %s worker %s origin %s", p.buildID, p.last.TakeID, p.release, origin)
	if part != "" {
		line += " part " + part
	}
	if id != "" {
		line += " version " + id
	}
	p.log(line + ": " + action)
}

func (p *previewReport) completeMap(a hq.PreviewBuildProgressReceipt) bool {
	if !a.Complete() {
		return false
	}
	for part := range p.kept {
		if a.Kept[part] == "" {
			return false
		}
	}
	for part := range a.Kept {
		if p.taken != nil && !p.taken[part] {
			return false
		}
	}
	return true
}

// A tell can be skipped. A request that grants permission to build cannot.
func (p *previewReport) require(ctx context.Context, part, id, previous string) error {
	report := p.last
	report.Sequence++
	report.Steps = append([]hq.PreviewBuildStep{}, p.last.Steps...)
	if id != "" {
		index := previewLastStep(report.Steps, part)
		if index < 0 || p.confirmed != p.last.Sequence || p.confirmed == 0 {
			return errPreviewProgressReceipt
		}
		report.Steps[index].AppVersionID = id
		report.Steps[index].InsteadOf = previous
	}
	for tries := 0; ; tries++ {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("confirm preview version: %w", err)
		}
		answer, err := p.hq.ReportPreviewBuild(ctx, p.buildID, report)
		if err == nil && answer.BuildID == p.buildID && answer.State == hq.PreviewBuildBuilding && answer.Sequence >= report.Sequence && p.completeMap(answer) {
			if id == "" && (answer.Sequence > report.Sequence || p.resumed && p.heard.IsZero()) {
				p.kept = answer.Kept
				report.Sequence = answer.Sequence + 1
				p.heard = time.Now()
				continue
			}
			if id == "" || answer.Kept[part] != "" {
				p.heard = time.Now()
				p.waits.hq = 0
				p.kept, p.confirmed, p.last.Sequence = answer.Kept, answer.Sequence, answer.Sequence
				return nil
			}
		}
		if previewFinishRefused(err) && id == "" {
			return fmt.Errorf("HQ refused the check's progress: %w", err)
		}
		if previewFinishRefused(err) {
			return fmt.Errorf("HQ refused the version of %s: %w", part, err)
		}
		if err == nil {
			err = errPreviewProgressReceipt
		}
		p.event(part, id, "wait for HQ")
		if err := p.waits.hqAgain(ctx, err, hqRetryDelay(tries)); err != nil {
			return fmt.Errorf("wait for the kept versions: %w", err)
		}
	}
}

func (p *previewReport) confirm(ctx context.Context, part, phase string) error {
	if err := p.step(ctx, part, phase, previewStarted); err != nil {
		return err
	}
	if p.confirmed == 0 || p.confirmed != p.last.Sequence {
		return p.require(ctx, part, "", "")
	}
	return nil
}

func (p *previewReport) name(ctx context.Context, part, id, previous string) error {
	action := "keep"
	if previous != "" {
		action = "replace " + previous
	}
	p.event(part, id, action)
	if err := p.require(ctx, part, id, previous); err != nil {
		return err
	}
	if p.kept[part] != id {
		p.event(part, p.kept[part], "winner")
	}
	return nil
}
