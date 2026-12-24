package main

import (
	"encoding/json"
	"net"
	"testing"
	"time"

	"github.com/SrihariPHS/clipsync/daemon/internal/wire"
)

func texts(m map[string]any) (out []string, now string) {
	for _, c := range list(m, "clips") {
		s, _ := c["text"].(string)
		out = append(out, s)
		if c["now"] == true {
			now = s
		}
	}
	return
}
func gone(m map[string]any) bool { return !linked(m) }

// What is copied while the other computer is away is there when it comes back, whichever of the two was away.
func TestCatchUp(t *testing.T) {
	hub, client, hs, cs := hostPair(t)
	hub.send(map[string]any{"do": "clip", "text": "seen"})
	client.wait("clip")
	client.in.Close()
	<-client.ended
	client.ended <- nil
	hub.waitFor("status", gone)
	hub.send(map[string]any{"do": "clip", "text": "one"})
	time.Sleep(20 * time.Millisecond) // they are told apart by the millisecond
	hub.send(map[string]any{"do": "clip", "text": "two"})
	time.Sleep(50 * time.Millisecond)
	client = startHost(t, cs)
	got, now := texts(client.wait("missed"))
	if len(got) != 3 || got[0] != "seen" || got[1] != "one" || got[2] != "two" || now != "two" {
		t.Fatal(got, now)
	}
	// Handed over and put on the clipboard, it isn't a new copy to send back.
	client.send(map[string]any{"do": "clip", "text": "two"})
	client.send(map[string]any{"do": "clip", "text": "back"})
	if m := hub.wait("clip"); m["text"] != "back" {
		t.Fatal("an echo came back", m)
	}
	// The one that passes things on was away.
	hub.in.Close()
	<-hub.ended
	hub.ended <- nil
	client.waitFor("status", gone)
	client.send(map[string]any{"do": "clip", "text": "while the hub slept"})
	time.Sleep(50 * time.Millisecond)
	hub = startHost(t, hs)
	client.send(map[string]any{"do": "wake"})
	got, now = texts(hub.wait("missed"))
	if now != "while the hub slept" || got[len(got)-1] != now {
		t.Fatal(got, now)
	}
}

// Nothing copied before a device was added goes to it, and old or odd things are left alone.
func TestCatchUpKeepsToItself(t *testing.T) {
	h, addr := setup(t)
	said := make(chan []wire.Clip, 4)
	before := wire.NewText("before you were added", "", "")
	h.route(nil, before)
	c := addClient(t, h, addr, "New")
	c.mu.Lock()
	c.missed = func(l []wire.Clip, _ *wire.Clip) { said <- l }
	c.mu.Unlock()
	select {
	case l := <-said:
		t.Fatal("told about", l)
	case <-time.After(300 * time.Millisecond):
	}
	var l *link
	h.mu.Lock()
	for _, l = range h.links {
	}
	h.missed = func(l []wire.Clip, _ *wire.Clip) { said <- l }
	h.mu.Unlock()
	old, bad, ahead := wire.NewText("days ago", "", ""), wire.NewText("bad\x00", "", ""), wire.NewText("from a fast clock", "", "")
	old.CopiedAt, ahead.CopiedAt = wire.Millis(time.Now().Add(-48*time.Hour)), wire.Millis(time.Now().Add(time.Hour))
	mine := wire.NewText("copied here", h.id(), "Hub")
	ahead = onThisClock(ahead, wire.Millis{}, time.Now())
	h.caughtUp(l, []wire.Clip{old, bad, ahead, before, mine})
	if got := <-said; len(got) != 1 || *got[0].Text != "from a fast clock" || got[0].CopiedAt.Time().After(time.Now()) || got[0].OriginName != "New" {
		t.Fatal(got)
	}
}

// A copy keeps its age whatever the other computer's clock says.
func TestOnThisClock(t *testing.T) {
	now := time.Now()
	for _, wrong := range []time.Duration{-3 * time.Hour, 0, 3 * time.Hour} {
		c := wire.NewText("x", "", "")
		c.CopiedAt = wire.Millis(now.Add(wrong - time.Minute))
		if at := onThisClock(c, wire.Millis(now.Add(wrong)), now).CopiedAt.Time(); !at.Equal(now.Add(-time.Minute)) {
			t.Fatal(wrong, now.Sub(at))
		}
	}
}

// Another computer with a code on show is mentioned once, and only to one with nothing to lose by joining it.
func TestWaiting(t *testing.T) {
	h, _ := setup(t)
	var heard []found
	h.waiting = func(f found) { heard = append(heard, f) }
	say := func(id, name string, from string) bool {
		b, _ := json.Marshal(answer{2, name, id})
		a, _ := net.ResolveUDPAddr("udp4", from)
		return h.heardWaiting(append([]byte(sayWaiting), b...), a)
	}
	desk := "0123456789abcdef0123456789abcdef"
	say(desk, "Desk", "8.8.8.8:5")           // not from here
	say(h.id(), "Me", "192.168.1.2:5")       // itself
	say(desk, "Two\nlines", "192.168.1.2:5") // not a name
	if len(heard) != 0 {
		t.Fatal(heard)
	}
	say(desk, "Desk", "192.168.1.2:5")
	say(desk, "Desk", "192.168.1.2:5")
	if len(heard) != 1 || heard[0].Name != "Desk" {
		t.Fatal(heard)
	}
	if h.heardWaiting([]byte(askNearby), &net.UDPAddr{IP: net.IPv4(192, 168, 1, 2)}) {
		t.Fatal("a question was taken for one of these")
	}
}
