package tools

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/workflow"
)

// containersSeveral is what lets a part run in several containers, for the agent.
const containersSeveral = "`# containers: several` when sign-ins, counters, live messages and uploads are kept in the database, Valkey or Object Storage, " +
	"tables change once (zsc exec-once) and timed jobs run once (run.crontab, or a lock in the database)"

// containersAsk asks for the containers note where a lease of a part whose
// zerops.yaml has none is taken: what to look for, and what each answer does.
const containersAsk = "%s does not say in how many containers %s may run. Zerops goes by that line, so it belongs in this change though nobody asked for it: " +
	"look in the code and write one comment line right above `- setup: %s`: " + containersSeveral + ": its Previews and production then run two or more. " +
	"Else `# containers: one, because <what people would notice with two>`: they then run one, also where production runs more today. " +
	"The line sets the number: scale nothing for it, and do not rework the app for it."

// containersFirstBuild asks, once a setup's real build takes the template's
// place, whether the seeded several is true of the code.
const containersFirstBuild = " This is the first build of %s, and its line in %s said several before there was code. Before you reply, look in the code " +
	"for what one running copy keeps to itself: who is online or in a room, sign-ins, counters, uploads, timers, a live connection that starts by polling " +
	"(Socket.IO does). In code the person brought, write `# containers: one, because <what people would notice with two>` there instead; in code you wrote, " +
	"move it to the database, Valkey or Object Storage. Then commit, push and hand over again. Found nothing: the line stays."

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
	return withContainerLines(text, s.lines)
}

// handoverContainers compares the containers note of each setup production
// builds with the one its branch was cut from. A note the change lost is
// refused, so an app born with one keeps it, and so is one container without a
// reason; a setup the change turns to one container is said in the reply and in
// the description. The first build in place of the template's asks whether its
// several is true, and is refused where the hand-over's parts leave it out.
// A setup main says nothing of is asked about
// again, and hands over.
func handoverContainers(ctx context.Context, deps ops.LeaseDeps, appID, repo string, held descriptionCopy, asked ops.Affecting, file, body string) (said handoverSaid, refusal error) {
	metas, err := workflow.ListServiceMetas(deps.StateDir)
	if err != nil {
		return handoverSaid{}, nil //nolint:nilerr // no pair read checks nothing
	}
	doc, err := ops.ParseZeropsYmlContent([]byte(body), "")
	if err != nil || doc == nil {
		return handoverSaid{}, nil //nolint:nilerr // the deploy checks name what does not parse
	}
	var base *string
	for _, stage := range reviewStages(metas, appID, repo) {
		setup := stage.SetupName
		if setup == "" || doc.FindEntry(setup) == nil {
			continue
		}
		note := ops.SetupContainers(body, setup)
		several := note.Said && !note.One
		if several && slices.Contains(ops.PlaceholderSetups(body), setup) {
			continue
		}
		if base == nil {
			out, err := deps.SSH.ExecSSH(ctx, held.name, baseFileCommand(held.root, file))
			if err != nil {
				return handoverSaid{}, nil //nolint:nilerr // a base not read compares nothing; the lease asks for the note
			}
			read := string(out)
			base = &read
		}
		before := ops.SetupContainers(*base, setup)
		switch {
		case several:
			if slices.Contains(ops.PlaceholderSetups(*base), setup) {
				if !asked.Changed(hq.PartRef{Repo: repo, Part: stage.Hostname}) {
					return handoverSaid{}, platform.NewPlatformError(platform.ErrInvalidParameter,
						fmt.Sprintf("Not handed over: this change writes the first build of %s and parts leaves it out, so its Preview would show main's \"Not built yet\" page.", stage.Hostname),
						fmt.Sprintf("Name every part the change changes since main, an earlier hand-over's too: add %s to parts and hand over again.", stage.Hostname))
				}
				said.reply += fmt.Sprintf(containersFirstBuild, setup, file)
			}
		case !note.Said && before.Said:
			return handoverSaid{}, platform.NewPlatformError(platform.ErrInvalidZeropsYml,
				fmt.Sprintf("Not handed over: %s lost the line that sets in how many containers %s runs.", file, setup),
				fmt.Sprintf("Write it right above `- setup: %s`: %s; else `# containers: one, because <what people would notice with two>`. "+
					"Then commit, push and hand over again.", setup, containersSeveral))
		case !note.Said:
			said.reply += " " + fmt.Sprintf(containersAsk, file, setup, setup) + " Then commit, push and hand over again."
		case before.One:
		case note.Why == "":
			return handoverSaid{}, platform.NewPlatformError(platform.ErrInvalidZeropsYml,
				fmt.Sprintf("Not handed over: %s puts %s in one container and gives no reason.", file, setup),
				fmt.Sprintf("Right above `- setup: %s` write `# containers: one, because <what people would notice with two>`, or %s. "+
					"Then commit, push and hand over again.", setup, containersSeveral))
		default:
			said.reply += fmt.Sprintf(" Setup %s runs in one container from this change on (%s): say so in one sentence of your reply, in the person's words. "+
				"The change's description says it already.", setup, note.Why)
			said.lines = append(said.lines, fmt.Sprintf("Setup %s runs in one container from this change on: %s", setup, plainMarkdown(note.Why)))
		}
	}
	said.compared = true
	return said, nil
}

// baseFileCommand prints file as the commit the checked-out branch was cut
// from main at holds it, nothing where that commit has none.
func baseFileCommand(root, file string) string {
	git := "git -C " + ops.ShellQuote(root)
	return "base=$(" + git + " merge-base HEAD origin/main) || exit 1; " + git + " show \"$base:./\"" + ops.ShellQuote(file) + " 2>/dev/null || true"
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

// withContainerLines is text with lines, the setups this change turns to one
// container, in place of those an earlier hand-over wrote, above the pictures
// it ends with. Lines that would make it longer than HQ keeps are left out.
func withContainerLines(text string, lines []string) string {
	if len(lines) == 0 && !hasContainerLine(text) {
		return text
	}
	var kept []string
	for line := range strings.SplitSeq(text, "\n") {
		if !oneContainerLine.MatchString(line) {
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

func hasContainerLine(text string) bool {
	for line := range strings.SplitSeq(text, "\n") {
		if oneContainerLine.MatchString(line) {
			return true
		}
	}
	return false
}

// leaseContainersNext asks for the containers note of each part a lease of this
// acquire holds whose zerops.yaml has none: an app from before the note, or code
// a person brought.
func leaseContainersNext(ctx context.Context, deps ops.LeaseDeps, views []ops.LeaseView) string {
	metas, err := workflow.ListServiceMetas(deps.StateDir)
	if err != nil || deps.SSH == nil {
		return ""
	}
	var said []string
	for _, v := range views {
		if v.Caller {
			continue
		}
		var setups []string
		for _, m := range metas {
			if m == nil || m.Hostname != v.Pool {
				continue
			}
			for _, s := range m.Stages {
				if s.SetupName != "" {
					setups = append(setups, s.SetupName)
				}
			}
		}
		if len(setups) == 0 {
			continue
		}
		file, body, err := ops.ReadRepoConfigFile(ctx, deps.SSH, v.Alias, ops.LeaseWorkDir)
		if err != nil || file == "" {
			continue
		}
		doc, err := ops.ParseZeropsYmlContent([]byte(body), "")
		if err != nil || doc == nil {
			continue
		}
		for _, setup := range setups {
			if doc.FindEntry(setup) != nil && !ops.SetupContainers(body, setup).Said {
				said = append(said, fmt.Sprintf(containersAsk, file, setup, setup))
			}
		}
	}
	return strings.Join(said, " ")
}
