// OMIT t.Parallel(): the case uses t.Setenv (ZCP_API_KEY, HOME, XDG_CONFIG_HOME).
package auth

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/auth/auth.go | if key == "" { → if false {
func TestResolve_AUKey_NoKeyIsRefusedWithAZcliLoginOnTheMachine(t *testing.T) {
	home := t.TempDir()
	for _, dir := range []string{filepath.Join(home, ".config", "zerops"), filepath.Join(home, "Library", "Application Support", "zerops")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cli.data"), []byte(`{"Token":"zcli-token"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("ZCP_API_KEY", "")

	_, err := Resolve(context.Background(), platform.NewMock().WithUserInfo(testUserInfo()).WithProjects([]platform.Project{testProject()}))

	var pe *platform.PlatformError
	if !errors.As(err, &pe) || pe.Code != platform.ErrAuthRequired {
		t.Fatalf("Resolve error = %v, want %s", err, platform.ErrAuthRequired)
	}
	if !strings.Contains(pe.Message, "ZCP_API_KEY") {
		t.Errorf("message = %q, want the variable named", pe.Message)
	}
}
