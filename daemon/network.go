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
func (s store) accept(raw net.Conn) (*secure.Result, error) {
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
		}
		return nil, e
	}
	return nil, errors.New("unknown connection")
}
func connect(ctx context.Context, c config) (*secure.Result, error) {
	for id, d := range c.Devices {
		if !c.active(id) {
			break
		}
		raw, e := dialer.DialContext(ctx, "tcp", c.Host)
		if e != nil {
			return nil, e
		}
		raw.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if _, e = raw.Write([]byte{'L'}); e == nil {
			var r *secure.Result
			r, e = secure.Dial(raw, c.id(), c.info(), d.Public)
			if e == nil {
				return r, nil
			}
		}
		raw.Close()
		return nil, e
	}
	return nil, errors.New("paused")
}

type link struct {
	id    string
	conn  *secure.Conn
	queue chan []byte
	done  chan struct{}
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
	l := &link{r.RemoteID, r.Conn, make(chan []byte, 1), make(chan struct{})}
	defer l.conn.Close()
	h.mu.Lock()
	if ctx.Err() != nil || !h.cfg.active(l.id) || h.cfg.Host != host {
		h.mu.Unlock()
		return
	}
	if old := h.links[l.id]; old != nil {
		old.conn.Close()
	}
	h.links[l.id] = l
	h.mu.Unlock()
	defer func() {
		close(l.done)
		h.mu.Lock()
		if h.links[l.id] == l {
			delete(h.links, l.id)
		}
		h.mu.Unlock()
	}()
	go l.write()
	for {
		l.conn.SetReadDeadline(time.Now().Add(35 * time.Second))
		env, e := wire.ReadFrame(l.conn)
		if e != nil || env.Version != 2 {
			return
		}
		if env.Kind == wire.Hello {
			continue
		}
		if env.Kind != wire.ClipMsg || env.Clip == nil || !validClip(*env.Clip) {
			return
		}
		h.route(l, *env.Clip)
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
			r, e := h.store.accept(raw)
			<-slots
			if e == nil && r != nil {
				h.session(ctx, r, "")
			}
		}()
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
			delay = min(5*time.Second, delay*2)
		}
	}
}
