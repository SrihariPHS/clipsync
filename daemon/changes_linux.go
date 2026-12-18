package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xfixes"
	"github.com/jezek/xgb/xproto"
	cb "golang.design/x/clipboard"
)

func sequence() uintptr { return 0 }

// Use XFixes selection notifications on X11. The portable watcher uses
// Wayland data-control events, but falls back to one-second polling on X11.
func changes(ctx context.Context) <-chan struct{} {
	if os.Getenv("WAYLAND_DISPLAY") == "" {
		// X servers can briefly reset when their last setup client exits.
		for attempt := 0; attempt < 5; attempt++ {
			if events, err := xEvents(ctx); err == nil {
				return events
			}
			time.Sleep(30 * time.Millisecond)
		}
		fmt.Fprintln(os.Stderr, "XFixes unavailable, using clipboard polling")
	}
	out := make(chan struct{}, 1)
	events := cb.Watch(ctx, cb.FmtText, cb.FmtImage)
	go func() {
		defer close(out)
		for event := range events {
			if !event.Sensitive {
				latest(out, struct{}{})
			}
		}
	}()
	return out
}
func xEvents(ctx context.Context) (<-chan struct{}, error) {
	conn, e := xgb.NewConn()
	if e != nil {
		return nil, e
	}
	if e = xfixes.Init(conn); e != nil {
		conn.Close()
		return nil, e
	}
	if _, e = xfixes.QueryVersion(conn, 2, 0).Reply(); e != nil {
		conn.Close()
		return nil, e
	}
	atom, e := xproto.InternAtom(conn, false, 9, "CLIPBOARD").Reply()
	if e != nil {
		conn.Close()
		return nil, e
	}
	root := xproto.Setup(conn).DefaultScreen(conn).Root
	if e = xfixes.SelectSelectionInputChecked(conn, root, atom.Atom, xfixes.SelectionEventMaskSetSelectionOwner).Check(); e != nil {
		conn.Close()
		return nil, e
	}
	out := make(chan struct{}, 1)
	context.AfterFunc(ctx, conn.Close)
	go func() {
		defer close(out)
		for {
			event, err := conn.WaitForEvent()
			if err != nil || event == nil {
				return
			}
			if change, ok := event.(xfixes.SelectionNotifyEvent); ok && change.Owner != 0 {
				latest(out, struct{}{})
			}
		}
	}()
	return out, nil
}
