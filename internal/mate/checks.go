package mate

import (
	"time"
)

// A Check is one hand-over check of a Draft revision, the build zcp runs on
// the person's behalf before it reports the Draft ready (docs/spec-mate.md
// §1.0a The checks section, §2.8a.6 Hand-over check). It is written only
// while and after a build runs.
type Check struct {
	App    string `json:"app"`
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	Head   string `json:"head"`
	// Process is the zcp process running the check: a running check whose
	// process is gone stopped with it.
	Process StandupProcess `json:"process"`
	// CallStartedAt is when the describe-change call that began the check
	// started.
	CallStartedAt string `json:"callStartedAt"`
	StartedAt     string `json:"startedAt"`
	State         string `json:"state"`
	Since         string `json:"since"`
	EndedAt       string `json:"endedAt,omitempty"`
	// Told: the call that began the check answered its outcome itself; an
	// ended check not told is the Mate's to be told of.
	Told    bool        `json:"told"`
	Parts   []CheckPart `json:"parts"`
	Outcome string      `json:"outcome,omitempty"`
}

// CheckPart is one part the check builds: its phase (build, deploy or
// health), its state there and since when.
type CheckPart struct {
	Hostname  string `json:"hostname"`
	Phase     string `json:"phase"`
	State     string `json:"state"`
	ProcessID string `json:"processId,omitempty"`
	At        string `json:"at"`
	Reason    string `json:"reason,omitempty"`
}

// A check's state.
const (
	CheckRunning    = "running"
	CheckPassed     = "passed"
	CheckFailed     = "failed"
	CheckUnfinished = "unfinished"
)

// A part's state in its phase.
const (
	CheckPartPending = "pending"
	CheckPartRunning = "running"
	CheckPartPassed  = "passed"
	CheckPartFailed  = "failed"
)

// checkKept is how long an ended check stays in the file.
const checkKept = 24 * time.Hour

// UpdateCheck changes the check of app's repository repo's Draft number, one
// per Draft: change receives the stored entry, or a zero one, and answers
// whether to store it; a new check of the Draft replaces the old one. Every
// write drops the checks that ended more than a day before now.
func UpdateCheck(path, app, repo string, number int, now time.Time, change func(*Check) bool) error {
	return UpdateStatusChecked(path, func(s *Status) error {
		kept := s.Checks[:0]
		var entry Check
		for _, c := range s.Checks {
			if c.App == app && c.Repo == repo && c.Number == number {
				entry = c
				continue
			}
			if ended, err := time.Parse(time.RFC3339Nano, c.EndedAt); err == nil && now.Sub(ended) > checkKept {
				continue
			}
			kept = append(kept, c)
		}
		if !change(&entry) {
			return errStatusUnchanged
		}
		entry.App, entry.Repo, entry.Number = app, repo, number
		if entry.Parts == nil {
			entry.Parts = []CheckPart{}
		}
		kept = append(kept, entry)
		s.Checks = kept
		return nil
	})
}
