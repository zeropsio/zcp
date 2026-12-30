package workflow

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/topology"
)

// PooledBirth is what a Mate's pooled plan's birth learned of the person's
// code, kept with the plan because the first message about the code is said
// from it: at the closing for parts main runs, at the handover for parts that
// ride on a Draft. nil on every other plan and on one an older zcp recorded.
type PooledBirth struct {
	// Stages are the stages of the plan's parts in the plan's order; empty
	// where the parts ride on a Draft.
	Stages []PooledStage `json:"stages,omitempty"`
	// OnGitHub is whether the person keeps the repository's code on GitHub.
	OnGitHub      bool `json:"onGitHub,omitempty"`
	GitHubStopped bool `json:"githubStopped,omitempty"`
	// Draft is the number of the Draft the parts ride on; 0 for none.
	Draft int `json:"draft,omitempty"`
	// MainEmpty is whether that Draft was cut from a main holding no code.
	MainEmpty bool `json:"mainEmpty,omitempty"`
	// Trunk is the repository's own name for its main branch, "" for "main".
	Trunk string `json:"trunk,omitempty"`
}

// PooledStage is one stage of a pooled plan's part once the birth ended.
type PooledStage struct {
	Hostname string `json:"hostname"`
	// Part is the part's name, its setup in the zerops file.
	Part  string     `json:"part"`
	Shows StageShows `json:"shows,omitempty"`
	// Cause is why a stage that shows nothing of main does not run.
	Cause string `json:"cause,omitempty"`
}

// StageShows is what a stage's address shows once its birth ended; "" for a
// stage that runs nothing of main's as it is.
type StageShows string

const (
	// StageShowsMain is a stage running the code main holds now.
	StageShowsMain StageShows = "main"
	// StageShowsPlaceholder is a stage whose setup in main is still the pool
	// template's page saying the part is not built yet.
	StageShowsPlaceholder StageShows = "placeholder"
)

// BirthDraft is the Draft a pooled pair was born on, kept with the pair so
// the Draft's handover, in any later session, knows its first message.
type BirthDraft struct {
	Number        int  `json:"number"`
	MainEmpty     bool `json:"mainEmpty,omitempty"`
	OnGitHub      bool `json:"onGitHub,omitempty"`
	GitHubStopped bool `json:"githubStopped,omitempty"`
	// Pageless is a Draft whose every part is internal-only: no address is
	// promised for it.
	Pageless bool `json:"pageless,omitempty"`
	// Closed are the parts born with no public address.
	Closed []string `json:"closed,omitempty"`
	// Trunk is PooledBirth.Trunk.
	Trunk string `json:"trunk,omitempty"`
}

// birthDraft is the Draft plan's parts were born on; nil for none.
func (p *ServicePlan) birthDraft() *BirthDraft {
	if p == nil || p.Birth == nil || p.Birth.Draft == 0 {
		return nil
	}
	pageless := len(p.Targets) > 0 && !slices.ContainsFunc(p.Targets, func(t BootstrapTarget) bool {
		return t.Runtime.PublicAccess != string(topology.PublicAccessNone)
	})
	return &BirthDraft{Number: p.Birth.Draft, MainEmpty: p.Birth.MainEmpty, OnGitHub: p.Birth.OnGitHub, GitHubStopped: p.Birth.GitHubStopped, Pageless: pageless, Closed: p.closedParts(), Trunk: p.Birth.Trunk}
}

// closedParts are the plan's parts it gives no public address.
func (p *ServicePlan) closedParts() []string {
	var closed []string
	for _, t := range p.Targets {
		if t.Runtime.PublicAccess != string(topology.PublicAccessNone) {
			continue
		}
		part := t.Runtime.DevHostname
		if _, name, ok := StageOfPool(part); ok {
			part = name
		}
		closed = append(closed, part)
	}
	return closed
}

// closedWords tell the person which parts nobody outside can open, so a part
// something of theirs calls is not found closed by its failing; "" for none.
func closedWords(closed []string) string {
	if len(closed) == 0 {
		return ""
	}
	quoted := make([]string, len(closed))
	for i, part := range closed {
		quoted[i] = "`" + part + "`"
	}
	has, it := "has", "it"
	if len(closed) > 1 {
		has, it = "have", "them"
	}
	return " " + andList(quoted) + " " + has + " no public address, so nobody outside the app can open " + it + ". If something else should, tell me and I give " + it + " one."
}

