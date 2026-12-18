package secure

import (
	"bytes"
	"crypto/rand"
	"errors"
	"net"
	"sync"
	"testing"
)

func ident(t *testing.T) Identity {
	t.Helper()
	id, err := NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

type out struct {
	r   *Result
	err error
}

func run(f func(net.Conn) (*Result, error), c net.Conn) <-chan out {
	ch := make(chan out, 1)
	go func() { r, err := f(c); ch <- out{r, err} }()
	return ch
}

func TestPairThenReconnect(t *testing.T) {
	host, joiner := ident(t), ident(t)
	code := NewPairingCode()
	if !ValidPairingCode(code) || !ValidPairingCode(FormatCode(code)) {
		t.Fatal("generated code invalid")
	}

	a, b := net.Pipe()
	hostCh := run(func(c net.Conn) (*Result, error) { return Pair(c, host, Info{Name: "Host"}, code, false) }, a)
	joinCh := run(func(c net.Conn) (*Result, error) { return Pair(c, joiner, Info{Name: "Joiner"}, FormatCode(code), true) }, b)
	h, j := <-hostCh, <-joinCh
	if h.err != nil || j.err != nil {
		t.Fatalf("pair: %v / %v", h.err, j.err)
	}
	if !bytes.Equal(h.r.RemotePublic, joiner.Key.Public) || !bytes.Equal(j.r.RemotePublic, host.Key.Public) {
		t.Fatal("static keys not exchanged")
	}
	if h.r.Remote.Name != "Joiner" || j.r.Remote.Name != "Host" {
		t.Fatalf("names: %q %q", h.r.Remote.Name, j.r.Remote.Name)
	}

	// Large message crosses many Noise records in both directions.
	data := make([]byte, 300_000)
	_, _ = rand.Read(data)
	var wg sync.WaitGroup
	wg.Add(1)
	got := make([]byte, len(data))
	go func() {
		defer wg.Done()
		n := 0
		for n < len(got) {
			m, err := h.r.Conn.Read(got[n:])
			if err != nil {
				t.Error(err)
				return
			}
			n += m
		}
	}()
	if _, err := j.r.Conn.Write(data); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if !bytes.Equal(got, data) {
		t.Fatal("stream corrupted")
	}

	// Reconnect with IK: the joiner dials the host.
	a, b = net.Pipe()
	known := func(pub []byte) bool { return bytes.Equal(pub, joiner.Key.Public) }
	accCh := run(func(c net.Conn) (*Result, error) { return Accept(c, host, Info{Name: "Host"}, known) }, a)
	dialCh := run(func(c net.Conn) (*Result, error) { return Dial(c, joiner, Info{Name: "Joiner"}, host.Key.Public) }, b)
	acc, dial := <-accCh, <-dialCh
	if acc.err != nil || dial.err != nil {
		t.Fatalf("reconnect: %v / %v", acc.err, dial.err)
	}
	if acc.r.RemoteID != DeviceID(joiner.Key.Public) || dial.r.RemoteID != DeviceID(host.Key.Public) {
		t.Fatal("wrong remote ids")
	}
}

func TestWrongCodeRejectedBeforeHostReveals(t *testing.T) {
	host, joiner := ident(t), ident(t)
	a, b := net.Pipe()
	hostCh := run(func(c net.Conn) (*Result, error) { return Pair(c, host, Info{Name: "Host"}, NewPairingCode(), false) }, a)
	joinCh := run(func(c net.Conn) (*Result, error) { return Pair(c, joiner, Info{Name: "Joiner"}, NewPairingCode(), true) }, b)
	h := <-hostCh
	if h.err == nil {
		t.Fatal("host accepted a wrong code")
	}
	a.Close()
	if j := <-joinCh; j.err == nil {
		t.Fatal("joiner completed with a wrong code")
	}
}

func TestUnknownInitiatorRejected(t *testing.T) {
	host, stranger, other := ident(t), ident(t), ident(t)
	a, b := net.Pipe()
	known := func(pub []byte) bool { return bytes.Equal(pub, other.Key.Public) }
	accCh := run(func(c net.Conn) (*Result, error) { return Accept(c, host, Info{Name: "Host"}, known) }, a)
	dialCh := run(func(c net.Conn) (*Result, error) { return Dial(c, stranger, Info{Name: "X"}, host.Key.Public) }, b)
	acc := <-accCh
	if !errors.Is(acc.err, ErrUnknownPeer) {
		t.Fatalf("want ErrUnknownPeer, got %v", acc.err)
	}
	a.Close()
	if d := <-dialCh; d.err == nil {
		t.Fatal("stranger completed a handshake")
	}
}

func TestDialWrongHostKeyFails(t *testing.T) {
	host, joiner, impostor := ident(t), ident(t), ident(t)
	a, b := net.Pipe()
	accCh := run(func(c net.Conn) (*Result, error) { return Accept(c, impostor, Info{}, func([]byte) bool { return true }) }, a)
	dialCh := run(func(c net.Conn) (*Result, error) { return Dial(c, joiner, Info{}, host.Key.Public) }, b)
	if acc := <-accCh; acc.err == nil {
		t.Fatal("impostor decrypted a message meant for another key")
	}
	a.Close()
	if d := <-dialCh; d.err == nil {
		t.Fatal("dial to wrong key succeeded")
	}
}

func TestCodeHelpers(t *testing.T) {
	if NormalizeCode(" ab12-cd34 ") != "AB12CD34" {
		t.Fatal("normalize")
	}
	for _, bad := range []string{"", "1234", "ZZZZ ZZZZ ZZZZ ZZZZ ZZZZ", "0123 4567 89AB CDEF 0123 4"} {
		if ValidPairingCode(bad) {
			t.Fatalf("%q accepted", bad)
		}
	}
}
