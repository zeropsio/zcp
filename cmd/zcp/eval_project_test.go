package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// witness: cmd/zcp/eval.go | 	if !ok || !requireEvalProject(info) { → 	if !ok {
// witness: cmd/zcp/eval.go | 	if binding == nil && !requireEvalProject(info) { → 	if false {
func TestEvalProject_EVPROJECT_APersonsProjectStays(t *testing.T) {
	h := newCLIHarness(t, "")
	h.server.projectName = "shop"
	for _, pair := range h.env {
		name, value, _ := strings.Cut(pair, "=")
		t.Setenv(name, value)
	}
	source := filepath.Join(h.workDir, "app.js")
	if err := os.WriteFile(source, []byte("app"), 0o600); err != nil {
		t.Fatal(err)
	}

	if code := runEvalCleanup(nil); code == 0 {
		t.Error("zcp eval cleanup succeeded in the project shop")
	}
	if code := runEvalCleanup([]string{"--prefix", "app"}); code == 0 {
		t.Error("zcp eval cleanup --prefix succeeded in the project shop")
	}
	if _, _, _, ok := initEvalRunner(); ok {
		t.Error("an evaluation run started in the project shop")
	}
	if _, err := os.Stat(source); err != nil {
		t.Errorf("the working directory's file is gone: %v", err)
	}
	for _, path := range h.server.requestPaths() {
		if strings.Contains(path, "service-stack") {
			t.Errorf("read the services of the project shop: %s", path)
		}
	}
}