// BornOnDraft is the birth of a pair of this Mate on Draft number; nil when
// none was born on it, or when the records do not read, which leaves the
// Draft its ordinary words.
func BornOnDraft(stateDir string, number int) *BirthDraft {
	metas, err := ListServiceMetas(stateDir)
	if err != nil {
		return nil
	}
	for _, m := range metas {
		if m.BornOnDraft != nil && m.BornOnDraft.Number == number {
			return m.BornOnDraft
		}
	}
	return nil
}

const (
	GitHubStoppedWords = "The GitHub connection has stopped. Merging waits until someone restores it in Mate."
	defaultTrunk       = "main"
	nothingToApprove   = "The code is as it was, so there is nothing to approve."
	emptyPlaceWords    = "The place for your app is ready, and there is nothing in it yet. Send me the code's address, or tell me what to build in it."
	nextIsADraft       = "When you want something in the code changed, I prepare it as a Draft and you look at it first."
)

// TrunkName is the repository's own name for its main branch.
func (d BirthDraft) TrunkName() string { return cmp.Or(d.Trunk, defaultTrunk) }

// trunkName is the plan's repository's own name for its main branch.
func (p *ServicePlan) trunkName() string {
	if p.Birth == nil {
		return defaultTrunk
	}
	return cmp.Or(p.Birth.Trunk, defaultTrunk)
}

// FirstWords are the first message about a Draft the person's code was
// brought in on: where it runs, what main holds, what the Draft adds and
// where it runs once it is on main.
func (d BirthDraft) FirstWords() string {
	if d.GitHubStopped {
		first := fmt.Sprintf("Done, it runs in Draft #%d.", d.Number)
		if d.Pageless {
			first += " It has no page to open."
		}
		return first + " " + GitHubStoppedWords + closedWords(d.Closed)
	}
	trunk := d.TrunkName()
	main := "Your code is on " + trunk + " as it was."
	switch {
	case d.MainEmpty:
		main = "The repository was empty, so there is nothing on " + trunk + " yet."
	case d.OnGitHub:
		main = "The " + trunk + " branch of your GitHub repository is as it was."
	}
	first := fmt.Sprintf("Done, it runs in Draft #%d. %s", d.Number, main)
	if !d.MainEmpty {
		first += " The Draft adds the settings it runs with here."
	}
	look, then := "Have a look at it.", ", at a new address that stays and that you can send on."
	if d.Pageless {
		look, then = "It has no page to open.", "."
	}
	if d.OnGitHub {
		look += " It goes to GitHub as a pull request."
	}
	return first + "\n\n" + look + " Once it is on " + trunk + ", it runs from there" + then + closedWords(d.Closed)
}

// servedWords are the message about code main runs as it is, each part at its
// address; addresses maps a stage to it, and a stage without one has no page.
func servedWords(served []PooledStage, addresses map[string]string, closed []string, birth *PooledBirth, trunk string) string {
	var paged, pageless []string
	for _, s := range served {
		if addresses[s.Hostname] == "" {
			pageless = append(pageless, fmt.Sprintf("`%s`, which has no page", s.Part))
			continue
		}
		link := "this one"
		if len(paged) == 0 {
			link = "this address"
		}
		paged = append(paged, fmt.Sprintf("`%s` at [%s](%s)", s.Part, link, addresses[s.Hostname]))
	}
	runs := "Done, it runs."
	switch {
	case len(served) == 1 && len(paged) == 1:
		runs = fmt.Sprintf("Done, it runs at [this address](%s).", addresses[served[0].Hostname])
	case len(served) == 1:
		runs = "Done, it runs. It has no page to open."
	case len(served) > 1:
		runs = "Done, it runs: " + andList(append(paged, pageless...)) + "."
	}
	if birth.GitHubStopped {
		return runs + closedWords(closed) + "\n\n" + GitHubStoppedWords
	}
	where := "It is on " + trunk + " now."
	if birth.OnGitHub {
		where = "It is on " + trunk + " in your GitHub repository."
	}
	var second []string
	switch len(paged) {
	case 0:
	case 1:
		second = append(second, "The address stays, and anyone you send it to can open it.")
	default:
		second = append(second, "The addresses stay, and anyone you send them to can open them.")
	}
	if birth.OnGitHub {
		second = append(second, "What you add to "+trunk+" on GitHub builds here by itself.")
	}
	second = append(second, nextIsADraft)
	return runs + " " + where + " " + nothingToApprove + closedWords(closed) + "\n\n" + strings.Join(second, " ")
}

