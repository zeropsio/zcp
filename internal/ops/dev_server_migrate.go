package ops

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/devsup"
	"gopkg.in/yaml.v3"
)

// A dev service whose dev setup predates the supervisor moves onto it on its
// first zerops_dev_server start: its run.start becomes zcp-devsup
// (docs/spec-mate.md §2.8a.2), the repo gains the declaration of the server
// being started, and the dev service is redeployed once from inside, which
// keeps uncommitted work. Nothing is left on the old path.

// DevsupStart is the dev setup's run.start under the supervisor.
const DevsupStart = "zcp-devsup run"

// DevsupStartFor is the dev setup's run.start for a supervisor whose repository
// root is root: DevsupStart for "" (variant A, /var/www), else `zcp-devsup run
// --root <root>` — a variant-B dev service's code volume, where the shared
// declaration lives (docs/spec-mate.md §2.8a.2).
func DevsupStartFor(root string) string {
	if root == "" {
		return DevsupStart
	}
	return DevsupStart + " --root " + shellWord(root)
}

// plainWordRe is a shell word that needs no quoting.
var plainWordRe = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)

// shellWord is s as one shell word: as it is when it needs no quoting.
func shellWord(s string) string {
	if plainWordRe.MatchString(s) {
		return s
	}
	return shellQuote(s)
}

// DevsupAsset is the release asset zcp-devsup ships as.
const DevsupAsset = "zcp-devsup-linux-amd64"

// devsupURLRe bounds a download URL to what the prepareCommands line carries
// inside single quotes.
var devsupURLRe = regexp.MustCompile(`^https?://[A-Za-z0-9._~:/?#\[\]@!$&()*+,;=%-]+/` + DevsupAsset + `$`)

// DevsupURL checks override (ZCP_DEVSUP_URL, a dev build's own upload), the
// download a dev setup installs zcp-devsup from in place of the file Zerops
// puts in every container; "" when there is none.
func DevsupURL(override string) (string, error) {
	if override != "" && !devsupURLRe.MatchString(override) {
		return "", fmt.Errorf("ZCP_DEVSUP_URL %q is not an http(s) URL ending in /%s", override, DevsupAsset)
	}
	return override, nil
}

// DevsupPrepareCommand is the run.prepareCommands line that installs
// zcp-devsup into the runtime image (never $HOME: a redeploy loses it); wget
// stands in where the base has no curl (Alpine).
func DevsupPrepareCommand(url string) string {
	return "sudo sh -c 'u=" + url + "; f=/usr/local/bin/zcp-devsup; " +
		`if command -v curl >/dev/null; then curl -fsSL "$u" -o "$f"; else wget -qO "$f" "$u"; fi && chmod 0755 "$f"'`
}

// AdoptSupervisorYAML puts the dev setup's run under the supervisor: run.start
// becomes DevsupStartFor(root), where root is the repository root the
// supervisor runs on ("" for /var/www). Every container has zcp-devsup on its
// PATH, so nothing installs it, unless url (ZCP_DEVSUP_URL) names another
// build. A download line the setup already carries stays as written. The lines
// are spliced into data so nothing else the user wrote changes. setup names
// the dev setup; empty picks the only setup, else the one named after
// hostname, else the one named "dev". It returns the setup it changed;
// changed is false when the setup already runs the supervisor.
func AdoptSupervisorYAML(data []byte, setup, hostname, url, root string) (out []byte, used string, changed bool, err error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, "", false, fmt.Errorf("zerops.yaml: %w", err)
	}
	entry, setup, err := devSetupEntry(&doc, setup, hostname)
	if err != nil {
		return nil, "", false, err
	}
	run := mappingValue(entry, "run")
	if run != nil && run.Kind != yaml.MappingNode {
		return nil, "", false, fmt.Errorf("zerops.yaml setup %q: run is not a mapping", setup)
	}
	want := supervisorLines{start: DevsupStartFor(root)}
	if url != "" && devsupInstallLine(run) == "" {
		want.prepare = DevsupPrepareCommand(url)
	}
	src := newYAMLSource(data, &doc)
	splices, err := supervisorSplices(src, entry, run, setup, want)
	if err != nil || len(splices) == 0 {
		return data, setup, false, err
	}
	out = src.apply(splices)
	if err := spliceVerified(data, out, setup, want); err != nil {
		return nil, "", false, fmt.Errorf("zerops.yaml setup %q: %w; set its run.start to %s by hand", setup, err, want.start)
	}
	return out, setup, true, nil
}

