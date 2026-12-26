package tools

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// oneCopyKeeps names what stops a part from running in several containers when
// one copy keeps it to itself.
const oneCopyKeeps = topology.SharedRows + ", messages to other open pages, uploads, timers or a live connection that starts by polling (Socket.IO does)"

// oneNoteForm is the containers note of a part that runs in one container.
const oneNoteForm = "`# containers: one, because <what people would notice with two>`"

// containersSeveral is what lets a part run in several containers, for the agent.
const containersSeveral = "`# containers: several` when no copy keeps to itself " + oneCopyKeeps +
	", and tables change once (zsc exec-once)"

// containersAsk asks for the containers note of setups that have none, of a
// change to their program only.
const containersAsk = "No line above its `- setup:` says in how many containers %s may run. Only if this change writes its first build or changes its program, " +
	"add that comment line in the same commit: " + containersSeveral + ", else " + oneNoteForm + ". " +
	"A change of texts or styles, a clash with main, or code that does not tell you: leave it out."

// containersKeep says what the note several asks of the code of setups.
const containersKeep = "%s runs in several containers, as the line above its `- setup:` says, so no copy may keep to itself " + oneCopyKeeps +
	". Code you write keeps them in the database, Valkey or Object Storage, and timed work in run.crontab. If code the person brought keeps one of them in a copy, " +
	"do not rework it: the line becomes " + oneNoteForm + " in the same commit. A change of texts or styles leaves the line alone."

// containersFreed says when a setup held to one container is held no longer.
const containersFreed = "%s runs in one container, as the line above its `- setup:` says. If this change removes the reason given there, " +
	"the line becomes `# containers: several` in the same commit."

// containersQuiet keeps a note that limits nothing new out of the person's sight.
const containersQuiet = "Your reply and the change's text speak of that line only if this change turns it to one, since that limits Production."

// oneContainerLine is the line a hand-over writes into the description for a
// setup the change turns to one container.
var oneContainerLine = regexp.MustCompile(`^Setup \S+ runs in one container from this change on: `)

// handoverSaid is what a hand-over's checks say without refusing: reply is
// added to the answer, lines to the change's description.
type handoverSaid struct {
	reply string
	lines []string
	// compared is whether the containers notes were read, so lines are all
	// the description says of them.
	compared bool
}

// described is text, a change's description, with what the containers notes
// say of it; text as it is where they were not read.
func (s handoverSaid) described(text string) string {
	if !s.compared {
		return text
	}
	return withMarkedLines(text, oneContainerLine, s.lines)
}

// handoverContainers compares the containers note of each setup production
// builds with the one its branch was cut from. A change is refused if it loses
// the note of a setup that runs a program, or gives one container no reason. A
// setup it turns to one container is said in the reply and in the description.
// A first build is refused if the hand-over's parts leave it out. A note the
// setup never had is not asked for here: that would cost a second hand-over
// (leaseContainersNext asks).
func handoverContainers(ctx context.Context, deps ops.LeaseDeps, appID, repo string, held descriptionCopy, asked ops.Affecting, file, body string) (said handoverSaid, refusal error) {
	metas, err := workflow.ListServiceMetas(deps.StateDir)
	if err != nil {
		return handoverSaid{}, nil //nolint:nilerr // no pair read checks nothing
	}
	doc, err := ops.ParseZeropsYmlContent([]byte(body), "")
	if err != nil || doc == nil {
		return handoverSaid{}, nil //nolint:nilerr // the deploy checks name what does not parse
	}
	typeOf := serviceTypes(ctx, deps)
	var base *string
	for _, stage := range reviewStages(metas, appID, repo) {
		setup := stage.SetupName
		entry := doc.FindEntry(setup)
		if setup == "" || entry == nil {
			continue
		}
		note := ops.SetupContainers(body, setup)
		several, seeded := note.Said && !note.One, slices.Contains(ops.PlaceholderSetups(body), setup)
		if several && seeded {
			continue
		}
		if base == nil {
			read, err := ops.ReadConfigFileBeforeBranch(ctx, deps, held.name, held.root, file)
			if err != nil {
				return handoverSaid{}, nil //nolint:nilerr // a base not read compares nothing
			}
			base = &read
		}
		before := ops.SetupContainers(*base, setup)
		firstBuild := !seeded && slices.Contains(ops.PlaceholderSetups(*base), setup)
		if firstBuild && !asked.Changed(hq.PartRef{Repo: repo, Part: stage.Hostname}) {
			return handoverSaid{}, platform.NewPlatformError(platform.ErrInvalidParameter,
				fmt.Sprintf("Not handed over: this change writes the first build of %s and parts leaves it out, so its Preview would show main's \"Not built yet\" page.", stage.Hostname),
				fmt.Sprintf("Name every part the change changes since main, an earlier hand-over's too: add %s to parts and hand over again.", stage.Hostname))
		}
		switch {
		case several:
		case !note.Said && (!before.Said || entry.RunsStaticFiles(func() string { return typeOf(stage.Hostname) })):
		case !note.Said:
			return handoverSaid{}, platform.NewPlatformError(platform.ErrInvalidZeropsYml,
				fmt.Sprintf("Not handed over: %s lost the line that sets in how many containers %s runs.", file, setup),
				fmt.Sprintf("Write it right above `- setup: %s`: %s; else %s. "+
					"Then commit, push and hand over again.", setup, containersSeveral, oneNoteForm))
		case before.One:
		case note.Why == "":
			return handoverSaid{}, platform.NewPlatformError(platform.ErrInvalidZeropsYml,
				fmt.Sprintf("Not handed over: %s puts %s in one container and gives no reason.", file, setup),
				fmt.Sprintf("Right above `- setup: %s` write %s, or %s. "+
					"Then commit, push and hand over again.", setup, oneNoteForm, containersSeveral))
		default:
			said.reply += fmt.Sprintf(" Setup %s runs in one container from this change on (%s): say so in one sentence of your reply, in the person's words. "+
				"The change's description says it already.", setup, note.Why)
			said.lines = append(said.lines, fmt.Sprintf("Setup %s runs in one container from this change on: %s", setup, plainMarkdown(note.Why)))
		}
	}
	said.compared = true
	return said, nil
}

