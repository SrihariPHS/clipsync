package main

import (
	"context"

	"golang.org/x/sys/windows"
)

func sameProgram(pid int) bool {
	h, e := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if e != nil {
		return false
	}
	defer windows.CloseHandle(h)
	name := make([]uint16, 1024)
	n := uint32(len(name))
	return windows.QueryFullProcessImageName(h, 0, &name[0], &n) == nil && sameName(windows.UTF16ToString(name[:n]))
}

// Windows has no polite signal for a program without a window. Settings are
// written whole and files resume, so stopping it loses nothing.
func askToQuit(pid int) error {
	h, e := windows.OpenProcess(windows.PROCESS_TERMINATE, false, uint32(pid))
	if e != nil {
		return e
	}
	defer windows.CloseHandle(h)
	return windows.TerminateProcess(h, 0)
}
func sendNudge(int)                          {}
func onNudge(context.Context, chan struct{}) {}
