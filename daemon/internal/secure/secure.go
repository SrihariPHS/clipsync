// Package secure is ClipSync's v2 transport: a Noise handshake over TCP, then
// AES-256-GCM transport messages. See docs/PROTOCOL.md.
//
//   - Pairing uses Noise_XXpsk0_25519_AESGCM_SHA256 with a PSK derived from a
//     one-time 80-bit code. A peer without the code cannot even get the host to
//     reveal its static key. Both sides learn and pin each other's static key.
//   - Paired devices reconnect with Noise_IK_25519_AESGCM_SHA256. The initiator
//     already knows the responder's key, so nothing identifying is revealed to
//     a stranger, and an unknown initiator is rejected after the first message.
package secure

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/flynn/noise"
)

const (
	maxNoiseMsg      = 65535
	tagSize          = 16
	maxPlainChunk    = maxNoiseMsg - tagSize
	handshakeTimeout = 10 * time.Second

	PairPrologue      = "ClipSync/2 pair"
	ReconnectPrologue = "ClipSync/2 link"
)

var suite = noise.NewCipherSuite(noise.DH25519, noise.CipherAESGCM, noise.HashSHA256)

// ErrUnknownPeer is returned to a responder when the initiator is not paired.
var ErrUnknownPeer = errors.New("secure: peer is not paired")

// Identity is this device's long-term X25519 key pair.
type Identity struct{ Key noise.DHKey }

func NewIdentity() (Identity, error) {
	k, err := suite.GenerateKeypair(rand.Reader)
	return Identity{Key: k}, err
}

func IdentityFrom(priv, pub []byte) (Identity, error) {
	if len(priv) != 32 || len(pub) != 32 {
		return Identity{}, errors.New("secure: bad key length")
	}
	return Identity{Key: noise.DHKey{Private: priv, Public: pub}}, nil
}

// DeviceID is the first 128 bits of SHA-256(public key), hex encoded.
func DeviceID(pub []byte) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:16])
}

// Info travels inside handshake payloads. The device ID is never taken from
// here; it is derived from the authenticated static key.
type Info struct {
	Name string `json:"name"`
}

// NormalizeCode strips grouping and upper-cases a pairing code.
func NormalizeCode(code string) string {
	var b strings.Builder
	for _, r := range code {
		if r == ' ' || r == '-' || r == '\t' || r == '\n' || r == '\r' {
			continue
		}
		b.WriteRune(r)
	}
	return strings.ToUpper(b.String())
}

// NewPairingCode returns 80 random bits as 20 hex characters.
func NewPairingCode() string {
	var b [10]byte
	_, _ = rand.Read(b[:])
	return strings.ToUpper(hex.EncodeToString(b[:]))
}

// ValidPairingCode reports whether code is 20 hex characters once normalized.
func ValidPairingCode(code string) bool {
	n := NormalizeCode(code)
	if len(n) != 20 {
		return false
	}
	_, err := hex.DecodeString(n)
	return err == nil
}

// FormatCode groups a code in fours for display.
func FormatCode(code string) string {
	n := NormalizeCode(code)
	var parts []string
	for i := 0; i < len(n); i += 4 {
		parts = append(parts, n[i:min(i+4, len(n))])
	}
	return strings.Join(parts, " ")
}

func pairingPSK(code string) []byte {
	m := hmac.New(sha256.New, []byte("ClipSync/2 pairing psk"))
	m.Write([]byte(NormalizeCode(code)))
	return m.Sum(nil)
}

// Result is what a completed handshake yields.
type Result struct {
	Conn         *Conn
	RemotePublic []byte
	RemoteID     string
	Remote       Info
}

// Pair runs the pairing handshake. The initiator is the device that entered the code.
func Pair(c net.Conn, id Identity, self Info, code string, initiator bool) (*Result, error) {
	cfg := noise.Config{
		CipherSuite:           suite,
		Pattern:               noise.HandshakeXX,
		Initiator:             initiator,
		Prologue:              []byte(PairPrologue),
		StaticKeypair:         id.Key,
		PresharedKey:          pairingPSK(code),
		PresharedKeyPlacement: 0,
	}
	return handshake(c, cfg, self, nil)
}

// Dial runs the reconnect handshake as initiator towards a known static key.
func Dial(c net.Conn, id Identity, self Info, remote []byte) (*Result, error) {
	cfg := noise.Config{
		CipherSuite:   suite,
		Pattern:       noise.HandshakeIK,
		Initiator:     true,
		Prologue:      []byte(ReconnectPrologue),
		StaticKeypair: id.Key,
		PeerStatic:    remote,
	}
	return handshake(c, cfg, self, nil)
}

// Accept runs the reconnect handshake as responder. known is called with the
// initiator's authenticated static key after message 1; returning false aborts
// before anything is revealed.
func Accept(c net.Conn, id Identity, self Info, known func(pub []byte) bool) (*Result, error) {
	cfg := noise.Config{
		CipherSuite:   suite,
		Pattern:       noise.HandshakeIK,
		Initiator:     false,
		Prologue:      []byte(ReconnectPrologue),
		StaticKeypair: id.Key,
	}
	return handshake(c, cfg, self, known)
}

