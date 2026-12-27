package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/nacl/box"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
)

// config is the run's settings: the config file's lines, plus those of the
// credentials file it names. A variable set in the environment wins.
type config map[string]string

var settings = []string{
	"ZCP_FARM_ACCOUNT_TOKEN", "ZCP_FARM_CLIENT_ID", "ZCP_E2E_GITHUB_PAT_ADMIN", "ZCP_E2E_LIVE_VPN", // required
	"ZCP_API_HOST", "ZCP_E2E_LIVE_VPN_GONE", "ZCP_E2E_LIVE_SSH",
}

func readConfig(path string) (config, error) {
	cfg := config{"ZCP_API_HOST": "api.app-prg1.zerops.io", "ZCP_E2E_LIVE_SSH": "ssh"}
	if err := cfg.read(path); err != nil {
		return nil, fmt.Errorf("read the settings: %w", err)
	}
	const credentials = "ZCP_E2E_LIVE_CREDENTIALS"
	if creds := cmp.Or(os.Getenv(credentials), cfg[credentials]); creds != "" {
		if err := cfg.read(expandHome(creds)); err != nil {
			return nil, fmt.Errorf("read the credentials: %w", err)
		}
	}
	for i, k := range settings {
		cfg[k] = cmp.Or(os.Getenv(k), cfg[k])
		if i < 4 && cfg[k] == "" {
			return nil, fmt.Errorf("%s is not set in %s", k, path)
		}
	}
	return cfg, nil
}

func (c config) read(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	for line := range strings.Lines(string(raw)) {
		line = strings.TrimPrefix(strings.TrimSpace(line), "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.HasPrefix(line, "#") {
			continue
		}
		c[k] = strings.Trim(v, "\"'")
	}
	return nil
}

func expandHome(s string) string {
	if rest, ok := strings.CutPrefix(s, "~/"); ok {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, rest)
	}
	return s
}

// command splits a setting into its words; no shell reads it.
func (c config) command(key string, replace ...string) []string {
	words := strings.Fields(c[key])
	for i, w := range words {
		words[i] = strings.NewReplacer(replace...).Replace(expandHome(w))
	}
	return words
}

// made is what the run created, written to the output directory before use so
// that -down finds it after a kill. It holds token ids, never tokens.
type made struct {
	Stamp    string            `json:"stamp"`
	Projects map[string]string `json:"projects"`
	Services map[string]string `json:"services"`
	Tokens   map[string]string `json:"tokens"`
	Repos    []string          `json:"repos"`
}

type lab struct {
	cfg   config
	dir   string
	admin platform.ProjectAdminClient
	z     *platform.ZeropsClient
	made  made
	zones map[string]string
	mu    sync.Mutex
}

func newLab(cfg config, dir string) (*lab, error) {
	l := &lab{cfg: cfg, dir: dir, zones: map[string]string{}, made: made{Projects: map[string]string{}, Services: map[string]string{}, Tokens: map[string]string{}}}
	if dir != "" {
		raw, err := os.ReadFile(filepath.Join(dir, "made.json"))
		if err != nil {
			return nil, fmt.Errorf("read what the run made: %w", err)
		}
		if err := json.Unmarshal(raw, &l.made); err != nil {
			return nil, fmt.Errorf("read what the run made: %w", err)
		}
	} else {
		var err error
		if l.dir, err = os.MkdirTemp("", "zcp-e2e-live-"); err != nil {
			return nil, fmt.Errorf("create the output directory: %w", err)
		}
	}
	var err error
	if l.admin, err = platform.NewProjectAdminClientForClient(cfg["ZCP_FARM_ACCOUNT_TOKEN"], cfg["ZCP_API_HOST"], cfg["ZCP_FARM_CLIENT_ID"]); err != nil {
		return nil, fmt.Errorf("open the account: %w", err)
	}
	if l.z, err = platform.NewZeropsClient(cfg["ZCP_FARM_ACCOUNT_TOKEN"], cfg["ZCP_API_HOST"]); err != nil {
		return nil, fmt.Errorf("open the account: %w", err)
	}
	return l, nil
}