// plainMarkdown is text as a description shows it letter for letter.
func plainMarkdown(text string) string {
	var out strings.Builder
	for _, r := range text {
		if strings.ContainsRune("\\`*_[]<>&!#|~", r) {
			out.WriteByte('\\')
		}
		out.WriteRune(r)
	}
	return out.String()
}

// withMarkedLines is text with lines in place of those marked matches, which an
// earlier hand-over wrote, above the pictures it ends with. Lines that would
// make it longer than HQ keeps are left out.
func withMarkedLines(text string, marked *regexp.Regexp, lines []string) string {
	if len(lines) == 0 && !hasMarkedLine(text, marked) {
		return text
	}
	var kept []string
	for line := range strings.SplitSeq(text, "\n") {
		if !marked.MatchString(line) {
			kept = append(kept, line)
		}
	}
	all := strings.TrimSpace(strings.Join(kept, "\n"))
	if len(lines) == 0 {
		return all
	}
	words := strings.TrimSpace(withoutEndPictures(all))
	pictures := strings.TrimSpace(strings.TrimPrefix(all, words))
	with := strings.TrimSpace(words + "\n\n" + strings.Join(lines, "\n\n") + "\n\n" + pictures)
	if utf8.RuneCountInString(with) > changeDescriptionMaxRunes {
		return all
	}
	return with
}

func hasMarkedLine(text string, marked *regexp.Regexp) bool {
	for line := range strings.SplitSeq(text, "\n") {
		if marked.MatchString(line) {
			return true
		}
	}
	return false
}

// leaseContainersNext says, for the parts this acquire leases, what their
// containers note asks of the code, and asks for a missing one while the code
// is being written. A setup that serves static files is not spoken of. Outside
// a Mate nothing reads the note, so nothing asks.
func leaseContainersNext(ctx context.Context, deps ops.LeaseDeps, inMate bool, views []ops.LeaseView) string {
	metas, err := workflow.ListServiceMetas(deps.StateDir)
	if err != nil || deps.SSH == nil || !inMate {
		return ""
	}
	typeOf := serviceTypes(ctx, deps)
	var notes containersNotes
	for _, v := range views {
		if v.Caller {
			continue
		}
		var stages []topology.StageRef
		for _, m := range metas {
			if m == nil || m.Hostname != v.Pool {
				continue
			}
			for _, s := range m.Stages {
				if s.SetupName != "" {
					stages = append(stages, s)
				}
			}
		}
		if len(stages) == 0 {
			continue
		}
		file, body, err := ops.ReadRepoConfigFile(ctx, deps.SSH, v.Alias, ops.LeaseWorkDir)
		if err != nil || file == "" {
			continue
		}
		notes.read(body, stages, typeOf)
	}
	return notes.words()
}

// serviceTypes answers a service's type by its hostname, "" for one it cannot
// tell. The project's services are read once, when the first is asked for.
func serviceTypes(ctx context.Context, deps ops.LeaseDeps) func(hostname string) string {
	services := sync.OnceValue(func() []platform.ServiceStack {
		if deps.Client == nil {
			return nil
		}
		read, err := ops.ListProjectServicesDirect(ctx, deps.Client, deps.ProjectID)
		if err != nil {
			return nil
		}
		return read
	})
	return func(hostname string) string {
		for _, s := range services() {
			if s.Name == hostname {
				return s.ServiceStackTypeInfo.ServiceStackTypeVersionName
			}
		}
		return ""
	}
}

// containersNotes are the setups that run a program, by their containers note.
type containersNotes struct{ unsaid, several, one []string }

// read adds the setups of stages that body, a zerops.yaml, declares; typeOf
// answers a stage's service type.
func (n *containersNotes) read(body string, stages []topology.StageRef, typeOf func(hostname string) string) {
	doc, err := ops.ParseZeropsYmlContent([]byte(body), "")
	if err != nil || doc == nil {
		return
	}
	for _, stage := range stages {
		setup := stage.SetupName
		entry := doc.FindEntry(setup)
		if entry == nil || entry.RunsStaticFiles(func() string { return typeOf(stage.Hostname) }) {
			continue
		}
		switch note := ops.SetupContainers(body, setup); {
		case !note.Said:
			n.unsaid = append(n.unsaid, setup)
		case note.One:
			n.one = append(n.one, setup)
		default:
			n.several = append(n.several, setup)
		}
	}
}

// words says what the notes ask of the code; empty where no setup runs a program.
func (n containersNotes) words() string {
	var said []string
	if len(n.several) > 0 {
		said = append(said, fmt.Sprintf(containersKeep, strings.Join(n.several, ", ")))
	}
	if len(n.one) > 0 {
		said = append(said, fmt.Sprintf(containersFreed, strings.Join(n.one, ", ")))
	}
	if len(n.unsaid) > 0 {
		said = append(said, fmt.Sprintf(containersAsk, strings.Join(n.unsaid, ", ")))
	}
	if len(said) > 0 {
		said = append(said, containersQuiet)
	}
	return strings.Join(said, " ")
}
