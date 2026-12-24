package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/SrihariPHS/clipsync/daemon/internal/secure"
	"github.com/SrihariPHS/clipsync/daemon/internal/wire"
	"image/png"
	"net"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type presence struct {
	Time   time.Time `json:"updated"`
	Online []string  `json:"online"`
	Phones []string  `json:"phones"`
	Relay  bool      `json:"relay"`
}
type hub struct {
	store    store
	me       string // this device's ID
	mu       sync.Mutex
	cfg      config
	links    map[string]*link
	apply    chan wire.Clip
	changed  chan struct{}
	reported []string
	notify   chan struct{}               // something worth reporting changed (never blocks)
	paired   func(id, name, kind string) // a device or phone was just paired
	maxDelay time.Duration               // longest wait between reconnect tries
	shelf    *shelf                      // nil only in tests that have no use for one
	ps       atomic.Pointer[phoneServer] // the phone page, only while phones are on
	psMu     sync.Mutex
	psWant   string
	askMu    sync.Mutex
	recent   []wire.Clip                             // newest first
	since    map[string]time.Time                    // when each was added, if that was since this started
	missed   func(clips []wire.Clip, now *wire.Clip) // caught up on; now is the one still worth having on the clipboard
	waiting  func(found)                             // another computer has a code on show
	offered  map[string]time.Time                    // when each was last mentioned; only the one loop touches it
}

func newHub(s store, c config) *hub {
	return &hub{store: s, me: secure.DeviceID(c.Public), cfg: c, links: map[string]*link{}, changed: make(chan struct{}, 1), notify: make(chan struct{}, 1), maxDelay: 5 * time.Second}
}
func (h *hub) id() string { return h.me }
func (h *hub) listening() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cfg.Listen
}

// stir answers the phones that are waiting for something to change.
func (h *hub) stir() {
	if ps := h.ps.Load(); ps != nil {
		ps.stir()
	}
}

// poke says something worth reporting changed.
func (h *hub) poke() { wake(h.notify) }

// shelfChanged passes a change on to every device that keeps a shelf.
func (h *hub) shelfChanged(list bool) {
	h.poke()
	if !list {
		return
	}
	// Called with the shelf's lock held, so the links are visited without waiting for theirs.
	go func() {
		h.mu.Lock()
		for _, l := range h.links {
			wake(l.shelf.kick)
			wake(l.shelf.look)
		}
		h.mu.Unlock()
		h.stir()
	}()
}

// learn remembers the hub's other addresses, so this client finds it at home and away.
func (h *hub) learn(id string, addrs []string) {
	hosts := goodHosts(addrs)
	h.mu.Lock()
	same := h.cfg.Host == "" || h.cfg.Devices[id].Public == nil || slices.Equal(hosts, h.cfg.Hosts)
	h.mu.Unlock()
	if same || len(hosts) == 0 {
		return
	}
	if h.store.edit(false, func(c *config) error { c.Hosts = hosts; return nil }) == nil {
		h.mu.Lock()
		h.cfg.Hosts = hosts
		h.mu.Unlock()
	}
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
	c.OriginID, c.OriginName = h.id(), h.cfg.Name
	if src != nil {
		if h.links[src.id] != src || !h.cfg.Devices[src.id].allows(c.Kind) {
			return
		}
		c.OriginID, c.OriginName = h.origin(src, c)
		if h.apply != nil {
			latest(h.apply, c)
		}
	}
	h.remember(c)
	h.forward(src, c)
	if ps := h.ps.Load(); ps != nil {
		ps.offer(c)
	}
}

// fromPhone takes a copy a phone sent: it lands here and goes on to the computers.
func (h *hub) fromPhone(id string, c wire.Clip) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	p, ok := h.cfg.Phones[id]
	if !ok || !h.cfg.allows(c.Kind) || !p.allows(c.Kind) {
		return false
	}
	c.OriginID, c.OriginName = id, p.Name
	if h.apply != nil {
		latest(h.apply, c)
	}
	h.remember(c)
	h.forward(nil, c)
	if ps := h.ps.Load(); ps != nil {
		ps.offer(c)
	}
	return true
}

