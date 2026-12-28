// Package state is the way to zcp's state folder, .zcp/state: what zcp
// remembers of a project. Each package below it holds one record and answers
// every question about it; nobody else opens that record's files
// (docs/spec-architecture.md).
package state

import (
	"path/filepath"

	"github.com/zeropsio/zcp/internal/state/internal/disk"
)

// Dir is a project's state folder. The zero Dir is none: a read finds nothing
// there, a write is refused.
type Dir = disk.Dir

// At is the state folder at path, "" for none.
func At(path string) Dir { return disk.At(path) }

// ProjectRoot is the folder the project lies in, "" with no state folder.
func ProjectRoot(d Dir) string {
	if d.None() {
		return ""
	}
	return filepath.Dir(filepath.Dir(disk.Path(d, "")))
}
