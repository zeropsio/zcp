package devsup

import (
	"testing"
	"time"
)

// witness: internal/devsup/run_lock_unix.go | err = flock(fd, unix.LOCK_EX|unix.LOCK_NB) → err = flock(fd, unix.LOCK_SH|unix.LOCK_NB)
func TestHoldStateDir_RLOne_ASecondWaitsUntilTheFirstExits(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	release1, err := HoldStateDir(dir, func() { t.Error("the first holder waited on an empty state dir") })
	if err != nil {
		t.Fatal(err)
	}
	waited := make(chan struct{})
	held := make(chan func(), 1)
	go func() {
		release2, err := HoldStateDir(dir, func() { close(waited) })
		if err != nil {
			t.Error(err)
			release2 = func() {}
		}
		held <- release2
	}()
	select {
	case <-waited:
	case release2 := <-held:
		release2()
		release1()
		t.Fatal("a second supervisor ran beside the first")
	case <-time.After(5 * time.Second):
		t.Fatal("the second neither waited nor ran")
	}
	select {
	case <-held:
		t.Fatal("the second ran while the first still held the state dir")
	case <-time.After(200 * time.Millisecond):
	}
	release1()
	select {
	case release2 := <-held:
		release2()
	case <-time.After(5 * time.Second):
		t.Fatal("the second did not run after the first exited")
	}
}
