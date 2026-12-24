package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"
)

// The shelf from the command line. Only one ClipSync may write to a profile, so
// when one is running it is asked: a small file goes in, and its answer comes out.

type shelfAsk struct {
	Do   string `json:"do"` // add or remove
	Path string `json:"path,omitempty"`
	ID   string `json:"id,omitempty"`
}
type shelfAnswer struct {
	ID      string `json:"id,omitempty"`
	Message string `json:"message,omitempty"`
}

func (sh *shelf) do(a shelfAsk, me, name string) (r shelfAnswer) {
	var e error
	if a.Do == "add" {
		r.ID, e = sh.put(a.Path, a.Path, me, name, true)
	} else {
		r.ID, e = a.ID, sh.take(a.ID)
	}
	if e != nil {
		r.Message = sentence(e)
	}
	return
}

// asked does what the command line asked for since last time.
func (h *hub) asked() {
	h.askMu.Lock()
	defer h.askMu.Unlock()
	names, _ := filepath.Glob(h.store.path("asks/*.ask"))
	for _, n := range names {
		var a shelfAsk
		b, e := os.ReadFile(n)
		os.Remove(n)
		if e != nil || json.Unmarshal(b, &a) != nil {
			continue
		}
		h.mu.Lock()
		name, on := h.cfg.Name, h.cfg.Shelf
		h.mu.Unlock()
		r := shelfAnswer{Message: "Turn on the shared shelf first: clipsync shelf on"}
		if on {
			r = h.shelf.do(a, h.id(), name)
		}
		h.store.write(filepath.Join("asks", filepath.Base(strings.TrimSuffix(n, ".ask")+".done")), r)
	}
}

func (s store) shelfDo(a shelfAsk) error {
	c, e := s.load()
	if e != nil {
		return e
	}
	if !c.Shelf {
		return errors.New("Turn on the shared shelf first: clipsync shelf on")
	}
	unlock, free, e := lockProfile(s)
	if e != nil {
		return e
	}
	var r shelfAnswer
	if free {
		defer unlock()
		sh, e := openShelf(s, func(bool) {})
		if e != nil {
			return e
		}
		h := newHub(s, c)
		r = sh.do(a, h.id(), c.Name)
	} else {
		if e := os.MkdirAll(s.path("asks"), 0700); e != nil {
			return e
		}
		id := newShelfID()
		if e := s.write("asks/"+id+".ask", a); e != nil {
			return e
		}
		s.nudge()
		answer := "asks/" + id + ".done"
		for end := time.Now().Add(2 * time.Minute); ; {
			if s.read(answer, &r) == nil {
				os.Remove(s.path(answer))
				break
			}
			if time.Now().After(end) {
				os.Remove(s.path("asks/" + id + ".ask"))
				return errors.New("ClipSync is running but did not answer. Restart it and try again.")
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	if r.Message != "" {
		return errors.New(r.Message)
	}
	return nil
}

// shelfNow reads the list without disturbing whoever is running.
func (s store) shelfNow() ([]shelfView, error) {
	c, e := s.load()
	if e != nil {
		return nil, e
	}
	var saved []*shelfEntry
	if e := s.read("shelf.json", &saved); e != nil && !errors.Is(e, os.ErrNotExist) {
		return nil, e
	}
	sh := &shelf{s: s, dir: s.path("shelf"), items: map[string]*shelfEntry{}}
	for _, it := range saved {
		if it != nil && goodItem(it.ShelfItem) {
			it.Here = sh.whole(&it.ShelfItem)
			sh.items[it.ID] = it
		}
	}
	v, _ := sh.view(newHub(s, c).id())
	return v, nil
}

func shelfCommand(s store, a []string, out io.Writer) error {
	n := len(a)
	switch {
	case n == 0 || n == 1 && a[0] == "--json":
		items, e := s.shelfNow()
		if e != nil {
			return e
		}
		if n == 1 {
			return json.NewEncoder(out).Encode(items)
		}
		if len(items) == 0 {
			fmt.Fprintln(out, "Nothing on the shelf.")
			return nil
		}
		w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		for _, it := range items {
			state := ""
			if !it.Here {
				state = "not here yet"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", it.ID[:6], it.Name, bytesText(it.Size), it.From, state)
		}
		return w.Flush()
	case n == 1 && (a[0] == "on" || a[0] == "off"):
		return s.change(func(c *config) error { c.Shelf = a[0] == "on"; return nil })
	case a[0] == "add" && n > 1:
		for _, p := range a[1:] {
			full, e := filepath.Abs(p)
			if e == nil {
				e = s.shelfDo(shelfAsk{Do: "add", Path: full})
			}
			if e != nil {
				return fmt.Errorf("%s: %w", filepath.Base(p), e)
			}
		}
		return nil
	case (a[0] == "remove" || a[0] == "get") && (n == 2 || n == 3 && a[0] == "get"):
		it, e := s.shelfFind(a[1])
		if e != nil {
			return e
		}
		if a[0] == "remove" {
			return s.shelfDo(shelfAsk{Do: "remove", ID: it.ID})
		}
		if !it.Here {
			return errors.New("That file has not arrived yet.")
		}
		dir := "."
		if n == 3 {
			dir = a[2]
		}
		to := freeName(filepath.Join(dir, it.Name))
		if e := copyFile(it.Path, to); e != nil {
			return e
		}
		fmt.Fprintln(out, to)
		return nil
	}
	return errors.New(usage)
}

// shelfFind takes the start of an ID or a file's name.
func (s store) shelfFind(what string) (shelfView, error) {
	items, e := s.shelfNow()
	if e != nil {
		return shelfView{}, e
	}
	hits := slices.DeleteFunc(items, func(v shelfView) bool {
		return !(len(what) >= 4 && strings.HasPrefix(v.ID, what)) && !strings.EqualFold(v.Name, what)
	})
	switch len(hits) {
	case 0:
		return shelfView{}, errors.New("Nothing on the shelf is called that.")
	case 1:
		return hits[0], nil
	}
	return shelfView{}, errors.New("More than one file matches. Use the ID that clipsync shelf shows.")
}

// freeName finds a name nothing has yet, so getting a file never replaces one.
func freeName(path string) string {
	ext := filepath.Ext(path)
	stem := strings.TrimSuffix(path, ext)
	for i := 2; ; i++ {
		if _, e := os.Lstat(path); errors.Is(e, os.ErrNotExist) {
			return path
		}
		path = fmt.Sprintf("%s %d%s", stem, i, ext)
	}
}
func bytesText(n int64) string {
	units := []string{"bytes", "KB", "MB", "GB"}
	f, i := float64(n), 0
	for f >= 1000 && i < len(units)-1 {
		f /= 1000
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%d bytes", n)
	}
	return fmt.Sprintf("%.1f %s", f, units[i])
}
