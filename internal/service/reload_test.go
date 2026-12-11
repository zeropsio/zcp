package service

import (
	"os"
	"os/exec"
	"slices"
	"testing"

	"github.com/zeropsio/zcp/internal/update"
)

// A reload ends every process under zcp but the server's own tree, as a restart of the unit would.
// witness: internal/service/reload.go | 		if c != server { → 		if true {
func TestService_RLSide_SideWorkSparesTheServerTree(t *testing.T) {
	t.Parallel()
	// 10 is zcp; 20 the server with its agent 21 and that agent's tool 22; 30 a build with child 31; 40 a git.
	parent := map[int]int{20: 10, 21: 20, 22: 21, 30: 10, 31: 30, 40: 10, 50: 1}
	got := sideWork(10, 20, parent)
	if want := []int{30, 31, 40}; !slices.Equal(got, want) {
		t.Errorf("sideWork = %v, want %v", got, want)
	}
}

// The zcp a reload execs adopts the server by pid and never marks itself a candidate's launch.
// witness: internal/service/reload.go | || strings.HasPrefix(kv, update.CandidateEnv+"=") { →  {
func TestService_RLEnv_AdoptionEnv(t *testing.T) {
	t.Parallel()
	env := []string{"A=1", update.CandidateEnv + "=1", adoptEnv + "=7", "B=2"}
	got := adoptionEnv(env, 42)
	if want := []string{"A=1", "B=2", adoptEnv + "=42"}; !slices.Equal(got, want) {
		t.Errorf("adoptionEnv = %v, want %v", got, want)
	}
}

// The adopted zcp reads ZCP_ADOPT once and clears it, so nothing it starts inherits the adoption.
// witness: internal/service/reload.go | os.Unsetenv(adoptEnv) → os.Getenv(adoptEnv)
func TestService_RLClear_AdoptedServerClearsTheVariable(t *testing.T) {
	t.Setenv(adoptEnv, "1234")
	if pid, ok := adoptedServer(); !ok || pid != 1234 {
		t.Fatalf("adoptedServer = %d %v, want 1234 true", pid, ok)
	}
	if _, set := os.LookupEnv(adoptEnv); set {
		t.Error("ZCP_ADOPT still set: the side work would inherit it")
	}
	t.Setenv(adoptEnv, "x")
	if pid, ok := adoptedServer(); !ok || pid != 0 {
		t.Errorf("a malformed ZCP_ADOPT = %d %v, want 0 true: never a second server", pid, ok)
	}
}

// A server found by pid (the reloaded zcp's view of its child) is supervised to its end, its exit
// status read as a started one's.
// witness: internal/service/service.go | 		return fmt.Errorf("%s exited: %w", name, &exec.ExitError{ProcessState: state}) → 		return nil
func TestService_RLSupervise_SuperviseAnAdoptedChild(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		code    string
		wantErr bool
	}{{"0", false}, {"3", true}} {
		cmd := exec.CommandContext(t.Context(), "sh", "-c", "sleep 0.2; exit "+tc.code) //nolint:gosec // the test's own two literal exit codes
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		child, err := os.FindProcess(cmd.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		err = superviseChild("sh", "sh", child, make(chan os.Signal, 1), nil)
		if (err != nil) != tc.wantErr {
			t.Errorf("exit %s: superviseChild = %v, want error %v", tc.code, err, tc.wantErr)
		}
	}
}
