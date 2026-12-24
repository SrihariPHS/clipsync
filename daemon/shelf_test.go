package main

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SrihariPHS/clipsync/daemon/internal/wire"
)

func testShelf(t testing.TB) *shelf {
	t.Helper()
	sh, e := openShelf(store(t.TempDir()), func(bool) {})
	must(t, e)
	t.Cleanup(sh.close)
	return sh
}
func file(t testing.TB, name string, body []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	must(t, os.WriteFile(p, body, 0600))
	return p
}
func random(n int) []byte { b := make([]byte, n); rand.Read(b); return b }

// sharing gives a hub a shelf and turns it on, as start does.
func sharing(t testing.TB, h *hub) *hub {
	t.Helper()
	sh, e := openShelf(h.store, h.shelfChanged)
	must(t, e)
	h.shelf = sh
	t.Cleanup(sh.close)
	must(t, h.store.edit(false, func(c *config) error { c.Shelf = true; return nil }))
	h.mu.Lock()
	h.cfg.Shelf = true
	h.mu.Unlock()
	return h
}
func shelfClient(t testing.TB, h *hub, addr, name string) *hub {
	s := store(t.TempDir())
	must(t, pair(t.Context(), s, addr, invite(t, h), name))
	must(t, h.reload())
	c := sharing(t, testHub(t, s))
	c.maxDelay = 300 * time.Millisecond
	go c.client(t.Context())
	waitLinks(t, c, 1)
	return c
}
func until(t testing.TB, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatal("never happened: " + what)
}
func holds(h *hub, id string, body []byte) func() bool {
	return func() bool {
		f, n := h.shelf.read(id)
		if f == nil {
			return false
		}
		defer f.Close()
		got := make([]byte, n)
		f.Read(got)
		return bytes.Equal(got, body)
	}
}
func shelved(h *hub) int { v, _ := h.shelf.view(h.id()); return len(v) }

func TestShelfReachesEveryone(t *testing.T) {
	h, addr := setup(t)
	sharing(t, h)
	a, b := shelfClient(t, h, addr, "A"), shelfClient(t, h, addr, "B")
	small, big := []byte("hello"), random(3*shelfPiece+17)
	one, e := a.shelf.put(file(t, "notes.txt", small), "notes.txt", a.id(), "A", true)
	must(t, e)
	two, e := h.shelf.put(file(t, "film.mov", big), "film.mov", h.id(), "Hub", true)
	must(t, e)
	empty, e := b.shelf.put(file(t, "empty", nil), "empty", b.id(), "B", true)
	must(t, e)
	for _, d := range []*hub{h, a, b} {
		until(t, "small file", holds(d, one, small))
		until(t, "big file", holds(d, two, big))
		until(t, "empty file", holds(d, empty, nil))
	}
	// Copies still pass while files do.
	clip := wire.NewText("still here", "", "")
	a.route(nil, clip)
	receive(t, b, clip)

	must(t, b.shelf.take(one))
	for _, d := range []*hub{h, a, b} {
		until(t, "taking off", func() bool { return shelved(d) == 2 })
	}
	again, e := b.shelf.restore(one)
	must(t, e)
	for _, d := range []*hub{h, a, b} {
		until(t, "putting back", holds(d, again, small))
	}
	// Nobody keeps talking once everything agrees.
	time.Sleep(200 * time.Millisecond)
	_, v := h.shelf.view(h.id())
	time.Sleep(300 * time.Millisecond)
	if _, now := h.shelf.view(h.id()); now != v {
		t.Fatal("lists keep going round")
	}
}

func TestShelfNeedsBothSides(t *testing.T) {
	h, addr := setup(t)
	sharing(t, h)
	c := addClient(t, h, addr, "Old") // has no shelf at all, like an older ClipSync
	_, e := h.shelf.put(file(t, "private.txt", []byte("x")), "private.txt", h.id(), "Hub", true)
	must(t, e)
	clip := wire.NewText("hi", "", "")
	h.route(nil, clip)
	receive(t, c, clip)
	waitLinks(t, h, 1)

	on := shelfClient(t, h, addr, "New")
	until(t, "sharing", func() bool { return shelved(on) == 1 })
	must(t, h.store.edit(false, func(c *config) error { return c.setDevice(on.id(), "files", "off") }))
	must(t, h.reload())
	waitLinks(t, on, 1)
	_, e = h.shelf.put(file(t, "later.txt", []byte("y")), "later.txt", h.id(), "Hub", true)
	must(t, e)
	time.Sleep(200 * time.Millisecond)
	if shelved(on) != 1 {
		t.Fatal("a file reached a device whose files are off")
	}
}

