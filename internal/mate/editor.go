package mate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/zeropsio/zcp/internal/runtime"
)

const editorUnit = "zerops@vscode.service"
const editorPath = "/etc/systemd/system/" + editorUnit
const editorDropIn = `[Unit]
Description=A Mate has no editor
[Service]
Type=oneshot
RemainAfterExit=yes
Restart=no
ExecStartPre=
ExecStart=
ExecStart=/bin/true
ExecStartPost=
`

func EnabledInStore(path string) (bool, error) {
	lines, err := LoadLiveEnv(path)
	if err != nil {
		return false, fmt.Errorf("read Mate flag: %w", err)
	}
	for _, line := range lines {
		if value, ok := strings.CutPrefix(line, "ZCP_MATE_ENABLED="); ok {
			return runtime.EnvEnabled(value), nil
		}
	}
	return false, nil
}

func RunEditorCommand(name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, name, args...).Output()
}

type editor struct {
	unit string
	run  func(string, ...string) ([]byte, error)
	log  io.Writer
}

func EditorOff(run func(string, ...string) ([]byte, error), log io.Writer) {
	editor{editorPath, run, log}.off()
}

func EditorOn(run func(string, ...string) ([]byte, error), log io.Writer) {
	editor{editorPath, run, log}.on()
}

func (e editor) sudo(args ...string) bool {
	if _, err := e.run("sudo", args...); err != nil {
		fmt.Fprintf(e.log, "sudo %s: %v\n", strings.Join(args, " "), err)
		return false
	}
	return true
}

func (e editor) removeLink() bool {
	target, err := os.Readlink(e.unit)
	if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.EINVAL) {
		fmt.Fprintln(e.log, err)
	}
	return target == "/dev/null" && e.sudo("rm", "-f", e.unit)
}

func (e editor) install(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintln(e.log, err)
		return false
	}
	if string(data) == editorDropIn {
		return false
	}
	f, err := os.CreateTemp("", "no-editor-*.conf")
	if err != nil {
		fmt.Fprintln(e.log, err)
		return false
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(editorDropIn)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		fmt.Fprintln(e.log, err)
		return false
	}
	return e.sudo("mkdir", "-p", filepath.Dir(path)) && e.sudo("install", "-m", "0644", f.Name(), path)
}

func (e editor) off() {
	installed := e.install(e.unit + ".d/no-editor.conf")
	linked := e.removeLink()
	if installed || linked {
		e.sudo("systemctl", "daemon-reload")
	}
	pid, err := e.run("systemctl", "show", "-p", "MainPID", "--value", editorUnit)
	if err != nil {
		fmt.Fprintf(e.log, "systemctl show MainPID for %s: %v\n", editorUnit, err)
	} else if strings.TrimSpace(string(pid)) == "0" {
		return
	}
	e.sudo("systemctl", "stop", "--no-block", editorUnit)
	e.sudo("systemctl", "reset-failed", editorUnit)
}

func (e editor) on() {
	path := e.unit + ".d/no-editor.conf"
	_, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintln(e.log, err)
	}
	removed := err == nil && e.sudo("rm", "-f", path)
	if removed {
		e.sudo("rmdir", "--ignore-fail-on-non-empty", filepath.Dir(path))
	}
	linked := e.removeLink()
	if removed || linked {
		e.sudo("systemctl", "daemon-reload")
	}
}
