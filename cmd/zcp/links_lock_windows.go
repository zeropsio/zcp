//go:build windows

package main

import "os"

// zcp links writes run in a Mate's Linux container; on Windows the lock is always free.
func tryLockLinksDir(*os.File) (bool, error) { return true, nil }
