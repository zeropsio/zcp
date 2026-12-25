package bundle

import (
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/recipe"
)

// witness: internal/ops/bundle/group.go | if len(gaps) > 0 && !inputs.NameGaps { → if len(gaps) > 0 {
// witness: internal/ops/bundle/group.go | if len(tier.heldBack) > 0 && !inputs.NameGaps { → if len(tier.heldBack) > 0 {
// witness: internal/ops/bundle/group.go | slices.Concat(tier.unclosed, tier.heldBack) → tier.unclosed
func TestBuildGroupRecipe_GSNameGaps_EveryTierComposesAndEachReadIsNamed(t *testing.T) {
	t.Parallel()
	inputs := closureInputs(setupVars{name: "runnerdev", vars: map[string]string{"NATS_PORT": "${broker_port}"}},
		setupVars{name: "runnerprod", vars: map[string]string{"MAIL_URL": "smtp://mailpit:1025", "SELF_URL": "http://runnerstage:8080"}})
	inputs.NameGaps = true
	layout, _, err := BuildGroupRecipe(inputs)
	if err != nil {
		t.Fatalf("BuildGroupRecipe: %v", err)
	}
	if len(layout.Tiers) != len(groupTierDirs) || len(layout.HeldBack) != 0 {
		t.Errorf("composed %d tiers with %v held back, want every tier", len(layout.Tiers), layout.HeldBack)
	}
	for _, title := range []string{"Stage", "Small Production"} {
		var mail, own *recipe.Gap
		for i, gap := range layout.Gaps {
			if gap.Title == title && gap.Service == "mailpit" {
				mail = &layout.Gaps[i]
			}
			if gap.Title == title && gap.Service == "runnerstage" {
				own = &layout.Gaps[i]
			}
		}
		if mail == nil || !mail.TestMail || mail.Runtime != "runner" || !strings.Contains(mail.Path, title) || !strings.Contains(mail.Read, "MAIL_URL") {
			t.Errorf("%s: the mail read is %+v", title, mail)
		}
		if own == nil || !own.Renamed || own.TestMail {
			t.Errorf("%s: the read of the app's own stage is %+v", title, own)
		}
	}

	// A tier held back for a utility left out of it composes too.
	held := kioskReadingItsHelper()
	if layout, _, err := BuildGroupRecipe(held); err != nil || len(layout.HeldBack) == 0 {
		t.Fatalf("the fixture holds no tier back: %v, %v", layout.HeldBack, err)
	}
	held.NameGaps = true
	if layout, _, err := BuildGroupRecipe(held); err != nil || len(layout.HeldBack) != 0 || len(layout.Gaps) == 0 || len(layout.Tiers) != len(groupTierDirs) {
		t.Errorf("held back %v, gaps %v, %d tiers, %v: want every tier composed and the read named", layout.HeldBack, layout.Gaps, len(layout.Tiers), err)
	}
}

// witness: internal/ops/bundle/group_gaps.go | if testMailCatchers[toolName(host)] { → if false {
// witness: internal/ops/bundle/group_gaps.go | if u.Hostname == host && testMailCatchers[toolName(repositoryName(u.BuildFromGit))] { → if u.Hostname == "" {
// witness: internal/ops/bundle/group_reads.go | if testMail { → if false {
func TestBuildGroupRecipe_GSTestMail_ARefusedReadOfAMailCatcherNamesTheRealMailServer(t *testing.T) {
	t.Parallel()
	refusal := func(host, reads string) string {
		inputs := closureInputs(setupVars{name: "runnerdev", vars: map[string]string{"NATS_PORT": "${broker_port}"}},
			setupVars{name: "runnerprod", vars: map[string]string{"URL": reads}})
		inputs.Utilities[0].Hostname = host
		inputs.ProjectHostnames = append(inputs.ProjectHostnames, host)
		if host == "mailhog" {
			inputs.Utilities = nil
		}
		_, _, err := BuildGroupRecipe(inputs)
		if err == nil {
			t.Fatalf("a setup reading %s composed", reads)
		}
		return err.Error()
	}
	for _, host := range []string{"mailhog", "inbox"} {
		if said := refusal(host, "smtp://"+host+":1025"); !strings.Contains(said, TestMailWords) {
			t.Errorf("the refusal of a read of %s does not say what belongs in Production:\n%s", host, said)
		}
	}
	if said := refusal("mailpit", "http://orphan:3000"); strings.Contains(said, TestMailWords) {
		t.Errorf("a read of an ordinary service is told of mail:\n%s", said)
	}
}
