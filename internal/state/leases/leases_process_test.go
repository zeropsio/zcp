package leases

import (
	"bufio"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/state"
)

const folderEnv = "ZCP_LEASES_TEST_FOLDER"

// TestMain lets this test binary be the other process of LE-TWO.
func TestMain(m *testing.M) {
	if folder := os.Getenv(folderEnv); folder != "" {
		_, _ = os.Stdout.WriteString("ready\n")
		if err := count(state.At(folder)); err != nil {
			panic(err)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// count adds one to the record's stable number a hundred times.
func count(dir state.Dir) error {
	for range 100 {
		held, err := Hold(dir, "devpool-1")
		if err != nil {
			return err
		}
		rec, _, err := held.Read()
		if err != nil {
			return err
		}
		rec.StableNumber++
		if err := held.Write(rec); err != nil {
			return err
		}
		held.Release()
	}
	return nil
}

// witness: internal/state/leases/leases.go | Every: 50 * time.Millisecond} → Every: 50 * time.Millisecond, Shared: true}
func TestHold_LETwo_TwoProcessesLoseNoChange(t *testing.T) {
	t.Parallel()
	folder, dir := recorded(t)
	held, err := Hold(dir, "devpool-1")
	if err != nil {
		t.Fatal(err)
	}
	others := make([]*exec.Cmd, 0, 2)
	for range 2 {
		cmd := exec.CommandContext(t.Context(), os.Args[0]) //nolint:gosec // re-runs this test binary
		cmd.Env = append(os.Environ(), folderEnv+"="+folder)
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if said, err := bufio.NewReader(out).ReadString('\n'); err != nil {
			t.Fatalf("the other process said %q (%v)", said, err)
		}
		others = append(others, cmd)
	}
	time.Sleep(150 * time.Millisecond) // both have asked for it by now
	if rec, _, err := held.Read(); err != nil || rec.StableNumber != 0 {
		t.Errorf("while this one holds it the record says %d (%v), want no change", rec.StableNumber, err)
	}
	held.Release()
	for _, cmd := range others {
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	if rec, _, err := Read(dir, "devpool-1"); err != nil || rec.StableNumber != 200 {
		t.Errorf("after two hundred changes the record says %s (%v)", strconv.Itoa(rec.StableNumber), err)
	}
}
