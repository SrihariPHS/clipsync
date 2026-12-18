// Package wire implements the ClipSync v1 data model exactly as the Swift
// ClipSyncCore module encodes it, so Go peers interoperate with the macOS app
// and with Nook. Field names, millisecond timestamps, base64 image data and
// the 4-byte length framing must not change without a protocol version bump.
package wire

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	MaxTextBytes  = 256 * 1024
	MaxImageBytes = 8 * 1024 * 1024
	// MaxHistoryImageBytes keeps an encoded history message inside one frame.
	MaxHistoryImageBytes = 3 * 1024 * 1024
	HistoryClips         = 25
	LegacyVersion        = 1
)

// Kind is the clip payload type.
type Kind string

const (
	KindText  Kind = "text"
	KindImage Kind = "image"
)

// Millis is a timestamp encoded as milliseconds since the Unix epoch, which is
// what Swift's JSONEncoder.dateEncodingStrategy.millisecondsSince1970 emits.
// Swift may produce fractional milliseconds, so decoding accepts floats.
type Millis time.Time

func (m Millis) Time() time.Time { return time.Time(m) }

func (m Millis) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Time(m).UnixMilli())
}

func (m *Millis) UnmarshalJSON(b []byte) error {
	var f float64
	if err := json.Unmarshal(b, &f); err != nil {
		return err
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return fmt.Errorf("invalid timestamp")
	}
	*m = Millis(time.UnixMilli(int64(math.Round(f))))
	return nil
}

// Clip is one clipboard item. IDs are upper-case UUID strings, as Swift writes them.
type Clip struct {
	ID         string  `json:"id"`
	Kind       Kind    `json:"kind"`
	Text       *string `json:"text,omitempty"`
	ImageData  []byte  `json:"imageData,omitempty"`
	CopiedAt   Millis  `json:"copiedAt"`
	OriginID   string  `json:"originID"`
	OriginName string  `json:"originName"`
}

func NewText(text, originID, originName string) Clip {
	return Clip{ID: NewUUID(), Kind: KindText, Text: &text, CopiedAt: Millis(time.Now()), OriginID: originID, OriginName: originName}
}

func NewImage(png []byte, originID, originName string) Clip {
	return Clip{ID: NewUUID(), Kind: KindImage, ImageData: png, CopiedAt: Millis(time.Now()), OriginID: originID, OriginName: originName}
}

// WithinLimits applies the guard rails to local copies and network clips.
func (c Clip) WithinLimits() bool {
	if c.ID == "" || len(c.ID) > 64 {
		return false
	}
	switch c.Kind {
	case KindText:
		return c.Text != nil && *c.Text != "" && len(*c.Text) <= MaxTextBytes && utf8.ValidString(*c.Text)
	case KindImage:
		return len(c.ImageData) > 0 && len(c.ImageData) <= MaxImageBytes
	}
	return false
}

// Fingerprint is a stable content hash used to avoid re-broadcasting echoes.
func (c Clip) Fingerprint() string {
	h := sha256.New()
	switch c.Kind {
	case KindText:
		if c.Text != nil {
			h.Write([]byte(*c.Text))
		}
	case KindImage:
		h.Write(c.ImageData)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Summary is a short one-line description for lists.
func (c Clip) Summary() string {
	if c.Kind == KindImage {
		return fmt.Sprintf("Image · %d KB", (len(c.ImageData)+1023)/1024)
	}
	if c.Text == nil {
		return "Empty clip"
	}
	s := strings.Join(strings.Fields(*c.Text), " ")
	if s == "" {
		return "Empty clip"
	}
	r := []rune(s)
	if len(r) > 90 {
		r = r[:90]
	}
	return string(r)
}

// Merge deduplicates by ID, sorts newest first and caps the result.
func Merge(existing, incoming []Clip, limit int) []Clip {
	all := make([]Clip, 0, len(existing)+len(incoming))
	all = append(all, existing...)
	all = append(all, incoming...)
	sort.SliceStable(all, func(i, j int) bool {
		a, b := all[i].CopiedAt.Time(), all[j].CopiedAt.Time()
		if a.Equal(b) {
			return strings.ToUpper(all[i].ID) > strings.ToUpper(all[j].ID)
		}
		return a.After(b)
	})
	seen := map[string]bool{}
	out := make([]Clip, 0, min(limit, len(all)))
	for _, c := range all {
		id := strings.ToUpper(c.ID)
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, c)
		if len(out) >= limit {
			break
		}
	}
	return out
}

// ShouldApplyOnConnect returns the newest incoming clip when it is recent and
// newer than anything held locally. It mirrors ClipMerge.shouldApplyOnConnect.
func ShouldApplyOnConnect(incoming, existing []Clip, now time.Time, maxAge time.Duration) *Clip {
	var newest *Clip
	for i := range incoming {
		if newest == nil || incoming[i].CopiedAt.Time().After(newest.CopiedAt.Time()) {
			newest = &incoming[i]
		}
	}
	if newest == nil || now.Sub(newest.CopiedAt.Time()) > maxAge {
		return nil
	}
	for _, c := range existing {
		if !c.CopiedAt.Time().Before(newest.CopiedAt.Time()) {
			return nil
		}
	}
	return newest
}

// Snapshot picks the clips offered to a peer on connect: newest first, at
// most HistoryClips, with the total image payload capped.
func Snapshot(history []Clip) []Clip {
	out := []Clip{}
	imageBytes := 0
	for _, c := range history {
		if len(out) >= HistoryClips {
			break
		}
		if c.Kind == KindImage {
			if imageBytes+len(c.ImageData) > MaxHistoryImageBytes {
				continue
			}
			imageBytes += len(c.ImageData)
		}
		out = append(out, c)
	}
	return out
}