// devsupInstallLine is the zcp-devsup install line in run's prepareCommands,
// "" when it carries none.
func devsupInstallLine(run *yaml.Node) string {
	prepare := mappingValue(run, "prepareCommands")
	if prepare == nil || prepare.Kind != yaml.SequenceNode {
		return ""
	}
	for _, item := range prepare.Content {
		if isDevsupInstall(item) {
			return item.Value
		}
	}
	return ""
}

// isDevsupInstall reports whether a prepareCommands item downloads zcp-devsup.
func isDevsupInstall(item *yaml.Node) bool {
	return item.Kind == yaml.ScalarNode && strings.Contains(item.Value, "/"+DevsupAsset)
}

// devSetupName is the setup a dev service deploys when none is named after it.
const devSetupName = "dev"

// devSetupEntry finds the dev setup's mapping and the setup's name.
func devSetupEntry(doc *yaml.Node, setup, hostname string) (*yaml.Node, string, error) {
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return nil, "", errors.New("zerops.yaml is empty")
	}
	zerops := mappingValue(doc.Content[0], "zerops")
	if zerops == nil || zerops.Kind != yaml.SequenceNode {
		return nil, "", errors.New("zerops.yaml has no zerops: list")
	}
	entries := map[string]*yaml.Node{}
	var names []string
	for _, entry := range zerops.Content {
		if name := mappingValue(entry, "setup"); name != nil {
			entries[name.Value] = entry
			names = append(names, name.Value)
		}
	}
	if setup == "" {
		switch {
		case len(names) == 1:
			setup = names[0]
		case entries[hostname] != nil:
			setup = hostname
		case entries[devSetupName] != nil:
			setup = devSetupName
		default:
			return nil, "", fmt.Errorf("zerops.yaml has several setups (%s) and none is named %s or dev — zcp cannot tell the dev setup", strings.Join(names, ", "), hostname)
		}
	}
	entry := entries[setup]
	if entry == nil {
		return nil, "", fmt.Errorf("zerops.yaml has no setup %q (setups: %s)", setup, strings.Join(names, ", "))
	}
	return entry, setup, nil
}