// andList joins items as a sentence lists them.
func andList(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	case 2:
		return items[0] + " and " + items[1]
	}
	return strings.Join(items[:len(items)-1], ", ") + ", and " + items[len(items)-1]
}

// Quoted is text as a Markdown quote: the message the agent writes, apart
// from what the answer tells the agent.
func Quoted(text string) string {
	return "> " + strings.ReplaceAll(strings.ReplaceAll(text, "\n", "\n> "), "\n> \n", "\n>\n")
}

// personWordsRules close every message a tool words for the person, with
// trunk as its code's main branch.
func personWordsRules(trunk string) string {
	return "Write it in the person's language, in natural words of that language, with \"Draft\" and \"" + trunk + "\" kept as they are. Add at most one sentence of your own, and only when they need it to try the app. Name no hostname, pool, stage, lease, branch, release or production, and nothing of what an HQ report after this message says (a recipe, its environments, a change it proposes there): that is Mate's own work. Only where they asked for a service by name, or to have it deployed, say in one sentence what it is called here and that it runs there once they accept and merge the Draft."
}

// draftClosing is the closing of a plan whose parts ride on a Draft. The
// person's code brought in on it is not theirs to see before its handover, and
// an agent that changed nothing itself takes the Draft for empty: the closing
// says the settings are the change and names each step to the handover.
func draftClosing(plan *ServicePlan) string {
	notForThem := "None of these addresses is for the person: their code comes to them in the Draft, and its handover (`zerops_workflow action=\"describe-change\" handover=true`) says what to tell them."
	trunk := plan.trunkName()
	stageBuild := " The stage of " + trunk + " runs each part by its stage setup in `zerops.yaml`: where that still builds Mate's \"Not built yet\" page, write the part's own build, files, port and start there and keep `cache: true` in its build, or " + trunk + " shows that page in place of their app."
	born := plan.birthDraft()
	if plan.Birth != nil && plan.Birth.GitHubStopped {
		notForThem += " " + GitHubStoppedWords
	}
	if born == nil {
		return notForThem
	}
	if born.MainEmpty {
		return notForThem + " There is no code on " + trunk + " yet, so write what they asked for on that branch first." + stageBuild
	}
	return fmt.Sprintf("%s The settings zcp wrote on the branch are Draft #%d's change, so hand it over in this turn even when you change nothing yourself: take the lease above, start the app's server in it and see the app on its page (a part without a page: in its log), then hand the Draft over.%s Until its answer gives you the words, write nothing to the person and do not end your turn.", notForThem, born.Number, stageBuild)
}

// PooledCloseFirst stands in for the closing while the plan's close step is
// open: words that end the turn there would leave the bootstrap unfinished.
const PooledCloseFirst = "Complete the close step first (`zerops_workflow action=\"complete\" step=\"close\"`): its answer says what to do and what to tell the person. Tell them nothing before it."

