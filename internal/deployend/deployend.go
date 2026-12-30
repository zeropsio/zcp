// Package deployend answers one question: how did this deploy of this service
// end, as far as Zerops told, and what comes next?
package deployend

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

type word uint8

const (
	notKnown word = iota // the zero value: no read brought an end
	running
	deployed
	failedByChange
	failedByZerops
	failedUnclear
	cancelled
	words
)

// row is a word: its name on the wire, what is said of the deploy, what comes
// next, and the call that brings an open deploy's end. {service} is the target.
type row struct {
	name, says, next string
	detail           func(End) string
	call             func(service string) (tool string, args map[string]string)
}

var table = [words]row{
	notKnown: {
		name: "not-known", says: "deploy not known", detail: End.lastSeen,
		next: `Read how it ended: zerops_workflow action="record-deploy" targetService="{service}" reads it and writes it down. No deploy of {service} before that.`,
		call: func(service string) (string, map[string]string) {
			return "zerops_workflow", map[string]string{"action": "record-deploy", "targetService": service}
		},
	},
	running: {
		name: "running", says: "deploy still building", detail: End.since,
		next: `Wait for it: zerops_process action="wait" service="{service}", then zerops_workflow action="record-deploy" targetService="{service}". No deploy of {service} before that.`,
		call: func(service string) (string, map[string]string) {
			return "zerops_process", map[string]string{"action": "wait", "service": service}
		},
	},
	deployed: {
		name: "deployed", says: "deploy ok",
		next: "Run zerops_verify for runtime state.",
	},
	failedByChange: {
		name: "failed-by-change", says: "deploy failed", detail: End.whereAndWhy,
		next: "Fix what the reason names, then deploy {service} again.",
	},
	failedByZerops: {
		name: "failed-by-zerops", says: "deploy failed at Zerops", detail: End.byProcess,
		next: "Deploy {service} again unchanged. When it fails the same way, tell the person and name the process.",
	},
	failedUnclear: {
		name: "failed-unclear", says: "deploy failed", detail: End.whereAndWhy,
		next: "Read the build's log or zcli's words first, then decide: fix the cause, or deploy {service} again unchanged.",
	},
	cancelled: {
		name: "cancelled", says: "deploy cancelled",
		next: "If you cancelled it yourself, go on. If a person did, ask before you deploy {service} again.",
	},
}

// End is how one deploy of one service ended. Only this package makes one.
type End struct {
	word             word
	service, version string
	// status is Zerops' own last word about the version.
	status string
	// process is the one Zerops failed, or the one that puts a version up again.
	process string
	phase   platform.VersionPhase
	class   topology.FailureClass
	// refused tells a read that Zerops refused from a wait that ran out.
	refused bool
	why     string
	// fix is the classifier's step for this failure.
	fix string
	// at is when the deploy ended, or when an open one began.
	at, seen time.Time
}

// Cause is what was read about a failure besides the version.
type Cause struct {
	Classified *topology.DeployFailureClassification
	// ZeropsProcess is the process Zerops itself failed.
	ZeropsProcess string
	// Unread is why the project's processes were not read, "" when they were.
	Unread string
}

// Read is the end that Zerops' answer about the version tells.
func Read(service string, version *platform.AppVersionEvent, cause Cause, seen time.Time) End {
	e := End{service: service, seen: seen}
	if version == nil {
		return e
	}
	e.version, e.status = version.ID, version.Status.String()
	switch {
	case version.Status.Is(platform.BuildStatusBackup):
		e.word, e.at = deployed, endedAt(version)
	case version.Status.Cancelled():
		e.word, e.at = cancelled, endedAt(version)
	case version.PipelineFailed():
		e.at = endedAt(version)
		e.fail(version.FailedPhase(), cause)
	case version.Status.Runs():
		e.word, e.at = deployed, endedAt(version)
	case version.Status.Is(platform.AppVersionStatusUploading) && version.Build == nil:
		// No build took it yet, so there is nothing to wait for.
		e.at = beganAt(version)
	case version.Status.InProgress():
		e.word, e.at = running, beganAt(version)
	}
	return e
}

func (e *End) fail(phase platform.VersionPhase, cause Cause) {
	e.word, e.phase, e.class = failedByChange, phase, phaseClass(phase)
	if c := cause.Classified; c != nil {
		e.why, e.fix = words300(c.LikelyCause), c.SuggestedAction
	}
	if e.why == "" {
		e.why = "Zerops says " + e.status
	}
	switch {
	case cause.ZeropsProcess != "":
		e.word, e.process = failedByZerops, cause.ZeropsProcess
	case cause.Unread != "":
		e.word = failedUnclear
		e.why += "; whether Zerops itself failed it was not read: " + words300(cause.Unread)
	}
}

