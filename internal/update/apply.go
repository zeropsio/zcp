package update

import (
	"os"
)

// CanWrite checks if the process can create files in dir.
func CanWrite(dir string) bool {
	f, err := os.CreateTemp(dir, ".zcp-write-test-*")
	if err != nil {
		return false
	}
	name := f.Name()
	f.Close()
	os.Remove(name)
	return true
}
