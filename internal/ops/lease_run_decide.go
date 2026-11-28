package ops

import "github.com/zeropsio/zcp/internal/platform"

// VersionRunRequest is a validated launch (Person and Request) or a stop
// (one of StopID and StopOrigin).
type VersionRunRequest struct {
	Person     string
	Request    string
	Replace    string
	StopID     string
	StopOrigin string
}

// VersionRunPool is a requested part's occupancy. Each holder uses one place.
type VersionRunPool struct {
	Pool     string             `json:"pool"`
	Capacity int                `json:"capacity"`
	Free     int                `json:"free"`
	Holders  []VersionRunHolder `json:"holders"`
}

type VersionRunHolder struct {
	Kind   string `json:"kind"`
	Alias  string `json:"alias"`
	Branch string `json:"branch,omitempty"`
	RunID  string `json:"run,omitempty"`
}

type VersionRunAction uint8

const (
	VersionRunNoMatch VersionRunAction = iota
	VersionRunLaunch
	VersionRunReturn
	VersionRunReplace
	VersionRunRefuse
	VersionRunStop
)

const (
	RunExistsCode   = "run_exists"
	PoolFullCode    = "pool_full"
	TreeMissingCode = "tree_missing"
)

type VersionRunDecision struct {
	Action VersionRunAction
	RunID  string
	Code   string
	Full   []VersionRunPool
}

// DecideVersionRun answers from this Mate's records (newest first) and one
// occupancy read per requested pool. It makes no reservation or release.
func DecideVersionRun(req VersionRunRequest, records []VersionRunRecord, pools []VersionRunPool) VersionRunDecision {
	if req.StopID != "" || req.StopOrigin != "" {
		return decideVersionRunStop(req, records)
	}
	var active string
	for _, rec := range records {
		if rec.Request == req.Request {
			if rec.Run.Person != req.Person {
				return VersionRunDecision{Action: VersionRunRefuse, Code: platform.ErrInvalidUsage}
			}
			return VersionRunDecision{Action: VersionRunReturn, RunID: rec.Run.ID}
		}
		if rec.Run.Person == req.Person && versionRunActive(rec.Run) {
			active = rec.Run.ID
		}
	}
	if active != "" && req.Replace != active {
		return VersionRunDecision{Action: VersionRunRefuse, Code: RunExistsCode, RunID: active}
	}
	if full := versionRunFullPools(pools, active); len(full) > 0 {
		return VersionRunDecision{Action: VersionRunRefuse, Code: PoolFullCode, Full: full}
	}
	if active != "" {
		return VersionRunDecision{Action: VersionRunReplace, RunID: active}
	}
	return VersionRunDecision{Action: VersionRunLaunch}
}

func versionRunFullPools(pools []VersionRunPool, replace string) []VersionRunPool {
	var full []VersionRunPool
	for _, pool := range pools {
		occupied := len(pool.Holders)
		for _, holder := range pool.Holders {
			if replace != "" && holder.RunID == replace {
				occupied--
			}
		}
		if occupied >= pool.Capacity {
			full = append(full, pool)
		}
	}
	return full
}

func decideVersionRunStop(req VersionRunRequest, records []VersionRunRecord) VersionRunDecision {
	var ended string
	for _, rec := range records {
		if req.StopID != "" && req.StopID != rec.Run.ID || req.StopOrigin != "" && req.StopOrigin != rec.Run.Origin {
			continue
		}
		if versionRunActive(rec.Run) || len(rec.Places) > 0 {
			return VersionRunDecision{Action: VersionRunStop, RunID: rec.Run.ID}
		}
		if ended == "" {
			ended = rec.Run.ID
		}
	}
	if ended != "" {
		return VersionRunDecision{Action: VersionRunReturn, RunID: ended}
	}
	return VersionRunDecision{Action: VersionRunNoMatch}
}
