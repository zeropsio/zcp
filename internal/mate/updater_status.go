package mate

// UpdaterStatus is `zcp mate status`'s "updater" key (docs/spec-mate.md §2.1e, status protocol 2),
// in the shape the Mate server reads and passes to HQ as it is.
type UpdaterStatus struct {
	Protocol       int    `json:"protocol"`
	Phase          string `json:"phase"`
	RunningVersion string `json:"runningVersion"`
	FailedVersion  string `json:"failedVersion,omitempty"`
	ZCPVersion     string `json:"zcpVersion"`
	To             string `json:"to,omitempty"`
	PostponedSince string `json:"postponedSince,omitempty"`
	PostponedFor   string `json:"postponedFor,omitempty"`
	PostponedWhy   string `json:"postponedWhy,omitempty"`
}

// The updater's phases a person sees (docs/spec-mate.md §2.1e).
const (
	PhaseIdle       = "idle"
	PhasePostponed  = "postponed"
	PhaseUpdating   = "updating"
	PhaseRolledBack = "rolled-back"
)
