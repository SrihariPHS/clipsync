package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/SrihariPHS/clipsync/daemon/internal/secure"
	"github.com/SrihariPHS/clipsync/daemon/internal/wire"
	"github.com/gofrs/flock"
	"image/png"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

type presence struct {
	Time   time.Time `json:"updated"`
	Online []string  `json:"online"`
	Relay  bool      `json:"relay"`
}
type hub struct {
	store    store
	mu       sync.Mutex
	cfg      config
	links    map[string]*link
	apply    chan wire.Clip
	changed  chan struct{}
	reported []string
}

func validClip(c wire.Clip) bool {
	if !c.WithinLimits() {
		return false
	}
	if c.Kind == wire.KindText {
		return len(c.ImageData) == 0 && !strings.ContainsRune(*c.Text, 0) && strings.TrimSpace(*c.Text) != ""
	}
	if c.Text != nil {
		return false
	}
	meta, e := png.DecodeConfig(bytes.NewReader(c.ImageData))
	if e != nil || int64(meta.Width)*int64(meta.Height) > 24000000 {
		return false
	}
	_, e = png.Decode(bytes.NewReader(c.ImageData))
	return e == nil
}

// A slow link may finish its current frame. Only the newest waiting copy matters.
func latest[T any](ch chan T, v T) {
	select {
	case ch <- v:
		return
	default:
	}
	select {
	case <-ch:
	default:
	}
	ch <- v
}
func (h *hub) route(src *link, c wire.Clip) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.cfg.allows(c.Kind) {
		return
	}
	id, name := secure.DeviceID(h.cfg.Public), h.cfg.Name
	if src != nil {
		if h.links[src.id] != src || !h.cfg.Devices[src.id].allows(c.Kind) {
			return
		}
		id, name = src.id, h.cfg.Devices[src.id].Name
		if h.apply != nil {
			latest(h.apply, c)
		}
	}
	c.OriginID = id
	c.OriginName = name
	var frame []byte
	for peer, l := range h.links {
		if l == src || !h.cfg.Devices[peer].allows(c.Kind) {
			continue
		}
		if frame == nil {
			env := wire.NewEnvelope(wire.ClipMsg, id, name, 2, "")
			env.Clip = &c
			var e error
			frame, e = wire.EncodeFrame(env)
			if e != nil {
				return
			}
		}
		latest(l.queue, frame)
	}
}
func (h *hub) reload() error {
	c, e := h.store.load()
	if e != nil {
		return e
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	old := h.cfg
	if !bytes.Equal(old.Public, c.Public) || old.Listen != c.Listen {
		return errors.New("profile changed; restart required")
	}
	h.cfg = c
	for id, l := range h.links {
		if !c.active(id) || c.Host != old.Host || c.policy != old.policy || c.Devices[id].policy != old.Devices[id].policy {
			delete(h.links, id)
			l.conn.Close()
		}
	}
	if c.Host != "" && (c.Host != old.Host || c.policy != old.policy || !samePolicies(c, old)) {
		latest(h.changed, struct{}{})
	}
	return nil
}
func samePolicies(a, b config) bool {
	if len(a.Devices) != len(b.Devices) {
		return false
	}
	for id, d := range a.Devices {
		if other, ok := b.Devices[id]; !ok || other.policy != d.policy {
			return false
		}
	}
	return true
}
func (h *hub) report() error {
	h.mu.Lock()
	live := presence{time.Now(), []string{}, h.apply == nil}
	for id := range h.links {
		live.Online = append(live.Online, id)
	}
	h.mu.Unlock()
	slices.Sort(live.Online)
	if h.reported != nil && slices.Equal(h.reported, live.Online) {
		return nil
	}
	h.reported = live.Online
	return h.store.write("live.json", live)
}
func run(parent context.Context, s store, relay bool) error {
	lock := flock.New(s.path("run.lock"))
	ok, e := lock.TryLock()
	if e != nil {
		return e
	}
	if !ok {
		return errors.New("already running")
	}
	defer lock.Unlock()
	c, e := s.load()
	if e != nil {
		return e
	}
	ctx, cancel := context.WithCancel(parent)
	h := &hub{store: s, cfg: c, links: map[string]*link{}, changed: make(chan struct{}, 1)}
	defer func() {
		cancel()
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, l := range h.links {
			l.conn.Close()
		}
		os.Remove(s.path("live.json"))
	}()
	if relay && c.Listen == "" {
		return errors.New("--relay requires a hub")
	}
	if !relay {
		h.apply = make(chan wire.Clip, 1)
		if e = h.clipboard(ctx); e != nil {
			return e
		}
	}
	errs := make(chan error, 1)
	if c.Listen != "" {
		ln, e := net.Listen("tcp", c.Listen)
		if e != nil {
			return e
		}
		defer ln.Close()
		fmt.Fprintln(os.Stderr, "Listening on", ln.Addr())
		go func() { errs <- h.listen(ctx, ln) }()
	} else {
		go h.client(ctx)
	}
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()

	if e = h.report(); e != nil {
		return e
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case e := <-errs:
			return e
		case <-tick.C:
			if e = h.reload(); e != nil {
				return e
			}

			if e = h.report(); e != nil {
				return e
			}
		}
	}
}
