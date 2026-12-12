//go:build !unix

package ops

// lockPreviewHolds locks nothing off Unix, where no Mate runs.
func lockPreviewHolds(string) (func(), error) {
	return func() {}, nil
}
