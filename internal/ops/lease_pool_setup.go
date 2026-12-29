package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"gopkg.in/yaml.v3"
)

// A pool container runs the run.envVariables of the version it was created
// from, a deploy reaches only containers created after it (DP-7), and zcp
// builds a pool from main only at its birth (docs/spec-mate.md §2.8b B-1). So
// in a Mate an acquire compares its pool with main's pool setup and, when they
// differ, has zcp rebuild the pool in the background (docs/spec-workflows.md
// §8 DP-45). Its own copy gets main's values as its branch's (DP-46).

// PoolMain is main as the Mate's HQ holds it: what an acquire compares its
// pool with (DP-45). Its zero value — outside a Mate — compares nothing.
type PoolMain struct {
	// Head is main's head commit of the repository at repoURL.
	Head func(ctx context.Context, repoURL string) (string, error)
	// ZeropsYaml is the zerops file (zerops.yaml, else zerops.yml) commit
	// holds in repository repo of application app; "" when it holds none.
	ZeropsYaml func(ctx context.Context, app, repo, commit string) (string, error)
	// Source is what a rebuild builds main's head from.
	Source DeploySource
}

// poolSetupCheck is how a pool (<state dir>/pools/<pool>.setup.json) stood
// against main's head, for its active version: Note is empty when the version
// runs main's pool setup's variables, else what the last rebuild failed on.
// Head and version are immutable, so it holds until main moves or the pool is
// deployed.
type poolSetupCheck struct {
	Main    string `json:"main"`
	Version string `json:"version"`
	Note    string `json:"note,omitempty"`
}

func poolSetupCheckPath(stateDir, pool string) string {
	return filepath.Join(stateDir, "pools", pool+".setup.json")
}

func readPoolSetupCheck(stateDir, pool string) poolSetupCheck {
	var c poolSetupCheck
	if raw, err := os.ReadFile(poolSetupCheckPath(stateDir, pool)); err == nil {
		_ = json.Unmarshal(raw, &c)
	}
	return c
}

// writePoolSetupCheck keeps c; a failed write only costs the next acquire a
// comparison.
func writePoolSetupCheck(stateDir, pool string, c poolSetupCheck) {
	path := poolSetupCheckPath(stateDir, pool)
	raw, err := json.Marshal(c)
	if err != nil || os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return
	}
	tmp := path + ".tmp"
	if os.WriteFile(tmp, raw, 0o600) == nil {
		_ = os.Rename(tmp, path)
	}
}

// bringPoolToMain compares the variables main's pool setup sets, for the
// repository repo of application app at repoURL, with those rp's active version
// deployed. When they differ it starts the pool's rebuild from main's head in
// the background and answers what the acquire's lease says of it. A rebuild
// that failed is not started again until main moves or the pool is deployed. A
// version that sets what main does may be of a rebuild that outlived the zcp
// that started it, so its free containers are rolled out.
func bringPoolToMain(ctx context.Context, d LeaseDeps, rp *resolvedPool, repoURL, app, repo string) string {
	pool, active := rp.svc.Name, rp.svc.ActiveAppVersion
	if d.Warm == nil || d.PoolMain.Head == nil || d.PoolMain.ZeropsYaml == nil || active == nil || active.ID == "" {
		return ""
	}
	unknown := func(what string, err error) string {
		return fmt.Sprintf("zcp could not read %s (%v), so it does not know whether pool %s runs the variables main's pool setup sets and did not rebuild it", what, err, pool)
	}
	head, err := d.PoolMain.Head(ctx, repoURL)
	if err != nil {
		return unknown("main's head", err)
	}
	if head == "" {
		return "" // main holds no commit: it sets nothing
	}
	kept := readPoolSetupCheck(d.StateDir, pool)
	if kept.Main == head && kept.Version == active.ID {
		return kept.Note
	}
	body, err := d.PoolMain.ZeropsYaml(ctx, app, repo, head)
	if err != nil {
		return unknown("main's zerops file", err)
	}
	setup := d.PoolParts.setup(pool)
	main, found, err := setupRunVariables(body, setup)
	if err != nil {
		return unknown("main's zerops file", err)
	}
	if !found {
		return "" // a Draft's new part, born from its branch (B-1): main sets nothing for it yet
	}
	deployed, err := versionVariables(ctx, d.Client, active.ID)
	if err != nil {
		return unknown("the variables the pool's version deployed", err)
	}
	lag := poolSetupLag(main, deployed)
	if len(lag) == 0 {
		rollOut := func() { rollOutPool(context.WithoutCancel(ctx), d, rp) }
		d.Warm.spawn(rollOut)
		writePoolSetupCheck(d.StateDir, pool, poolSetupCheck{Main: head, Version: active.ID})
		return ""
	}
	differs := fmt.Sprintf("pool %s runs %s otherwise than main's pool setup sets", pool, strings.Join(lag, ", "))
	d.Warm.spawn(func() {
		// Each step bounds itself.
		version, err := rebuildPoolFromMain(context.WithoutCancel(ctx), d, rp, app+"/"+repo, setup, head)
		check := poolSetupCheck{Main: head, Version: version}
		var overtaken *OvertakenError
		switch {
		case errors.As(err, &overtaken), platform.ClassOf(err) == platform.ClassUnreachable:
			return // the next acquire compares again
		case err != nil:
			check.Version = active.ID
			check.Note = fmt.Sprintf("%s, and zcp could not rebuild it from main at %s: %v. zcp rebuilds it once main moves; to try again now, deploy the pool: zerops_deploy sourceService=\"<this lease>\" targetService=%q sha=\"origin/main\"", differs, shortCommitID(head), err, pool)
		}
		writePoolSetupCheck(d.StateDir, pool, check)
	})
	return fmt.Sprintf("%s, so zcp is rebuilding it from main at %s in the background: nothing waits for it, and this copy's dev servers and zcp run have the values its branch sets", differs, shortCommitID(head))
}