// PooledClosing is what a Mate's agent does and says once a pooled plan is
// closed, from what the birth found: the message for code main runs, no
// address where none of the person's code runs yet, and nothing for a Draft,
// whose handover words it. unresolved are the stages open to the internet
// whose address did not read.
func PooledClosing(plan *ServicePlan, urls []RuntimeURL, unresolved []string) string {
	if plan.Draft != "" {
		return draftClosing(plan)
	}
	var served, waiting []PooledStage
	stopped := ""
	placeholder := false
	trunk := plan.trunkName()
	if plan.Birth != nil {
		if plan.Birth.GitHubStopped {
			stopped = " " + GitHubStoppedWords
		}
		for _, s := range plan.Birth.Stages {
			switch s.Shows {
			case StageShowsMain:
				served = append(served, s)
			case StageShowsPlaceholder:
				placeholder = true
			default:
				waiting = append(waiting, s)
			}
		}
	}
	addresses := make(map[string]string, len(urls))
	for _, u := range urls {
		addresses[u.Hostname] = u.URL
	}
	var open, unread []string
	for _, s := range served {
		if addresses[s.Hostname] != "" {
			open = append(open, addresses[s.Hostname])
		} else if slices.Contains(unresolved, s.Hostname) {
			unread = append(unread, s.Hostname)
			addresses[s.Hostname] = "<the address of " + s.Hostname + ">"
		}
	}
	not := make([]string, 0, len(waiting))
	for _, s := range waiting {
		cause := s.Cause
		if cause == "" {
			cause = "its cause is not known, read its logs"
		}
		not = append(not, fmt.Sprintf("`%s` (%s)", s.Part, strings.TrimSuffix(cause, ".")))
	}

	switch {
	case len(served) == 0 && len(waiting) > 0:
		return "The person's code is on " + trunk + " and does not run yet: " + andList(not) + ". Give them no address and never say it runs. Read the cause, tell them in one short message what it lacks, and that you are adding it in a Draft and will tell them when it runs, for example:\n\n" +
			Quoted("The code is on "+trunk+", but it does not run yet: it needs a database. I am adding one in a Draft and will tell you when it runs."+stopped) +
			"\n\n" + personWordsRules(trunk) + " Then go on in this turn: the fix goes on a lease's branch, and its Draft's handover says what to tell them."
	case len(served) == 0 && placeholder:
		return "The code on " + trunk + " is only the setup Mate wrote: each stage shows a page saying its part is not built yet, and none of the person's code runs. Give them no address and never say it runs. When they asked for an app, go on in this turn: write it on a lease's branch, and its Draft's handover says what to tell them. In a plain Vite app write each route's page as an `import()`, in React `lazy(() => import(\"./pages/X\"))`, never a static import: a dev page that requests hundreds of files sometimes stays blank. When they asked only for a place for one, this is your whole message, with what they said comes next in its second sentence:\n\n" +
			Quoted(emptyPlaceWords+stopped) + "\n\n" + personWordsRules(trunk) + " Then end your turn."
	case len(served) == 0:
		return "No stage is known to run the person's code: give them no address and never say it runs before you opened it and saw it. `zerops_discover` names each stage's state." + stopped
	}

	servedClosed := slices.DeleteFunc(plan.closedParts(), func(part string) bool {
		return !slices.ContainsFunc(served, func(s PooledStage) bool { return s.Part == part })
	})
	var sb strings.Builder
	if len(unread) > 0 {
		fmt.Fprintf(&sb, "Read the address of %s first: it is not listed below yet (`zerops_discover`). ", andList(unread))
	}
	if len(open) > 0 {
		fmt.Fprintf(&sb, "Open %s. Once it shows the app, this is", andList(open))
	} else {
		sb.WriteString("This is")
	}
	sb.WriteString(" your whole message to the person:\n\n" + Quoted(servedWords(served, addresses, servedClosed, plan.Birth, trunk)) + "\n\n" + personWordsRules(trunk))
	if len(waiting) > 0 {
		fmt.Fprintf(&sb, " Between its two paragraphs say in one sentence what does not run yet and why, and that you are fixing it in a Draft: %s. Then fix it in this turn on a lease's branch.", andList(not))
	}
	if placeholder {
		sb.WriteString(" A part whose stage still shows Mate's page (no code of its own on " + trunk + ") is not in it: write that part on a lease's branch.")
	}
	if len(waiting) == 0 && !placeholder {
		sb.WriteString(" Then end your turn, unless their task asked for a change too: that goes on a lease's branch now, and its Draft's handover says what to tell them.")
	}
	sb.WriteString(" When the address does not show the app, never say it runs: find why and fix it on a lease's branch, as a Draft.")
	return sb.String()
}
