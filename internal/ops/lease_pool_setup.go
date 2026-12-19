package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
	"gopkg.in/yaml.v3"
)

// A pool container runs the run.envVariables of the version it was created
// from, a deploy reaches only containers created after it (DP-7), and zcp
// builds a pool from main only at its birth (docs/spec-mate.md §2.8b B-1). So
// in a Mate an acquire brings the pool to main's pool setup's variables
// before it reserves, and hands back a reserved container of an older
// version that runs other ones (docs/spec-workflows.md §8 DP-45).

// PoolMain is main as the Mate's HQ holds it: what an acquire brings a pool
// to before it reserves (DP-45). Its zero value — outside a Mate — brings
// nothing.
type PoolMain struct {
	// Head is main's head commit of the repository at repoURL.
	Head func(ctx context.Context, repoURL string) (string, error)
	// ZeropsYaml is the zerops file (zerops.yaml, else zerops.yml) commit
	// holds in repository repo of application app; "" when it holds none.
	ZeropsYaml func(ctx context.Context, app, repo, commit string) (string, error)
	// Source is what a rebuild builds main's head from.
	Source DeploySource
}

// poolSetupWait bounds an acquire's wait for its pool's rebuild to main's
// setup; DP-39's reservation start counts from its end.
const poolSetupWait = 4 * time.Minute

// poolSetupSwaps is how many reserved containers of an older version an
// acquire hands back before it keeps the one it got (DP-45).
const poolSetupSwaps = 3

// poolSetup is what an acquire knows of its pool's setup before it reserves:
// the version known to run main's variables ("" when unknown), main's zerops
// file at its head and the setup in it (empty when a kept comparison
// answered), and the note the lease carries.
type poolSetup struct {
	version     string
	main, setup string
	note        string
	ms          int64
}

