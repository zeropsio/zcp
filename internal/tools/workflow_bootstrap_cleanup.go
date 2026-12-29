package tools

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/zeropsio/zcp/internal/workflow"
)

const mountStatusMounted = "MOUNTED"

// cleanupImportYAML moves the import.yaml this bootstrap imported from the
// project root to each mounted service. The import.yaml belongs with the service — it persists
// across deploys (via deployFiles: [.]) and is needed for repo creation / buildFromGit.
//
// In container mode (isContainer=true):
//   - Copies to each mounted service path that has no file of that name. A
//     service's own file stays (docs/spec-workflows.md §8 DR-15), and the
//     returned line says so.
//   - Deletes from project root only if at least one service has the copy and
//     none kept another file in its place.
//
// In local mode (isContainer=false):
//   - No-op. File stays at project root for the user.
//
// stateDir is expected to be {projectRoot}/.zcp/state/.
func cleanupImportYAML(stateDir string, mounts []workflow.AutoMountInfo, isContainer bool) string {
	if !isContainer {
		return ""
	}

	projectRoot := projectRootFromState(stateDir)

	fileNames := []string{"import.yaml", "import.yml"}
	var found string
	var content []byte
	for _, name := range fileNames {
		candidate := filepath.Join(projectRoot, name)
		data, err := os.ReadFile(candidate)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "zcp: read import file for cleanup: %v\n", err)
			return ""
		}
		found = candidate
		content = data
		break
	}
	if found == "" {
		return ""
	}

	// Copy to each mounted service. Mount write-readiness is guaranteed by
	// the write probe in SystemMounter.waitForReady.
	copied := 0
	var own []string
	fileName := filepath.Base(found)
	for _, m := range mounts {
		if m.MountPath == "" || m.Status != mountStatusMounted {
			continue
		}
		dest := filepath.Join(m.MountPath, fileName)
		has, writeErr := putNewFile(dest, content)
		if writeErr != nil {
			fmt.Fprintf(os.Stderr, "zcp: copy import file to %s: %v\n", dest, writeErr)
			continue
		}
		if !has {
			own = append(own, dest)
			continue
		}
		copied++
	}
	if len(own) > 0 {
		return fmt.Sprintf("%s already exists with other content and was left as it is, so the imported file stays at %s.", strings.Join(own, ", "), found)
	}

	// Delete from project root only if at least one service has the file.
	if copied > 0 {
		if err := os.Remove(found); err != nil {
			fmt.Fprintf(os.Stderr, "zcp: remove import file: %v\n", err)
		}
	}
	return ""
}

// putNewFile writes content to path unless a file is already there, and reports
// whether path now has that content.
func putNewFile(path string, content []byte) (bool, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		there, readErr := os.ReadFile(path)
		return readErr == nil && bytes.Equal(there, content), nil
	}
	if err != nil {
		return false, err
	}
	_, err = f.Write(content)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(path)
		return false, err
	}
	return true, nil
}
