package mate

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const wantDropIn = `[Unit]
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

// witness: internal/mate/editor.go | if string(data) == editorDropIn { → if string(data) != editorDropIn {
func TestEditorOff_EODropin_ReloadsBeforeStopping(t *testing.T) {
	for _, tt := range []struct {
		name, text, pid string
		linked, fail    bool
		want            string
	}{
		{"fresh", "", "0", false, false, "mkdir install daemon-reload"},
		{"idle", wantDropIn, "0", false, false, ""},
		{"running", wantDropIn, "42", false, false, "stop reset-failed"},
		{"linked", wantDropIn, "0", true, false, "rm daemon-reload"},
		{"different", "old", "42", true, false, "mkdir install rm daemon-reload stop reset-failed"},
		{"install failed", "", "42", false, true, "mkdir install stop reset-failed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			unit := filepath.Join(t.TempDir(), "zerops@vscode.service")
			dir := unit + ".d"
			path := filepath.Join(dir, "no-editor.conf")
			if tt.text != "" {
				if err := os.Mkdir(dir, 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(tt.text), 0644); err != nil {
					t.Fatal(err)
				}
			}
			if tt.linked {
				if err := os.Symlink("/dev/null", unit); err != nil {
					t.Fatal(err)
				}
			}
			var calls []string
			var log bytes.Buffer
			run := func(name string, args ...string) ([]byte, error) {
				cmd := name + " " + strings.Join(args, " ")
				switch cmd {
				case "systemctl show -p MainPID --value zerops@vscode.service":
					return []byte(tt.pid + "\n"), nil
				case "sudo mkdir -p " + dir, "sudo rm -f " + unit:
					calls = append(calls, args[0])
				case "sudo systemctl daemon-reload", "sudo systemctl stop --no-block zerops@vscode.service", "sudo systemctl reset-failed zerops@vscode.service":
					calls = append(calls, args[1])
				default:
					if len(args) != 5 || cmd != "sudo install -m 0644 "+args[3]+" "+path {
						t.Fatalf("unexpected command %s", cmd)
					}
					data, err := os.ReadFile(args[3])
					if err != nil || string(data) != wantDropIn {
						t.Fatalf("drop-in %q, %v", data, err)
					}
					calls = append(calls, "install")
					if tt.fail {
						return nil, errors.New("write failed")
					}
				}
				return nil, nil
			}
			editor{unit, run, &log}.off()
			if got := strings.Join(calls, " "); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
			if strings.Contains(log.String(), "write failed") != tt.fail || strings.Count(log.String(), "\n") > 1 || !tt.fail && log.Len() != 0 {
				t.Errorf("log %q", log.String())
			}
		})
	}
}

// witness: internal/mate/editor.go | if removed || linked { → if removed && linked {
func TestEditorOn_EORestore_RemovesOnlyOurOverrides(t *testing.T) {
	for _, tt := range []struct {
		name           string
		dropIn, linked bool
		want           string
	}{
		{"both", true, true, "rm rmdir rm daemon-reload"},
		{"drop-in", true, false, "rm rmdir daemon-reload"},
		{"link", false, true, "rm daemon-reload"},
		{"neither", false, false, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			unit := filepath.Join(t.TempDir(), "zerops@vscode.service")
			dir := unit + ".d"
			path := filepath.Join(dir, "no-editor.conf")
			if tt.linked {
				if err := os.Symlink("/dev/null", unit); err != nil {
					t.Fatal(err)
				}
			}
			if tt.dropIn {
				if err := os.Mkdir(dir, 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(wantDropIn), 0644); err != nil {
					t.Fatal(err)
				}
			}
			var calls []string
			var log bytes.Buffer
			run := func(name string, args ...string) ([]byte, error) {
				cmd := name + " " + strings.Join(args, " ")
				switch cmd {
				case "sudo rm -f " + path, "sudo rm -f " + unit, "sudo rmdir --ignore-fail-on-non-empty " + dir:
					calls = append(calls, args[0])
				case "sudo systemctl daemon-reload":
					calls = append(calls, args[1])
				default:
					t.Fatalf("unexpected command %s", cmd)
				}
				return nil, nil
			}
			editor{unit, run, &log}.on()
			if got := strings.Join(calls, " "); got != tt.want || log.Len() != 0 {
				t.Errorf("got %q, want %q, log %q", got, tt.want, log.String())
			}
		})
	}
}
