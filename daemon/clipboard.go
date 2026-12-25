package main

import (
	"context"
	"fmt"
	"github.com/SrihariPHS/clipsync/daemon/internal/wire"
	cb "golang.design/x/clipboard"
	"os"
	"slices"
	"time"
)

var marker = cb.Register("application/x-clipsync-received")

func publish(ctx context.Context, c wire.Clip) error {
	item := cb.Item{Format: cb.FmtImage, Bytes: c.ImageData}
	if c.Kind == wire.KindText {
		item = cb.Item{Format: cb.FmtText, Bytes: []byte(*c.Text)}
	}
	_, e := cb.WriteAll(ctx, item, cb.Item{Format: marker, Bytes: []byte("2")})
	return e
}
func localCopy(ctx context.Context) (wire.Clip, bool) {
	formats, e := cb.Formats(ctx)
	if e != nil || slices.Contains(formats, marker) || slices.Contains(formats, cb.FmtFiles) {
		return wire.Clip{}, false
	}
	if secret, e := cb.Sensitive(ctx); e != nil || secret {
		return wire.Clip{}, false
	}
	var c wire.Clip
	if slices.Contains(formats, cb.FmtText) {
		b, e := cb.Read(ctx, cb.FmtText)
		if e != nil {
			return c, false
		}
		c = wire.NewText(string(b), "", "")
	} else if slices.Contains(formats, cb.FmtImage) {
		b, e := cb.Read(ctx, cb.FmtImage)
		if e != nil {
			return c, false
		}
		c = wire.NewImage(b, "", "")
	}
	secret, e := cb.Sensitive(ctx)
	return c, e == nil && !secret && validClip(c)
}
func (h *hub) clipboard(ctx context.Context) error {
	if e := cb.Init(); e != nil {
		return e
	}
	go h.follow(ctx, changes, publish)
	return nil
}

// Passes copies both ways until ctx ends.
func (h *hub) follow(ctx context.Context, watch func(context.Context) <-chan struct{}, publish func(context.Context, wire.Clip) error) {
	events := watch(ctx)
	var again <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case c := <-h.apply:
			if e := publish(ctx, c); e != nil {
				fmt.Fprintln(os.Stderr, "Could not update clipboard:", e)
			}
		case <-again:
			events = watch(ctx)
		case _, ok := <-events:
			if !ok {
				// The desktop dropped the watcher, not the clipboard: keep applying copies and watch again.
				events, again = nil, time.After(time.Second)
				continue
			}
			h.mu.Lock()
			enabled := h.cfg.Enabled && len(h.links) > 0
			h.mu.Unlock()
			if !enabled {
				continue
			}
			before := sequence()
			c, ok := localCopy(ctx)
			if ok && before == sequence() {
				h.route(nil, c)
			}
		}
	}
}
func poll(ctx context.Context) <-chan struct{} {
	out := make(chan struct{}, 1)
	last := sequence()
	go func() {
		defer close(out)
		t := time.NewTicker(45 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if now := sequence(); now != last {
					last = now
					latest(out, struct{}{})
				}
			}
		}
	}()
	return out
}