func TestShelfOfflineThenBack(t *testing.T) {
	h, addr := setup(t)
	sharing(t, h)
	c := shelfClient(t, h, addr, "Away")
	id, e := h.shelf.put(file(t, "a.txt", []byte("a")), "a.txt", h.id(), "Hub", true)
	must(t, e)
	until(t, "first", holds(c, id, []byte("a")))
	c.mu.Lock()
	c.cfg.Enabled = false // not at home
	for _, l := range c.links {
		l.conn.Close()
	}
	c.mu.Unlock()
	waitLinks(t, h, 0)
	must(t, h.shelf.take(id))
	mine, e := c.shelf.put(file(t, "b.txt", []byte("b")), "b.txt", c.id(), "Away", true)
	must(t, e)
	c.mu.Lock()
	c.cfg.Enabled = true
	c.mu.Unlock()
	until(t, "made offline", holds(h, mine, []byte("b")))
	until(t, "removed while away", func() bool { return shelved(c) == 1 })
}

func TestShelfResumes(t *testing.T) {
	from, to := testShelf(t), testShelf(t)
	body := random(10_000)
	id, e := from.put(file(t, "x.bin", body), "x.bin", "a", "A", true)
	must(t, e)
	items, _ := from.list()
	to.merge(items)
	theirs := map[string]bool{id: true}
	_, at, ok := to.begin("link", theirs)
	if !ok || at != 0 {
		t.Fatal("did not start at the beginning")
	}
	to.receive("link", id, 0, body[:6000])
	to.left("link")
	// As after a restart.
	to2, e := openShelf(to.s, func(bool) {})
	must(t, e)
	_, at, ok = to2.begin("other", theirs)
	if !ok || at != 6000 {
		t.Fatalf("resumed at %d", at)
	}
	if to2.receive("link", id, 6000, body[6000:]) {
		t.Fatal("took a piece from the wrong device")
	}
	if to2.receive("other", id, 0, body[:10]) {
		t.Fatal("took a piece out of order")
	}
	if !to2.receive("other", id, 6000, body[6000:]) {
		t.Fatal("not finished")
	}
	if f, _ := to2.read(id); f == nil {
		t.Fatal("not here")
	} else {
		f.Close()
	}
}
func TestShelfRefusesDamage(t *testing.T) {
	from, to := testShelf(t), testShelf(t)
	id, e := from.put(file(t, "x.bin", []byte("right")), "x.bin", "a", "A", true)
	must(t, e)
	items, _ := from.list()
	to.merge(items)
	to.begin(1, map[string]bool{id: true})
	to.receive(1, id, 0, []byte("wrong"))
	v, _ := to.view("b")
	if v[0].Here || v[0].Problem == "" {
		t.Fatal("kept a damaged file")
	}
	if _, _, again := to.begin(1, map[string]bool{id: true}); again {
		t.Fatal("asks for the same damaged file for ever")
	}
	to.left(1)
	if _, _, again := to.begin(2, map[string]bool{id: true}); !again {
		t.Fatal("never tries again")
	}
}

