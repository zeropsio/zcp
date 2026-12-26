package workflow

import (
	"time"

	"github.com/zeropsio/zcp/internal/deployend"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// up is a deploy that went up at a time no test asks for.
var up = landed("v1", "")

// landed is the end of version, which went up at the time at.
func landed(version, at string) deployend.End {
	return endOf(version, platform.AppVersionStatusActive, "", at)
}

// failed is a version of appdev that ended in status for the reason said.
func failed(status platform.VersionWord, said string) deployend.End {
	return endOf("v1", status, said, "2026-04-26T10:02:00Z")
}

func endOf(version string, status platform.VersionWord, said, at string) deployend.End {
	seen, _ := time.Parse(time.RFC3339, at)
	cause := deployend.Cause{}
	if said != "" {
		cause.Classified = &topology.DeployFailureClassification{LikelyCause: said}
	}
	event := &platform.AppVersionEvent{ID: version, Status: status.Status(), Created: at}
	event.Build = &platform.BuildInfo{PipelineStart: &at, PipelineFinish: &at}
	return deployend.Read("appdev", event, cause, seen)
}
