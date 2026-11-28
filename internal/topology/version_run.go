package topology

// VersionRun is the public value shared by the lease CLI and Mate status file.
type VersionRun struct {
	ID      string           `json:"id"`
	Person  string           `json:"person"`
	Change  int              `json:"change"`
	Version int              `json:"version"`
	Commit  string           `json:"commit"`
	Origin  string           `json:"origin"`
	State   VersionRunState  `json:"state"`
	Phase   VersionRunPhase  `json:"phase"`
	Parts   []VersionRunPart `json:"parts"`
	Reason  string           `json:"reason,omitempty"`
}

type VersionRunState string

const (
	VersionRunStarting VersionRunState = "starting"
	VersionRunRunning  VersionRunState = "running"
	VersionRunFailed   VersionRunState = "failed"
	VersionRunStopped  VersionRunState = "stopped"
)

type VersionRunPhase string

const (
	VersionRunPlace    VersionRunPhase = "place"
	VersionRunCheckout VersionRunPhase = "checkout"
	VersionRunInstall  VersionRunPhase = "install"
	VersionRunStart    VersionRunPhase = "start"
)

// VersionRunPart identifies a place and its temporary address.
type VersionRunPart struct {
	Pool    string `json:"pool"`
	Alias   string `json:"alias"`
	Address string `json:"address"`
}
