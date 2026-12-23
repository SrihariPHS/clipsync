package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gofrs/flock"
)

// lockProfile makes this the one ClipSync using a profile, and notes which
// process that is so another can ask it to make way.
func lockProfile(s store) (unlock func(), ok bool, e error) {
	lock := flock.New(s.path("run.lock"))
	if ok, e = lock.TryLock(); e != nil || !ok {
		return nil, ok, e
	}
	pid := s.path("run.pid")
	if e := os.WriteFile(pid, []byte(strconv.Itoa(os.Getpid())), 0600); e != nil {
		lock.Unlock()
		return nil, false, e
	}
	// Says that a hang-up signal is news here, and not a reason to stop.
	hears := s.path("run.hears")
	os.WriteFile(hears, nil, 0600)
	return func() { os.Remove(hears); os.Remove(pid); lock.Unlock() }, true, nil
}

// nudge tells the ClipSync using this profile that something was written to it.
func (s store) nudge() {
	if _, e := os.Stat(s.path("run.hears")); e != nil {
		return
	}
	b, _ := os.ReadFile(s.path("run.pid"))
	if pid, e := strconv.Atoi(strings.TrimSpace(string(b))); e == nil && pid > 1 && pid != os.Getpid() && sameProgram(pid) {
		sendNudge(pid)
	}
}

// takeOver asks the ClipSync using this profile to quit, and waits until it has.
// A process ID can be reused, so it is only ever sent to another ClipSync.
func takeOver(ctx context.Context, s store) error {
	b, e := os.ReadFile(s.path("run.pid"))
	if e != nil {
		return errors.New("The other ClipSync could not be found.")
	}
	pid, e := strconv.Atoi(strings.TrimSpace(string(b)))
	if e != nil || pid <= 1 || pid == os.Getpid() || !sameProgram(pid) {
		return errors.New("The other ClipSync could not be found.")
	}
	if e := askToQuit(pid); e != nil {
		return e
	}
	for range 50 {
		lock := flock.New(s.path("run.lock"))
		if ok, e := lock.TryLock(); e == nil && ok {
			lock.Unlock()
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return errors.New("The other ClipSync did not quit.")
}

// sameName compares program files, so a copy inside another app still counts.
func sameName(path string) bool {
	me, e := os.Executable()
	if e != nil {
		return false
	}
	base := func(p string) string {
		return strings.TrimSuffix(strings.ToLower(filepath.Base(strings.TrimSpace(p))), ".exe")
	}
	return base(path) == "clipsync" || base(path) == base(me)
}
