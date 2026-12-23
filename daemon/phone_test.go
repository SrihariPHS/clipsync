package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/SrihariPHS/clipsync/daemon/internal/wire"
	"golang.org/x/crypto/chacha20poly1305"
)

// tphone does what the page does.
type tphone struct {
	t    *testing.T
	base string
	id   string
	key  []byte
	s    string
	n    uint64
}

func phoneHub(t *testing.T) (*hub, *tphone) {
	h, _ := setup(t)
	sharing(t, h)
	port := freePort(t)
	must(t, h.store.edit(false, func(c *config) error { c.PhoneOn, c.PhonePort = true, port; return nil }))
	must(t, h.reload())
	must(t, h.syncPhones())
	t.Cleanup(h.stop)
	inv, e := invitePhone(h.store)
	must(t, e)
	must(t, h.reload())
	return h, &tphone{t: t, base: "http://127.0.0.1:" + strconv.Itoa(port), id: inv.ID, key: inv.Key}
}
func (p *tphone) raw(op string, body []byte, change func(*http.Request)) (int, []byte) {
	p.t.Helper()
	r, _ := http.NewRequest("POST", p.base+"/p/"+p.id+"/"+op, bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/octet-stream")
	r.Header.Set("User-Agent", "Mozilla/5.0 (iPhone; CPU iPhone OS 19_0)")
	if change != nil {
		change(r)
	}
	res, e := http.DefaultClient.Do(r)
	must(p.t, e)
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, b
}
func (p *tphone) seal(op string, ask any, payload []byte) []byte {
	h, _ := json.Marshal(ask)
	plain := binary.BigEndian.AppendUint32(nil, uint32(len(h)))
	c, _ := chacha20poly1305.NewX(p.key)
	nonce := random(24)
	return c.Seal(nonce, nonce, slices.Concat(plain, h, payload), []byte("clipsync-phone/1 request "+p.id+" "+op))
}
func (p *tphone) call(op string, ask phoneAsk, payload []byte) (int, phoneReply, []byte) {
	p.t.Helper()
	ask.Op = op
	if op == "hello" {
		ask.R = "abc"
	} else {
		p.n++
		ask.S, ask.N = p.s, p.n
	}
	code, b := p.raw(op, p.seal(op, ask, payload), nil)
	if code != 200 {
		return code, phoneReply{}, nil
	}
	c, _ := chacha20poly1305.NewX(p.key)
	plain, e := c.Open(nil, b[:24], b[24:], []byte("clipsync-phone/1 response "+p.id+" "+op))
	must(p.t, e)
	n := binary.BigEndian.Uint32(plain)
	var head phoneReply
	must(p.t, json.Unmarshal(plain[4:4+n], &head))
	body := plain[4+n:]
	if op == "hello" {
		if head.R != "abc" {
			p.t.Fatal("hello was not answered")
		}
		p.s, p.n = head.S, 0
	} else if head.S != p.s || head.N != p.n {
		p.t.Fatal("answer to something else")
	}
	return code, head, body
}
func TestPhone(t *testing.T) {
	h, p := phoneHub(t)
	code, head, _ := p.call("hello", phoneAsk{}, nil)
	if code != 200 || head.Name != "Hub" || !*head.Files || head.Shelf == nil {
		t.Fatal(code, head)
	}
	h.mu.Lock()
	ph := h.cfg.Phones[p.id]
	h.mu.Unlock()
	if ph.Name != "iPhone" {
		t.Fatal(ph.Name)
	}
	if code, _, _ := p.call("send", phoneAsk{Kind: "text"}, []byte("from phone")); code != 200 {
		t.Fatal(code)
	}
	if c := <-h.apply; *c.Text != "from phone" || c.OriginName != "iPhone" {
		t.Fatal(c)
	}
	seen := head.Shelf.V
	type polled struct {
		head phoneReply
		body []byte
	}
	ch := make(chan polled, 1)
	poll := func(since string, shelf uint64) {
		go func() { _, a, b := p.call("poll", phoneAsk{Since: since, Shelf: &shelf}, nil); ch <- polled{a, b} }()
	}
	poll("", seen)
	until(t, "online", func() bool { return len(h.phonesOnline()) == 1 })
	h.route(nil, wire.NewText("to phone", "", ""))
	r := <-ch
	if string(r.body) != "to phone" {
		t.Fatal(r)
	}
	since := r.head.Clip.ID
	poll(since, seen)
	body := random(phonePiece + 100)
	id, e := h.shelf.put(file(t, "pic.jpg", body), "pic.jpg", h.id(), "Hub", true)
	must(t, e)
	r = <-ch
	if r.head.Clip != nil || r.head.Shelf == nil || r.head.Shelf.Items[0].Name != "pic.jpg" {
		t.Fatal(r)
	}
	var got []byte
	for done := false; !done; {
		code, a, b := p.call("get", phoneAsk{ID: id, Offset: int64(len(got))}, nil)
		if code != 200 {
			t.Fatal(code)
		}
		got, done = append(got, b...), a.Done
	}
	if !bytes.Equal(got, body) {
		t.Fatal("download differs")
	}

	up := phoneAsk{ID: newShelfID(), Name: "../IMG 1.heic", Size: int64(len(body))}
	code, a, _ := p.call("put", up, body[:phonePiece])
	if code != 200 || a.Got != phonePiece || a.Done {
		t.Fatal(code, a)
	}
	if _, a, _ = p.call("put", up, body[:phonePiece]); a.Got != phonePiece || a.Done {
		t.Fatal("a piece sent twice", a)
	}
	up.Offset = phonePiece
	for range 2 { // the second as if the first answer was lost
		if code, a, _ = p.call("put", up, body[phonePiece:]); code != 200 || !a.Done {
			t.Fatal(code, a)
		}
	}
	v, _ := h.shelf.view(h.id())
	if len(v) != 2 || v[0].Name != "IMG 1.heic" || v[0].From != "iPhone" || !holds(h, v[0].ID, body)() {
		t.Fatal(v)
	}
	if code, _, _ := p.call("drop", phoneAsk{ID: id}, nil); code != 200 || shelved(h) != 1 {
		t.Fatal("drop", code)
	}
	if code, _, _ := p.call("undo", phoneAsk{ID: id}, nil); code != 200 || shelved(h) != 2 {
		t.Fatal("undo", code)
	}
	if code, _, _ := p.call("get", phoneAsk{ID: id}, nil); code != http.StatusGone { // back under a new ID
		t.Fatal(code)
	}

	// Files off for this phone: copies go on, files don't.
	must(t, h.store.edit(false, func(c *config) error { return c.setDevice(p.id, "files", "off") }))
	must(t, h.reload())
	if code, _, _ := p.call("get", phoneAsk{ID: v[0].ID}, nil); code != http.StatusLocked {
		t.Fatal(code)
	}
	if code, _, _ := p.call("send", phoneAsk{Kind: "text"}, []byte("x")); code != 200 {
		t.Fatal(code)
	}
	must(t, h.store.edit(false, func(c *config) error { return c.forget(p.id) }))
	must(t, h.reload())
	if code, _, _ := p.call("poll", phoneAsk{}, nil); code != 401 {
		t.Fatal("a forgotten phone still gets in", code)
	}
}
func TestPhoneRefuses(t *testing.T) {
	h, p := phoneHub(t)
	res, e := http.Get(p.base + "/")
	must(t, e)
	page, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(res.Header.Get("Content-Security-Policy"), "script-src 'sha256-") || strings.Contains(string(page), "/*CIPHER*/") {
		t.Fatal("page", res.StatusCode, res.Header)
	}
	as := func(f func(*http.Request)) int { c, _ := p.raw("hello", random(100), f); return c }
	if c := as(func(r *http.Request) { r.Host = "evil.example" }); c != 403 {
		t.Fatal("name rebinding", c)
	}
	if c := as(func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }); c != 415 {
		t.Fatal("cross-site", c)
	}
	first := p.seal("hello", phoneAsk{Op: "hello", R: "x"}, nil)
	if c, _ := p.raw("hello", first, nil); c != 200 {
		t.Fatal(c)
	}
	p.call("hello", phoneAsk{}, nil)
	sent := p.seal("send", phoneAsk{Op: "send", S: p.s, N: 1, Kind: "text"}, []byte("once"))
	if c, _ := p.raw("send", sent, nil); c != 200 {
		t.Fatal(c)
	}
	if c, _ := p.raw("send", sent, nil); c != 409 {
		t.Fatal("the same message counted twice", c)
	}
	if c, _ := p.raw("poll", sent, nil); c != 401 {
		t.Fatal("a message for one thing used for another", c)
	}
	// An invite is for one phone, and doesn't last.
	inv, e := invitePhone(h.store)
	must(t, e)
	must(t, h.store.edit(false, func(c *config) error { return nil }))
	h.mu.Lock()
	inv.Expires = time.Now().Add(-time.Second)
	h.cfg.PhoneInvite = &inv
	h.mu.Unlock()
	late := &tphone{t: t, base: p.base, id: inv.ID, key: inv.Key}
	if c, _, _ := late.call("hello", phoneAsk{}, nil); c != 401 {
		t.Fatal("an old invite worked", c)
	}
	guess := &tphone{t: t, base: p.base, id: p.id, key: random(32)}
	last := 0
	for range 25 {
		last, _, _ = guess.call("hello", phoneAsk{}, nil)
	}
	if last != 429 {
		t.Fatal("guessing goes on for ever", last)
	}
}
func TestWindow(t *testing.T) {
	var w window
	for _, c := range []struct {
		n  uint64
		ok bool
	}{{0, false}, {1, true}, {1, false}, {5, true}, {3, true}, {3, false}, {200, true}, {100, false}, {199, true}, {199, false}} {
		if w.take(c.n) != c.ok {
			t.Fatal(c)
		}
	}
}
