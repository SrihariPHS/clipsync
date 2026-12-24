package main

import (
	"fmt"
	"time"

	"golang.org/x/sys/unix"
)

// copyFile clones when the disk can, which is instant and takes no room.
func copyFile(from, to string) error {
	if unix.Clonefile(from, to, 0) == nil {
		unix.Removexattr(to, "com.apple.quarantine")
		return unix.Chmod(to, 0600)
	}
	return copyBytes(from, to)
}

// fromElsewhere marks a file as downloaded, so macOS checks it before opening an app inside.
func fromElsewhere(path string) {
	unix.Setxattr(path, "com.apple.quarantine", []byte(fmt.Sprintf("0081;%x;ClipSync;", time.Now().Unix())), 0)
}
