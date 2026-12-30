//go:build linux

package main

import (
	"os"
	"syscall"
)

func doctorAccess(path string, mode uint32) bool {
	const atFDCWD, atEAccess = -100, 0x200
	return syscall.Faccessat(atFDCWD, path, mode, atEAccess) == nil
}

func doctorOwns(info os.FileInfo) bool {
	return int(info.Sys().(*syscall.Stat_t).Uid) == os.Geteuid() || os.Geteuid() == 0
}
