package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/SrihariPHS/clipsync/daemon/internal/secure"
	"github.com/SrihariPHS/clipsync/daemon/internal/wire"
)

// clipsync host runs inside another app, such as Nook. That app watches the
// clipboard itself; copies, commands and news pass as one JSON object a line,
// in on stdin and out on stdout. Closing stdin ends it.

var hostListen = "0.0.0.0:43821"
var errBusy = errors.New("ClipSync is already running")

const hostLine = 14 << 20 // a full-size picture as base64, and a little

type hostOut struct {
	mu sync.Mutex
	w  io.Writer
}

func (o *hostOut) emit(v any) {
	b, e := json.Marshal(v)
	if e != nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.w.Write(append(b, '\n'))
}

type hostCmd struct {
	Do      string   `json:"do"`
	Name    string   `json:"name"`
	Address string   `json:"address"`
	Code    string   `json:"code"`
	ID      string   `json:"id"`
	What    string   `json:"what"`
	On      bool     `json:"on"`
	Replace bool     `json:"replace"` // join: leave the ones it is set up with, once the new one agrees
	Text    *string  `json:"text"`
	PNG     []byte   `json:"png"`
	Paths   []string `json:"paths"`
}
type hostDevice struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	Online bool   `json:"online"`
	On     bool   `json:"on"`
	Text   bool   `json:"text"`
	Image  bool   `json:"image"`
	Files  bool   `json:"files"`
	Shelf  bool   `json:"shelf"` // its shelf is on too, so files pass now
}
type hostApp struct {
	s         store
	o         *hostOut
	ctx       context.Context
	h         *hub
	stopH     context.CancelFunc
	errs      <-chan error
	notify    chan struct{}
	changed   chan struct{} // the profile was written by someone else
	last      []byte
	lastShelf []byte
	echoMu    sync.Mutex
	echo      string
	files     sync.WaitGroup // copying onto the shelf, off the main loop
}

func (a *hostApp) failed(do, msg string) {
	a.o.emit(map[string]any{"event": "error", "do": do, "message": msg})
}

// engine starts syncing with the profile as it is now, in place of any before.
func (a *hostApp) engine() {
	a.halt()
	c, e := a.s.load()
	if errors.Is(e, os.ErrNotExist) {
		return
	}
	if e != nil {
		a.failed("start", "ClipSync's saved settings could not be read.")
		return
	}
	h := newHub(a.s, c)
	h.notify = a.notify
	h.maxDelay = 2 * time.Minute // the app says "wake" when it is worth trying sooner
	h.apply = make(chan wire.Clip, 1)
	h.paired = func(id, name, kind string) {
		a.o.emit(map[string]any{"event": "paired", "id": id, "name": name, "kind": kind})
		wake(a.changed)
	}
	h.missed = a.caughtUp
	h.waiting = func(f found) {
		a.o.emit(map[string]any{"event": "waiting", "name": f.Name, "address": f.Address, "via": f.Via})
	}
	ctx, cancel := context.WithCancel(a.ctx)
	errs, e := h.start(ctx)
	if e != nil {
		cancel()
		a.failed("start", "ClipSync could not start listening: "+e.Error())
		return
	}
	a.h, a.stopH, a.errs = h, cancel, errs
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case c := <-h.apply:
				a.deliver(c)
			}
		}
	}()
}
func (a *hostApp) halt() {
	if a.h == nil {
		return
	}
	a.files.Wait()
	a.stopH()
	a.h.stop()
	a.h, a.errs = nil, nil
	os.Remove(a.s.path("live.json"))
}
func (a *hostApp) deliver(c wire.Clip) {
	a.echoMu.Lock()
	a.echo = c.Fingerprint()
	a.echoMu.Unlock()
	m := said(c)
	m["event"] = "clip"
	a.o.emit(m)
}
func said(c wire.Clip) map[string]any {
	m := map[string]any{"kind": c.Kind, "from": c.OriginName}
	if c.Kind == wire.KindText {
		m["text"] = *c.Text
	} else {
		m["png"] = c.ImageData
	}
	return m
}

// caughtUp says what was copied elsewhere while this computer was away, oldest first, and which of them, if any, is
// new enough to still be what you would want to paste.
func (a *hostApp) caughtUp(clips []wire.Clip, now *wire.Clip) {
	list := []map[string]any{}
	for i := len(clips) - 1; i >= 0; i-- {
		m := said(clips[i])
		m["at"] = clips[i].CopiedAt
		if now != nil && clips[i].ID == now.ID {
			m["now"] = true
			a.echoMu.Lock()
			a.echo = now.Fingerprint()
			a.echoMu.Unlock()
		}
		list = append(list, m)
	}
	a.o.emit(map[string]any{"event": "missed", "clips": list})
}