func TestShelfMergeOrder(t *testing.T) {
	a := testShelf(t)
	id, e := a.put(file(t, "x", []byte("x")), "x", "a", "A", true)
	must(t, e)
	before, _ := a.list()
	must(t, a.take(id))
	after, _ := a.list()
	b := testShelf(t)
	b.merge(after)
	b.merge(before) // the older news arrives last
	if v, _ := b.view("b"); len(v) != 0 {
		t.Fatal("a removed file came back")
	}
	if b.merge(after) || b.merge(before) {
		t.Fatal("old news counted as new")
	}
}
func TestShelfNames(t *testing.T) {
	for in, want := range map[string]string{
		"../../etc/passwd": "passwd", `C:\a\b.txt`: "b.txt", ".zshrc": "zshrc", "a:b?.txt": "a-b-.txt", "CON.txt": "_CON.txt", "com1": "_com1", "..": "File", "": "File",
		"name. ": "name", "tab\tand\nline": "tabandline", "tidy\u202etxt.exe": "tidytxt.exe", "Résumé.pdf": "Résumé.pdf", ". .x": "x",
	} {
		if got := shelfName(in); got != want {
			t.Errorf("%q became %q, not %q", in, got, want)
		}
	}
	long := shelfName(strings.Repeat("é", 300) + ".pdf")
	if len(long) > 180 || !strings.HasSuffix(long, ".pdf") || shelfName(long) != long {
		t.Error("long name", len(long))
	}
	bad := []wire.ShelfItem{
		{ID: "../../x", Name: "x", Digest: strings.Repeat("a", 64), Added: 1},
		{ID: strings.Repeat("a", 32), Name: "../x", Digest: strings.Repeat("a", 64), Added: 1},
		{ID: strings.Repeat("a", 32), Name: "x", Digest: strings.Repeat("a", 64), Added: 1, Size: maxShelfFile + 1},
		{ID: strings.Repeat("a", 32), Name: "x", Digest: "no", Added: 1},
	}
	sh := testShelf(t)
	if sh.merge(bad) {
		t.Fatal("took a bad item")
	}
}
func TestShelfLimitsAndDamage(t *testing.T) {
	sh := testShelf(t)
	dir := t.TempDir()
	if _, e := sh.put(dir, "folder", "a", "A", true); e == nil {
		t.Fatal("took a folder")
	}
	huge := filepath.Join(dir, "huge")
	f, e := os.Create(huge)
	must(t, e)
	must(t, f.Truncate(maxShelfFile+1))
	f.Close()
	if _, e := sh.put(huge, "huge", "a", "A", true); e != errTooBig {
		t.Fatal(e)
	}
	same := file(t, "one", []byte("1"))
	x, e := sh.put(same, "one", "a", "A", true)
	must(t, e)
	y, e := sh.put(same, "one", "a", "A", true)
	must(t, e)
	if x != y {
		t.Fatal("the same file twice")
	}
	for i := 1; i < maxShelfItems; i++ {
		_, e := sh.put(file(t, "n", fmt.Append(nil, i)), "n", "a", "A", true)
		must(t, e)
	}
	if _, e := sh.put(file(t, "over", []byte("!")), "over", "a", "A", true); e != errShelfFull {
		t.Fatal(e)
	}
	must(t, os.WriteFile(sh.s.path("shelf.json"), []byte("{nonsense"), 0600))
	again, e := openShelf(sh.s, func(bool) {})
	must(t, e)
	if v, _ := again.view("a"); len(v) != 0 {
		t.Fatal("made something of a damaged list")
	}
	if _, e := os.Stat(sh.s.path("shelf.damaged.json")); e != nil {
		t.Fatal("damaged list was not kept")
	}
}
func TestShelfCommands(t *testing.T) {
	s := store(t.TempDir())
	must(t, command(t.Context(), s, []string{"init", "Desk", "127.0.0.1:1"}))
	p := file(t, "plan.txt", []byte("plan"))
	if e := shelfCommand(s, []string{"add", p}, os.Stderr); e == nil {
		t.Fatal("added while off")
	}
	must(t, shelfCommand(s, []string{"on"}, os.Stderr))
	must(t, shelfCommand(s, []string{"add", p}, os.Stderr))
	var out bytes.Buffer
	must(t, shelfCommand(s, nil, &out))
	if !strings.Contains(out.String(), "plan.txt") || !strings.Contains(out.String(), "Desk") {
		t.Fatal(out.String())
	}
	to := t.TempDir()
	must(t, shelfCommand(s, []string{"get", "PLAN.txt", to}, &out))
	must(t, shelfCommand(s, []string{"get", "plan.txt", to}, &out))
	if b, e := os.ReadFile(filepath.Join(to, "plan 2.txt")); e != nil || string(b) != "plan" {
		t.Fatal("getting twice", e)
	}
	must(t, shelfCommand(s, []string{"remove", "plan.txt"}, &out))
	if v, e := s.shelfNow(); e != nil || len(v) != 0 {
		t.Fatal(v, e)
	}
}
