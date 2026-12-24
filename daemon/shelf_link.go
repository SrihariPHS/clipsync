package main

import (
	"io"
	"sync"
	"time"

	"github.com/SrihariPHS/clipsync/daemon/internal/wire"
)

// Small enough that a copied line never waits long behind a big file.
const shelfPiece = 256 << 10

// shelfPeer is the shelf's side of one link. The link's reader hands it
// messages and never waits for it; one goroutine does all the sending.
type shelfPeer struct {
	h      *hub
	l      *link
	sh     *shelf
	ready  chan struct{} // they keep a shelf too
	once   sync.Once
	kick   chan struct{} // our list changed: send it
	look   chan struct{} // there may be a file to fetch
	wants  chan wire.ShelfMsg
	mu     sync.Mutex
	theirs map[string]bool // what they hold whole
}

func newShelfPeer(h *hub, l *link) *shelfPeer {
	return &shelfPeer{h: h, l: l, sh: h.shelf, ready: make(chan struct{}), kick: make(chan struct{}, 1), look: make(chan struct{}, 1), wants: make(chan wire.ShelfMsg, 8), theirs: map[string]bool{}}
}

// hello greets the other side: that we keep a shelf, and where else a hub can be found.
func (p *shelfPeer) hello() bool {
	env := wire.Envelope{Kind: wire.Hello, Version: 2, Recent: true, Addrs: hubAddresses(p.h.listening())}
	if p.sh != nil && p.shares() {
		note := wire.ShelfReady
		env.Note = &note
	}
	return p.send(env)
}

// isReady says whether both sides keep a shelf, so files pass between them.
func (p *shelfPeer) isReady() bool {
	select {
	case <-p.ready:
		return true
	default:
		return false
	}
}
func (p *shelfPeer) shares() bool {
	p.h.mu.Lock()
	defer p.h.mu.Unlock()
	return p.h.links[p.l.id] == p.l && p.h.cfg.shares(p.l.id)
}
func (p *shelfPeer) send(env wire.Envelope) bool {
	frame, e := wire.EncodeFrame(env)
	if e != nil {
		return false
	}
	p.l.conn.SetWriteDeadline(time.Now().Add(60 * time.Second))
	if _, e = p.l.conn.Write(frame); e != nil {
		p.l.conn.Close()
		return false
	}
	return true
}
func (p *shelfPeer) say(m wire.ShelfMsg) bool {
	return p.shares() && p.send(wire.Envelope{Kind: wire.Shelf, Version: 2, Shelf: &m})
}

func (p *shelfPeer) run() {
	if !p.hello() || p.sh == nil {
		return
	}
	select {
	case <-p.l.done:
		return
	case <-p.ready:
	}
	sent := uint64(0)
	list := func() bool {
		items, version := p.sh.list()
		if version == sent {
			return true
		}
		sent = version
		return p.say(wire.ShelfMsg{Op: "list", Items: items})
	}
	// news deals with whatever is waiting, without waiting itself.
	news := func() bool {
		select {
		case <-p.l.done:
			return false
		case <-p.kick:
			return list()
		case <-p.look:
			return p.fetch()
		default:
			return true
		}
	}
	if !list() {
		return
	}
	for {
		ok := true
		select {
		case <-p.l.done:
			return
		case <-p.kick:
			ok = list()
		case <-p.look:
			ok = p.fetch()
		case m := <-p.wants:
			ok = p.stream(m, news)
		}
		if !ok {
			return
		}
	}
}

// fetch asks for the next file they have and we don't.
func (p *shelfPeer) fetch() bool {
	p.mu.Lock()
	id, offset, ok := p.sh.begin(p, p.theirs)
	p.mu.Unlock()
	return !ok || p.say(wire.ShelfMsg{Op: "want", ID: id, Offset: offset})
}

// stream sends a file from where they left off, dealing with other news between pieces.
func (p *shelfPeer) stream(m wire.ShelfMsg, news func() bool) bool {
	f, size := p.sh.read(m.ID)
	if f == nil || m.Offset < 0 || m.Offset > size {
		if f != nil {
			f.Close()
		}
		return p.say(wire.ShelfMsg{Op: "missing", ID: m.ID})
	}
	defer f.Close()
	buf := make([]byte, shelfPiece)
	for at := m.Offset; ; {
		if !news() {
			return false
		}
		if !p.sh.wanted(m.ID) {
			return true // they hear that it went from the list
		}
		piece := buf[:min(int64(len(buf)), size-at)]
		if _, e := f.ReadAt(piece, at); e != nil && e != io.EOF {
			return p.say(wire.ShelfMsg{Op: "missing", ID: m.ID})
		}
		if !p.say(wire.ShelfMsg{Op: "data", ID: m.ID, Offset: at, Data: piece}) {
			return false
		}
		if at += int64(len(piece)); at >= size {
			return true
		}
	}
}

func wake(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// handle takes a message the link read. It reports false only for one that breaks the rules.
func (p *shelfPeer) handle(env *wire.Envelope) bool {
	if env.Kind == wire.Hello {
		if p.sh != nil && env.Note != nil && *env.Note == wire.ShelfReady {
			p.once.Do(func() { close(p.ready); p.h.poke() })
		}
		if len(env.Addrs) > 0 {
			p.h.learn(p.l.id, env.Addrs)
		}
		return true
	}
	m := env.Shelf
	if m == nil {
		return false
	}
	if p.sh == nil || !p.shares() {
		return true
	}
	switch m.Op {
	case "list":
		p.mu.Lock()
		clear(p.theirs)
		for _, it := range m.Items {
			if it.Here {
				p.theirs[it.ID] = true
			}
		}
		p.mu.Unlock()
		p.sh.merge(m.Items)
		wake(p.look)
	case "want":
		select {
		case p.wants <- *m:
		default: // it only ever needs one at a time
		}
	case "data":
		if p.sh.receive(p, m.ID, m.Offset, m.Data) {
			wake(p.look)
		}
	case "missing":
		p.mu.Lock()
		delete(p.theirs, m.ID)
		p.mu.Unlock()
		p.sh.giveUp(p, m.ID)
		wake(p.look)
	}
	return true
}
