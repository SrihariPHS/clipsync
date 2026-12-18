package wire

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// FrameLimit is the largest frame either side accepts (16 MiB).
const FrameLimit = 16 * 1024 * 1024

// NewUUID returns a random upper-case UUIDv4 string.
func NewUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := strings.ToUpper(hex.EncodeToString(b[:]))
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// EnvKind is the envelope message type.
type EnvKind string

const (
	Hello          EnvKind = "hello"
	ClipMsg        EnvKind = "clip"
	HistoryRequest EnvKind = "historyRequest"
	History        EnvKind = "history"
	ErrorMsg       EnvKind = "error"
)

// Envelope is the only message type on the wire. Version 1 is the original
// LAN protocol; version 2 carries the same envelope inside the encrypted
// channel and may populate Addrs on hello.
type Envelope struct {
	Kind       EnvKind  `json:"kind"`
	SenderID   string   `json:"senderID"`
	SenderName string   `json:"senderName"`
	Version    int      `json:"version"`
	CodeHash   string   `json:"codeHash"`
	SentAt     Millis   `json:"sentAt"`
	Clip       *Clip    `json:"clip,omitempty"`
	Clips      []Clip   `json:"clips,omitempty"`
	Note       *string  `json:"note,omitempty"`
	Addrs      []string `json:"addrs,omitempty"`
}

func NewEnvelope(kind EnvKind, id, name string, version int, codeHash string) Envelope {
	return Envelope{Kind: kind, SenderID: id, SenderName: name, Version: version, CodeHash: codeHash, SentAt: Millis(time.Now())}
}

// LegacyCodeHash matches Swift PairingCode.hash: SHA-256 of the trimmed,
// lower-cased code, hex encoded; empty for an empty code.
func LegacyCodeHash(code string) string {
	n := strings.ToLower(strings.TrimSpace(code))
	if n == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(n))
	return hex.EncodeToString(sum[:])
}

var ErrFrameTooLarge = errors.New("frame too large")

// EncodeFrame returns a 4-byte big-endian length followed by the JSON payload.
func EncodeFrame(v any) ([]byte, error) {
	payload, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	if len(payload) > FrameLimit {
		return nil, fmt.Errorf("%w: %d", ErrFrameTooLarge, len(payload))
	}
	out := make([]byte, 4+len(payload))
	binary.BigEndian.PutUint32(out, uint32(len(payload)))
	copy(out[4:], payload)
	return out, nil
}

// ReadFrame reads one frame from r and decodes it as an Envelope.
func ReadFrame(r io.Reader) (*Envelope, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n > FrameLimit {
		return nil, fmt.Errorf("%w: %d", ErrFrameTooLarge, n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	var env Envelope
	if err := json.Unmarshal(buf, &env); err != nil {
		return nil, fmt.Errorf("decode envelope: %w", err)
	}
	return &env, nil
}