// poolSetupCheck is the kept comparison of a pool (<state dir>/pools/<pool>.setup.json):
// main's head and the active version found to run main's pool setup's
// variables. Both are immutable, so it holds until main moves or the pool is
// deployed.
type poolSetupCheck struct {
	Main    string `json:"main"`
	Version string `json:"version"`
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

// bringPoolToMain is DP-45's step before an acquire reserves a container of
// rp for the repository repo of application app at repoURL: it compares the
// variables main's pool setup sets with those the pool's active version
// deployed and, when they differ, builds main's head into the pool, waits for
// it within poolSetupWait and rolls the pool out. nil when the pool has no
// build yet (the stand-up's to birth) or d brings no pool to main.
func bringPoolToMain(ctx context.Context, d LeaseDeps, rp *resolvedPool, repoURL, app, repo string) *poolSetup {
	pool, active := rp.svc.Name, rp.svc.ActiveAppVersion
	if d.PoolMain.Head == nil || d.PoolMain.ZeropsYaml == nil || active == nil || active.ID == "" {
		return nil
	}
	begun := d.now()
	out := &poolSetup{}
	defer func() { out.ms = d.sinceMs(begun) }()
	unknown := func(why string) *poolSetup {
		out.note = fmt.Sprintf("zcp could not tell whether pool %s runs the variables main's pool setup sets (%s), so this copy runs the pool's as they are", pool, why)
		return out
	}
	head, err := d.PoolMain.Head(ctx, repoURL)
	if err != nil {
		return unknown("main's head: " + err.Error())
	}
	if head == "" {
		return nil // main holds no commit: it sets nothing
	}
	if readPoolSetupCheck(d.StateDir, pool) == (poolSetupCheck{Main: head, Version: active.ID}) {
		out.version = active.ID
		return out
	}
	body, err := d.PoolMain.ZeropsYaml(ctx, app, repo, head)
	if err != nil {
		return unknown("main's zerops file: " + err.Error())
	}
	setup := d.PoolParts.setup(pool)
	if _, found, err := setupRunVariables(body, setup); err != nil {
		return unknown(err.Error())
	} else if !found {
		return nil // a Draft's new part, born from its branch (B-1): main sets nothing for it yet
	}
	deployed, err := versionVariables(ctx, d.Client, rp.svc, active.ID)
	if err != nil {
		return unknown("the variables its version deployed: " + err.Error())
	}
	lag, err := poolSetupLag(body, setup, deployed)
	if err != nil {
		return unknown(err.Error())
	}
	out.main, out.setup = body, setup
	if len(lag) == 0 {
		out.version = active.ID
		writePoolSetupCheck(d.StateDir, pool, poolSetupCheck{Main: head, Version: active.ID})
		return out
	}
	differ := strings.Join(lag, ", ")
	version, err := rebuildPoolFromMain(ctx, d, rp, app+"/"+repo, setup, head)
	if err != nil {
		out.note = fmt.Sprintf("pool %s runs %s otherwise than main's pool setup sets, and zcp could not rebuild it from main at %s (%v), so this copy runs them as the pool's version sets them", pool, differ, shortCommitID(head), err)
		return out
	}
	out.version = version
	writePoolSetupCheck(d.StateDir, pool, poolSetupCheck{Main: head, Version: version})
	out.note = fmt.Sprintf("pool %s ran %s otherwise than main's pool setup sets, so zcp rebuilt it from main at %s in %s and this copy runs main's", pool, differ, shortCommitID(head), d.now().Sub(begun).Round(time.Second))
	return out
}

// rebuildPoolFromMain commit-deploys main's head into rp's pool (B-1's
// deploy: a commit is built once however many acquires ask), waits for it
// within poolSetupWait and rolls the pool out so its free containers run
// it. It answers the pool's new active version.
func rebuildPoolFromMain(ctx context.Context, d LeaseDeps, rp *resolvedPool, repository, setup, head string) (string, error) {
	wait, cancel := context.WithTimeout(ctx, poolSetupWait)
	defer cancel()
	res, err := CommitDeploy(wait, d.Client, d.PoolMain.Source, CommitDeployRequest{
		ServiceID: rp.svc.ID, Hostname: rp.svc.Name, Setup: setup, Repository: repository, Commit: head,
	})
	if err != nil {
		return "", err
	}
	if res.ProcessID != "" {
		waited, err := WaitProcesses(wait, d.Client, []string{res.ProcessID}, nil)
		switch {
		case err != nil:
			return "", err
		case waited.TimedOut:
			return "", fmt.Errorf("its build was still running after %s", poolSetupWait)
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
	// Free containers of the older version are replaced now; one the
	// rollout skips is handed back at the reservation (poolSetupSwaps).
	if d.holdPoolMemory(ctx, rp) == nil {
		_, _ = rp.api.Rollout(ctx)
	}
	return res.AppVersionID, nil
}

// runsMain says whether container c runs main's pool setup's variables: it
// was created from the version known to run them, or from one whose
// variables are the same. Unknown — no version known, or a read that fails —
// counts as running them: the container is kept, as before DP-45.
func (s *poolSetup) runsMain(ctx context.Context, client platform.Client, pool *platform.ServiceStack, c platform.SwarmContainer) bool {
	if s == nil || s.version == "" || c.AppVersionID == "" || c.AppVersionID == s.version {
		return true
	}
	deployed, err := versionVariables(ctx, client, pool, c.AppVersionID)
	if err != nil {
		return true
	}
	if s.main == "" {
		known, err := versionVariables(ctx, client, pool, s.version)
		if err != nil {
			return true
		}
		return maps.Equal(known, deployed)
	}
	lag, err := poolSetupLag(s.main, s.setup, deployed)
	return err != nil || len(lag) == 0
}

// versionVariables is the run.envVariables version id of pool deployed, as
// the platform answers them (AppVersionEnvVars): name → value as written.
func versionVariables(ctx context.Context, client platform.Client, pool *platform.ServiceStack, id string) (map[string]string, error) {
	svc := *pool
	svc.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: id}
	rows, err := AppVersionEnvVars(ctx, client, svc)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(rows))
	for _, row := range rows {
		out[row.Key] = row.Content
	}
	return out, nil
}

// poolSetupLag is each variable, sorted, that setup's run.envVariables in
// body — a zerops file, `extends` resolved, each value as written — and
// deployed — the run.envVariables a pool version deployed — differ on: one
// sets it and the other does not, or they hold it with other values. A
// body that does not parse or holds no such setup is an error.
func poolSetupLag(body, setup string, deployed map[string]string) ([]string, error) {
	main, found, err := setupRunVariables(body, setup)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("main's zerops file holds no setup %q", setup)
	}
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
	return lag, nil
}

// setupRunVariables is setup's run.envVariables in body, a zerops file, as
// the platform resolves `extends`, each value the text it is written as;
// found is false when body holds no such setup.
func setupRunVariables(body, setup string) (vars map[string]string, found bool, err error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(body), &doc); err != nil {
		return nil, false, fmt.Errorf("main's zerops file does not parse: %w", err)
	}
	root, _ := writtenYAML(&doc).(map[string]any)
	var setups []map[string]any
	list, _ := root["zerops"].([]any)
	for _, item := range list {
		if s, ok := item.(map[string]any); ok {
			setups = append(setups, s)
		}
	}
	for _, s := range resolveExtends(setups) {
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
// null is nil, as resolveExtends reads a removed key.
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