func (l *lab) close() { l.admin.Close() }

// name is what the run calls a project of its own; down deletes every one.
func (l *lab) name(role string) string { return "zcp-e2e-live-" + l.made.Stamp + "-" + role }

func (l *lab) save() error {
	raw, err := json.MarshalIndent(l.made, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(l.dir, "made.json"), raw, 0o600)
}

func (l *lab) project(ctx context.Context, role, yaml string) error {
	r, err := l.admin.CreateAndImportProject(ctx, yaml)
	if err != nil {
		return fmt.Errorf("create the %s project: %w", role, err)
	}
	return l.created(role, r)
}

func (l *lab) created(role string, r *platform.ImportResult) error {
	l.made.Projects[role] = r.ProjectID
	for _, s := range r.ServiceStacks {
		l.made.Services[role+"/"+s.Name] = s.ID
	}
	return l.save()
}

func (l *lab) token(ctx context.Context, role, name string) (string, error) {
	t, err := l.z.MintProjectScopedToken(ctx, l.cfg["ZCP_FARM_CLIENT_ID"], l.made.Projects[role], "zcp-e2e-live-"+name)
	if err != nil {
		return "", fmt.Errorf("mint the %s token: %w", name, err)
	}
	l.made.Tokens[name] = t.TokenID
	return t.Token, l.save()
}

// boxToken mints a key in sudo mode, which platform.MintProjectScopedToken
// never does: a Mate's key has none.
func (l *lab) boxToken(ctx context.Context) (string, error) {
	raw, err := json.Marshal(map[string]any{
		"name": "zcp-e2e-live-box", "roleCode": "NO_ACCESS", "sudo": true,
		"canViewFinances": false, "canEditFinances": false, "canCreateProjects": false,
		"projects": []any{map[string]any{"projectId": l.made.Projects["live"], "roleCode": "BASIC_USER"}},
	})
	if err != nil {
		return "", err
	}
	host := strings.TrimPrefix(l.cfg["ZCP_API_HOST"], "https://")
	body, err := call(ctx, http.MethodPost, "https://"+host+"/api/rest/public/client/"+l.cfg["ZCP_FARM_CLIENT_ID"]+"/integration-token", l.cfg["ZCP_FARM_ACCOUNT_TOKEN"], raw)
	if err != nil {
		return "", fmt.Errorf("mint the Box token: %w", err)
	}
	var out struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Token == "" {
		return "", errors.New("mint the Box token: Zerops answered no token")
	}
	l.made.Tokens["box"] = out.ID
	return out.Token, l.save()
}

func call(ctx context.Context, method, url, token string, body []byte, also ...int) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return out, nil
	}
	if slices.Contains(also, resp.StatusCode) {
		return out, nil
	}
	return nil, fmt.Errorf("%s %s: %d", method, req.URL.Path, resp.StatusCode)
}

func (l *lab) github(ctx context.Context, method, path string, in any, also ...int) ([]byte, error) {
	var raw []byte
	if in != nil {
		var err error
		if raw, err = json.Marshal(in); err != nil {
			return nil, err
		}
	}
	return call(ctx, method, "https://api.github.com"+path, l.cfg["ZCP_E2E_GITHUB_PAT_ADMIN"], raw, also...)
}

func (l *lab) repo(ctx context.Context, owner, name string) (string, error) {
	full := owner + "/" + name
	l.made.Repos = append(l.made.Repos, full)
	if err := l.save(); err != nil {
		return "", err
	}
	_, err := l.github(ctx, http.MethodPost, "/user/repos", map[string]any{"name": name, "private": true, "auto_init": true})
	return full, err
}

