package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/SrihariPHS/clipsync/daemon/internal/wire"
)

// The shelf is a short list of files every device sees. A file put on it is
// copied, so the original can move or change, and taking one off removes only
// copies. Each device keeps the whole list; the hub passes on what changes.
//
// An item never changes after it is made, except to be marked gone. That makes
// merging two lists safe in any order, after any interruption.

const (
	maxShelfFile  = 1 << 30
	maxShelfTotal = 5 << 30
	maxShelfItems = 200
	keepGone      = 30 * 24 * time.Hour
	keepRemoved   = time.Hour // how long taking one off can be undone
)

var shelfID = regexp.MustCompile(`^[0-9a-f]{32}$`)
var shelfDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

var errTooBig = errors.New("Files on the shelf can be up to 1 GB.")
var errShelfFull = errors.New("The shelf is full. Take something off first.")

type shelfEntry struct {
	wire.ShelfItem
	Source string `json:"source,omitempty"` // where it was on this computer
}
type shelf struct {
	s       store
	dir     string
	mu      sync.Mutex
	items   map[string]*shelfEntry
	fetches map[string]*fetch
	trouble map[string]string
	version uint64
	changed func(list bool) // never blocks. list is false when only progress moved
	told    time.Time
	saveMu  sync.Mutex
	closed  bool
}

// fetch is one file on its way here from one peer.
type fetch struct {
	from     any
	f        *os.File
	got      int64
	checking bool // all here, being checked
}

func openShelf(s store, changed func(list bool)) (*shelf, error) {
	sh := &shelf{s: s, dir: s.path("shelf"), items: map[string]*shelfEntry{}, fetches: map[string]*fetch{}, trouble: map[string]string{}, changed: changed, version: uint64(time.Now().UnixMilli())}
	if e := os.MkdirAll(sh.dir, 0700); e != nil {
		return nil, e
	}
	var saved []*shelfEntry
	if e := s.read("shelf.json", &saved); e != nil && !errors.Is(e, os.ErrNotExist) {
		// Damaged. Keep it aside and start again: other devices still have the list.
		os.Rename(s.path("shelf.json"), s.path("shelf.damaged.json"))
		saved = nil
	}
	for _, it := range saved {
		if it != nil && goodItem(it.ShelfItem) {
			it.Here = it.Gone == 0 && sh.whole(&it.ShelfItem)
			sh.items[it.ID] = it
		}
	}
	os.RemoveAll(filepath.Join(sh.dir, ".removed"))
	os.RemoveAll(filepath.Join(sh.dir, ".sending"))
	sh.sweep()
	return sh, nil
}

// clearShelf removes the list and every copy. Call it while nothing uses the profile.
func clearShelf(s store) {
	os.Remove(s.path("shelf.json"))
	os.RemoveAll(s.path("shelf"))
}

// goodItem checks an item from a file or another device before it is used.
func goodItem(it wire.ShelfItem) bool {
	return shelfID.MatchString(it.ID) && shelfDigest.MatchString(it.Digest) && it.Size >= 0 && it.Size <= maxShelfFile &&
		it.Name == shelfName(it.Name) && len(it.FromName) <= 120 && utf8.ValidString(it.FromName) && len(it.From) <= 64 && it.Added > 0 && it.Gone >= 0
}

// shelfName makes a name safe to save on any system: no folders, no hidden
// files, nothing Windows refuses.
func shelfName(name string) string {
	name = strings.ToValidUTF8(name, "")
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		if strings.ContainsRune(`:*?"<>|`, r) {
			return '-'
		}
		return r
	}, name)
	// Trimming one end can expose more at the other.
	for {
		t := strings.TrimRight(strings.TrimLeft(strings.TrimSpace(name), "."), ". ")
		if t == name {
			break
		}
		name = t
	}
	for len(name) > 180 { // cut the middle of a long name, keeping its ending
		ext := filepath.Ext(name)
		if len(ext) > 20 {
			ext = ""
		}
		stem := []rune(strings.TrimSuffix(name, ext))
		name = strings.TrimRight(string(stem[:len(stem)-1]), ". ") + ext
	}
	if name == "" {
		return "File"
	}
	stem, _, _ := strings.Cut(strings.ToUpper(name), ".")
	stem = strings.TrimSpace(stem)
	if slices.Contains([]string{"CON", "PRN", "AUX", "NUL"}, stem) || len(stem) == 4 && (strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT")) && stem[3] >= '0' && stem[3] <= '9' {
		return "_" + name
	}
	return name
}

func newShelfID() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
func (sh *shelf) path(it *wire.ShelfItem) string { return filepath.Join(sh.dir, it.ID, it.Name) }
func (sh *shelf) part(id string) string          { return filepath.Join(sh.dir, id+".part") }
func (sh *shelf) whole(it *wire.ShelfItem) bool {
	fi, e := os.Lstat(sh.path(it))
	return e == nil && fi.Mode().IsRegular() && fi.Size() == it.Size
}