// Unseen is a deploy whose end zcp did not see: its wait ran out, or refusal
// is why Zerops refused the read. last is its version as last read, if any.
func Unseen(service string, last *platform.AppVersionEvent, refusal string, seen time.Time) End {
	e := Read(service, last, Cause{}, seen)
	switch {
	case refusal != "":
		e.word, e.refused, e.why = notKnown, true, words300(refusal)
	case !e.Open():
		return e
	case e.version == "":
		e.why = "no build of it showed"
	}
	return e
}

// NotSent is a deploy of which nothing was built: its configuration was
// refused, or its push did not arrive.
func NotSent(service string, class topology.FailureClass, said, fix string, seen time.Time) End {
	e := End{word: failedUnclear, service: service, class: class, why: words300(said), fix: fix, at: seen, seen: seen}
	switch class {
	case topology.FailureClassConfig, topology.FailureClassCredential, topology.FailureClassBuild, topology.FailureClassStart:
		e.word = failedByChange
	case topology.FailureClassNetwork, topology.FailureClassVerify, topology.FailureClassOther:
	}
	return e
}

// ByProcess names the process that puts a version up again. The version's own
// status then tells of an earlier deploy of it.
func (e End) ByProcess(id string) End {
	if e.process == "" {
		e.process = id
	}
	return e
}

// Deployed is whether this deploy put its version up.
func (e End) Deployed() bool { return e.word == deployed }

// Open is whether this deploy may still go up.
func (e End) Open() bool { return e.word == notKnown || e.word == running }

// Cancelled reports that somebody stopped the deploy.
func (e End) Cancelled() bool { return e.word == cancelled }

// Failed is whether the deploy ended without its version up, a cancelled one apart.
func (e End) Failed() bool {
	return e.word == failedByChange || e.word == failedByZerops || e.word == failedUnclear
}

// Version is the app version this deploy made or put up, "" while none showed.
func (e End) Version() string { return e.version }

// Process is the process that Zerops failed or that puts the version up again.
func (e End) Process() string { return e.process }

// Phase is the build step a deploy failed in, "" for one that did not fail there.
func (e End) Phase() platform.VersionPhase { return e.phase }

// Class is what kind of failure ended the deploy, "" for one that did not fail.
func (e End) Class() topology.FailureClass { return e.class }

// At is when the deploy ended, or when an open one was last looked at. Zerops'
// clock may run ahead of this one, and nothing ends after it was seen.
func (e End) At() time.Time {
	if e.at.IsZero() || e.Open() || !e.seen.IsZero() && e.at.After(e.seen) {
		return e.seen
	}
	return e.at
}

// Says is what is told of the deploy after its service's name.
func (e End) Says() string {
	says := table[e.word].says
	if detail := table[e.word].detail; detail != nil {
		says += detail(e)
	}
	return says
}

// Line is the one sentence about the deploy.
func (e End) Line() string { return e.service + ": " + e.Says() }

func (e End) InspectVersion() End {
	e.fix = fmt.Sprintf("Call zerops_events serviceHostname=%q. Check whether version %q is active in appVersions before deploying %s again.", e.service, e.version, e.service)
	return e
}

// Next is what comes next, in one sentence of advice.
func (e End) Next() string {
	if e.fix != "" && (e.word == notKnown || e.word == failedByChange || e.word == failedUnclear && e.version == "") {
		return e.fix
	}
	return strings.ReplaceAll(table[e.word].next, "{service}", e.service)
}

// Tally counts ends by how they ended ("1 deployed, 1 still building").
func Tally(ends []End) string {
	var counted []string
	for _, said := range []struct {
		word string
		is   func(End) bool
	}{
		{"deployed", End.Deployed},
		{"still building", func(e End) bool { return e.word == running }},
		{"not known", func(e End) bool { return e.word == notKnown }},
		{"failed", End.Failed},
		{"cancelled", func(e End) bool { return e.word == cancelled }},
	} {
		n := 0
		for _, e := range ends {
			if said.is(e) {
				n++
			}
		}
		if n > 0 {
			counted = append(counted, fmt.Sprintf("%d %s", n, said.word))
		}
	}
	return strings.Join(counted, ", ")
}

// Call is the tool call that brings the end of an open deploy, "" for any other.
func (e End) Call() (tool string, args map[string]string) {
	if e.word == notKnown && e.fix != "" {
		return "zerops_events", map[string]string{"serviceHostname": e.service}
	}
	if call := table[e.word].call; call != nil {
		return call(e.service)
	}
	return "", nil
}

