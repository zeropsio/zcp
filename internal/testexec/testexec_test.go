package testexec

import (
	"os"
	"path/filepath"
	"testing"
)

// witness: internal/testexec/guard.go | if err != nil || mode&0o111 == 0 { → if err != nil || mode&0o111 != 0 {
func TestExecWrites_TXOneWriter_EveryTestExecutableGoesThroughWriteFile(t *testing.T) {
	t.Parallel()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("module root %s: %v", root, err)
	}
	here, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	found, err := Unguarded(root, here)
	if err != nil {
		t.Fatal(err)
	}
	for _, at := range found {
		t.Errorf("%s writes an executable with os.WriteFile; use testexec.WriteFile", at)
	}
}
