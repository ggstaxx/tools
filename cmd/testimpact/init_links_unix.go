//go:build unix

package main

import (
	"os"
	"syscall"
)

func starterHardLinked(_ *os.Root, _ string, info os.FileInfo) (bool, error) {
	return info.Sys().(*syscall.Stat_t).Nlink > 1, nil
}
