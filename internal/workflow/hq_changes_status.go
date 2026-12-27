package workflow

import (
	"fmt"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
)

// HQRepoChanges is one repository's changes as status names them, in one
// line: each change the ledger keeps there, each branch zcp's leases hold
// there with no open change, and each branch waiting to open past HQ's open
// limit (HQWaitingOpen).
type HQRepoChanges struct {
	Repo     string          `json:"repo"`
	Changes  []HQChangeLine  `json:"changes"`
	Branches []HQBranchLine  `json:"branches"`
	Waiting  []HQWaitingLine `json:"waiting,omitempty"`
}

// HQWaitingLine is a branch waiting to open, by its title.
type HQWaitingLine struct {
	Branch string `json:"branch"`
	Title  string `json:"title"`
}

// Words say what waits and the Mate's two ways on: open it once a slot is
// free, or let it go.
func (w HQWaitingLine) Words() string {
	return fmt.Sprintf(`branch %s waits to open (%q): HQ's open limit was full; open-change branch=%q title=%q once a draft closes or merges, or close-change branch=%q to let it go`,
		w.Branch, w.Title, w.Branch, w.Title, w.Branch)
}

// HQChangeLine is one change: its number and branch, the repositories it
// touches when several, its standing (ready or
// draft, behind main, conflicting; an old one's age), and the leases on its
// branch, by alias. Merged is a change HQ merged since zcp last told it: its
// leases hold merged work. LandedWith is, on a change HQ closed because
// another change's landing carried all of it to main, that change's number:
// its work is on main as a merged one's is; 0 otherwise.
type HQChangeLine struct {
	Number int    `json:"number"`
	Branch string `json:"branch"`
	// Repos are the repositories the change touches where it touches
	// several; absent for one, which is its line's repository.
	Repos      []string `json:"repos,omitempty"`
	Labels     []string `json:"labels"`
	Leases     []string `json:"leases"`
	Merged     bool     `json:"merged"`
	LandedWith int      `json:"landedWith,omitempty"`
	// Open is the owner's last-known standing; it is not part of tool output.
	Open bool `json:"-"`
}

// ChangeStandingLabels renders the two sides of HQ's standing independently,
// then next, HQ's one next move on the change, in the words of NextWords. A
// branch that diverged on GitHub carries none: HQ's wait for GitHub ends only
// once the Mate takes those commits in, which its step (ChangeStep) says.
func ChangeStandingLabels(standing hq.ChangeStanding, version int, checks string, next *hq.ChangeNext, authorID *string) []string {
	var labels []string
	if standing.Draft != nil {
		labels = append(labels, changeStandingLabel("draft", standing.Draft, ""))
	}
	if version > 0 {
		labels = append(labels, fmt.Sprintf("accepted version %d", version))
	}
	if standing.Change != nil {
		labels = append(labels, changeStandingLabel("change", standing.Change, checks))
	}
	if side := standing.Change; side != nil && side.Kind == hq.StandingSending && side.Reason == hq.StandingDiverged {
		return labels
	}
	if words := NextWords(next, authorID); words != "" {
		labels = append(labels, words)
	}
	return labels
}

func changeStandingLabel(subject string, side *hq.StandingSide, checks string) string {
	var details []string
	for _, detail := range []string{side.Reason, side.Wait, side.RetryAt, side.Note} {
		if detail != "" {
			details = append(details, detail)
		}
	}
	for _, note := range side.Notes {
		if note == "checks state" && checks != "" {
			note += " (" + checks + ")"
		}
		details = append(details, note)
	}
	kind := side.Kind
	switch kind {
	case "rebuild-failed":
		kind = "Preview rebuild failed"
	case "github-wait":
		kind = "waiting for GitHub"
	case "newer-work":
		kind = "with a newer draft"
	}
	label := subject + " " + kind
	if len(details) > 0 {
		label += " (" + strings.Join(details, ", ") + ")"
	}
	return label
}

// Across names the repositories the change touches where it touches
// several — " across app + api" — and nothing for one.
func (c HQChangeLine) Across() string {
	if len(c.Repos) < 2 {
		return ""
	}
	return " across " + strings.Join(c.Repos, " + ")
}

// Landing is how the change's work reached main, in the words a person reads
// — "merged", or "merged as part of #N" for one another change's landing
// carried; "" while it has not.
func (c HQChangeLine) Landing() string {
	switch {
	case c.LandedWith > 0:
		return fmt.Sprintf("merged as part of #%d", c.LandedWith)
	case c.Merged:
		return "merged"
	}
	return ""
}

// HQBranchLine is a branch leases hold with no open change of the Mate's.
type HQBranchLine struct {
	Branch string   `json:"branch"`
	Leases []string `json:"leases"`
	// Standing says what became of the branch's last change, "no change yet"
	// for one that never had any; "" while HQ has not answered.
	Standing string `json:"standing,omitempty"`
}

// renderHQChanges is status's Changes section: one line per repository,
// skipped when the Mate keeps no change and leases no branch in HQ, labelled
// by whether the Mate has heard a state.
func renderHQChanges(b *strings.Builder, env StateEnvelope) {
	if env.HQStateStanding != "" {
		fmt.Fprintln(b, env.HQStateStanding)
	}
	if len(env.HQChanges) == 0 {
		return
	}
	if env.HQChangesAsLastRead {
		fmt.Fprintln(b, "Changes (zcp's records):")
	} else {
		fmt.Fprintln(b, "Changes (as HQ last sent it):")
	}
	for _, repo := range env.HQChanges {
		items := make([]string, 0, len(repo.Changes)+len(repo.Branches)+len(repo.Waiting))
		for _, c := range repo.Changes {
			item := fmt.Sprintf("#%d %s", c.Number, c.Branch)
			if c.Branch == "" {
				item = fmt.Sprintf("#%d", c.Number)
			}
			item += c.Across()
			if len(c.Labels) > 0 {
				item += " (" + strings.Join(c.Labels, " · ") + ")"
			}
			if landing := c.Landing(); landing != "" {
				items = append(items, item+landedWords(landing, c.Leases))
				continue
			}
			if len(c.Leases) > 0 {
				item += " — leases " + strings.Join(c.Leases, ", ")
			}
			items = append(items, item)
		}
		for _, br := range repo.Branches {
			item := fmt.Sprintf("branch %s — leases %s", br.Branch, strings.Join(br.Leases, ", "))
			if br.Standing != "" {
				item += ": " + br.Standing
			}
			items = append(items, item)
		}
		for _, w := range repo.Waiting {
			items = append(items, w.Words())
		}
		fmt.Fprintf(b, "  - HQ %s: %s\n", repo.Repo, strings.Join(items, "; "))
	}
}

// landedWords is what the item of a change whose work is on main says after
// its number and branch, by its landing (HQChangeLine.Landing): the leases
// still on its branch hold work main has, to release, and new work starts
// from main.
func landedWords(landing string, leases []string) string {
	if len(leases) == 0 {
		return ": " + landing + " — start new work from main"
	}
	return fmt.Sprintf(" — leases %s: %s — release them, or start new work from main", strings.Join(leases, ", "), landing)
}
