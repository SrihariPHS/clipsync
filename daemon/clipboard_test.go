package main

import (
	"context"
	"testing"
	"time"

	"github.com/SrihariPHS/clipsync/daemon/internal/wire"
)

// The desktop can drop the connection that reports copies. What arrives from other devices must still be put on the
// clipboard, and copies made here must be noticed again.
func TestClipboardOutlivesItsWatcher(t *testing.T) {
	h, _ := setup(t)
	watched := make(chan struct{}, 2)
	watch := func(context.Context) <-chan struct{} {
		events := make(chan struct{})
		if len(watched) == 0 {
			close(events)
		}
		watched <- struct{}{}
		return events
	}
	published := make(chan string, 1)
	go h.follow(t.Context(), watch, func(_ context.Context, c wire.Clip) error { published <- *c.Text; return nil })
	time.Sleep(20 * time.Millisecond) // let it see that the first watcher ended
	h.apply <- wire.NewText("from another device", "", "")
	select {
	case got := <-published:
		if got != "from another device" {
			t.Fatal("wrong copy:", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a copy from another device was not put on the clipboard")
	}
	for end := time.Now().Add(3 * time.Second); len(watched) < 2; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("copies made here are not watched for again")
		}
	}
}
