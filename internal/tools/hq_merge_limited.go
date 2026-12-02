package tools

import (
	"fmt"

	"github.com/zeropsio/zcp/internal/hq"
)

// mergeLimitedRule is the application’s rule for who merges and releases.
const mergeLimitedRule = `Only eligible people can Merge an accepted change or approve a release in this application. Follow the controls Mate offers them.`

type mergeGuidance struct {
	limited, known bool
	standing       string
}

func mergeGuidanceOf(read hq.MateRead) mergeGuidance {
	limited, known := read.MergeLimited()
	standing := read.Standing()
	if !known {
		standing = fmt.Sprintf("Who can merge or release is unknown (%v).", read.FactError("mergeLimited"))
	}
	return mergeGuidance{limited: limited, known: known, standing: standing}
}

func (g mergeGuidance) who() string {
	switch {
	case !g.known:
		return "someone with merge access"
	case g.limited:
		return "someone who merges here"
	default:
		return "the person"
	}
}

func (g mergeGuidance) note() string {
	line := g.standing
	if g.known && g.limited {
		line = joinNext(mergeLimitedRule, line)
	}
	if line != "" {
		return " " + line
	}
	return ""
}