func writeMsg(c net.Conn, msg []byte) error {
	if len(msg) > maxNoiseMsg {
		return errors.New("secure: message too large")
	}
	buf := make([]byte, 2+len(msg))
	binary.BigEndian.PutUint16(buf, uint16(len(msg)))
	copy(buf[2:], msg)
	_, err := c.Write(buf)
	return err
}

func readMsg(c net.Conn) ([]byte, error) {
	var h [2]byte
	if _, err := io.ReadFull(c, h[:]); err != nil {
		return nil, err
	}
	buf := make([]byte, binary.BigEndian.Uint16(h[:]))
	_, err := io.ReadFull(c, buf)
	return buf, err
}

func handshake(c net.Conn, cfg noise.Config, self Info, known func([]byte) bool) (*Result, error) {
	_ = c.SetDeadline(time.Now().Add(handshakeTimeout))
	defer c.SetDeadline(time.Time{})

	hs, err := noise.NewHandshakeState(cfg)
	if err != nil {
		return nil, err
	}
	payload, _ := json.Marshal(self)
	var remote Info
	var send, recv *noise.CipherState

	step := cfg.Initiator // true: our turn to write
	for send == nil {
		if step {
			// XX message 1 is "e" only and stays empty; every later message
			// (and IK message 1) carries our encrypted device info.
			p := payload
			if cfg.Pattern.Name == "XX" && hs.MessageIndex() == 0 {
				p = nil
			}
			msg, cs0, cs1, err := hs.WriteMessage(nil, p)
			if err != nil {
				return nil, err
			}
			if err := writeMsg(c, msg); err != nil {
				return nil, err
			}
			if cs0 != nil {
				send, recv = pickInitiator(cfg.Initiator, cs0, cs1)
			}
		} else {
			msg, err := readMsg(c)
			if err != nil {
				return nil, err
			}
			p, cs0, cs1, err := hs.ReadMessage(nil, msg)
			if err != nil {
				return nil, fmt.Errorf("secure: handshake failed: %w", err)
			}
			if len(p) > 0 {
				if len(p) > 1024 || json.Unmarshal(p, &remote) != nil {
					return nil, errors.New("secure: bad handshake payload")
				}
			}
			if known != nil && hs.PeerStatic() != nil && !known(hs.PeerStatic()) {
				return nil, ErrUnknownPeer
			}
			if cs0 != nil {
				send, recv = pickInitiator(cfg.Initiator, cs0, cs1)
			}
		}
		step = !step
	}
	rs := hs.PeerStatic()
	if len(rs) != 32 {
		return nil, errors.New("secure: missing peer key")
	}
	remote.Name = cleanName(remote.Name)
	return &Result{
		Conn:         &Conn{raw: c, enc: send, dec: recv},
		RemotePublic: append([]byte(nil), rs...),
		RemoteID:     DeviceID(rs),
		Remote:       remote,
	}, nil
}

// pickInitiator maps flynn/noise cipher states: cs0 encrypts initiator to
// responder, cs1 responder to initiator.
func pickInitiator(initiator bool, cs0, cs1 *noise.CipherState) (send, recv *noise.CipherState) {
	if initiator {
		return cs0, cs1
	}
	return cs1, cs0
}

func cleanName(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
		if b.Len() >= 60 {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

// Conn carries an ordered byte stream over Noise transport messages.
type Conn struct {
	raw net.Conn
	wmu sync.Mutex
	rmu sync.Mutex
	enc *noise.CipherState
	dec *noise.CipherState
	buf []byte
}

func (c *Conn) Write(p []byte) (int, error) {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	total := 0
	for len(p) > 0 {
		n := min(len(p), maxPlainChunk)
		ct, err := c.enc.Encrypt(nil, nil, p[:n])
		if err != nil {
			return total, err
		}
		if err := writeMsg(c.raw, ct); err != nil {
			return total, err
		}
		total += n
		p = p[n:]
	}
	return total, nil
}

func (c *Conn) Read(p []byte) (int, error) {
	c.rmu.Lock()
	defer c.rmu.Unlock()
	for len(c.buf) == 0 {
		ct, err := readMsg(c.raw)
		if err != nil {
			return 0, err
		}
		pt, err := c.dec.Decrypt(nil, nil, ct)
		if err != nil {
			return 0, fmt.Errorf("secure: decrypt: %w", err)
		}
		c.buf = pt
	}
	n := copy(p, c.buf)
	c.buf = c.buf[n:]
	return n, nil
}

func (c *Conn) Close() error                       { return c.raw.Close() }
func (c *Conn) SetDeadline(t time.Time) error      { return c.raw.SetDeadline(t) }
func (c *Conn) SetReadDeadline(t time.Time) error  { return c.raw.SetReadDeadline(t) }
func (c *Conn) SetWriteDeadline(t time.Time) error { return c.raw.SetWriteDeadline(t) }
func (c *Conn) RemoteAddr() net.Addr               { return c.raw.RemoteAddr() }
func (c *Conn) LocalAddr() net.Addr                { return c.raw.LocalAddr() }
