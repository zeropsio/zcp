package topology

import (
	"slices"
	"time"
)

// DevServerState is one declared dev server on its dev service's envelope
// snapshot (docs/spec-mate.md §2.8a.3): the supervisor's status verbatim, as
// zcp read it at ReadAt.
type DevServerState struct {
	Name     string          `json:"name"`
	Port     int             `json:"port,omitempty"`
	URL      string          `json:"url,omitempty"`
	Status   string          `json:"status"`
	ReadAt   time.Time       `json:"readAt"`
	Verify   *DevServerProbe `json:"verify,omitempty"`
	LastExit *DevServerExit  `json:"lastExit,omitempty"`
	// URLUnread: the read could not learn the server's address (a platform
	// read it needs failed), so URL is no answer; never stored or sent.
	URLUnread bool `json:"-"`
}

// KeepUnreadURLs is fresh, each server whose address its read could not
// learn keeping the address old holds for it: a read that failed to get an
// address never takes a known one away, one that found none does.
func KeepUnreadURLs(old *[]DevServerState, fresh []DevServerState) []DevServerState {
	out := slices.Clone(fresh)
	if old == nil {
		return out
	}
	for i := range out {
		if !out[i].URLUnread {
			continue
		}
		for _, prev := range *old {
			if prev.Name == out[i].Name {
				out[i].URL = prev.URL
				break
			}
		}
	}
	return out
}

// DevServerProbe is zcp's HTTP probe of a dev server's port, set only when
// the call that read the server probed it.
type DevServerProbe struct {
	OK         bool      `json:"ok"`
	HTTPStatus int       `json:"httpStatus,omitempty"`
	At         time.Time `json:"at"`
}

// DevServerExit is the supervisor's record of a server's last exit.
type DevServerExit struct {
	Code   *int      `json:"code,omitempty"`
	Signal string    `json:"signal,omitempty"`
	At     time.Time `json:"at"`
	// OutOfMemory: an out-of-memory killer killed it.
	OutOfMemory bool `json:"outOfMemory,omitempty"`
}

// StageWire is one stage of a pair as the envelope carries it: hostname and
// setup only (docs/spec-mate.md §2.8a.3).
type StageWire struct {
	Hostname string `json:"hostname"`
	Setup    string `json:"setup,omitempty"`
	// Part is the part the stage builds: a pool-keyed pair's from its
	// leases' dev servers, else the stage's setup, else the stage hostname
	// without its `stage` suffix (docs/spec-mate.md §2.8a.3).
	Part string `json:"part,omitempty"`
}
