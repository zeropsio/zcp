//go:build !unix

package update

// lockDir takes no lock where flock is absent; the version read again before the rename still
// keeps the higher of two updates in most orders.
func lockDir(string) (func(), error) { return func() {}, nil }
