package main

import (
	"os/exec"
	"syscall"
)

// hideWindow keeps a console from flashing up when ClipSync runs inside another app.
func hideWindow(c *exec.Cmd) { c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true} }