// echoed says whether a copy is the one just handed over, which is not a new copy.
func (a *hostApp) echoed(c wire.Clip) bool {
	a.echoMu.Lock()
	defer a.echoMu.Unlock()
	same := c.Fingerprint() == a.echo
	if !same {
		a.echo = ""
	}
	return same
}

// reload reads the profile again; a change that needs a restart restarts.
func (a *hostApp) reload() {
	switch {
	case a.h == nil:
		a.engine()
	default:
		if _, e := os.Stat(a.s.path("config.json")); errors.Is(e, os.ErrNotExist) {
			a.halt()
		} else if a.h.reload() != nil {
			a.engine()
		} else if e := a.h.syncPhones(); e != nil {
			a.failed("phone", e.Error())
		}
	}
	a.news()
}

// news says what is different since last time, if anything is.
func (a *hostApp) news() {
	a.status()
	a.shelf()
}
func (a *hostApp) status() {
	st := map[string]any{"event": "status", "configured": false, "phoneOn": false, "devices": []hostDevice{}}
	if h := a.h; h != nil {
		h.mu.Lock()
		c := h.cfg
		devs := []hostDevice{}
		for id, d := range c.Devices {
			l, on := h.links[id]
			devs = append(devs, hostDevice{id, d.Name, "computer", on, d.Enabled, d.Text, d.Image, !d.NoFiles, on && l.shelf.isReady()})
		}
		h.mu.Unlock()
		online := h.phonesOnline()
		for id, p := range c.Phones {
			devs = append(devs, hostDevice{id, p.Name, "phone", slices.Contains(online, id), p.Enabled, p.Text, p.Image, !p.NoFiles, c.shares(id)})
		}
		slices.SortFunc(devs, func(x, y hostDevice) int { return strings.Compare(x.Kind+x.Name+x.ID, y.Kind+y.Name+y.ID) })
		st["configured"], st["name"], st["phoneOn"], st["devices"] = true, c.Name, c.PhoneOn, devs
		st["id"] = h.id()
		st["role"], st["address"] = "hub", c.Listen
		if c.Host != "" {
			st["role"], st["address"] = "client", c.Host
		}
		st["shelf"] = c.Shelf
		st["local"] = map[string]bool{"on": c.Enabled, "text": c.Text, "image": c.Image}
	}
	b, _ := json.Marshal(st)
	if bytes.Equal(b, a.last) {
		return
	}
	a.last = b
	if a.h != nil {
		a.h.report()
	}
	a.o.emit(json.RawMessage(b))
}
func (a *hostApp) shelf() {
	if a.h == nil {
		a.lastShelf = nil
		return
	}
	a.h.mu.Lock()
	on := a.h.cfg.Shelf
	a.h.mu.Unlock()
	items := []shelfView{}
	if on {
		items, _ = a.h.shelf.view(a.h.id())
	}
	b, _ := json.Marshal(map[string]any{"event": "shelf", "on": on, "items": items})
	if !bytes.Equal(b, a.lastShelf) {
		a.lastShelf = b
		a.o.emit(json.RawMessage(b))
	}
}

// hostName checks a name a person gave their computer.
func hostName(n string) error {
	if strings.TrimSpace(n) == "" || len(n) > 60 || strings.ContainsAny(n, "\r\n\t") {
		return errors.New("Choose a short name for this computer.")
	}
	return nil
}
func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

// sentence makes an error fit to show.
func sentence(e error) string {
	s := e.Error()
	if s == "" {
		return "Something went wrong."
	}
	s = strings.ToUpper(s[:1]) + s[1:]
	if !strings.HasSuffix(s, ".") {
		s += "."
	}
	return s
}

// reached explains why joining failed in terms of what to do about it.
func reached(e error) string {
	var n net.Error
	switch {
	case errors.As(e, &n) && n.Timeout(), strings.Contains(e.Error(), "refused"), strings.Contains(e.Error(), "unreachable"), strings.Contains(e.Error(), "no route"), strings.Contains(e.Error(), "no such host"):
		return "That computer could not be reached. Check that ClipSync is on there, and that both are on the same network or both use Tailscale."
	}
	return "That computer did not accept the code. Ask it for a new one."
}

