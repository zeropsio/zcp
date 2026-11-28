package tools

import "github.com/zeropsio/zcp/internal/hq"

// mergeLimitedRule is the application’s rule for who merges and releases.
const mergeLimitedRule = `Only eligible people can Merge an accepted change or approve a release in this application. Follow the controls Mate offers them.`

// mergeLimitedNote is the rule after a sentence said in an application that
// limits who merges, "" where nothing is limited.
func mergeLimitedNote(limited bool) string {
	if limited {
		return " " + mergeLimitedRule
	}
	return ""
}

// whoMerges names who merges a change, and releases: the person — or, in an
// application that limits who merges, someone who may there, never promised
// to be the Mate's person.
func whoMerges(limited bool) string {
	if limited {
		return "someone who merges here"
	}
	return "the person"
}

// mergeLimitedHeard reports whether the application HQ holds the Mate in
// limits who merges, as id's link last heard its state; false while no state
// is heard, as from an HQ that limits nothing.
func mergeLimitedHeard(id hq.Identity) bool {
	doc, err := id.ReadMateState()
	if err != nil {
		return false
	}
	state, err := doc.Heard()
	return err == nil && state.MergeLimited
}
