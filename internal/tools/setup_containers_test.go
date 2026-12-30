package tools

import (
	"context"
	"errors"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

const (
	severalYAML = "zerops:\n  # containers: several\n  - setup: web\n"
	oneYAML     = "zerops:\n  # containers: one, because rooms live in the app's memory_map.\n  - setup: web\n"
	unsaidYAML  = "zerops:\n  - setup: web\n"
	staticYAML  = unsaidYAML + "    run:\n      base: static\n"
	seededYAML  = severalYAML + "    build:\n      base: nodejs@22\n      deployFiles: .zcp/stage-placeholder/~\n"
	builtYAML   = severalYAML + "    build:\n      base: nodejs@22\n      deployFiles: ./\n"
)

func webPart(t *testing.T) string {
	t.Helper()
	stateDir := t.TempDir()
	if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{
		Hostname: "webpool", Mode: topology.PlanModeStandard, BootstrappedAt: "2026-12-01T00:00:00Z",
		Stages: []topology.StageRef{{Hostname: "webstage", SetupName: "web"}},
		HQ:     &workflow.HQRepoRef{AppID: "app-1", Repo: "web"},
	}); err != nil {
		t.Fatal(err)
	}
	return stateDir
}

// witness: internal/tools/setup_containers.go | (!before.Said || entry.RunsStaticFiles(func() string { return typeOf(stage.Hostname) })): → entry.RunsStaticFiles(func() string { return typeOf(stage.Hostname) }):
// witness: internal/tools/setup_containers.go | (!before.Said || entry.RunsStaticFiles(func() string { return typeOf(stage.Hostname) })) → (!before.Said || typeOf("") != "")
func TestHandover_SCHandover_TheContainersNote_IsKeptAndATurnedOneIsSaid(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, base, body, wantRefuse, wantLine string
	}{
		{name: "kept", base: severalYAML, body: severalYAML},
		{name: "lost", base: severalYAML, body: unsaidYAML, wantRefuse: "lost the line that sets in how many containers web runs"},
		{name: "never said", base: unsaidYAML, body: unsaidYAML},
		{name: "lost by a static page", base: severalYAML, body: staticYAML},
		{name: "turned to one", base: severalYAML, body: oneYAML, wantLine: `Setup web runs in one container from this change on: rooms live in the app's memory\_map.`},
		{name: "first said as one", base: "", body: oneYAML, wantLine: `Setup web runs in one container from this change on: rooms live in the app's memory\_map.`},
		{name: "one before it too", base: oneYAML, body: oneYAML},
		{name: "one without a reason", base: severalYAML, body: strings.Replace(oneYAML, ", because rooms live in the app's memory_map.", "", 1), wantRefuse: "gives no reason"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			said, err := handoverContainers(context.Background(), ops.LeaseDeps{StateDir: webPart(t), SSH: catSSH{tt.base}}, "app-1", "web",
				descriptionCopy{name: "web-1", root: "/var/www"}, ops.Affecting{Touched: []string{"web"}}, "zerops.yaml", tt.body)
			if tt.wantRefuse != "" {
				var pe *platform.PlatformError
				if !errors.As(err, &pe) || !strings.Contains(pe.Message, tt.wantRefuse) || !strings.Contains(pe.Suggestion, "hand over again") {
					t.Fatalf("want a refusal saying %q, got %v", tt.wantRefuse, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("want a hand-over, got %v", err)
			}
			if got := strings.Join(said.lines, "\n"); got != tt.wantLine {
				t.Errorf("the description gets %q, want %q", got, tt.wantLine)
			}
			if told := said.reply != ""; told != (tt.wantLine != "") {
				t.Errorf("the reply says %q", said.reply)
			}
		})
	}
}