// ciRepo fills the repository whose push deploys fixgit from GitHub.
func (l *lab) ciRepo(ctx context.Context, repo string) error {
	token, err := l.token(ctx, "live", "ci")
	if err != nil {
		return err
	}
	raw, err := l.github(ctx, http.MethodGet, "/repos/"+repo+"/actions/secrets/public-key", nil)
	if err != nil {
		return err
	}
	var key struct {
		ID  string `json:"key_id"` //nolint:tagliatelle // GitHub's name
		Key string `json:"key"`
	}
	if err := json.Unmarshal(raw, &key); err != nil {
		return fmt.Errorf("read the repository's key: %w", err)
	}
	public, err := base64.StdEncoding.DecodeString(key.Key)
	if err != nil || len(public) != 32 {
		return errors.New("read the repository's key: not 32 bytes")
	}
	sealed, err := box.SealAnonymous(nil, []byte(token), (*[32]byte)(public), rand.Reader)
	if err != nil {
		return err
	}
	if _, err := l.github(ctx, http.MethodPut, "/repos/"+repo+"/actions/secrets/ZEROPS_TOKEN",
		map[string]any{"encrypted_value": base64.StdEncoding.EncodeToString(sealed), "key_id": key.ID}); err != nil {
		return err
	}
	for _, f := range []struct{ path, text string }{
		{"zerops.yml", ciZeropsYAML},
		{"server.js", "require('http').createServer((q, r) => r.end('ok')).listen(3000)\n"},
		{".github/workflows/deploy.yml", strings.ReplaceAll(ciWorkflow, "SERVICE_ID", l.made.Services["live/fixgit"])},
	} {
		if _, err := l.github(ctx, http.MethodPut, "/repos/"+repo+"/contents/"+f.path,
			map[string]any{"message": "e2e fixture", "content": base64.StdEncoding.EncodeToString([]byte(f.text))}); err != nil {
			return err
		}
	}
	return nil
}

