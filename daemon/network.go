package main

import (
	"context"
	"errors"
	"github.com/SrihariPHS/clipsync/daemon/internal/secure"
	"github.com/SrihariPHS/clipsync/daemon/internal/wire"
	"io"
	"net"
	"time"
)

var dialer = net.Dialer{Timeout: 5 * time.Second}

func join(ctx context.Context, c *config, code string) error {
	raw, e := dialer.DialContext(ctx, "tcp", c.Host)
	if e != nil {
		return e
	}
	defer raw.Close()
	raw.SetDeadline(time.Now().Add(10 * time.Second))
	if _, e = raw.Write([]byte{'P'}); e != nil {
		return e
	}
	r, e := secure.Pair(raw, c.id(), c.info(), code, true)
	if e != nil {
		return e
	}
	raw.SetReadDeadline(time.Now().Add(10 * time.Second))
	var ack [1]byte
	if _, e = io.ReadFull(r.Conn, ack[:]); e != nil || ack[0] != 1 {
		return errors.New("hub did not confirm pairing; request a fresh invite")
	}
	c.add(r)
	return nil
}
func (s store) accept(raw net.Conn, paired func(*secure.Result)) (*secure.Result, error) {
	raw.SetReadDeadline(time.Now().Add(5 * time.Second))
	var mode [1]byte
	if _, e := io.ReadFull(raw, mode[:]); e != nil {
		return nil, e
	}
	c, e := s.load()
	if e != nil {
		return nil, e
	}
	switch mode[0] {
	case 'L':
		return secure.Accept(raw, c.id(), c.info(), func(pub []byte) bool { return c.active(secure.DeviceID(pub)) })
	case 'P':
		if !c.Enabled || c.Code == "" || !time.Now().Before(c.Expires) {
			return nil, errors.New("no invite")
		}
		r, e := secure.Pair(raw, c.id(), c.info(), c.Code, false)
		if e != nil {
			return nil, e
		}
		e = s.edit(false, func(latest *config) error {
			if !latest.Enabled || latest.Code != c.Code || !time.Now().Before(latest.Expires) {
				return errors.New("expired invite")
			}
			if _, exists := latest.Devices[r.RemoteID]; exists {
				return errors.New("already paired")
			}
			latest.Code = ""
			latest.add(r)
			return nil
		})
		if e == nil {
			raw.SetWriteDeadline(time.Now().Add(time.Second))
			_, e = r.Conn.Write([]byte{1})
			if e == nil && paired != nil {
				paired(r)
			}
		}
		return nil, e
	}
	return nil, errors.New("unknown connection")
}

// connect reaches the hub at whichever of its addresses answers first. Which one
// it is doesn't matter for safety: only the hub has the pinned key.
func connect(ctx context.Context, c config) (*secure.Result, error) {
	for id, d := range c.Devices {
		if !c.active(id) {
			break
		}
		hosts := []string{c.Host}
		for _, a := range goodHosts(c.Hosts) {
			if a != c.Host {
				hosts = append(hosts, a)
			}
		}
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		type try struct {
			r *secure.Result
			e error
		}
		tries := make(chan try, len(hosts))
		for i, host := range hosts {
			go func() {
				// A head start for the address you gave, then the others in turn.
				select {
				case <-ctx.Done():
					tries <- try{nil, ctx.Err()}
					return
				case <-time.After(time.Duration(i) * 350 * time.Millisecond):
				}
				r, e := dial(ctx, c, host, d.Public)
				tries <- try{r, e}
			}()
		}
		var first error
		for n := range hosts {
			t := <-tries
			if t.e == nil {
				cancel()
				go func() {
					for range len(hosts) - n - 1 {
						if late := <-tries; late.r != nil {
							late.r.Conn.Close()
						}
					}
				}()
				return t.r, nil
			}
			if first == nil {
				first = t.e
			}
		}
		return nil, first
	}
	return nil, errors.New("paused")
}
func dial(ctx context.Context, c config, host string, key []byte) (*secure.Result, error) {
	raw, e := dialer.DialContext(ctx, "tcp", host)
	if e != nil {
		return nil, e
	}
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	raw.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, e = raw.Write([]byte{'L'}); e == nil {
		var r *secure.Result
		if r, e = secure.Dial(raw, c.id(), c.info(), key); e == nil {
			if stop() {
				return r, nil
			}
			e = ctx.Err()
		}
	}
	raw.Close()
	return nil, e
}

