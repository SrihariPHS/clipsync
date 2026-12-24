package main

import (
	"time"

	"github.com/SrihariPHS/clipsync/daemon/internal/wire"
)

// What was copied lately, for a computer that was asleep or away at the time. It is only ever in memory, and each
// side hands it over when they meet again. A peer says on its hello that it takes them; one that doesn't would hang up.

const (
	recentClips = 10
	recentAge   = 24 * time.Hour
	// Older than this it goes in the list of what was copied, not on the clipboard.
	recentApply = time.Hour
)

// remember keeps a copy that has just been made or passed on. Call it with the lock held.
func (h *hub) remember(in ...wire.Clip) {
	h.recent = wire.Snapshot(wire.Merge(h.recent, in, recentClips))
}

// meet notes when a device was added: what was copied before that is none of its business. Call it with the lock held.
func (h *hub) meet(id string) {
	if h.since == nil {
		h.since = map[string]time.Time{}
	}
	h.since[id] = time.Now()
}

// catchUp hands a peer what it may have missed.
func (h *hub) catchUp(l *link) {
	h.mu.Lock()
	var out []wire.Clip
	for _, c := range h.recent {
		if time.Since(c.CopiedAt.Time()) < recentAge && !c.CopiedAt.Time().Before(h.since[l.id]) && h.links[l.id] == l && h.cfg.Devices[l.id].allows(c.Kind) {
			out = append(out, c)
		}
	}
	h.mu.Unlock()
	if len(out) > 0 {
		l.shelf.send(wire.Envelope{Kind: wire.History, Version: 2, Clips: out})
	}
}

// caughtUp takes in what a peer has that this computer missed, and passes it on to the others.
func (h *hub) caughtUp(src *link, in []wire.Clip) {
	now := time.Now()
	h.mu.Lock()
	if h.links[src.id] != src {
		h.mu.Unlock()
		return
	}
	known := map[string]bool{}
	for _, c := range h.recent {
		known[c.ID] = true
	}
	var fresh []wire.Clip
	for _, c := range in {
		if len(fresh) >= recentClips || known[c.ID] || !validClip(c) || !h.cfg.allows(c.Kind) || !h.cfg.Devices[src.id].allows(c.Kind) || now.Sub(c.CopiedAt.Time()) > recentAge {
			continue
		}
		known[c.ID] = true
		if c.CopiedAt.Time().After(now) {
			c.CopiedAt = wire.Millis(now) // its clock is ahead
		}
		c.OriginID, c.OriginName = h.origin(src, c)
		fresh = append(fresh, c)
	}
	if len(fresh) == 0 {
		h.mu.Unlock()
		return
	}
	newest := wire.ShouldApplyOnConnect(fresh, h.recent, now, recentApply)
	h.remember(fresh...)
	if newest != nil {
		if h.apply != nil && h.missed == nil {
			latest(h.apply, *newest)
		}
		if ps := h.ps.Load(); ps != nil {
			ps.offer(*newest)
		}
	}
	var others []*link
	for id, l := range h.links {
		if l != src && l.recent && h.cfg.Devices[id].Public != nil {
			others = append(others, l)
		}
	}
	missed := h.missed
	h.mu.Unlock()
	for _, l := range others {
		go h.catchUp(l)
	}
	if missed != nil {
		missed(wire.Merge(nil, fresh, recentClips), newest)
	}
}

// origin is who a copy came from. A client takes its hub's word for it, since only the hub knows the others.
func (h *hub) origin(src *link, c wire.Clip) (string, string) {
	if h.cfg.Host != "" && c.OriginID != "" && len(c.OriginID) <= 64 && c.OriginID != h.id() && hostName(c.OriginName) == nil {
		return c.OriginID, c.OriginName
	}
	return src.id, h.cfg.Devices[src.id].Name
}