// sweep clears away what belongs to nothing. Call it before anything is running, or with the lock.
func (sh *shelf) sweep() {
	for id, it := range sh.items {
		if it.Gone != 0 && time.Since(time.UnixMilli(it.Gone)) > keepGone {
			delete(sh.items, id)
		}
	}
	entries, _ := os.ReadDir(sh.dir)
	for _, d := range entries {
		id := strings.TrimSuffix(d.Name(), ".part")
		if it := sh.items[id]; shelfID.MatchString(id) && (it == nil || it.Gone != 0) {
			os.RemoveAll(filepath.Join(sh.dir, d.Name()))
		}
	}
	removed, _ := os.ReadDir(filepath.Join(sh.dir, ".removed"))
	for _, d := range removed {
		if fi, e := d.Info(); e == nil && time.Since(fi.ModTime()) > keepRemoved {
			os.RemoveAll(filepath.Join(sh.dir, ".removed", d.Name()))
		}
	}
}

// touched records a change to the list and tells everyone. Call it with the lock held.
func (sh *shelf) touched() {
	sh.version++
	sh.told = time.Now()
	sh.changed(true)
}

// save writes the list as it is now. Writers take turns, so an older list never lands last.
func (sh *shelf) save() error {
	sh.saveMu.Lock()
	defer sh.saveMu.Unlock()
	sh.mu.Lock()
	out := make([]shelfEntry, 0, len(sh.items))
	for _, it := range sh.items {
		out = append(out, *it)
	}
	sh.mu.Unlock()
	slices.SortFunc(out, func(a, b shelfEntry) int { return strings.Compare(a.ID, b.ID) })
	return sh.s.write("shelf.json", out)
}

// room says whether another file of this size fits. Call it with the lock held.
func (sh *shelf) room(size int64) error {
	n := 0
	for _, it := range sh.items {
		if it.Gone == 0 {
			n++
			size += it.Size
		}
	}
	if n >= maxShelfItems || size > maxShelfTotal {
		return errShelfFull
	}
	return nil
}

// put adds the file at path, which stays where it is. The same file twice is one item.
func (sh *shelf) put(path, name, from, fromName string, keepSource bool) (string, error) {
	fi, e := os.Stat(path)
	if e != nil {
		return "", errors.New("That file could not be read.")
	}
	if !fi.Mode().IsRegular() {
		return "", errors.New("Only files can go on the shelf, not folders.")
	}
	if fi.Size() > maxShelfFile {
		return "", errTooBig
	}
	sh.mu.Lock()
	e = sh.room(fi.Size())
	sh.mu.Unlock()
	if e != nil {
		return "", e
	}
	it := &shelfEntry{ShelfItem: wire.ShelfItem{ID: newShelfID(), Name: shelfName(name), From: from, FromName: fromName, Added: time.Now().UnixMilli()}}
	if keepSource {
		it.Source = path
	}
	dir := filepath.Join(sh.dir, it.ID)
	if e := os.Mkdir(dir, 0700); e != nil {
		return "", e
	}
	kept := false
	defer func() {
		if !kept {
			os.RemoveAll(dir)
		}
	}()
	if e := copyFile(path, sh.path(&it.ShelfItem)); e != nil {
		return "", errors.New("That file could not be copied to the shelf.")
	}
	// Read the copy, not the original, so what is described is what is sent.
	if it.Digest, it.Size, e = digest(sh.path(&it.ShelfItem)); e != nil {
		return "", e
	}
	if it.Size > maxShelfFile {
		return "", errTooBig
	}
	sh.mu.Lock()
	for _, old := range sh.items {
		if old.Gone == 0 && old.Digest == it.Digest && old.Name == it.Name {
			if keepSource && old.Source == "" && old.From == from {
				old.Source = path
			}
			sh.mu.Unlock()
			return old.ID, nil
		}
	}
	if e := sh.room(it.Size); e != nil {
		sh.mu.Unlock()
		return "", e
	}
	it.Here, kept = true, true
	sh.items[it.ID] = it
	sh.touched()
	sh.mu.Unlock()
	return it.ID, sh.save()
}

func digest(path string) (string, int64, error) {
	f, e := os.Open(path)
	if e != nil {
		return "", 0, e
	}
	defer f.Close()
	h := sha256.New()
	n, e := io.Copy(h, f)
	return fmt.Sprintf("%x", h.Sum(nil)), n, e
}

func (sh *shelf) take(id string) error {
	sh.mu.Lock()
	it := sh.items[id]
	if it == nil || it.Gone != 0 {
		sh.mu.Unlock()
		return nil // already off, perhaps by another device
	}
	sh.drop(it, time.Now().UnixMilli())
	sh.touched()
	sh.mu.Unlock()
	return sh.save()
}

