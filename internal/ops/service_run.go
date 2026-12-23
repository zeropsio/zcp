package ops

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/topology"
)

// A service's code is sshfs-mounted into the zcp container, and a command
// started there runs on zcp: its runtime and dependencies read file by file
// over the mount, on the container the agent itself runs in. `zcp run` runs
// the command in the service instead, over ssh, as `zcp git` runs git there.

// BuildServiceRunCommand is the remote command of a `zcp run` call: a script
// that changes into dir and runs argv, each argument through ShellQuote, so
// every byte the caller gave reaches the command as data. Like a `zcp git`
// call's (BuildBrokeredGitCommand) the script runs under /bin/sh whatever
// the login shell, ShellQuoted whole as its one -c argument. The command is
// not exec'd: a shell builtin (`command -v`, `test`) is a command too. Nor is
// it the script's last word, which a shell execs in its own place: the shell
// stays to say how the command ended, so one a signal ended — a `timeout`
// that fired, a process the kernel killed for memory — is its 128+n, where
// sshd would report a signalled top process and ssh end with its own 255.
// The script first moves its shell into a scope of its own (ownScopeStep):
// over ssh it would run under the platform agent's task limit. Node gets heap
// (NodeHeap.step), and the command the variables envFile exports, which the
// script removes ("" for none).
func BuildServiceRunCommand(dir string, argv []string, heap NodeHeap, envFile string) string {
	var b strings.Builder
	b.WriteString(ownScopeStep(ownScopeRun))
	if envFile != "" {
		file := ShellQuote(envFile)
		b.WriteString("if [ -r " + file + " ]; then . " + file + "; rm -f " + file + "; fi; ")
	}
	b.WriteString(heap.step())
	b.WriteString("cd ")
	b.WriteString(ShellQuote(dir))
	b.WriteString(" &&")
	for _, a := range argv {
		b.WriteByte(' ')
		b.WriteString(ShellQuote(a))
	}
	b.WriteString("; exit $?")
	return "/bin/sh -c " + ShellQuote(b.String())
}

// ServiceRunDir is the directory of host a `zcp run` call made from cwd runs
// in. zcp mounts host's /var/www at <CodeMountRoot>/<host> (platform.Mount),
// so a cwd in a folder of that mount names the same folder of the service,
// and the command runs there — typed in a package's folder, it runs in that
// package. From anywhere else it runs in checkout, where the service's code
// is.
func ServiceRunDir(host, checkout, cwd string) string {
	if !path.IsAbs(cwd) {
		return checkout
	}
	mount := path.Join(topology.CodeMountRoot, host)
	if rel, inMount := strings.CutPrefix(path.Clean(cwd), mount+"/"); inMount {
		return path.Join(topology.CodeMountRoot, rel)
	}
	return checkout
}

// RunInService runs argv in host at dir over ssh, Node given heap, the caller's
// stdin, stdout and stderr passed through, and returns the command's exit code.
// env reaches host as a file only its user reads: on the command line every
// process list there would show its values. When no
// answer of the command came back — ssh ended with its own 255, could not
// run, or ctx stopped it — it returns an error saying so, with exit code 255
// (or -1 when ssh did not end by itself). A stopped call's command may still
// be running in host: nothing but its own end, or a limit it was started
// under, stops it.
func RunInService(ctx context.Context, ssh SSHStdioRunner, host, dir string, argv []string, heap NodeHeap, env map[string]string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	envFile := ""
	if len(env) > 0 {
		envFile = "/tmp/.zcp-run-" + rand.Text()
		exports := strings.Builder{}
		for _, name := range slices.Sorted(maps.Keys(env)) {
			exports.WriteString("export " + name + "=" + ShellQuote(env[name]) + "\n")
		}
		exit, err := ssh.ExecSSHStdio(ctx, host, "umask 077 && cat > "+ShellQuote(envFile), strings.NewReader(exports.String()), io.Discard, stderr)
		if err != nil {
			return exit, fmt.Errorf("hand the command its variables over ssh: %w", err)
		}
		if exit == sshTransportExit {
			return exit, fmt.Errorf("ssh to %s failed (exit %d): the message above is ssh's own, not the command's answer", host, exit)
		}
		if exit != 0 {
			fmt.Fprintf(stderr, "zcp run: could not hand the command the variables the zerops.yaml checked out in %s sets (exit %d), so it runs with the container's own, whose addresses of other parts are main's\n", host, exit)
			envFile = ""
		}
	}
	exit, err := ssh.ExecSSHStdio(ctx, host, BuildServiceRunCommand(dir, argv, heap, envFile), stdin, stdout, stderr)
	if err != nil {
		return exit, fmt.Errorf("run the command over ssh: %w", err)
	}
	if exit == sshTransportExit {
		return exit, fmt.Errorf("ssh to %s failed (exit %d): the message above is ssh's own, not the command's answer", host, exit)
	}
	return exit, nil
}
