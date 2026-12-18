package wire

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// A frame produced by the Swift ClipSyncCore encoder (fractional ms, optionals omitted).
const swiftHello = `{"kind":"hello","senderID":"A1B2C3D4-0000-4000-8000-000000000001","senderName":"Sriharis MacBook Air","version":1,"codeHash":"","sentAt":1766000000123.456}`
const swiftClip = `{"kind":"clip","senderID":"A1B2C3D4-0000-4000-8000-000000000001","senderName":"Air","version":1,"codeHash":"","sentAt":1766000000000,"clip":{"id":"E621E1F8-C36C-495A-93FC-0C247A3E6E5F","kind":"text","text":"héllo","copiedAt":1766000000000,"originID":"A1B2C3D4-0000-4000-8000-000000000001","originName":"Air"}}`

func TestDecodeSwiftEnvelopes(t *testing.T) {
	var e Envelope
	if err := json.Unmarshal([]byte(swiftHello), &e); err != nil {
		t.Fatal(err)
	}
	if e.Kind != Hello || e.Version != 1 || e.SentAt.Time().UnixMilli() != 1766000000123 {
		t.Fatalf("bad hello: %+v", e)
	}
	if err := json.Unmarshal([]byte(swiftClip), &e); err != nil {
		t.Fatal(err)
	}
	if e.Clip == nil || *e.Clip.Text != "héllo" || !e.Clip.WithinLimits() {
		t.Fatalf("bad clip: %+v", e.Clip)
	}
}

func TestEncodeMatchesSwiftShape(t *testing.T) {
	c := NewText("hi", "ID1", "Linux")
	env := NewEnvelope(ClipMsg, "ID1", "Linux", 1, "")
	env.Clip = &c
	b, _ := json.Marshal(env)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	for _, k := range []string{"kind", "senderID", "senderName", "version", "codeHash", "sentAt", "clip"} {
		if _, ok := m[k]; !ok {
			t.Errorf("missing %s", k)
		}
	}
	for _, k := range []string{"clips", "note", "addrs"} {
		if _, ok := m[k]; ok {
			t.Errorf("optional %s should be omitted", k)
		}
	}
	clip := m["clip"].(map[string]any)
	if _, ok := clip["imageData"]; ok {
		t.Error("imageData must be omitted for text")
	}
	if _, isNum := clip["copiedAt"].(float64); !isNum {
		t.Error("copiedAt must be a number")
	}
	if id := clip["id"].(string); id != strings.ToUpper(id) || len(id) != 36 {
		t.Errorf("id %q", id)
	}
}

func TestFrameRoundTripAndLimit(t *testing.T) {
	env := NewEnvelope(Hello, "a", "b", 1, "")
	f, err := EncodeFrame(env)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ReadFrame(bytes.NewReader(f))
	if err != nil || got.SenderID != "a" {
		t.Fatalf("%v %+v", err, got)
	}
	big := []byte{0x01, 0x00, 0x00, 0x01} // 16 MiB + 1
	if _, err := ReadFrame(bytes.NewReader(big)); err == nil {
		t.Fatal("oversize frame accepted")
	}
}

func TestLegacyCodeHash(t *testing.T) {
	// SHA-256("secret"), as Swift PairingCode.hash("  Secret ") computes it.
	if got := LegacyCodeHash("  Secret "); got != "2bb80d537b1da3e38bd30361aa855686bde0eacd7162fef6a25fe97bf527a25b" {
		t.Fatal(got)
	}
	if LegacyCodeHash("   ") != "" {
		t.Fatal("empty code must hash to empty")
	}
}

func TestLimits(t *testing.T) {
	long := strings.Repeat("a", MaxTextBytes+1)
	if NewText(long, "a", "b").WithinLimits() {
		t.Fatal("oversize text accepted")
	}
	if NewText("", "a", "b").WithinLimits() {
		t.Fatal("empty text accepted")
	}
	if !NewImage([]byte{1}, "a", "b").WithinLimits() {
		t.Fatal("small image rejected")
	}
}

func TestMergeAndApplyOnConnect(t *testing.T) {
	now := time.Now()
	mk := func(id string, age time.Duration) Clip {
		c := NewText(id, "o", "n")
		c.ID = id
		c.CopiedAt = Millis(now.Add(-age))
		return c
	}
	a, b := mk("A", time.Minute), mk("B", 2*time.Minute)
	m := Merge([]Clip{b}, []Clip{a, b}, 10)
	if len(m) != 2 || m[0].ID != "A" {
		t.Fatalf("%+v", m)
	}
	if got := ShouldApplyOnConnect([]Clip{a}, []Clip{b}, now, time.Hour); got == nil || got.ID != "A" {
		t.Fatal("should apply newer")
	}
	if ShouldApplyOnConnect([]Clip{b}, []Clip{a}, now, time.Hour) != nil {
		t.Fatal("must not clobber newer local clip")
	}
	old := mk("C", 2*time.Hour)
	if ShouldApplyOnConnect([]Clip{old}, nil, now, time.Hour) != nil {
		t.Fatal("must not apply stale clip")
	}
}