// witness: internal/tools/setup_containers.go | firstBuild := !seeded && slices.Contains( → firstBuild := !seeded && !slices.Contains(
// witness: internal/tools/setup_containers.go | if firstBuild && !asked.Changed( → if firstBuild && several && !asked.Changed(
func TestHandover_SCFirstBuild_IsRefusedWhereThePartsLeaveItOut(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, base, body string
		stated           []hq.PartRef
		refused          bool
	}{
		{name: "the first build", base: seededYAML, body: builtYAML},
		{name: "the first build named", base: seededYAML, body: builtYAML, stated: []hq.PartRef{{Repo: "web", Part: "webstage"}}},
		{name: "the first build left out of parts", base: seededYAML, body: builtYAML, stated: []hq.PartRef{{Repo: "web", Part: "apistage"}}, refused: true},
		{name: "a first build in one container left out of parts", base: seededYAML, body: strings.Replace(builtYAML, "several", "one, because the bot connects once.", 1), stated: []hq.PartRef{{Repo: "web", Part: "apistage"}}, refused: true},
		{name: "a later change that leaves it out", base: builtYAML, body: builtYAML, stated: []hq.PartRef{{Repo: "web", Part: "apistage"}}},
		{name: "a later change", base: builtYAML, body: builtYAML},
		{name: "a part not built yet", base: seededYAML, body: seededYAML},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			said, err := handoverContainers(context.Background(), ops.LeaseDeps{StateDir: webPart(t), SSH: catSSH{tt.base}}, "app-1", "web",
				descriptionCopy{name: "web-1", root: "/var/www"}, ops.Affecting{Touched: []string{"web"}, Stated: tt.stated}, "zerops.yaml", tt.body)
			if tt.refused {
				if err == nil || !strings.Contains(err.Error(), "webstage and parts leaves it out") {
					t.Fatalf("want a refusal naming webstage, got %v", err)
				}
				return
			}
			if err != nil || len(said.lines) != 0 || said.reply != "" {
				t.Fatalf("want a hand-over that says nothing of containers, got %q, %q, %v", said.reply, said.lines, err)
			}
		})
	}
}