// up creates the projects, repositories, tokens and services, and prepares
// the fixtures and the test binary in the two zcp containers.
func (l *lab) up(ctx context.Context, binary string) error {
	stamp := strconv.FormatInt(time.Now().Unix(), 36)
	l.made.Stamp = stamp
	raw, err := l.github(ctx, http.MethodGet, "/user", nil)
	if err != nil {
		return err
	}
	var user struct {
		Login string `json:"login"`
	}
	if err := json.Unmarshal(raw, &user); err != nil {
		return fmt.Errorf("read the GitHub user: %w", err)
	}
	ci, err := l.repo(ctx, user.Login, "gite2e-live-"+stamp+"-ci")
	if err != nil {
		return err
	}
	launch, err := l.repo(ctx, user.Login, "gite2e-live-"+stamp+"-launch")
	if err != nil {
		return err
	}

	for _, role := range []string{"live", "recipe"} {
		if err := l.project(ctx, role, "project:\n  name: "+l.name(role)+"\n  sshIsolation: \"vpn project\"\nservices: []\n"); err != nil {
			return err
		}
	}
	lt, err := l.z.MintDelegatedLaunchTokenIn(ctx, l.cfg["ZCP_FARM_CLIENT_ID"], "zcp-e2e-live-launch")
	if err != nil {
		return fmt.Errorf("mint the launch token: %w", err)
	}
	l.made.Tokens["launch"] = lt.TokenID
	if err := l.save(); err != nil {
		return err
	}
	// The production project is born under the launch key, as a launch makes it.
	admin, err := platform.NewProjectAdminClient(lt.Token, l.cfg["ZCP_API_HOST"]) //nolint:contextcheck // it takes none
	if err != nil {
		return fmt.Errorf("open the launch token: %w", err)
	}
	defer admin.Close()
	prod, err := admin.CreateAndImportProject(ctx, "project:\n  name: "+l.name("prod")+"\n"+prodServices)
	if err != nil {
		return fmt.Errorf("create the prod project: %w", err)
	}
	if err := l.created("prod", prod); err != nil {
		return err
	}

	key, err := l.token(ctx, "live", "live")
	if err != nil {
		return err
	}
	boxKey, err := l.boxToken(ctx)
	if err != nil {
		return err
	}
	recipeKey, err := l.token(ctx, "recipe", "recipe")
	if err != nil {
		return err
	}
	pat := l.cfg["ZCP_E2E_GITHUB_PAT_ADMIN"]
	for role, yaml := range map[string]string{
		"live": zcpService(4, true, map[string]string{"ZCP_API_KEY": key, "ZCP_E2E_BOX_KEY": boxKey, "ZCP_E2E_LAUNCH_KEY": lt.Token, "ZCP_E2E_LAUNCH_GIT_TOKEN": pat}) +
			strings.ReplaceAll(liveServices, "GIT_TOKEN_VALUE", strconv.Quote(pat)),
		"recipe": zcpService(2, false, map[string]string{"ZCP_API_KEY": recipeKey}),
	} {
		r, err := l.z.ImportServices(ctx, l.made.Projects[role], "services:\n"+yaml)
		if err != nil {
			return fmt.Errorf("import the %s services: %w", role, err)
		}
		r.ProjectID = l.made.Projects[role]
		if err := l.created(role, r); err != nil {
			return err
		}
	}
	if err := l.ciRepo(ctx, ci); err != nil {
		return err
	}
	for role, id := range l.made.Projects {
		if err := l.settled(ctx, role, id); err != nil {
			return err
		}
	}
	// fixgit's shell sees its imported secret only after a later variable write.
	if _, err := ops.EnvSetService(ctx, l.z, l.made.Services["live/fixgit"], "E2E_READY", "1", false); err != nil {
		return fmt.Errorf("write fixgit's variable: %w", err)
	}

	env := map[string]string{
		"ZCP_E2E_GIT_INIT_SERVICE": "fixinit", "ZCP_E2E_ENV_SERVICE": "fixinit",
		"ZCP_E2E_GIT_DELIVERY_SERVICE": "fixgit", "ZCP_E2E_GIT_DELIVERY_REMOTE": "https://github.com/" + ci, "ZCP_E2E_GIT_DELIVERY_FULLCHAIN": "1",
		"ZCP_E2E_LAUNCH_GIT_REMOTE": "https://github.com/" + launch, "ZCP_E2E_LAUNCH_PROJECT": l.name("launch"),
		"ZCP_E2E_PROD_PROJECT": l.made.Projects["prod"], "ZCP_E2E_PROD_SERVICE": l.made.Services["prod/web"],
		"ZCP_E2E_VERIFY_BROKEN_BLADE_SERVICE": "fixblade", "ZCP_E2E_VERIFY_HEALTHY_WEB_SERVICE": "fixweb",
		"ZCP_E2E_PROJECT_ID": l.made.Projects["live"],
		"ZCP_RECORD":         "1",
	}
	if err := l.container(ctx, "recipe", binary, map[string]string{"ZCP_E2E_RECIPE_PROJECT_ID": l.made.Projects["recipe"]}); err != nil {
		return err
	}
	if err := l.container(ctx, "live", binary, env); err != nil {
		return err
	}
	out, err := l.ssh(ctx, "live", strings.NewReader(strings.ReplaceAll(fixtures, "CI_REPO", ci)), "bash -s")
	if err != nil {
		return fmt.Errorf("prepare the fixtures: %w\n%s", err, out)
	}
	return nil
}

func (l *lab) settled(ctx context.Context, role, id string) error {
	return wait(ctx, "the "+role+" project's processes", 25*time.Minute, 10*time.Second, func() (bool, error) {
		ps, err := l.z.GetProjectProcessesDirect(ctx, id)
		if err != nil || len(ps) == 0 {
			return false, err
		}
		var open []error
		for _, p := range ps {
			if p.Status != "FINISHED" {
				open = append(open, fmt.Errorf("%s is %s", p.ActionName, p.Status))
			}
		}
		return len(open) == 0, errors.Join(open...)
	})
}

