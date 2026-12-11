//go:build !unix

package service

// endSideWork has no process tree to read here; the Mate's supervisor runs only on Linux.
func endSideWork(int) {}