// witness: internal/tools/setup_containers.go | if !marked.MatchString(line) { → if line != "" {
func TestHandover_SCDescription_ATurnedPartsLine_StandsOnceAboveThePictures(t *testing.T) {
	t.Parallel()
	line := "Setup web runs in one container from this change on: it polls."
	earlier := "Setup web runs in one container from this change on: rooms live in memory."
	for _, tt := range []struct {
		name, text string
		lines      []string
		want       string
	}{
		{name: "added", text: "Adds the bot.", lines: []string{line}, want: "Adds the bot.\n\n" + line},
		{name: "above the pictures", text: "Adds the bot.\n\n![shot](picture:a)", lines: []string{line}, want: "Adds the bot.\n\n" + line + "\n\n![shot](picture:a)"},
		{name: "in place of the earlier one", text: "Adds the bot.\n\n" + earlier, lines: []string{line}, want: "Adds the bot.\n\n" + line},
		{name: "gone when the part runs in several again", text: "Adds the bot.\n\n" + earlier, want: "Adds the bot."},
		{name: "nothing to say", text: "Adds the bot.\n", want: "Adds the bot.\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := withMarkedLines(tt.text, oneContainerLine, tt.lines); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// witness: internal/tools/setup_containers.go | if v.Caller { → if !v.Caller {
// witness: internal/tools/setup_containers.go | deps.SSH == nil || !inMate { → deps.SSH == nil {
// witness: internal/tools/setup_containers.go | entry == nil || entry.RunsStaticFiles(func() string { return typeOf(stage.Hostname) }) → entry == nil
// witness: internal/ops/deploy_validate.go | base = serviceType() → base = ""
// witness: internal/tools/setup_containers.go | case note.One: → case !note.One:
func TestAcquireLease_SCAsk_APartsNote_IsAskedForOrKept(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, body string
		stageType  string
		caller     bool
		outside    bool
		want       string
	}{
		{name: "nothing said", body: unsaidYAML, want: "says in how many containers web may run"},
		{name: "several", body: severalYAML, want: "web runs in several containers"},
		{name: "one", body: oneYAML, want: "web runs in one container"},
		{name: "a static page that says nothing", body: staticYAML},
		{name: "a page whose static base only its service says", body: unsaidYAML, stageType: "static"},
		{name: "a program whose base only its service says", body: unsaidYAML, stageType: "nodejs@24", want: "says in how many containers web may run"},
		{name: "a static page that says several", body: severalYAML + "    run:\n      base: static\n"},
		{name: "a caller's copy, whose code this work does not change", body: unsaidYAML, caller: true},
		{name: "outside a Mate", body: unsaidYAML, outside: true},
		{name: "a file without the part's setup", body: "zerops:\n  - setup: other\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			client := platform.NewMock().WithServices([]platform.ServiceStack{{ID: "s", Name: "webstage", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: tt.stageType}}})
			next := leaseContainersNext(context.Background(), ops.LeaseDeps{Client: client, StateDir: webPart(t), SSH: catSSH{"@@zcp-file zerops.yaml\n" + tt.body}}, !tt.outside,
				[]ops.LeaseView{{Pool: "webpool", Alias: "web-1", Caller: tt.caller}})
			if tt.want == "" && next != "" || !strings.Contains(next, tt.want) {
				t.Errorf("want %q said, got %q", tt.want, next)
			}
		})
	}
}

// shellIn runs a command in a checkout of its own in place of /var/www.
type shellIn struct {
	catSSH
	root string
}

func (s shellIn) ExecSSH(ctx context.Context, _, command string) ([]byte, error) {
	return exec.CommandContext(ctx, "sh", "-c", strings.ReplaceAll(command, "/var/www", s.root)).Output() //nolint:gosec,wrapcheck // the hand-over's own git reads, in a temp checkout
}

// TestHandover_SCHandoverUnread_ABaseThatDoesNotReadComparesNothing: a blobless
// checkout can lack the file of the commit the branch left, and that is no main
// without a note.
//
// witness: internal/tools/setup_containers.go | held.name, held.root, file) → held.name, held.root, file+".none")
func TestHandover_SCHandoverUnread_ABaseThatDoesNotReadComparesNothing(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if out, err := exec.CommandContext(t.Context(), "sh", "-ec", "cd \"$0\"; git init -q; printf '%s' \"$1\" > zerops.yaml; git add .; "+
		"git -c user.name=t -c user.email=t@example.com commit -qm c; git update-ref refs/remotes/origin/main HEAD; "+
		"b=$(git rev-parse HEAD:zerops.yaml); rm -f \".git/objects/$(echo \"$b\" | cut -c1-2)/$(echo \"$b\" | cut -c3-)\"", root, oneYAML).CombinedOutput(); err != nil {
		t.Fatalf("setup: %v: %s", err, out)
	}
	said, err := handoverContainers(t.Context(), ops.LeaseDeps{StateDir: webPart(t), SSH: shellIn{root: root}}, "app-1", "web",
		descriptionCopy{name: "web-1", root: "/var/www"}, ops.Affecting{Touched: []string{"web"}}, "zerops.yaml", oneYAML)
	if err != nil || said.reply != "" || said.compared {
		t.Errorf("a part main holds in one container already: got %+v, %v; want nothing said and nothing compared", said, err)
	}
}

// scaledClient keeps the container counts it was asked for.
type scaledClient struct {
	platform.Client
	asked []int32
}

func (c *scaledClient) SetAutoscaling(ctx context.Context, id string, p platform.AutoscalingParams) (*platform.Process, error) {
	if p.HorizontalMinCount != nil && p.HorizontalMaxCount != nil {
		c.asked = append(c.asked, *p.HorizontalMinCount, *p.HorizontalMaxCount)
	}
	return c.Client.SetAutoscaling(ctx, id, p) //nolint:wrapcheck // a test double passes the mock's answer on.
}

// witness: internal/tools/review_build_run.go | opened.CommittedYaml, opened.ZeropsYaml = opened.ZeropsYaml, yaml → opened.ZeropsYaml = yaml
func TestPreviewStage_SCPreview_TheBuildReadsTheCommittedNote(t *testing.T) {
	t.Parallel()
	d := previewTestDeps(t)
	source := reviewTestSource{yaml: "zerops:\n  # containers: several\n  - setup: api\n    run:\n      base: nodejs@22\n      start: node server.js\n      ports:\n        - port: 3000\n          httpSupport: true\n"}
	run := previewTestRun(t, d, &previewReport{}, source)
	client := &scaledClient{Client: d.client}
	if _, _, err := ops.PreparePreview(t.Context(), client, "project", run.readySource(&previewPart{binding: previewTestBinding()}), ops.CommitDeployRequest{
		ServiceID: "preview", Hostname: "apic7", Setup: "api", Repository: "app/code", Commit: "abc123",
	}, "", true); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(client.asked, []int32{2, 2}) {
		t.Errorf("a change whose file says several asked for %v containers, want 2 to 2", client.asked)
	}
}