// container opens the project's VPN and puts the test binary, with the script
// that runs it, into its zcp service.
func (l *lab) container(ctx context.Context, role, binary string, env map[string]string) error {
	vpn := l.cfg.command("ZCP_E2E_LIVE_VPN", "{project}", l.made.Projects[role], "{pid}", strconv.Itoa(os.Getpid()))
	if err := wait(ctx, "the VPN of the "+role+" project", 5*time.Minute, 10*time.Second, func() (bool, error) {
		out, err := exec.CommandContext(ctx, vpn[0], vpn[1:]...).Output() //nolint:gosec // the maintainer's own setting
		words := strings.Fields(string(out))
		if err != nil || len(words) == 0 {
			return false, fmt.Errorf("%s: %w", vpn[0], errors.Join(err, errors.New("no zone")))
		}
		l.zones[role] = words[len(words)-1]
		return true, nil
	}); err != nil {
		return err
	}
	if err := wait(ctx, "zcp in the "+role+" project", 15*time.Minute, 10*time.Second, func() (bool, error) {
		out, err := l.ssh(ctx, role, nil, "zcp version && printenv ZCP_API_KEY > /dev/null")
		if err != nil {
			return false, fmt.Errorf("%w: %s", err, out)
		}
		fmt.Printf("%s: %s", role, out)
		return true, nil
	}); err != nil {
		return err
	}
	f, err := os.Open(binary)
	if err != nil {
		return err
	}
	defer f.Close()
	if out, err := l.ssh(ctx, role, f, "mkdir -p /var/www/runs && cat > /var/www/e2e-test && chmod +x /var/www/e2e-test"); err != nil {
		return fmt.Errorf("copy the tests to %s: %w: %s", role, err, out)
	}
	var script strings.Builder
	for k, v := range env {
		fmt.Fprintf(&script, "export %s=%q\n", k, v)
	}
	script.WriteString(runScript)
	if out, err := l.ssh(ctx, role, strings.NewReader(script.String()), "cat > /var/www/run.sh"); err != nil {
		return fmt.Errorf("write the run script to %s: %w: %s", role, err, out)
	}
	return nil
}

// ssh runs a command in the project's zcp container.
func (l *lab) ssh(ctx context.Context, role string, stdin io.Reader, command string) ([]byte, error) {
	args := append(l.cfg.command("ZCP_E2E_LIVE_SSH"),
		"-o", "BatchMode=yes", "-o", "ConnectTimeout=20", "-o", "ServerAliveInterval=15", "-o", "StrictHostKeyChecking=no",
		"-o", "UserKnownHostsFile=/dev/null", "-o", "LogLevel=ERROR", "zerops@zcp."+l.zones[role], command)
	cmd := exec.CommandContext(ctx, args[0], args[1:]...) //nolint:gosec // the maintainer's own setting
	cmd.Stdin = stdin
	return cmd.CombinedOutput()
}

// inContainer runs the tests detached, so a dropped connection ends nothing,
// and brings the log here.
func (l *lab) inContainer(ctx context.Context, role, name string, args ...string) ([]verdict, error) {
	log := "/var/www/runs/" + name + ".log"
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	if out, err := l.ssh(ctx, role, nil, "(setsid nohup bash /var/www/run.sh "+strings.Join(quoted, " ")+" > "+log+" 2>&1 < /dev/null &)"); err != nil {
		return nil, fmt.Errorf("start %s: %w: %s", name, err, out)
	}
	seen := 0
	ended := wait(ctx, "the run "+name, 160*time.Minute, 20*time.Second, func() (bool, error) {
		out, err := l.ssh(ctx, role, nil, "grep -E '^(--- |EXIT )' "+log+" || true")
		if err != nil {
			return false, err
		}
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		for _, line := range lines[min(seen, len(lines)):] {
			if line != "" {
				fmt.Println(time.Now().Format("15:04"), line)
				seen++
			}
		}
		return strings.HasPrefix(lines[len(lines)-1], "EXIT "), nil
	})
	raw, err := l.ssh(ctx, role, nil, "cat "+log)
	if err != nil {
		return nil, errors.Join(ended, fmt.Errorf("read the log of %s: %w", name, err))
	}
	file := filepath.Join(l.dir, name+".log")
	if err := os.WriteFile(file, raw, 0o600); err != nil {
		return nil, errors.Join(ended, err)
	}
	v := verdicts(raw, file)
	// The test binary exits 0 when no test failed, 1 when one did, and with
	// another number when it broke off. A pattern may leave this run no test.
	red := slices.ContainsFunc(v, func(v verdict) bool { return v.state == failed })
	if want := map[bool]string{false: "\nEXIT 0\n", true: "\nEXIT 1\n"}[red]; !bytes.HasSuffix(raw, []byte(want)) {
		ended = errors.Join(ended, fmt.Errorf("the run %s broke off: %s", name, file))
	}
	return v, ended
}

