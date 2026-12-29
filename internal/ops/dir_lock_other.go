//go:build !unix

package ops

// lockDir locks nothing off Unix, where no Mate runs.
func lockDir(string) (func(), error) {
	return func() {}, nil
}