// drop marks an item gone and puts its copy aside for a while. Call it with the lock held.
func (sh *shelf) drop(it *shelfEntry, when int64) {
	it.Gone, it.Here = when, false
	delete(sh.trouble, it.ID)
	if f := sh.fetches[it.ID]; f != nil {
		f.f.Close()
		delete(sh.fetches, it.ID)
	}
	os.Remove(sh.part(it.ID))
	aside := filepath.Join(sh.dir, ".removed")
	os.MkdirAll(aside, 0700)
	to := filepath.Join(aside, it.ID)
	if os.Rename(filepath.Join(sh.dir, it.ID), to) == nil {
		now := time.Now()
		os.Chtimes(to, now, now)
	}
	sh.sweep()
}

// restore undoes taking a file off. It comes back as a new item, because gone is for good.
func (sh *shelf) restore(id string) (string, error) {
	sh.mu.Lock()
	it := sh.items[id]
	if it == nil || it.Gone == 0 {
		sh.mu.Unlock()
		return id, nil
	}
	old := *it
	sh.mu.Unlock()
	new, e := sh.put(filepath.Join(sh.dir, ".removed", id, old.Name), old.Name, old.From, old.FromName, false)
	if e != nil {
		return "", errors.New("That file is no longer kept here.")
	}
	if old.Source != "" {
		sh.mu.Lock()
		sh.items[new].Source = old.Source
		sh.touched()
		sh.mu.Unlock()
		e = sh.save()
	}
	os.RemoveAll(filepath.Join(sh.dir, ".removed", id))
	return new, e
}

// list is everything, gone or not, as other computers are sent it.
func (sh *shelf) list() ([]wire.ShelfItem, uint64) {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	out := make([]wire.ShelfItem, 0, len(sh.items))
	for _, it := range sh.items {
		out = append(out, it.ShelfItem)
	}
	slices.SortFunc(out, func(a, b wire.ShelfItem) int { return strings.Compare(a.ID, b.ID) })
	return out, sh.version
}

// merge takes in another device's list and says whether anything was new.
func (sh *shelf) merge(in []wire.ShelfItem) bool {
	if len(in) > 4*maxShelfItems {
		in = in[:4*maxShelfItems]
	}
	sh.mu.Lock()
	news := false
	for _, it := range in {
		if !goodItem(it) {
			continue
		}
		it.Here = false
		if now := time.Now().UnixMilli(); it.Gone > now {
			it.Gone = now // its clock is ahead
		}
		mine := sh.items[it.ID]
		switch {
		case mine == nil && it.Gone != 0:
			// Remembered, so a device that still has it hears that it went.
			if time.Since(time.UnixMilli(it.Gone)) < keepGone && len(sh.items) < 4*maxShelfItems {
				sh.items[it.ID] = &shelfEntry{ShelfItem: it}
				news = true
			}
		case mine == nil:
			if sh.room(it.Size) == nil {
				sh.items[it.ID] = &shelfEntry{ShelfItem: it}
				news = true
			}
		case it.Gone != 0 && mine.Gone == 0:
			sh.drop(mine, it.Gone)
			news = true
		}
	}
	if news {
		sh.touched()
	}
	sh.mu.Unlock()
	if news {
		sh.save()
	}
	return news
}

// begin starts fetching the next file this peer has and we don't. ok is false when there is none.
func (sh *shelf) begin(from any, theirs map[string]bool) (id string, offset int64, ok bool) {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if sh.closed {
		return "", 0, false
	}
	for _, f := range sh.fetches {
		if f.from == from {
			return "", 0, false // one at a time from each
		}
	}
	var next *shelfEntry
	for _, it := range sh.items {
		// Small files first, so one big one doesn't hold up the rest.
		if it.Gone == 0 && !it.Here && theirs[it.ID] && sh.fetches[it.ID] == nil && sh.trouble[it.ID] == "" && (next == nil || it.Size < next.Size || it.Size == next.Size && it.ID < next.ID) {
			next = it
		}
	}
	if next == nil {
		return "", 0, false
	}
	f, e := os.OpenFile(sh.part(next.ID), os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		sh.trouble[next.ID] = "Couldn’t save it here."
		sh.touched()
		return "", 0, false
	}
	got, e := f.Seek(0, io.SeekEnd)
	if e != nil || got >= next.Size {
		f.Truncate(0)
		f.Seek(0, io.SeekStart)
		got = 0
	}
	sh.fetches[next.ID] = &fetch{from: from, f: f, got: got}
	return next.ID, got, true
}