func (l *lab) onLaptop(ctx context.Context, tests ...string) ([]verdict, error) {
	name := "update-" + strconv.FormatInt(time.Now().Unix(), 36)
	key, err := l.token(ctx, "live", name)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "go", "test", "-tags", "e2e", "-count=1", "-v", "-timeout", "900s", "-run", "^("+strings.Join(tests, "|")+")$", "./e2e/") //nolint:gosec // this file's own test names
	cmd.Env = append(os.Environ(), "ZCP_API_KEY="+key, "ZCP_API_HOST="+l.cfg["ZCP_API_HOST"])
	raw, runErr := cmd.CombinedOutput()
	file := filepath.Join(l.dir, name+".log")
	if err := os.WriteFile(file, raw, 0o600); err != nil {
		return nil, err
	}
	v := verdicts(raw, file)
	if len(v) != len(tests) {
		return v, fmt.Errorf("the update tests broke off: %w: %s", runErr, file)
	}
	return v, nil
}

// down deletes what the run made; a second call deletes what the first could not.
func (l *lab) down(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Minute)
	defer cancel()
	var errs []error
	if l.made.Stamp != "" { // a cut run may have made a project it did not note
		all, err := l.z.ListProjects(ctx, l.cfg["ZCP_FARM_CLIENT_ID"])
		if err != nil {
			errs = append(errs, fmt.Errorf("list the projects: %w", err))
		}
		for _, p := range all {
			if role, ours := strings.CutPrefix(p.Name, l.name("")); ours {
				l.made.Projects[role] = p.ID
			}
		}
	}
	ends := map[string]string{}
	for role, id := range l.made.Projects {
		p, err := l.admin.DeleteProject(ctx, id)
		if err != nil && !said(err, "projectNotFound") {
			errs = append(errs, fmt.Errorf("the %s project %s: %w", role, id, err))
			continue
		}
		if p != nil {
			ends[role] = p.ID
		}
	}
	for role, id := range l.made.Projects {
		if end := ends[role]; end != "" {
			if err := l.deleted(ctx, role, end); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		if gone := l.cfg.command("ZCP_E2E_LIVE_VPN_GONE", "{project}", id); len(gone) > 0 {
			if out, err := exec.CommandContext(ctx, gone[0], gone[1:]...).CombinedOutput(); err != nil { //nolint:gosec // the maintainer's own setting
				errs = append(errs, fmt.Errorf("the VPN of the %s project %s: %w: %s", role, id, err, out))
			}
		}
		delete(l.made.Projects, role)
	}
	for name, id := range l.made.Tokens {
		// A token whose one project is gone is gone with it.
		if err := l.z.RevokeIntegrationToken(ctx, l.cfg["ZCP_FARM_CLIENT_ID"], id); err != nil && !said(err, "clientUserConnectionNotFound") {
			errs = append(errs, fmt.Errorf("the token %s: %w", name, err))
			continue
		}
		delete(l.made.Tokens, name)
	}
	var left []string
	for _, repo := range l.made.Repos {
		if _, err := l.github(ctx, http.MethodDelete, "/repos/"+repo, nil, http.StatusNotFound); err != nil {
			errs = append(errs, err)
			left = append(left, repo)
		}
	}
	l.made.Repos = left
	return errors.Join(append(errs, l.save())...)
}

// deleted waits for the end of the process that deletes a project. Zerops may
// drop the process with the project.
func (l *lab) deleted(ctx context.Context, role, process string) error {
	return wait(ctx, "the deletion of the "+role+" project", 5*time.Minute, 5*time.Second, func() (bool, error) {
		p, err := l.z.GetProcess(ctx, process)
		if err != nil {
			return said(err, "processNotFound") || said(err, "projectNotFound"), err
		}
		return p.Status == platform.ProcessStatusFinished, fmt.Errorf("it is %s", p.Status)
	})
}

func said(err error, code string) bool {
	var pe *platform.PlatformError
	return errors.As(err, &pe) && pe.APICode == code
}