type link struct {
	id     string
	conn   *secure.Conn
	queue  chan []byte
	done   chan struct{}
	shelf  *shelfPeer
	recent bool // takes what it missed; set under the hub's lock
}

func (l *link) write() {
	defer l.conn.Close()
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	ping, _ := wire.EncodeFrame(wire.Envelope{Kind: wire.Hello, Version: 2})
	for {
		var b []byte
		select {
		case <-l.done:
			return
		case b = <-l.queue:
		case <-tick.C:
			b = ping
		}
		l.conn.SetWriteDeadline(time.Now().Add(15 * time.Second))
		if _, e := l.conn.Write(b); e != nil {
			return
		}
	}
}
func (h *hub) session(ctx context.Context, r *secure.Result, host string) {
	l := &link{id: r.RemoteID, conn: r.Conn, queue: make(chan []byte, 1), done: make(chan struct{})}
	l.shelf = newShelfPeer(h, l)
	defer l.conn.Close()
	h.mu.Lock()
	known := h.cfg.Devices[l.id].Public != nil
	h.mu.Unlock()
	if !known {
		h.reload() // paired a moment ago by another process
	}
	h.mu.Lock()
	if !known {
		h.meet(l.id)
	}
	if ctx.Err() != nil || !h.cfg.active(l.id) || h.cfg.Host != host {
		h.mu.Unlock()
		return
	}
	if old := h.links[l.id]; old != nil {
		old.conn.Close()
	}
	h.links[l.id] = l
	h.mu.Unlock()
	h.poke()
	h.stir()
	defer func() {
		close(l.done)
		if h.shelf != nil {
			h.shelf.left(l.shelf)
		}
		h.mu.Lock()
		if h.links[l.id] == l {
			delete(h.links, l.id)
		}
		h.mu.Unlock()
		h.poke()
		h.stir()
	}()
	go l.write()
	go l.shelf.run()
	for {
		l.conn.SetReadDeadline(time.Now().Add(35 * time.Second))
		env, e := wire.ReadFrame(l.conn)
		if e != nil || env.Version != 2 {
			return
		}
		if env.Kind == wire.Hello || env.Kind == wire.Shelf {
			if !l.shelf.handle(env) {
				return
			}
			if env.Kind == wire.Hello && env.Recent {
				h.mu.Lock()
				first := !l.recent
				l.recent = true
				h.mu.Unlock()
				if first {
					go h.catchUp(l)
				}
			}
			continue
		}
		if env.Kind == wire.History {
			now := time.Now()
			for i, c := range env.Clips {
				env.Clips[i] = onThisClock(c, env.SentAt, now)
			}
			h.caughtUp(l, env.Clips)
			continue
		}
		if env.Kind != wire.ClipMsg || env.Clip == nil || !validClip(*env.Clip) {
			return
		}
		h.route(l, onThisClock(*env.Clip, env.SentAt, time.Now()))
	}
}
func (h *hub) listen(ctx context.Context, ln net.Listener) error {
	slots := make(chan struct{}, 24)
	for {
		raw, e := ln.Accept()
		if e != nil {
			return e
		}
		select {
		case slots <- struct{}{}:
		default:
			raw.Close()
			continue
		}
		go func() {
			defer raw.Close()
			r, e := h.store.accept(raw, h.justPaired)
			<-slots
			if e == nil && r != nil {
				h.session(ctx, r, "")
			}
		}()
	}
}
func (h *hub) justPaired(r *secure.Result) {
	h.mu.Lock()
	h.meet(r.RemoteID)
	h.mu.Unlock()
	if h.paired != nil {
		h.paired(r.RemoteID, r.Remote.Name, "computer")
	}
}
func (h *hub) client(ctx context.Context) {
	delay := 250 * time.Millisecond
	for ctx.Err() == nil {
		h.mu.Lock()
		c := h.cfg
		h.mu.Unlock()
		r, e := connect(ctx, c)
		if e == nil {
			h.session(ctx, r, c.Host)
			delay = 250 * time.Millisecond
		}
		select {
		case <-ctx.Done():
			return
		case <-h.changed:
			delay = 250 * time.Millisecond
		case <-time.After(delay):
			delay = min(h.maxDelay, delay*2)
		}
	}
}