// forward sends a copy to every link but the one it came from. Call it with the lock held.
func (h *hub) forward(src *link, c wire.Clip) {
	var frame []byte
	for peer, l := range h.links {
		if l == src || !h.cfg.Devices[peer].allows(c.Kind) {
			continue
		}
		if frame == nil {
			env := wire.NewEnvelope(wire.ClipMsg, c.OriginID, c.OriginName, 2, "")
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
	if !reflect.DeepEqual(old, c) {
		h.stir()
	}
	for id, l := range h.links {
		if !c.active(id) || c.Host != old.Host || c.policy != old.policy || c.Shelf != old.Shelf || c.Devices[id].policy != old.Devices[id].policy {
			delete(h.links, id)
			l.conn.Close()
		}
	}
	if c.Host != "" && (c.Host != old.Host || c.policy != old.policy || c.Shelf != old.Shelf || !samePolicies(c, old)) {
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
	phones := h.phonesOnline()
	h.mu.Lock()
	live := presence{time.Now(), []string{}, phones, h.apply == nil}
	for id := range h.links {
		live.Online = append(live.Online, id)
	}
	h.mu.Unlock()
	slices.Sort(live.Online)
	now := append(slices.Clone(live.Online), live.Phones...)
	if h.reported != nil && slices.Equal(h.reported, now) {
		return nil
	}
	h.reported = append([]string{}, now...)
	return h.store.write("live.json", live)
}

// start brings up the hub's listener or the client's link, the shelf and the phone page.
func (h *hub) start(ctx context.Context) (<-chan error, error) {
	errs := make(chan error, 1)
	sh, e := openShelf(h.store, h.shelfChanged)
	if e != nil {
		return nil, e
	}
	h.shelf = sh
	if h.cfg.Listen != "" {
		ln, e := net.Listen("tcp", h.cfg.Listen)
		if e != nil {
			return nil, e
		}
		fmt.Fprintln(os.Stderr, "Listening on", ln.Addr())
		go func() { <-ctx.Done(); ln.Close() }()
		go h.answerNearby(ctx, h.cfg.Listen)
		go func() {
			if e := h.listen(ctx, h.guard(ln)); ctx.Err() == nil {
				errs <- e
			}
		}()
	} else {
		go h.client(ctx)
	}
	if e := h.syncPhones(); e != nil {
		fmt.Fprintln(os.Stderr, e)
	}
	return errs, nil
}

// guard keeps the wider internet out of a hub that listens on every address.
// One bound to a single address on purpose, for a domain say, is left alone.
func (h *hub) guard(ln net.Listener) net.Listener {
	if a, ok := ln.Addr().(*net.TCPAddr); ok && a.IP.IsUnspecified() {
		return guardListener{ln}
	}
	return ln
}
func (h *hub) stop() {
	h.mu.Lock()
	for _, l := range h.links {
		l.conn.Close()
	}
	h.mu.Unlock()
	if h.shelf != nil {
		h.shelf.close()
	}
	if ps := h.ps.Swap(nil); ps != nil {
		ps.close()
	}
}
func run(parent context.Context, s store, relay bool) error {
	unlock, ok, e := lockProfile(s)
	if e != nil {
		return e
	}
	if !ok {
		return errors.New("already running")
	}
	defer unlock()
	c, e := s.load()
	if e != nil {
		return e
	}
	ctx, cancel := context.WithCancel(parent)
	h := newHub(s, c)
	defer func() {
		cancel()
		h.stop()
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
	errs, e := h.start(ctx)
	if e != nil {
		return e
	}
	nudged := make(chan struct{}, 1) // the tick below looks anyway; this keeps the signal from ending it
	onNudge(ctx, nudged)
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
			if e = h.syncPhones(); e != nil && h.psWant != "" {
				fmt.Fprintln(os.Stderr, e)
			}
			go h.asked()
			if e = h.report(); e != nil {
				return e
			}
		}
	}
}
