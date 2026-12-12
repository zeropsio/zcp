package ops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/hq"
)

// StageDefinition is what a commit says about how its parts' stages are
// built and run, apart from the code: the inputs a Preview build prepares a
// part's setup from (ReviewStageSetup, WirePreviewSetup) and filters its
// source by (docs/spec-mate.md §2.8a.6, Hand-over check).
type StageDefinition struct {
	// ZeropsYaml is the root zerops.yaml (zerops.yml when there is none),
	// "" when the commit has neither.
	ZeropsYaml string
	// DeployIgnore is the root .deployignore, "" when absent.
	DeployIgnore string
	// DevServers is .zcp/dev-servers.json, "" when absent.
	DevServers string
}

// StageDefinitionChanged answers whether head defines a part's stage
// otherwise than main: its setup entry, extends resolved, differs, the
// .deployignore differs, or so does what the dev-server declaration gives
// the stage's preparation (the pool's listening ports, which make the part
// serve HTTP, and the sibling wiring). Every input of the preparation is
// compared; a text that does not parse is compared as text.
func StageDefinitionChanged(main, head StageDefinition, setup, pool string) bool {
	if main.DeployIgnore != head.DeployIgnore {
		return true
	}
	if !reflect.DeepEqual(stageSetupEntry(main.ZeropsYaml, setup), stageSetupEntry(head.ZeropsYaml, setup)) {
		return true
	}
	return !reflect.DeepEqual(stageDeclaration(main.DevServers, pool), stageDeclaration(head.DevServers, pool))
}

// stageSetupEntry is setup's entry with its extends resolved; nil when the
// body has none, the body itself when it does not parse.
func stageSetupEntry(body, setup string) any {
	var raw struct {
		Zerops []map[string]any `yaml:"zerops"`
	}
	if err := yaml.Unmarshal([]byte(body), &raw); err != nil {
		return body
	}
	for _, entry := range resolveExtends(raw.Zerops) {
		if entry["setup"] == setup {
			return entry
		}
	}
	return nil
}

// stageDeclared is what a dev-server declaration gives one part's stage.
type stageDeclared struct {
	Ports             []int
	SiblingEnv        map[string]string
	SiblingPreviewEnv map[string]string
}

func stageDeclaration(body, pool string) any {
	if strings.TrimSpace(body) == "" {
		return stageDeclared{}
	}
	parsed, err := devsup.ParseDeclaration([]byte(body))
	if err != nil {
		return body
	}
	declared := stageDeclared{SiblingEnv: parsed.SiblingEnv, SiblingPreviewEnv: parsed.SiblingPreviewEnv}
	for _, server := range parsed.Servers {
		if pool != "" && server.Service == pool && server.Port > 0 {
			declared.Ports = append(declared.Ports, server.Port)
		}
	}
	slices.Sort(declared.Ports)
	if len(declared.SiblingEnv) == 0 {
		declared.SiblingEnv = nil
	}
	if len(declared.SiblingPreviewEnv) == 0 {
		declared.SiblingPreviewEnv = nil
	}
	return declared
}

// ReadStageDefinitions reads, through HQ as a Preview build's source does,
// the stage definition of repository's main and of head merged onto main;
// where the two conflict, head's own stands for the merge.
func ReadStageDefinitions(ctx context.Context, httpClient hq.Doer, id hq.Identity, repository, main, head string) (StageDefinition, StageDefinition, error) {
	project, err := hq.OpenProject(httpClient, id)
	if err != nil {
		return StageDefinition{}, StageDefinition{}, fmt.Errorf("read stage definitions: %w", err)
	}
	app, name, ok := strings.Cut(repository, "/")
	if !ok || app == "" || name == "" {
		return StageDefinition{}, StageDefinition{}, fmt.Errorf("read stage definitions: invalid repository %q", repository)
	}
	repoURL, err := hq.RepoURLAt(id.Origin, id.OrgID, app, name)
	if err != nil {
		return StageDefinition{}, StageDefinition{}, fmt.Errorf("read stage definitions: %w", err)
	}
	removeLeftScratches()
	dir, err := os.MkdirTemp("", scratchPrefix+strconv.Itoa(os.Getpid())+"-")
	if err != nil {
		return StageDefinition{}, StageDefinition{}, fmt.Errorf("read stage definitions: %w", err)
	}
	defer os.RemoveAll(dir)
	g := sourceGit{dir: dir, env: append(project.GitEnv(), "LC_ALL=C"), key: id.Key}
	if _, err := g.run(ctx, nil, "init", "--bare", "-q"); err != nil {
		return StageDefinition{}, StageDefinition{}, fmt.Errorf("read stage definitions: %w", err)
	}
	fetch := append(append([]string{"-c", "http.followRedirects=false"}, fetchLowSpeed...), "fetch", "-q", "--no-tags", repoURL, main, head)
	if _, err := g.run(ctx, nil, fetch...); err != nil {
		return StageDefinition{}, StageDefinition{}, &PreviewFetchError{Err: err}
	}
	merged, err := g.mergeTree(ctx, main, head)
	var conflict *MergeConflictError
	if errors.As(err, &conflict) {
		merged, err = head, nil
	}
	if err != nil {
		return StageDefinition{}, StageDefinition{}, fmt.Errorf("read stage definitions: %w", err)
	}
	mainDef, err := g.stageDefinition(ctx, main)
	if err != nil {
		return StageDefinition{}, StageDefinition{}, fmt.Errorf("read main's stage definition: %w", err)
	}
	headDef, err := g.stageDefinition(ctx, merged)
	if err != nil {
		return StageDefinition{}, StageDefinition{}, fmt.Errorf("read the change's stage definition: %w", err)
	}
	return mainDef, headDef, nil
}

// mergeTree is the tree of head merged onto main, as a Preview build merges
// them; a conflict is a MergeConflictError naming its files.
func (g sourceGit) mergeTree(ctx context.Context, main, head string) (string, error) {
	args := []string{"merge-tree", "--write-tree", "--name-only", "-z", main, head}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir, cmd.Env, cmd.WaitDelay = g.dir, g.env, gitWaitDelay
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("merge stopped: %w", ctx.Err())
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			fields := strings.Split(stdout.String(), "\x00")
			var paths []string
			for _, path := range fields[1:] {
				if path == "" {
					break
				}
				paths = append(paths, path)
			}
			return "", &MergeConflictError{Paths: paths}
		}
		return "", g.failure(args, stderr.String(), err)
	}
	return strings.TrimSpace(strings.TrimRight(stdout.String(), "\x00")), nil
}

// stageDefinition reads commit's stage definition.
func (g sourceGit) stageDefinition(ctx context.Context, commit string) (StageDefinition, error) {
	var def StageDefinition
	yaml, err := g.zeropsYaml(ctx, commit)
	var missing *MissingDeployConfigError
	if err != nil && !errors.As(err, &missing) {
		return StageDefinition{}, err
	}
	def.ZeropsYaml = yaml
	if def.DeployIgnore, err = g.optionalBlob(ctx, commit, deployIgnore); err != nil {
		return StageDefinition{}, err
	}
	if def.DevServers, err = g.optionalBlob(ctx, commit, devsup.DeclarationPath); err != nil {
		return StageDefinition{}, err
	}
	return def, nil
}