// mappingValue is the value of key in mapping m, nil when absent.
func mappingValue(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// readZeropsYAMLCmd prints the zerops.yaml (or zerops.yml) in dir after a
// line naming the file.
func readZeropsYAMLCmd(dir string) string {
	q := shellQuote(dir)
	return `for f in zerops.yaml zerops.yml; do if [ -f ` + q + `/"$f" ]; then echo "@@zcp-file $f"; cat ` + q + `/"$f"; exit 0; fi; done; echo "@@zcp-file -"`
}

// ReadRepoConfigFile reads the repo config file in hostname's dir —
// zerops.yaml, else zerops.yml — and names the one it read; file is "" when
// dir holds neither.
func ReadRepoConfigFile(ctx context.Context, ssh SSHDeployer, hostname, dir string) (file, content string, err error) {
	out, err := ssh.ExecSSH(ctx, hostname, readZeropsYAMLCmd(dir))
	if err != nil {
		return "", "", fmt.Errorf("read zerops.yaml (or zerops.yml) on %s: %w", hostname, err)
	}
	head, body, _ := strings.Cut(string(out), "\n")
	file, ok := strings.CutPrefix(strings.TrimSpace(head), "@@zcp-file ")
	if !ok || file == "-" {
		return "", "", nil
	}
	return file, body, nil
}

// ReadConfigFileBeforeBranch reads file of the HQ repository checked out in
// hostname's dir as it stood on main where the branch checked out there left
// it, "" when main held none; a read that did not run is an error, never "".
// A blobless checkout fetches the old content from HQ (LeaseDeps.gitSSH).
func ReadConfigFileBeforeBranch(ctx context.Context, d LeaseDeps, hostname, dir, file string) (string, error) {
	g := leaseGitRead + shellQuote(cmp.Or(dir, LeaseWorkDir))
	out, err := d.gitSSH(true).ExecSSH(ctx, hostname,
		"base=$("+g+" merge-base HEAD refs/remotes/origin/main); case $? in 0) ;; 1) exit 0;; *) exit 3;; esac; "+
			"held=$("+g+" ls-tree --name-only \"$base\" -- "+shellQuote(file)+") || exit 3; "+
			"[ -n \"$held\" ] || exit 0; "+g+" show \"$base:\"./"+shellQuote(file))
	if err != nil {
		return "", fmt.Errorf("read %s before the branch on %s: %w", file, hostname, err)
	}
	return string(out), nil
}

// BranchFiles are the paths commit head of the HQ repository checked out in
// hostname's dir changes against main where its branch left it; none where
// the two share no history, and an error where the read did not run.
func BranchFiles(ctx context.Context, d LeaseDeps, hostname, dir, head string) ([]string, error) {
	g := leaseGitRead + shellQuote(cmp.Or(dir, LeaseWorkDir))
	out, err := d.gitSSH(true).ExecSSH(ctx, hostname,
		"start=$("+g+" merge-base "+shellQuote(head)+" refs/remotes/origin/main); case $? in 0) ;; 1) exit 0;; *) exit 4;; esac; "+
			g+" -c core.quotePath=false diff --name-only --no-renames \"$start\" "+shellQuote(head))
	if err != nil {
		return nil, fmt.Errorf("read the files the branch changes on %s: %w", hostname, err)
	}
	return strings.FieldsFunc(string(out), func(r rune) bool { return r == '\n' }), nil
}

// PublicAddressesInCode are the public addresses under label, a project's
// subdomain label, that the files committed in hostname's dir hold: file by
// file, each once. The zerops.yaml, the .zcp folder and Markdown are no code.
func PublicAddressesInCode(ctx context.Context, d LeaseDeps, hostname, dir, label string) (map[string][]string, error) {
	found := map[string][]string{}
	if label == "" {
		return found, nil
	}
	out, err := d.gitSSH(true).ExecSSH(ctx, hostname, leaseGitRead+shellQuote(cmp.Or(dir, LeaseWorkDir))+
		" grep -IozE --no-color --no-line-number --threads=1 -e "+shellQuote("https://[A-Za-z0-9-]+-"+label+`(-[0-9]+)?\.[A-Za-z0-9.-]+`)+
		" HEAD -- . ':(exclude)*.md' ':(exclude,glob)**/.zcp/**' ':(exclude)*zerops.yaml' ':(exclude)*zerops.yml' | tr '\\000' ' '")
	if err != nil {
		return nil, fmt.Errorf("read the addresses in the code on %s: %w", hostname, err)
	}
	for line := range strings.Lines(string(out)) {
		held, address, ok := strings.Cut(strings.TrimRight(line, "\n"), " https://")
		file, isHead := strings.CutPrefix(held, "HEAD:")
		if address = "https://" + address; ok && isHead && !slices.Contains(found[file], address) {
			found[file] = append(found[file], address)
		}
	}
	return found, nil
}

// CodeNames says whether a file committed in hostname's dir, Markdown aside,
// holds word.
func CodeNames(ctx context.Context, d LeaseDeps, hostname, dir, word string) (bool, error) {
	out, err := d.gitSSH(true).ExecSSH(ctx, hostname, leaseGitRead+shellQuote(cmp.Or(dir, LeaseWorkDir))+
		" grep -Iqw --threads=1 -e "+shellQuote(word)+" HEAD -- . ':(exclude)*.md'; case $? in 0) echo named ;; 1) ;; *) exit 3 ;; esac")
	if err != nil {
		return false, fmt.Errorf("look for %s in the code on %s: %w", word, hostname, err)
	}
	return strings.TrimSpace(string(out)) == "named", nil
}

// ReadDevServerDeclaration reads .zcp/dev-servers.json in hostname's dir, ""
// when it holds none; an error when it did not read.
func ReadDevServerDeclaration(ctx context.Context, ssh SSHDeployer, hostname, dir string) (string, error) {
	path := shellQuote(strings.TrimSuffix(cmp.Or(dir, LeaseWorkDir), "/") + "/" + devsup.DeclarationPath)
	out, err := ssh.ExecSSH(ctx, hostname, "if [ -e "+path+" ]; then cat "+path+"; fi")
	if err != nil {
		return "", fmt.Errorf("read %s on %s: %w", devsup.DeclarationPath, hostname, err)
	}
	return string(out), nil
}

// DevSetupAdoption is what AdoptSupervisorInDevSetup did to a dev setup.
type DevSetupAdoption struct {
	// File is the config file's name (zerops.yaml or zerops.yml), Setup the
	// dev setup's.
	File, Setup string
	// Changed is false when the setup already runs the supervisor.
	Changed bool
}

// AdoptSupervisorInDevSetup rewrites the zerops.yaml in hostname's dir — the
// folder its deploy runs from, "" for /var/www — so its dev setup runs the
// supervisor on the repository root given as root (AdoptSupervisorYAML).
func AdoptSupervisorInDevSetup(ctx context.Context, ssh SSHDeployer, hostname, setup, url, dir, root string) (DevSetupAdoption, error) {
	var a DevSetupAdoption
	var err error
	a.File, a.Setup, a.Changed, err = rewriteDevSetup(ctx, ssh, hostname, dir, func(data []byte) ([]byte, string, bool, error) {
		return AdoptSupervisorYAML(data, setup, hostname, url, root)
	})
	return a, err
}

// ReplaceDevsupDownloadYAML takes the zcp-devsup download line out of the dev
// setup, so its container runs the file Zerops puts there, or points it at url
// (ZCP_DEVSUP_URL) when that is set. It changes nothing else. from is the
// download the line named, "" when the setup carries no such line or it names
// url already. setup is picked as in AdoptSupervisorYAML.
func ReplaceDevsupDownloadYAML(data []byte, setup, hostname, url string) (out []byte, used, from string, err error) {
	if !bytes.Contains(data, []byte("/"+DevsupAsset)) {
		return data, setup, "", nil
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, "", "", fmt.Errorf("zerops.yaml: %w", err)
	}
	entry, setup, err := devSetupEntry(&doc, setup, hostname)
	if err != nil {
		return nil, "", "", err
	}
	run := mappingValue(entry, "run")
	line := devsupInstallLine(run)
	want := supervisorLines{dropPrepare: url == ""}
	if url != "" {
		want.prepare = DevsupPrepareCommand(url)
	}
	if line == "" || line == want.prepare {
		return data, setup, "", nil
	}
	src := newYAMLSource(data, &doc)
	var splices []splice
	byHand := "remove its zcp-devsup line from run.prepareCommands by hand"
	if want.dropPrepare {
		splices, err = dropPrepareSplices(src, run)
	} else {
		byHand = "replace its zcp-devsup line in run.prepareCommands by hand with: " + want.prepare
		splices, err = prepareSplice(src, mappingValue(run, "prepareCommands"), setup, want.prepare)
	}
	if err == nil {
		out = src.apply(splices)
		err = spliceVerified(data, out, setup, want)
	}
	if err != nil {
		return nil, "", "", fmt.Errorf("zerops.yaml setup %q: %w; %s", setup, err, byHand)
	}
	return out, setup, pinnedDownload(line), nil
}

// pinnedDownload is the URL a zcp-devsup install line downloads, the whole
// line when it is not one zcp wrote.
func pinnedDownload(line string) string {
	_, rest, ok := strings.Cut(line, "u=")
	url, _, end := strings.Cut(rest, ";")
	if !ok || !end || !strings.HasSuffix(url, "/"+DevsupAsset) {
		return line
	}
	return url
}

// ReplaceDevsupDownloadInDevSetup is ReplaceDevsupDownloadYAML on the
// zerops.yaml in hostname's dir (as AdoptSupervisorInDevSetup); from is ""
// when nothing changed.
func ReplaceDevsupDownloadInDevSetup(ctx context.Context, ssh SSHDeployer, hostname, setup, url, dir string) (file, used, from string, err error) {
	file, used, _, err = rewriteDevSetup(ctx, ssh, hostname, dir, func(data []byte) ([]byte, string, bool, error) {
		out, used, replaced, err := ReplaceDevsupDownloadYAML(data, setup, hostname, url)
		from = replaced
		return out, used, replaced != "", err
	})
	if err != nil {
		return file, used, "", err
	}
	return file, used, from, nil
}

// rewriteDevSetup reads the zerops.yaml (or zerops.yml) in hostname's dir, ""
// for /var/www, and writes back what edit makes of it when edit changed it.
func rewriteDevSetup(ctx context.Context, ssh SSHDeployer, hostname, dir string, edit func([]byte) ([]byte, string, bool, error)) (file, used string, changed bool, err error) {
	if dir == "" {
		dir = DevRepoRoot
	}
	readCtx, cancel := context.WithTimeout(ctx, containerIdentityTimeout)
	defer cancel()
	file, body, err := ReadRepoConfigFile(readCtx, ssh, hostname, dir)
	if err != nil {
		return "", "", false, err
	}
	if file == "" {
		return "", "", false, fmt.Errorf("%s has no zerops.yaml (or zerops.yml) in %s", hostname, dir)
	}
	updated, used, changed, err := edit([]byte(body))
	if err != nil {
		// The parse and splice messages name the config file generically; the
		// file is known here, so the agent is told its real name and never
		// has reason to rename it.
		return file, used, false, configFileError{err: err, file: file}
	}
	if !changed {
		return file, used, false, nil
	}
	target := strings.TrimSuffix(dir, "/") + "/" + file
	cmd := fmt.Sprintf(`printf '%%s' %s > %s && mv -f %s %s`,
		shellQuote(string(updated)), shellQuote(target+".zcp-tmp"), shellQuote(target+".zcp-tmp"), shellQuote(target))
	writeCtx, cancelWrite := context.WithTimeout(ctx, containerIdentityTimeout)
	defer cancelWrite()
	if _, err := ssh.ExecSSH(writeCtx, hostname, cmd); err != nil {
		return file, used, false, fmt.Errorf("write %s on %s: %w", file, hostname, err)
	}
	return file, used, true, nil
}

// crewCopiesCmd prints a line per crew copy (a git worktree in .crew/<name>),
// another for one git cannot read, a folder that lost its .git among them.
const crewCopiesCmd = `cd '` + DevRepoRoot + `/.crew' 2>/dev/null || exit 0; for d in */; do d=${d%/}; [ -e "$d/.git" ] || [ -n "$(ls -A "$d" 2>&1)" ] || continue; if [ -e "$d/.git" ] && GIT_OPTIONAL_LOCKS=0 git -C "$d" rev-parse --git-dir >/dev/null 2>&1; then echo "@@zcp-crew-copy $d"; else echo "@@zcp-crew-unread $d"; fi; done`

// CrewCopiesHolding names hostname's crew copies (.crew/<name>) with the files
// a redeploy would lose (checkoutHolds). A copy that cannot be read counts, and
// alone: git's walk of the others stops at it.
func CrewCopiesHolding(ctx context.Context, ssh SSHDeployer, hostname string) ([]string, error) {
	listCtx, cancel := context.WithTimeout(ctx, containerIdentityTimeout)
	defer cancel()
	out, err := ssh.ExecSSH(listCtx, hostname, crewCopiesCmd)
	if err != nil {
		return nil, fmt.Errorf("read the crew copies on %s: %w", hostname, err)
	}
	var held, unread []string
	for line := range strings.Lines(string(out)) {
		if name, ok := strings.CutPrefix(strings.TrimSpace(line), "@@zcp-crew-unread "); ok {
			unread = append(unread, ".crew/"+name+" (git cannot read it)")
		}
	}
	if len(unread) > 0 {
		return unread, nil
	}
	for line := range strings.Lines(string(out)) {
		name, ok := strings.CutPrefix(strings.TrimSpace(line), "@@zcp-crew-copy ")
		if !ok {
			continue
		}
		files, err := crewCopyHolds(ctx, ssh, hostname, DevRepoRoot+"/.crew/"+name)
		switch {
		case err != nil:
			held = append(held, fmt.Sprintf(".crew/%s (not read, try again: %v)", name, err))
		case len(files) > 0:
			more := ""
			if n := len(files) - ignoredNamesShown; n > 0 {
				files, more = files[:ignoredNamesShown], fmt.Sprintf(" and %d more", n)
			}
			held = append(held, ".crew/"+name+" ("+strings.Join(files, ", ")+more+")")
		}
	}
	return held, nil
}

// crewCopyHolds is checkoutHolds with the files named from the copy's folder.
func crewCopyHolds(ctx context.Context, ssh SSHDeployer, hostname, copyPath string) ([]string, error) {
	readCtx, cancel := context.WithTimeout(ctx, containerIdentityTimeout)
	defer cancel()
	files, err := checkoutHolds(readCtx, ssh, hostname, copyPath)
	for i, file := range files {
		files[i] = strings.Replace(file, copyPath+"/", "", 1)
	}
	return files, err
}

// DeclareDevServerForStart writes the declaration entry a start of p asks for
// on a dev service without the supervisor yet, and returns the server's name.
func DeclareDevServerForStart(ctx context.Context, ssh SSHDeployer, p DevServerParams) (string, error) {
	ds, err := ReadDevServers(ctx, ssh, p.Hostname, p.Root)
	var noSup *NoSupervisorError
	if err != nil && !errors.As(err, &noSup) {
		return "", err
	}
	if ds.DeclarationErr != nil {
		return "", declarationProblem(ds)
	}
	name, err := resolveServerName(p, ds, true)
	if err != nil {
		return "", err
	}
	declared, isDeclared := ds.Server(name)
	want, err := wantedServer(p, name, declared, isDeclared, isDeclared, false)
	if err != nil {
		return "", err
	}
	if decl, changed := DeclareDevServer(ds.Declared, want); changed {
		if err := WriteDevDeclaration(ctx, ssh, p.Hostname, p.Root, decl); err != nil {
			return "", err
		}
	}
	return name, nil
}

// DevServersAfterDeploy reads hostname's dev servers right after a deploy
// replaced its container: the supervisor starts every declared server by
// itself, so a dev service with exactly one declared server reports it as
// its start would (health probe on its port). *NoSupervisorError when its
// dev setup does not run the supervisor.
func DevServersAfterDeploy(ctx context.Context, ssh SSHDeployer, hostname, root string) (*DevServers, *DevServerResult, error) {
	ds, err := ReadDevServers(ctx, ssh, hostname, root)
	if err != nil {
		return nil, nil, err
	}
	servers := ds.Servers()
	if len(servers) != 1 {
		return ds, nil, nil
	}
	server := servers[0]
	result := newResult(devServerActionStart, hostname, server.Name)
	st := ds.State.Servers[server.Name]
	result.LogFile, result.PID = st.LogPath, st.Pid
	switch {
	case st.Status == devsup.StatusCrashed:
		applyCrash(ctx, ssh, result, server.Name, st)
	case st.Status == devsup.StatusStopped || st.Status == "":
		// Declared with autostart false, or not run by this supervisor.
		result.Reason = reasonStopped
		result.Message = fmt.Sprintf("Dev server %s is declared but not running; start it with zerops_dev_server action=start hostname=%s.", serverLabel(hostname, server.Name), hostname)
	case server.Port == 0:
		result.Message = fmt.Sprintf("Dev server %s is %s under the supervisor.", serverLabel(hostname, server.Name), st.Status)
	default:
		if result, err = probeStarted(ctx, ssh, ds, result, DevServerParams{Hostname: hostname}, server.Name, server.Port, ds.ReadAt); err != nil {
			return nil, nil, err
		}
	}
	result.settle(ds)
	return ds, result, nil
}
