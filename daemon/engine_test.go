package main

import (
	"bytes"
	"context"
	"github.com/SrihariPHS/clipsync/daemon/internal/secure"
	"github.com/SrihariPHS/clipsync/daemon/internal/wire"
	"image"
	"image/png"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"
)

func must(t testing.TB, e error) {
	t.Helper()
	if e != nil {
		t.Fatal(e)
	}
}
func testHub(t testing.TB, s store) *hub {
	c, e := s.load()
	must(t, e)
	h := &hub{store: s, cfg: c, links: map[string]*link{}, apply: make(chan wire.Clip, 1), changed: make(chan struct{}, 1)}
	t.Cleanup(func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, l := range h.links {
			l.conn.Close()
		}
	})
	return h
}
func setup(t testing.TB) (*hub, string) {
	ln, e := net.Listen("tcp4", "127.0.0.1:0")
	must(t, e)
	s := store(t.TempDir())
	must(t, command(t.Context(), s, []string{"init", "Hub", ln.Addr().String()}))
	h := testHub(t, s)
	ctx := t.Context()
	go h.listen(ctx, ln)
	t.Cleanup(func() { ln.Close() })
	return h, "localhost:" + strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
}
func invite(t testing.TB, h *hub) string {
	code := secure.NewPairingCode()
	must(t, h.store.edit(false, func(c *config) error { c.Code = code; c.Expires = time.Now().Add(time.Minute); return nil }))
	return code
}
func pair(ctx context.Context, s store, addr, code, name string) error {
	return s.edit(true, func(c *config) error { c.Name = name; c.Host = addr; return join(ctx, c, code) })
}
func waitLinks(t testing.TB, h *hub, n int) {
	t.Helper()
	end := time.Now().Add(4 * time.Second)
	for time.Now().Before(end) {
		h.mu.Lock()
		got := len(h.links)
		h.mu.Unlock()
		if got == n {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("expected %d connected peers", n)
}
func addClient(t testing.TB, h *hub, addr, name string) *hub {
	s := store(t.TempDir())
	must(t, pair(t.Context(), s, addr, invite(t, h), name))
	must(t, h.reload())
	client := testHub(t, s)
	ctx := t.Context()
	go client.client(ctx)
	waitLinks(t, client, 1)
	return client
}
func receive(t testing.TB, h *hub, want wire.Clip) {
	t.Helper()
	select {
	case got := <-h.apply:
		if got.ID != want.ID || got.Fingerprint() != want.Fingerprint() {
			t.Fatalf("unexpected %s clip", got.Kind)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no clip received")
	}
}
func quiet(t testing.TB, h *hub) {
	t.Helper()
	select {
	case <-h.apply:
		t.Fatal("unexpected clip")
	case <-time.After(80 * time.Millisecond):
	}
}
func picture(t testing.TB) wire.Clip {
	var buf bytes.Buffer
	must(t, png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 4, 4))))
	return wire.NewImage(buf.Bytes(), "", "")
}
func TestThreeDevices(t *testing.T) {
	h, addr := setup(t)
	a := addClient(t, h, addr, "Laptop")
	b := addClient(t, h, addr, "Desktop")
	waitLinks(t, h, 2)
	clip := wire.NewText("Hello 🌏\n", "", "")
	a.route(nil, clip)
	receive(t, b, clip)
	receive(t, h, clip)
	quiet(t, a)
	img := picture(t)
	h.route(nil, img)
	receive(t, a, img)
	receive(t, b, img)
	id := secure.DeviceID(b.cfg.Public)
	set := func(kind, value string) {
		must(t, command(t.Context(), h.store, []string{"set", id, kind, value}))
		must(t, h.reload())
	}
	set("image", "off")
	waitLinks(t, h, 2)
	b.route(nil, img)
	quiet(t, a)
	quiet(t, h)
	a.route(nil, img)
	receive(t, h, img)
	quiet(t, b)
	b.route(nil, clip)
	receive(t, a, clip)
	receive(t, h, clip)
	set("sync", "off")
	waitLinks(t, h, 1)
	waitLinks(t, b, 0)
	h.route(nil, clip)
	receive(t, a, clip)
	quiet(t, b)
	set("sync", "on")
	waitLinks(t, h, 2)
	waitLinks(t, b, 1)
	h.route(nil, clip)
	receive(t, b, clip)
	must(t, command(t.Context(), h.store, []string{"forget", id}))
	must(t, h.reload())
	waitLinks(t, b, 0)
	if r, e := connect(t.Context(), b.cfg); e == nil {
		r.Conn.Close()
		t.Fatal("revoked client reconnected")
	}
}
func TestInvite(t *testing.T) {
	h, addr := setup(t)
	code := invite(t, h)
	if pair(t.Context(), store(t.TempDir()), addr, secure.NewPairingCode(), "bad") == nil {
		t.Fatal("wrong code accepted")
	}
	var wg sync.WaitGroup
	successes := make(chan bool, 2)
	for i := 0; i < 2; i++ {
		s := store(t.TempDir())
		wg.Go(func() { successes <- pair(t.Context(), s, addr, code, "racer") == nil })
	}
	wg.Wait()
	if (<-successes) == (<-successes) {
		t.Fatal("expected exactly one pairing")
	}
	must(t, h.store.edit(false, func(c *config) error { c.Code = code; c.Expires = time.Now().Add(-time.Minute); return nil }))
	if pair(t.Context(), store(t.TempDir()), addr, code, "expired") == nil {
		t.Fatal("expired invite accepted")
	}
}
func TestConcurrentEdits(t *testing.T) {
	h, _ := setup(t)
	var wg sync.WaitGroup
	for _, k := range []string{"text", "image"} {
		wg.Go(func() {
			if e := command(t.Context(), h.store, []string{"set", "local", k, "off"}); e != nil {
				t.Error(e)
			}
		})
	}
	wg.Wait()
	must(t, h.reload())
	if h.cfg.Text || h.cfg.Image {
		t.Fatal("lost settings")
	}
}
func TestRejectMalformed(t *testing.T) {
	c := wire.NewText("ok", "", "")
	c.ImageData = []byte("hidden")
	if validClip(c) || validClip(wire.NewImage([]byte("invalid"), "", "")) {
		t.Fatal("invalid clip accepted")
	}
}
func BenchmarkRelay(b *testing.B) {
	h, addr := setup(b)
	a := addClient(b, h, addr, "one")
	other := addClient(b, h, addr, "two")
	waitLinks(b, h, 2)
	c := wire.NewText("small message", "", "")
	for b.Loop() {
		a.route(nil, c)
		receive(b, other, c)
	}
}

func TestBindingAndEndpoint(t *testing.T) {
	s := store(t.TempDir())
	run := func(a ...string) error { return command(t.Context(), s, a) }
	must(t, run("init", "Mini"))
	c, e := s.load()
	must(t, e)
	if c.Listen != "127.0.0.1:43821" {
		t.Fatal("unsafe default binding")
	}
	for _, bad := range []string{"https://host", "host:0", "host:65536", "bad host:42"} {
		if _, e := address(bad); e == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	must(t, run("listen", "127.0.0.1:43822"))
	after, e := s.load()
	must(t, e)
	if after.Listen != "127.0.0.1:43822" || !bytes.Equal(after.Public, c.Public) {
		t.Fatal("rebinding changed identity or failed")
	}
	if run("endpoint", "example.com") == nil {
		t.Fatal("hub accepted client-only setting")
	}
	if run("init", "Other") == nil {
		t.Fatal("overwrote profile")
	}
}
