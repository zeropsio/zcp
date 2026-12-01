package ops

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/devsup"
)

// personZeropsYml is a person's zerops.yml with a stage setup and its own
// comments, the shape a repository kept on GitHub brings.
const personZeropsYml = `zerops:
  - setup: docs
    build:
      os: ubuntu
      base: nodejs@20
      buildCommands:
        - yarn
        - yarn build
      deployFiles:
        - apps/docs/build/~
    run:
      base: static
      initCommands:
        # Serve markdown as text.
        - sudo service nginx reload
`

// docsPart is the part a plan names for that repository: its stage setup
// exists, its pool setup does not.
var docsPart = PoolPart{Part: "docs", Pool: "docspool", Stage: "docsstage", DevType: "ubuntu/nodejs@24", StageType: "static"}

// PT-SETUP-ADDS — A main holding code without the parts' setups gets exactly
// the absent ones: each missing pool or stage setup appended after every
// byte a person wrote to the zerops file the main holds, and previewPortBase
// declared, so the change passes the setup check.
// witness: internal/ops/pool_setup_change.go | if pool == nil || stage == nil { → if stage == nil {
func TestPoolSetupChange_PTSetupAdds_OnlyTheAbsentSetups(t *testing.T) {
	t.Parallel()
	files, err := SetupFiles([]PoolPart{docsPart}, seedCatalog(), "zerops.yml", personZeropsYml, "")
	if err != nil {
		t.Fatalf("SetupFiles: %v", err)
	}
	if _, ok := files["zerops.yaml"]; ok {
		t.Errorf("the change writes a zerops.yaml beside the zerops.yml the main holds")
	}
	body := files["zerops.yml"]
	if !strings.HasPrefix(body, personZeropsYml) {
		t.Errorf("the person's zerops.yml is not kept byte for byte:\n%s", body)
	}
	doc, err := ParseZeropsYmlContent([]byte(body), "zerops.yml")
	if err != nil {
		t.Fatalf("the changed zerops.yml does not parse: %v\n%s", err, body)
	}
	if got := len(doc.Zerops); got != 2 {
		t.Errorf("setups = %d, want 2 (the person's docs and the added docspool)", got)
	}
	if lacks := CheckPoolSetups(body, files[devsup.DeclarationPath], []PoolPart{docsPart}); len(lacks) != 0 {
		t.Errorf("the change still lacks:\n%s", strings.Join(lacks, "\n"))
	}
}

