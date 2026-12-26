package deployend

import "github.com/zeropsio/zcp/internal/platform"

// Old is an end in the fields the released web still reads. It goes when that
// web reads the end itself.
type Old struct {
	Status      string `json:"status"`
	BuildStatus string `json:"buildStatus,omitempty"`
	FailedPhase string `json:"failedPhase,omitempty"`
	Suggestion  string `json:"suggestion,omitempty"`
	Refused     string `json:"refused,omitempty"`
	TimedOut    bool   `json:"timedOut,omitempty"`
}

// Old is the end in the old fields.
func (e End) Old() Old {
	old := Old{Status: e.status, BuildStatus: e.status, FailedPhase: string(e.phase)}
	switch {
	case e.Deployed():
		old.Status = platform.BuildStatusDeployed
	case e.Open():
		old.Status = "BUILD_TRIGGERED"
		if e.refused {
			old.Refused = e.why
		} else {
			old.TimedOut = !e.seen.IsZero()
		}
	case e.version == "" && e.status == "":
		old.Status, old.FailedPhase = "PUSH_FAILED", "push"
	}
	if !e.Deployed() && !e.Open() {
		old.Suggestion = e.Next()
	}
	return old
}
