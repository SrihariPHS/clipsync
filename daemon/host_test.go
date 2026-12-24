package main

import (
	"bufio"
	"encoding/json"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// tparent plays the app a host runs inside.
type tparent struct {
	t      *testing.T
	in     io.WriteCloser
	events chan map[string]any
	last   map[string]map[string]any
	ended  chan error
}

func startHost(t *testing.T, s store) *tparent {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	p := &tparent{t: t, in: inW, events: make(chan map[string]any, 256), last: map[string]map[string]any{}, ended: make(chan error, 1)}
	go func() { p.ended <- host(t.Context(), s, false, inR, outW); outW.Close() }()
	go func() {
		defer close(p.events)
		r := bufio.NewReader(outR)
		for {
			line, e := r.ReadBytes('\n')
			if e != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(line, &m) == nil {
				p.events <- m
			}
		}
	}()
	t.Cleanup(func() { inW.Close(); <-p.ended })
	return p
}
func (p *tparent) send(m map[string]any) { b, _ := json.Marshal(m); p.in.Write(append(b, '\n')) }
func (p *tparent) wait(event string) map[string]any {
	p.t.Helper()
	return p.waitFor(event, func(map[string]any) bool { return true })
}
func (p *tparent) waitFor(event string, ok func(map[string]any) bool) map[string]any {
	p.t.Helper()
	// Status and shelf are only sent when they change, so the one wanted may have come already.
	if m := p.last[event]; m != nil && ok(m) {
		return m
	}
	end := time.After(20 * time.Second)
	for {
		select {
		case m, open := <-p.events:
			if !open {
				p.t.Fatalf("host ended while waiting for %s", event)
			}
			name := m["event"].(string)
			if name == "status" || name == "shelf" {
				p.last[name] = m
			}
			if name == "error" && event != "error" {
				p.t.Fatalf("host error: %v", m)
			}
			if name == event && ok(m) {
				return m
			}
		case <-end:
			p.t.Fatalf("no %s event; last %v", event, p.last)
		}
	}
}
func list(m map[string]any, key string) (out []map[string]any) {
	for _, d := range m[key].([]any) {
		out = append(out, d.(map[string]any))
	}
	return
}

// Below the ports a system gives to outgoing connections, or another test's could take it before it is used.
func freePort(t *testing.T) int {
	t.Helper()
	for range 50 {
		port := 20000 + rand.IntN(12000)
		if ln, e := net.Listen("tcp", ":"+strconv.Itoa(port)); e == nil {
			ln.Close()
			return port
		}
	}
	t.Fatal("no free port")
	return 0
}
func linked(m map[string]any) bool {
	d := list(m, "devices")
	return len(d) == 1 && d[0]["online"] == true
}
func hostPair(t *testing.T) (hub, client *tparent, hs, cs store) {
	old := hostListen
	hostListen = "127.0.0.1:" + strconv.Itoa(freePort(t))
	t.Cleanup(func() { hostListen = old })
	hs, cs = store(t.TempDir()), store(t.TempDir())
	hub, client = startHost(t, hs), startHost(t, cs)
	if m := hub.wait("status"); m["configured"] != false {
		t.Fatal("a new profile says it is set up")
	}
	hub.send(map[string]any{"do": "setup", "name": "Desk"})
	m := hub.waitFor("status", func(m map[string]any) bool { return m["configured"] == true })
	if m["role"] != "hub" || m["name"] != "Desk" || m["address"] != hostListen || m["shelf"] != false {
		t.Fatal(m)
	}
	hub.send(map[string]any{"do": "invite"})
	inv := hub.wait("invite")
	client.send(map[string]any{"do": "join", "name": "Lap", "address": inv["address"], "code": inv["code"]})
	client.waitFor("status", linked)
	hub.waitFor("status", linked)
	return
}
func TestHostCopiesAndShelf(t *testing.T) {
	hub, client, _, _ := hostPair(t)
	hub.send(map[string]any{"do": "clip", "text": "from desk"})
	if m := client.wait("clip"); m["text"] != "from desk" || m["kind"] != "text" || m["from"] != "Desk" {
		t.Fatal(m)
	}
	client.send(map[string]any{"do": "clip", "text": "from desk"}) // the app noticing what it was just given
	client.send(map[string]any{"do": "clip", "text": "from lap"})
	if m := hub.wait("clip"); m["text"] != "from lap" {
		t.Fatal(m)
	}
	p := file(t, "notes.txt", []byte("hello"))
	hub.send(map[string]any{"do": "shelf-add", "paths": []string{p}})
	if m := hub.wait("error"); m["message"] != "Turn on the shared shelf first." {
		t.Fatal(m)
	}
	for _, x := range []*tparent{hub, client} {
		x.send(map[string]any{"do": "set", "id": "local", "what": "files", "on": true})
	}
	for _, x := range []*tparent{hub, client} {
		x.waitFor("status", func(m map[string]any) bool { return linked(m) && list(m, "devices")[0]["shelf"] == true })
	}
	hub.send(map[string]any{"do": "shelf-add", "paths": []string{p, filepath.Join(t.TempDir(), "missing")}})
	hub.wait("shelf-problem")
	here := func(m map[string]any) bool { i := list(m, "items"); return len(i) == 1 && i[0]["here"] == true }
	mine := list(hub.waitFor("shelf", here), "items")[0]
	theirs := list(client.waitFor("shelf", here), "items")[0]
	if mine["source"] != p || mine["mine"] != true || theirs["mine"] != false || theirs["from"] != "Desk" || theirs["source"] != nil {
		t.Fatal(mine, theirs)
	}
	if b, e := os.ReadFile(theirs["path"].(string)); e != nil || string(b) != "hello" {
		t.Fatal("contents", e)
	}
	client.send(map[string]any{"do": "shelf-remove", "id": theirs["id"]})
	none := func(m map[string]any) bool { return len(list(m, "items")) == 0 }
	hub.waitFor("shelf", none)
	hub.send(map[string]any{"do": "shelf-restore", "id": theirs["id"]})
	client.waitFor("shelf", here)
}

func TestHostJoinIsSafe(t *testing.T) {
	hub, client, _, cs := hostPair(t)
	before, e := cs.load()
	must(t, e)
	client.send(map[string]any{"do": "join", "replace": true, "name": "Lap", "address": hostListen, "code": "0123-4567-89ab-cdef-0123"})
	client.wait("error")
	if after, e := cs.load(); e != nil || string(after.Private) != string(before.Private) {
		t.Fatal("a wrong code lost the pairing that worked")
	}
	hub.send(map[string]any{"do": "invite"})
	inv := hub.wait("invite")
	client.send(map[string]any{"do": "join", "replace": true, "name": "Lap 2", "address": inv["address"], "code": inv["code"]})
	if m := client.wait("joined"); m["name"] != "Desk" {
		t.Fatal(m)
	}
	client.waitFor("status", func(m map[string]any) bool { return m["name"] == "Lap 2" && linked(m) })
}
func TestHostErrorsAndBusy(t *testing.T) {
	old := hostListen
	hostListen = "127.0.0.1:" + strconv.Itoa(freePort(t))
	defer func() { hostListen = old }()
	s := store(t.TempDir())
	p := startHost(t, s)
	p.wait("status")
	for _, c := range []struct{ do, want string }{
		{"invite", "Set up ClipSync first."}, {"bogus", "ClipSync does not know that command."}, {"shelf-add", "Set up ClipSync first."},
	} {
		p.send(map[string]any{"do": c.do})
		if m := p.wait("error"); m["message"] != c.want || m["do"] != c.do {
			t.Fatal(m)
		}
	}
	io.WriteString(p.in, "{not json\n")
	p.wait("error")
	p.send(map[string]any{"do": "setup", "name": "Desk"})
	p.waitFor("status", func(m map[string]any) bool { return m["configured"] == true })
	for _, c := range []struct {
		m    map[string]any
		want string
	}{
		{map[string]any{"do": "phone-invite"}, "Turn on phones first."},
		{map[string]any{"do": "clip", "text": ""}, "That copy cannot be shared."},
		{map[string]any{"do": "forget", "id": "abc"}, "Specify a paired device ID on the hub."},
		{map[string]any{"do": "setup", "name": "x"}, "ClipSync is already set up. Reset it to start over."},
	} {
		p.send(c.m)
		if m := p.wait("error"); m["message"] != c.want {
			t.Fatal(m)
		}
	}
	var out strings.Builder
	if e := host(t.Context(), s, false, strings.NewReader(""), &out); e != errBusy || !strings.Contains(out.String(), `"busy"`) {
		t.Fatal(e, out.String())
	}
	p.send(map[string]any{"do": "reset"})
	p.waitFor("status", func(m map[string]any) bool { return m["configured"] == false })
	if _, e := os.Stat(s.path("config.json")); e == nil {
		t.Fatal("reset kept the settings")
	}
}

// Settings written by versions before phones and the shelf.
func TestOldSettings(t *testing.T) {
	s := store(t.TempDir())
	must(t, command(t.Context(), s, []string{"init", "Desk", "127.0.0.1:1"}))
	var raw map[string]any
	must(t, s.read("config.json", &raw))
	for _, k := range []string{"PhoneOn", "PhonePort", "Phones", "PhoneInvite", "Shelf", "Hosts", "noFiles"} {
		if _, there := raw[k]; there {
			t.Error("an older ClipSync would see", k)
		}
	}
	raw["nookFiles"] = true // from a test version; must not stop it loading
	must(t, s.write("config.json", raw))
	c, e := s.load()
	must(t, e)
	if c.Shelf || c.PhoneOn || c.phonePort() != defaultPhonePort {
		t.Fatal("something came on by itself")
	}
}