// rebuildPoolFromMain commit-deploys main's head into rp's pool (B-1's
// deploy: a commit is built once however many acquires ask), waits for it and
// rolls the pool out so its free containers run it. It answers the pool's new
// active version.
func rebuildPoolFromMain(ctx context.Context, d LeaseDeps, rp *resolvedPool, repository, setup, head string) (string, error) {
	res, err := CommitDeploy(ctx, d.Client, d.PoolMain.Source, CommitDeployRequest{
		ServiceID: rp.svc.ID, Hostname: rp.svc.Name, Setup: setup, Repository: repository, Commit: head,
		Over: &rp.svc.ActiveAppVersion.ID,
	})
	if err != nil {
		return "", err
	}
	if res.ProcessID != "" {
		waited, err := WaitProcesses(ctx, d.Client, []string{res.ProcessID}, nil)
		switch {
		case err != nil:
			return "", err
		case waited.TimedOut:
			return "", fmt.Errorf("wait for its build: %w", context.DeadlineExceeded)
		case len(waited.Processes) == 1 && waited.Processes[0].Status != platform.ProcessStatusFinished:
			return "", fmt.Errorf("its build ended %s", strings.ToLower(waited.Processes[0].Status))
		}
	}
	svc, err := d.Client.GetService(ctx, rp.svc.ID)
	if err != nil {
		return "", fmt.Errorf("read the pool after its build: %w", err)
	}
	if svc.ActiveAppVersion == nil || svc.ActiveAppVersion.ID != res.AppVersionID {
		return "", errors.New("its build did not become the pool's active version")
	}
	rollOutPool(ctx, d, rp)
	return res.AppVersionID, nil
}

// rollOutPool replaces rp's free containers of an older version, best-effort;
// it changes nothing where every one runs the active version.
func rollOutPool(ctx context.Context, d LeaseDeps, rp *resolvedPool) {
	if d.holdPoolMemory(ctx, rp) == nil {
		_, _ = rp.api.Rollout(ctx)
	}
}

// versionVariables is the run.envVariables a pool's version id deployed:
// name → value as written.
func versionVariables(ctx context.Context, client platform.Client, id string) (map[string]string, error) {
	rows, err := AppVersionEnvVars(ctx, client, platform.ServiceStack{ActiveAppVersion: &platform.ActiveAppVersionDigest{ID: id}})
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(rows))
	for _, row := range rows {
		out[row.Key] = row.Content
	}
	return out, nil
}

// poolSetupLag is each variable, sorted, that main's pool setup (main) and a
// pool version (deployed) differ on: one sets it and the other does not, or
// they hold it with other values.
func poolSetupLag(main, deployed map[string]string) []string {
	var lag []string
	for name, want := range main {
		if have, ok := deployed[name]; !ok || have != want {
			lag = append(lag, name)
		}
	}
	for name := range deployed {
		if _, ok := main[name]; !ok {
			lag = append(lag, name)
		}
	}
	slices.Sort(lag)
	return lag
}

// setupRunVariables is setup's run.envVariables in body, a zerops file, as
// the platform resolves `extends`, each value the text it is written as;
// found is false when body holds no such setup.
func setupRunVariables(body, setup string) (vars map[string]string, found bool, err error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(body), &doc); err != nil {
		return nil, false, fmt.Errorf("the zerops file does not parse: %w", err)
	}
	root, _ := writtenYAML(&doc).(map[string]any)
	var setups []map[string]any
	list, _ := root["zerops"].([]any)
	for _, item := range list {
		if s, ok := item.(map[string]any); ok {
			setups = append(setups, s)
		}
	}
	for _, s := range bundle.ResolveExtends(setups) {
		if name, _ := s["setup"].(string); name != setup {
			continue
		}
		run, _ := s["run"].(map[string]any)
		vars, _ := run["envVariables"].(map[string]any)
		out := make(map[string]string, len(vars))
		for name, value := range vars {
			if text, ok := value.(string); ok {
				out[name] = text
			}
		}
		return out, true, nil
	}
	return nil, false, nil
}

// writtenYAML is n as maps, lists and the text of each scalar as written; a
// null is nil, as ResolveExtends reads a removed key.
func writtenYAML(n *yaml.Node) any {
	switch n.Kind {
	case yaml.DocumentNode:
		if len(n.Content) == 0 {
			return nil
		}
		return writtenYAML(n.Content[0])
	case yaml.AliasNode:
		return writtenYAML(n.Alias)
	case yaml.MappingNode:
		out := make(map[string]any, len(n.Content)/2)
		for i := 0; i+1 < len(n.Content); i += 2 {
			out[n.Content[i].Value] = writtenYAML(n.Content[i+1])
		}
		return out
	case yaml.SequenceNode:
		out := make([]any, 0, len(n.Content))
		for _, item := range n.Content {
			out = append(out, writtenYAML(item))
		}
		return out
	case yaml.ScalarNode:
		if n.Tag == "!!null" {
			return nil
		}
		return n.Value
	}
	return nil
}

// shortCommitID is how much of a commit a lease's note names.
func shortCommitID(commit string) string { return commit[:min(10, len(commit))] }