// PT-SETUP-KEEPS — What a person wrote is never rewritten: a pool setup they
// wrote that lacks a piece refuses the change naming it, and a declaration
// they wrote keeps its servers and keys and gains previewPortBase only where
// it sets none.
// witness: internal/ops/pool_setup_change.go | return nil, &SetupRefusedError{Lacks: lacks} → lacks = nil
func TestPoolSetupChange_PTSetupKeeps_APersonsSetupIsNeverRewritten(t *testing.T) {
	t.Parallel()
	ownPool := personZeropsYml + `  - setup: docspool
    build:
      base: nodejs@24
    run:
      base: nodejs@24
      start: yarn start
`
	_, err := SetupFiles([]PoolPart{docsPart}, seedCatalog(), "zerops.yml", ownPool, "")
	var refused *SetupRefusedError
	if !errors.As(err, &refused) || !strings.Contains(refused.Error(), `"docspool"`) {
		t.Fatalf("a pool setup lacking the supervisor: err = %v, want a refusal naming docspool", err)
	}

	declaration := `{"version": 1, "siblingEnv": {"API_HOST": "apipool"}, "servers": [{"name": "docs", "command": "yarn start", "service": "docspool"}]}`
	files, err := SetupFiles([]PoolPart{docsPart}, seedCatalog(), "zerops.yml", personZeropsYml, declaration)
	if err != nil {
		t.Fatalf("SetupFiles: %v", err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal([]byte(files[devsup.DeclarationPath]), &got); err != nil {
		t.Fatalf("the declaration does not parse: %v", err)
	}
	for _, key := range []string{"siblingEnv", "servers", "previewPortBase"} {
		if _, ok := got[key]; !ok {
			t.Errorf("the declaration lacks %q:\n%s", key, files[devsup.DeclarationPath])
		}
	}
	if !strings.Contains(string(got["servers"]), `"yarn start"`) {
		t.Errorf("the person's server is not kept: %s", got["servers"])
	}

	based := `{"version": 1, "previewPortBase": 8000, "servers": []}`
	files, err = SetupFiles([]PoolPart{docsPart}, seedCatalog(), "zerops.yml", personZeropsYml, based)
	if err != nil {
		t.Fatalf("SetupFiles: %v", err)
	}
	if _, ok := files[devsup.DeclarationPath]; ok {
		t.Errorf("a declaration setting previewPortBase is written again")
	}
	if !strings.Contains(files["zerops.yml"], "port: 8001") {
		t.Errorf("the pool's preview ports do not follow the person's previewPortBase 8000:\n%s", files["zerops.yml"])
	}
}

// PT-SETUP-FORMS — Every form a zerops file's list takes gets the setups:
// the list indented or flush with its key, a flow list, a list followed by
// another key, and no list at all, each passing the setup check after.
// witness: internal/ops/pool_setup_change.go | top.Content[at].Content = append(top.Content[at].Content, added.Content...) → top.Content[at].Content = added.Content
func TestPoolSetupChange_PTSetupForms_EveryListFormTakesTheSetups(t *testing.T) {
	t.Parallel()
	tests := map[string]string{
		"flush with its key":   "zerops:\n- setup: docs\n  run:\n    base: static\n",
		"a flow list":          "zerops: [{setup: docs, run: {base: static}}]\n",
		"another key after":    "zerops:\n  - setup: docs\n    run:\n      base: static\nproject:\n  name: x\n",
		"indented by four":     "zerops:\n    -   setup: docs\n        run:\n          base: static\n",
		"a comment at the end": personZeropsYml + "# the end\n",
	}
	for name, body := range tests {
		files, err := SetupFiles([]PoolPart{docsPart}, seedCatalog(), "zerops.yaml", body, "")
		if err != nil {
			t.Errorf("%s: SetupFiles: %v", name, err)
			continue
		}
		if lacks := CheckPoolSetups(files["zerops.yaml"], files[devsup.DeclarationPath], []PoolPart{docsPart}); len(lacks) != 0 {
			t.Errorf("%s: the change still lacks %s:\n%s", name, strings.Join(lacks, " "), files["zerops.yaml"])
		}
		if !strings.Contains(files["zerops.yaml"], "setup: docs") {
			t.Errorf("%s: the person's docs setup is gone:\n%s", name, files["zerops.yaml"])
		}
	}
}

// PT-SETUP-BIRTH — Pooled parts are born from main while main holds their
// setups, from the Mate's open setup change while only that holds them, and
// are not built while neither does.
// witness: internal/ops/pool_setup_change.go | case setup != "" && len(setupLacks) == 0: → case setup != "":
func TestPoolSetupChange_PTSetupBirth_TheHeadThatHoldsTheSetups(t *testing.T) {
	t.Parallel()
	lacking := []string{`zerops.yml has no pool setup "docspool".`}
	tests := []struct {
		name       string
		mainLacks  []string
		setup      string
		setupLacks []string
		want       string
		wantBuilt  bool
	}{
		{"main holds the setups", nil, "s1", nil, "m1", true},
		{"main lacks, the setup change holds them", lacking, "s1", nil, "s1", true},
		{"main lacks, no setup change", lacking, "", nil, "", false},
		{"main lacks, the setup change lacks them too", lacking, "s1", lacking, "", false},
	}
	for _, tt := range tests {
		got, built := BirthHead("m1", tt.mainLacks, tt.setup, tt.setupLacks)
		if got != tt.want || built != tt.wantBuilt {
			t.Errorf("%s: BirthHead = %q, %v; want %q, %v", tt.name, got, built, tt.want, tt.wantBuilt)
		}
	}
}

// PT-SETUP-PARENTS — The setup commit sits on main's head, and also on the
// setup branch's head when an earlier setup change left one there, so the
// push only moves the branch forward and the change differs from main by
// the setup alone.
// witness: internal/ops/pool_setup_change.go | return []string{main, branchHead} → return []string{main}
func TestPoolSetupChange_PTSetupParents_FastForwardOverAnEarlierBranch(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, branch string
		want         []string
	}{
		{"no setup branch yet", "", []string{"m1"}},
		{"the branch at main's head", "m1", []string{"m1"}},
		{"an earlier setup change's branch", "old", []string{"m1", "old"}},
	}
	for _, tt := range tests {
		if got := SetupParents("m1", tt.branch); strings.Join(got, ",") != strings.Join(tt.want, ",") {
			t.Errorf("%s: SetupParents = %v, want %v", tt.name, got, tt.want)
		}
	}
}
