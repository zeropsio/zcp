package recipe

import "testing"

// witness: internal/authoring/recipe/validators_tier_prose.go | strings.Cut(" "+rest, " #") → strings.Cut(" "+rest, " ##")
func TestYAMLLine_YLComment_AValueIsReadWithoutTheCommentAfterIt(t *testing.T) {
	t.Parallel()
	const tier = "services:\n  - hostname: \"db\" # the app's data\n    type: postgresql:ha@18 # two copies\n    minContainers: 2 # both\n    priority: 10 # first\n"
	blocks := parseYAMLServiceBlocks(tier)
	if len(blocks) != 1 || blocks[0].hostname != "db" || blocks[0].serviceType != "postgresql:ha@18" || blocks[0].mode != "HA" || blocks[0].minContainers != 2 {
		t.Errorf("the tier reads as %+v", blocks)
	}
	if host, ok := serviceHostnameFromLine("  - hostname: db # data"); !ok || host != "db" {
		t.Errorf("the hostname reads as %q", host)
	}
	if !hasPriorityServices(tier) {
		t.Error("the priority was not read")
	}
	if base := extractDevRunBase("zerops:\n  - setup: dev # here\n    run:\n      base: nodejs@22 # LTS\n"); base != "nodejs@22" {
		t.Errorf("the dev setup's base reads as %q", base)
	}
	if got := yamlLineValue(" a#b"); got != "a#b" {
		t.Errorf("a # inside a value was cut: %q", got)
	}
}