func (a *hostApp) command(line []byte) {
	var m hostCmd
	if json.Unmarshal(line, &m) != nil {
		a.failed("", "That was not a command ClipSync understands.")
		return
	}
	fail := func(msg string) { a.failed(m.Do, msg) }
	configured := a.h != nil
	needs := func() bool {
		if !configured {
			fail("Set up ClipSync first.")
		}
		return configured
	}
	edit := func(fn func(*config) error) bool {
		if e := a.s.edit(false, fn); e != nil {
			fail(sentence(e))
			return false
		}
		a.reload()
		return true
	}
	switch m.Do {
	case "status":
		a.last, a.lastShelf = nil, nil
		a.news()
	case "setup":
		if configured {
			fail("ClipSync is already set up. Reset it to start over.")
		} else if e := hostName(m.Name); e != nil {
			fail(e.Error())
		} else if e := a.s.edit(true, func(c *config) error { c.Name, c.Listen = m.Name, hostListen; return nil }); e != nil {
			fail(sentence(e))
		} else {
			a.engine()
		}
	case "join":
		host, hostErr := address(strings.TrimSpace(m.Address))
		switch {
		case configured && !m.Replace:
			fail("ClipSync is already set up. Reset it to join another computer.")
		case hostName(m.Name) != nil:
			fail("Choose a short name for this computer.")
		case hostErr != nil || strings.HasPrefix(host, ":"):
			fail("That address does not look right. Use the one the other computer showed.")
		case !secure.ValidPairingCode(m.Code):
			fail("That code does not look right. Use the one the other computer shows.")
		default:
			// Nothing here changes unless the other computer agrees.
			c, e := freshConfig()
			if e == nil {
				c.Name, c.Host = m.Name, host
				e = join(a.ctx, &c, m.Code)
			}
			if e != nil {
				fail(reached(e))
				return
			}
			if configured {
				a.h.mu.Lock()
				c.Shelf = a.h.cfg.Shelf
				a.h.mu.Unlock()
				a.halt()
				clearShelf(a.s) // it belonged to the others
			}
			if e := a.s.replace(c); e != nil {
				fail(sentence(e))
			}
			a.engine()
			for id, d := range c.Devices {
				a.o.emit(map[string]any{"event": "joined", "id": id, "name": d.Name})
			}
		}
	case "reset":
		a.halt()
		if e := a.s.erase(); e != nil {
			fail(sentence(e))
		}
		a.last = nil
	case "invite":
		if !needs() {
			return
		}
		listen := a.h.listening()
		if listen == "" {
			fail("Only the main computer can invite others.")
			return
		}
		code, until := secure.NewPairingCode(), time.Now().Add(5*time.Minute)
		if !edit(func(c *config) error {
			if !c.Enabled {
				return errors.New("sharing is paused; turn it on first")
			}
			c.Code, c.Expires = code, until
			return nil
		}) {
			return
		}
		inv := map[string]any{"event": "invite", "code": secure.FormatCode(code), "address": listen, "expires": until.UTC().Format(time.RFC3339)}
		if all := hubAddresses(listen); len(all) > 0 {
			inv["address"] = all[0]
			host, _, _ := net.SplitHostPort(all[0])
			if tail := tailIPv4(); tail != "" && host != tail {
				_, port, _ := net.SplitHostPort(listen)
				inv["awayAddress"] = net.JoinHostPort(tail, port)
			}
		}
		a.o.emit(inv)
		go a.h.announce(a.ctx, code)
	case "phone":
		if needs() {
			edit(func(c *config) error { c.PhoneOn = m.On; return nil })
		}
	case "phone-invite":
		if !needs() {
			return
		}
		inv, e := invitePhone(a.s)
		if e != nil {
			fail(sentence(e))
			return
		}
		a.reload()
		a.h.mu.Lock()
		port := a.h.cfg.phonePort()
		a.h.mu.Unlock()
		url, other, away := phoneLinks(inv.ID, inv.Key, port)
		a.o.emit(map[string]any{"event": "phone-invite", "url": url, "otherURL": other, "awayURL": away, "expires": inv.Expires.UTC().Format(time.RFC3339)})
	case "set":
		if needs() {
			edit(func(c *config) error { return c.setDevice(m.ID, m.What, onOff(m.On)) })
		}
	case "forget":
		if needs() {
			edit(func(c *config) error { return c.forget(m.ID) })
		}
	case "clip":
		if !needs() {
			return
		}
		var c wire.Clip
		if m.Text != nil {
			c = wire.NewText(*m.Text, "", "")
		} else {
			c = wire.NewImage(m.PNG, "", "")
		}
		if !validClip(c) {
			fail("That copy cannot be shared.")
		} else if !a.echoed(c) {
			a.h.route(nil, c)
		}
	case "nearby":
		own := ""
		if configured {
			own = a.h.id()
		}
		_, port, _ := net.SplitHostPort(hostListen)
		n, _ := strconv.Atoi(port)
		go func() {
			a.o.emit(map[string]any{"event": "nearby", "computers": nearby(a.ctx, n, own)})
		}()
	case "wake": // the network changed, or someone is about to use it
		if configured {
			wake(a.h.changed)
		}
	case "shelf-add":
		if !needs() || !a.shelfOn(fail) {
			return
		}
		h := a.h
		h.mu.Lock()
		name := h.cfg.Name
		h.mu.Unlock()
		a.files.Add(1)
		go func() {
			defer a.files.Done()
			for _, p := range m.Paths {
				if _, e := h.shelf.put(p, p, h.id(), name, true); e != nil {
					a.o.emit(map[string]any{"event": "shelf-problem", "path": p, "message": sentence(e)})
				}
			}
		}()
	case "shelf-remove", "shelf-restore":
		if !needs() || !a.shelfOn(fail) {
			return
		}
		e := error(nil)
		if m.Do == "shelf-remove" {
			e = a.h.shelf.take(m.ID)
		} else {
			_, e = a.h.shelf.restore(m.ID)
		}
		if e != nil {
			fail(sentence(e))
		}
	default:
		fail("ClipSync does not know that command.")
	}
}
func (a *hostApp) shelfOn(fail func(string)) bool {
	a.h.mu.Lock()
	on := a.h.cfg.Shelf
	a.h.mu.Unlock()
	if !on {
		fail("Turn on the shared shelf first.")
	}
	return on
}

