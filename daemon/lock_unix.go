//go:build !windows

package main

import (
	"context"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"syscall"
)

func sameProgram(pid int) bool {
	out, e := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "comm=").Output()
	return e == nil && sameName(string(out))
}
func askToQuit(pid int) error { return syscall.Kill(pid, syscall.SIGTERM) }
func sendNudge(pid int)       { syscall.Kill(pid, syscall.SIGHUP) }

// onNudge passes on the signal another ClipSync sends after changing the profile.
func onNudge(ctx context.Context, ch chan struct{}) {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGHUP)
	go func() {
		defer signal.Stop(sig)
		for {
			select {
			case <-ctx.Done():
				return
			case <-sig:
				wake(ch)
			}
		}
	}()
}
