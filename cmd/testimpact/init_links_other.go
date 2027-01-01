//go:build !unix && !windows

package main

import "os"

// Link counts are unavailable on these platforms. Rename only replaces the entry.
func starterHardLinked(*os.Root, string, os.FileInfo) (bool, error) {
	return false, nil
}
