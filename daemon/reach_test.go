package main

import (
	"net"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestAllowedAddresses(t *testing.T) {
	for a, want := range map[string]bool{
		"127.0.0.1": true, "192.168.1.4": true, "10.1.2.3": true, "169.254.3.4": true, "100.101.102.103": true, "fd7a:115c:a1e0::1": true, "fe80::1": true, "::ffff:192.168.1.4": true,
		"8.8.8.8": false, "100.128.0.1": false, "2001:4860:4860::8888": false, "::ffff:8.8.8.8": false,
	} {
		if allowedIP(netip.MustParseAddr(a)) != want {
			t.Error(a)
		}
	}
	got := goodHosts([]string{"192.168.1.4:43821", "192.168.1.4:43821", "8.8.8.8:1", "127.0.0.1:1", "evil.example:1", "100.64.0.9:43821", "10.0.0.1:0"})
	if strings.Join(got, " ") != "192.168.1.4:43821 100.64.0.9:43821" {
		t.Error(got)
	}
	for h, want := range map[string]bool{"192.168.1.4:43822": true, "localhost": true, "mac.tail1234.ts.net:43822": true, "evil.example": false, "8.8.8.8": false, "192.168.1.4.evil.example": false} {
		if hostOK(h) != want {
			t.Error(h)
		}
	}
}
func TestTailPeers(t *testing.T) {
	got := parseTailPeers([]byte(`{"Peer":{"a":{"HostName":"Desk","OS":"macOS","Online":true,"TailscaleIPs":["100.64.0.2","fd7a:115c:a1e0::2"]},"b":{"HostName":"Phone","OS":"iOS","Online":true,"TailscaleIPs":["100.64.0.3"]},"c":{"HostName":"Off","OS":"linux","Online":false,"TailscaleIPs":["100.64.0.4"]},"d":{"HostName":"Odd","OS":"linux","Online":true,"TailscaleIPs":["8.8.8.8"]}}}`))
	if len(got) != 1 || got[0].Name != "Desk" {
		t.Fatal(got)
	}
	if parseTailPeers([]byte("not json")) != nil {
		t.Fatal("made something of nonsense")
	}
}

// Only a computer showing an invite answers, and only that long.
func TestNearby(t *testing.T) {
	h, _ := setup(t)
	port := freePort(t)
	go h.answerNearby(t.Context(), net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	time.Sleep(50 * time.Millisecond)
	if got := nearby(t.Context(), port, ""); len(got) != 0 {
		t.Fatal("answered without an invite", got)
	}
	invite(t, h)
	got := nearby(t.Context(), port, "")
	if len(got) != 1 || got[0].Name != "Hub" || got[0].Via != "network" {
		t.Fatal(got)
	}
	if got := nearby(t.Context(), port, h.id()); len(got) != 0 {
		t.Fatal("found itself")
	}
}

// Away from home the hub answers at a different address, and only the real one is believed.
func TestRoaming(t *testing.T) {
	h, addr := setup(t)
	c := addClient(t, h, addr, "Lap")
	real := c.cfg.Host
	_, other := setup(t)
	must(t, c.store.edit(false, func(k *config) error { k.Host = "127.0.0.1:1"; return nil }))
	must(t, c.reload())
	waitLinks(t, c, 0)
	cfg := c.cfg
	id := h.id()
	dialTo := func(host string) error {
		r, e := dial(t.Context(), cfg, host, cfg.Devices[id].Public)
		if e == nil {
			r.Conn.Close()
		}
		return e
	}
	if e := dialTo(real); e != nil {
		t.Fatal(e)
	}
	if dialTo(other) == nil {
		t.Fatal("believed a computer that only has the address")
	}
	// learn keeps only addresses worth trying, and only from the hub it is paired with.
	c.learn(id, []string{"192.168.1.9:43821", "8.8.8.8:43821"})
	if k, _ := c.store.load(); len(k.Hosts) != 1 {
		t.Fatal(k.Hosts)
	}
	c.learn("someone", []string{"192.168.1.10:43821"})
	if k, _ := c.store.load(); k.Hosts[0] != "192.168.1.9:43821" {
		t.Fatal(k.Hosts)
	}
}
