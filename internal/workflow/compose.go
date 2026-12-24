package workflow

import (
	"sort"
	"strings"
)

// ComposeBodyBudget is the most bytes a status's guidance takes. The rest of
// the 32 KB a tool answer may carry is for what RenderStatus writes around it.
const ComposeBodyBudget = 24 * 1024

// envelopeBlockBaseline is the envelope block of a small project, which the
// headroom above ComposeBodyBudget already holds; the block grows with services.
const envelopeBlockBaseline = 2 * 1024

// GuidanceBudget is ComposeBodyBudget less what env's services add to the rest
// of the answer: their own lines, and the envelope block past a small project's.
func GuidanceBudget(env StateEnvelope) int {
	var lines strings.Builder
	renderServices(&lines, env)
	renderLeases(&lines, env)
	perService := lines.Len() + max(len(AppendEnvelope("", env))-envelopeBlockBaseline, 0)
	return max(ComposeBodyBudget-perService, 0)
}

// ComposeUnderBudget keeps matches within budget bytes: the least important
// atom (highest Priority, then the last id) first becomes its title and first
// paragraph. Priority 0 and references stay whole, and a set that fits is
// returned as it is.
func ComposeUnderBudget(matches []MatchedRender, corpus []KnowledgeAtom, budget int) []MatchedRender {
	total := 0
	for _, m := range matches {
		total += len(m.Body)
	}
	if total <= budget || len(matches) == 0 {
		return matches
	}

	byID := make(map[string]KnowledgeAtom, len(corpus))
	for _, a := range corpus {
		byID[a.ID] = a
	}

	// An atom the corpus does not know stays whole.
	order := make([]int, 0, len(matches))
	for i, m := range matches {
		a, ok := byID[m.AtomID]
		if !ok || a.Reference || a.Priority <= 0 {
			continue
		}
		order = append(order, i)
	}
	sort.SliceStable(order, func(x, y int) bool {
		ax := byID[matches[order[x]].AtomID]
		ay := byID[matches[order[y]].AtomID]
		if ax.Priority != ay.Priority {
			return ax.Priority > ay.Priority
		}
		return matches[order[x]].AtomID > matches[order[y]].AtomID
	})

	out := make([]MatchedRender, len(matches))
	copy(out, matches)
	for _, idx := range order {
		if total <= budget {
			break
		}
		a := byID[out[idx].AtomID]
		// The id header is no prose: it stays in front of the head it is cut from.
		header := atomIDHeader(out[idx].AtomID)
		prose, headed := strings.CutPrefix(out[idx].Body, header)
		newBody := composedHead(a.Title, prose)
		if headed {
			newBody = header + newBody
		}
		if len(newBody) >= len(out[idx].Body) {
			continue // the head is no shorter
		}
		total -= len(out[idx].Body) - len(newBody)
		out[idx].Body = newBody
	}
	return out
}

// composedHead is an atom's title and first paragraph, its values already
// filled in. It names no page to pull: an inline atom has none.
func composedHead(title, body string) string {
	const maxLen = 240
	lever := firstMeaningfulParagraph(body)
	if len(lever) > maxLen {
		lever = strings.TrimSpace(lever[:maxLen]) + "…"
	}
	if title == "" {
		return lever
	}
	if lever == "" {
		return "**" + title + "**"
	}
	return "**" + title + "** — " + lever
}

// firstMeaningfulParagraph returns body's first paragraph on one line, past
// any headings in front of it.
func firstMeaningfulParagraph(body string) string {
	lines := strings.Split(body, "\n")
	var para []string
	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		if t == "" {
			if len(para) > 0 {
				break
			}
			continue
		}
		if len(para) == 0 && strings.HasPrefix(t, "#") {
			continue
		}
		para = append(para, t)
	}
	return strings.Join(para, " ")
}
