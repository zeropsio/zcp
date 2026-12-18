//go:build windows

package main

import "os"

// zcp links writes run in a Mate's Linux container, where one lock serialises them; Windows has
// no such lock here, so it refuses writes rather than risk losing one.
func tryLockLinksDir(*os.File) (bool, error) { return false, errLinksWritesNeedLinux }

// unlockLinksDir has no lock to release here.
func unlockLinksDir(*os.File) {}