func (e End) lastSeen() string {
	var told []string
	if e.status != "" {
		told = append(told, "last seen "+e.status+" "+clock(e.seen))
	}
	if e.why != "" {
		told = append(told, e.why)
	}
	if len(told) == 0 {
		return ""
	}
	return " (" + strings.Join(told, "; ") + ")"
}

func (e End) since() string {
	var told []string
	if e.version != "" {
		told = append(told, "version "+e.version)
	}
	if !e.at.IsZero() {
		told = append(told, "since "+clock(e.at))
	}
	if len(told) == 0 {
		return ""
	}
	return " (" + strings.Join(told, ", ") + ")"
}

func (e End) byProcess() string { return " (process " + e.process + ")" }

func (e End) whereAndWhy() string {
	where := ""
	switch e.phase {
	case platform.VersionPhaseBuild:
		where = " in the build"
	case platform.VersionPhasePrepare:
		where = " while its runtime was prepared"
	case platform.VersionPhaseInit:
		where = " at its start"
	}
	if e.why == "" {
		return where
	}
	return where + ": " + e.why
}

func clock(at time.Time) string { return at.UTC().Format("15:04 UTC") }

func phaseClass(phase platform.VersionPhase) topology.FailureClass {
	switch phase {
	case platform.VersionPhaseBuild:
		return topology.FailureClassBuild
	case platform.VersionPhasePrepare, platform.VersionPhaseInit:
		return topology.FailureClassStart
	}
	return topology.FailureClassOther
}

func endedAt(version *platform.AppVersionEvent) time.Time {
	if version.Build == nil {
		return time.Time{}
	}
	return firstTime(version.Build.PipelineFailed, version.Build.PipelineFinish)
}

func beganAt(version *platform.AppVersionEvent) time.Time {
	if version.Build != nil {
		if at := firstTime(version.Build.PipelineStart); !at.IsZero() {
			return at
		}
	}
	return firstTime(&version.Created)
}

func firstTime(stamps ...*string) time.Time {
	for _, stamp := range stamps {
		if stamp == nil {
			continue
		}
		if at, err := time.Parse(time.RFC3339, *stamp); err == nil {
			return at
		}
	}
	return time.Time{}
}

var urlCredential = regexp.MustCompile(`://[^/\s@]+@`)

// words300 is said on one line without a URL's credential and its last full
// stop, cut at 300 characters.
func words300(said string) string {
	said = strings.TrimSuffix(urlCredential.ReplaceAllString(strings.Join(strings.Fields(said), " "), "://***@"), ".")
	if cut := []rune(said); len(cut) > 300 {
		return string(cut[:300]) + "…"
	}
	return said
}

type wire struct {
	Word    string                `json:"word"`
	Service string                `json:"service"`
	Version string                `json:"version,omitempty"`
	Status  string                `json:"status,omitempty"`
	Process string                `json:"process,omitempty"`
	Phase   platform.VersionPhase `json:"phase,omitempty"`
	Class   topology.FailureClass `json:"class,omitempty"`
	Refused bool                  `json:"refused,omitempty"`
	Why     string                `json:"why,omitempty"`
	Fix     string                `json:"fix,omitempty"`
	At      time.Time             `json:"at,omitzero"`
	Seen    time.Time             `json:"seen,omitzero"`
	// Line and Next are for the reader; reading an End back makes them anew.
	Line string `json:"line"`
	Next string `json:"next"`
}

// MarshalJSON is how an End is stored and sent: private fields alone are {}.
func (e End) MarshalJSON() ([]byte, error) {
	out, err := json.Marshal(wire{
		Word: table[e.word].name, Service: e.service, Version: e.version, Status: e.status, Process: e.process,
		Phase: e.phase, Class: e.class, Refused: e.refused, Why: e.why, Fix: e.fix, At: e.at.UTC(), Seen: e.seen.UTC(),
		Line: e.Line(), Next: e.Next(),
	})
	if err != nil {
		return nil, fmt.Errorf("deploy end of %s: %w", e.service, err)
	}
	return out, nil
}

// UnmarshalJSON reads one back. A word this build does not know is not known.
func (e *End) UnmarshalJSON(raw []byte) error {
	var w wire
	if err := json.Unmarshal(raw, &w); err != nil {
		return fmt.Errorf("deploy end: %w", err)
	}
	*e = End{
		service: w.Service, version: w.Version, status: w.Status, process: w.Process, phase: w.Phase,
		class: w.Class, refused: w.Refused, why: w.Why, fix: w.Fix, at: w.At, seen: w.Seen,
	}
	for at, row := range table {
		if row.name == w.Word {
			e.word = word(at)
		}
	}
	return nil
}