func host(parent context.Context, s store, takeOverFirst bool, in io.Reader, out io.Writer) error {
	o := &hostOut{w: out}
	unlock, ok, e := lockProfile(s)
	if e == nil && !ok && takeOverFirst {
		if e = takeOver(parent, s); e == nil {
			unlock, ok, e = lockProfile(s)
		}
	}
	if e != nil {
		o.emit(map[string]any{"event": "error", "do": "start", "message": sentence(e)})
		return e
	}
	if !ok {
		o.emit(map[string]any{"event": "busy"})
		return errBusy
	}
	defer unlock()
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	a := &hostApp{s: s, o: o, ctx: ctx, notify: make(chan struct{}, 1), changed: make(chan struct{}, 1)}
	defer a.halt()
	lines := make(chan []byte)
	go func() {
		defer close(lines)
		r := bufio.NewReaderSize(in, 64<<10)
		for {
			line, e := readLine(r)
			if e != nil {
				return
			}
			if len(bytes.TrimSpace(line)) == 0 {
				continue
			}
			select {
			case lines <- line:
			case <-ctx.Done():
				return
			}
		}
	}()
	onNudge(ctx, a.changed)
	// Windows has no way to be told, so there it looks now and then.
	var look <-chan time.Time
	if runtime.GOOS == "windows" {
		t := time.NewTicker(3 * time.Second)
		defer t.Stop()
		look = t.C
	}
	written := s.written()
	a.engine()
	a.news()
	for {
		select {
		case <-ctx.Done():
			return nil
		case e := <-a.errs:
			a.failed("start", "ClipSync stopped listening: "+e.Error())
			return e
		case line, open := <-lines:
			if !open {
				return nil
			}
			a.command(line)
			a.news()
			written = s.written()
		case <-a.notify:
			a.news()
		case <-a.changed:
			a.reload()
			a.asked()
			written = s.written()
		case <-look:
			if now := s.written(); !now.Equal(written) {
				written = now
				a.reload()
			}
			a.asked()
		}
	}
}
func (a *hostApp) asked() {
	if a.h != nil {
		h := a.h
		a.files.Add(1)
		go func() { defer a.files.Done(); h.asked() }()
	}
}

// readLine reads one line, skipping over any that is absurdly long.
func readLine(r *bufio.Reader) ([]byte, error) {
	var line []byte
	skip := false
	for {
		part, e := r.ReadSlice('\n')
		if !skip {
			line = append(line, part...)
		}
		if len(line) > hostLine {
			line, skip = nil, true
		}
		if errors.Is(e, bufio.ErrBufferFull) {
			continue
		}
		if skip && e == nil {
			return []byte("?"), nil // answered as something not understood
		}
		return line, e
	}
}