// receive takes in one piece of a file. done is true once the file is finished with, whether it worked or not.
func (sh *shelf) receive(from any, id string, offset int64, data []byte) (done bool) {
	sh.mu.Lock()
	it, f := sh.items[id], sh.fetches[id]
	if it == nil || f == nil || f.from != from || f.checking || offset != f.got {
		sh.mu.Unlock()
		return false
	}
	fail := func(why string, again bool) bool {
		f.f.Close()
		delete(sh.fetches, id)
		if !again {
			sh.trouble[id] = why
		}
		sh.touched()
		sh.mu.Unlock()
		return true
	}
	if f.got+int64(len(data)) > it.Size || len(data) == 0 && it.Size != 0 {
		os.Remove(sh.part(id))
		return fail("It didn’t arrive whole.", false)
	}
	if _, e := f.f.Write(data); e != nil {
		return fail("There isn’t room for it here.", false)
	}
	f.got += int64(len(data))
	if f.got < it.Size {
		if time.Since(sh.told) > 250*time.Millisecond { // progress, without a flood
			sh.told = time.Now()
			sh.changed(false)
		}
		sh.mu.Unlock()
		return false
	}
	want := it.ShelfItem
	f.checking = true
	if e := f.f.Close(); e != nil {
		return fail("There isn’t room for it here.", false)
	}
	sh.mu.Unlock()

	// Checking a big file takes a moment. The fetch entry keeps its place meanwhile.
	sum, n, e := digest(sh.part(id))
	good := e == nil && n == want.Size && sum == want.Digest
	if good {
		final := sh.path(&want)
		good = os.MkdirAll(filepath.Dir(final), 0700) == nil && os.Rename(sh.part(id), final) == nil
		if good {
			fromElsewhere(final)
		}
	}
	sh.mu.Lock()
	delete(sh.fetches, id)
	it = sh.items[id]
	switch {
	case it == nil || it.Gone != 0: // taken off meanwhile
		os.RemoveAll(filepath.Join(sh.dir, id))
	case good:
		it.Here = true
	default:
		sh.trouble[id] = "It didn’t arrive whole."
	}
	if !good {
		os.Remove(sh.part(id))
	}
	sh.touched()
	sh.mu.Unlock()
	return true
}

// close lets go of every file on its way here, so the folder can be cleared. What arrived is kept.
func (sh *shelf) close() {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	sh.closed = true
	for id, f := range sh.fetches {
		if !f.checking {
			f.f.Close()
			delete(sh.fetches, id)
		}
	}
}

// left forgets what was coming from a peer that went away. What arrived is kept, to carry on from.
func (sh *shelf) left(from any) {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	for id, f := range sh.fetches {
		if f.from == from && !f.checking {
			f.f.Close()
			delete(sh.fetches, id)
		}
	}
	// A fresh start may do better: the disk may have been cleared, or the file sent badly.
	clear(sh.trouble)
}

// giveUp stops waiting for a file a peer turned out not to have.
func (sh *shelf) giveUp(from any, id string) {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if f := sh.fetches[id]; f != nil && f.from == from && !f.checking {
		f.f.Close()
		delete(sh.fetches, id)
	}
}

// read opens a whole file to send, or nil if it isn't here.
func (sh *shelf) read(id string) (*os.File, int64) {
	sh.mu.Lock()
	it := sh.items[id]
	if it == nil || it.Gone != 0 || !it.Here {
		sh.mu.Unlock()
		return nil, 0
	}
	path, size := sh.path(&it.ShelfItem), it.Size
	sh.mu.Unlock()
	f, e := os.Open(path)
	if e != nil {
		return nil, 0
	}
	return f, size
}
func (sh *shelf) wanted(id string) bool {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	it := sh.items[id]
	return it != nil && it.Gone == 0
}

// shelfView is one item as the app or a phone shows it: newest first.
type shelfView struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Size    int64  `json:"size"`
	From    string `json:"from"`
	Mine    bool   `json:"mine"`
	Here    bool   `json:"here"`
	Got     int64  `json:"got"`
	Added   int64  `json:"added"`
	Path    string `json:"path,omitempty"`
	Source  string `json:"source,omitempty"`
	Problem string `json:"problem,omitempty"`
}

func (sh *shelf) view(me string) ([]shelfView, uint64) {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	out := []shelfView{}
	for _, it := range sh.items {
		if it.Gone != 0 {
			continue
		}
		v := shelfView{ID: it.ID, Name: it.Name, Size: it.Size, From: it.FromName, Mine: it.From == me, Here: it.Here, Added: it.Added, Source: it.Source, Problem: sh.trouble[it.ID]}
		if it.Here {
			v.Got, v.Path = it.Size, sh.path(&it.ShelfItem)
		} else if f := sh.fetches[it.ID]; f != nil {
			v.Got = f.got
		}
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b shelfView) int {
		if a.Added != b.Added {
			if a.Added > b.Added {
				return -1
			}
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out, sh.version
}
