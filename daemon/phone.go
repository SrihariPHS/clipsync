package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/SrihariPHS/clipsync/daemon/internal/wire"
	"golang.org/x/crypto/chacha20poly1305"
)

// A phone has nothing to install: it opens a page this computer serves. The
// page is plain HTTP, so every request is sealed with a key that is only in the
// link, after the #, which browsers never send.

//go:embed phone/page.html
var phonePage string

//go:embed phone/cipher.js
var phoneCipher string

//go:embed phone/icon.png
var phoneIcon []byte

const (
	phoneSmall = 64 << 10
	phonePiece = 512 << 10
	phoneWait  = 25 * time.Second // shorter than the page's own limit
	phoneGrace = 6 * time.Second  // between two waits a phone still counts as here
)

type phoneServer struct {
	h        *hub
	srv      *http.Server
	page     string
	policy   string
	mu       sync.Mutex
	clip     *wire.Clip
	news     chan struct{} // closed when there is something new
	sessions map[string]*phoneSession
	uploads  map[string]*phoneUpload
	waiting  map[string]int
	seen     map[string]time.Time
	fails    map[netip.Addr]*tally
}
type phoneSession struct {
	phone string
	win   window
	used  time.Time
}
type phoneUpload struct {
	phone, name string
	f           *os.File
	size, got   int64
	used        time.Time
	done        bool // on the shelf; kept a while in case the phone missed the answer
}
type tally struct {
	n     int
	since time.Time
}

// window accepts each number once, a little out of order.
type window struct {
	top  uint64
	seen uint64
}

func (w *window) take(n uint64) bool {
	switch {
	case n == 0:
		return false
	case n > w.top:
		if d := n - w.top; d < 64 {
			w.seen <<= d
		} else {
			w.seen = 0
		}
		w.seen |= 1
		w.top = n
		return true
	case w.top-n >= 64 || w.seen&(1<<(w.top-n)) != 0:
		return false
	}
	w.seen |= 1 << (w.top - n)
	return true
}

func buildPage() (page, policy string) {
	page = strings.Replace(phonePage, "/*CIPHER*/", phoneCipher, 1)
	hash := func(tag string) string {
		_, rest, _ := strings.Cut(page, "<"+tag+">")
		body, _, _ := strings.Cut(rest, "</"+tag+">")
		sum := sha256.Sum256([]byte(body))
		return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
	}
	return page, "default-src 'none'; script-src " + hash("script") + "; style-src " + hash("style") +
		"; img-src 'self' blob: data:; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
}

func startPhones(h *hub, port int) (*phoneServer, error) {
	ln, e := net.Listen("tcp", ":"+strconv.Itoa(port))
	if e != nil {
		return nil, errors.New("The phone page could not start. Another program may be using its port.")
	}
	p := &phoneServer{h: h, news: make(chan struct{}), sessions: map[string]*phoneSession{}, uploads: map[string]*phoneUpload{}, waiting: map[string]int{}, seen: map[string]time.Time{}, fails: map[netip.Addr]*tally{}}
	p.page, p.policy = buildPage()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", p.index)
	mux.HandleFunc("GET /apple-touch-icon.png", p.icon)
	mux.HandleFunc("POST /p/{id}/{op}", p.api)
	p.srv = &http.Server{Handler: p.guard(mux), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 16 << 10}
	go p.srv.Serve(guardListener{ln})
	return p, nil
}
func (p *phoneServer) close() {
	p.srv.Close()
	p.mu.Lock()
	defer p.mu.Unlock()
	for id := range p.uploads {
		p.dropUpload(id)
	}
}

// syncPhones starts or stops the page to match the settings.
func (h *hub) syncPhones() error {
	h.mu.Lock()
	c := h.cfg
	h.mu.Unlock()
	want := ""
	if c.PhoneOn {
		want = strconv.Itoa(c.phonePort())
	}
	h.psMu.Lock()
	defer h.psMu.Unlock()
	if want == h.psWant {
		return nil
	}
	h.psWant = want
	if old := h.ps.Swap(nil); old != nil {
		old.close()
	}
	if want == "" {
		return nil
	}
	ps, e := startPhones(h, c.phonePort())
	if e != nil {
		return e
	}
	h.ps.Store(ps)
	return nil
}
func (h *hub) phonesOnline() []string {
	if ps := h.ps.Load(); ps != nil {
		return ps.online()
	}
	return []string{}
}

func (p *phoneServer) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d := w.Header()
		d.Set("Cache-Control", "no-store")
		d.Set("Referrer-Policy", "no-referrer")
		d.Set("X-Content-Type-Options", "nosniff")
		d.Set("X-Frame-Options", "DENY")
		if !hostOK(r.Host) {
			http.Error(w, "Open the link ClipSync gave you.", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}
func (p *phoneServer) index(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", p.policy)
	io.WriteString(w, p.page)
}
func (p *phoneServer) icon(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "image/png")
	w.Write(phoneIcon)
}

// Wrong keys are counted, so nobody can keep guessing.
func (p *phoneServer) blocked(ip netip.Addr) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	t := p.fails[ip]
	if t != nil && time.Since(t.since) > time.Minute {
		delete(p.fails, ip)
		return false
	}
	return t != nil && t.n >= 20
}
func (p *phoneServer) fail(ip netip.Addr) {
	p.mu.Lock()
	defer p.mu.Unlock()
	t := p.fails[ip]
	if t == nil || time.Since(t.since) > time.Minute {
		if len(p.fails) > 256 {
			clear(p.fails)
		}
		t = &tally{since: time.Now()}
		p.fails[ip] = t
	}
	t.n++
}

type phoneAsk struct {
	Op     string  `json:"op"`
	R      string  `json:"r"`
	S      string  `json:"s"`
	N      uint64  `json:"n"`
	Since  string  `json:"since"`
	Shelf  *uint64 `json:"shelf"` // the list it last saw, if it knows about the shelf
	Kind   string  `json:"kind"`
	ID     string  `json:"id"`
	Name   string  `json:"name"`
	Size   int64   `json:"size"`
	Offset int64   `json:"offset"`
}
type phoneClip struct {
	ID   string    `json:"id"`
	Kind wire.Kind `json:"kind"`
}
type phoneShelf struct {
	V     uint64           `json:"v"`
	Items []phoneShelfItem `json:"items"`
}
type phoneShelfItem struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Size int64  `json:"size"`
	From string `json:"from"`
	Here bool   `json:"here"`
}
type phoneReply struct {
	R      string      `json:"r,omitempty"`
	S      string      `json:"s,omitempty"`
	N      uint64      `json:"n,omitempty"`
	Name   string      `json:"name,omitempty"`
	Linked *bool       `json:"linked,omitempty"`
	Sync   *bool       `json:"sync,omitempty"`
	Clip   *phoneClip  `json:"clip,omitempty"`
	Files  *bool       `json:"files,omitempty"`
	Shelf  *phoneShelf `json:"shelf,omitempty"`
	Away   string      `json:"away,omitempty"` // this page's address over Tailscale
	Got    int64       `json:"got"`
	Done   bool        `json:"done,omitempty"`
}

func phoneAAD(way, id, op string) []byte {
	return []byte("clipsync-phone/1 " + way + " " + id + " " + op)
}
func phoneOpen(key []byte, id, op string, b []byte, into any) (payload []byte, ok bool) {
	c, e := chacha20poly1305.NewX(key)
	if e != nil || len(b) < c.NonceSize()+c.Overhead()+4 {
		return nil, false
	}
	plain, e := c.Open(nil, b[:c.NonceSize()], b[c.NonceSize():], phoneAAD("request", id, op))
	if e != nil || len(plain) < 4 {
		return nil, false
	}
	n := binary.BigEndian.Uint32(plain)
	if uint64(n) > uint64(len(plain)-4) || json.Unmarshal(plain[4:4+n], into) != nil {
		return nil, false
	}
	return plain[4+n:], true
}
func phoneSeal(key []byte, id, op string, head any, payload []byte) []byte {
	h, _ := json.Marshal(head)
	plain := binary.BigEndian.AppendUint32(make([]byte, 0, 4+len(h)+len(payload)), uint32(len(h)))
	plain = append(append(plain, h...), payload...)
	c, _ := chacha20poly1305.NewX(key)
	nonce := make([]byte, c.NonceSize(), c.NonceSize()+len(plain)+c.Overhead())
	rand.Read(nonce)
	return c.Seal(nonce, nonce, plain, phoneAAD("response", id, op))
}

var phoneOps = map[string]int64{"hello": phoneSmall, "poll": phoneSmall, "send": wire.MaxImageBytes + phoneSmall, "get": phoneSmall, "put": phonePiece + phoneSmall, "drop": phoneSmall, "undo": phoneSmall}

func (p *phoneServer) api(w http.ResponseWriter, r *http.Request) {
	id, op := r.PathValue("id"), r.PathValue("op")
	limit, known := phoneOps[op]
	ap, _ := netip.ParseAddrPort(r.RemoteAddr)
	ip := ap.Addr().Unmap().WithZone("")
	stop := func(code int) { w.WriteHeader(code) }
	switch {
	case !known || !shelfID.MatchString(id):
		stop(http.StatusNotFound)
		return
	case r.Header.Get("Content-Type") != "application/octet-stream": // also what keeps other sites out
		stop(http.StatusUnsupportedMediaType)
		return
	case p.blocked(ip):
		stop(http.StatusTooManyRequests)
		return
	}
	h := p.h
	h.mu.Lock()
	ph, paired := h.cfg.Phones[id]
	inv := h.cfg.PhoneInvite
	h.mu.Unlock()
	key := ph.Key
	invited := !paired && op == "hello" && inv != nil && time.Now().Before(inv.Expires) && subtle.ConstantTimeCompare([]byte(inv.ID), []byte(id)) == 1
	if invited {
		key = inv.Key
	}
	if len(key) != 32 {
		p.fail(ip)
		stop(http.StatusUnauthorized)
		return
	}
	rc := http.NewResponseController(w)
	rc.SetReadDeadline(time.Now().Add(time.Minute))
	body, e := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	rc.SetReadDeadline(time.Time{})
	if e != nil {
		var big *http.MaxBytesError
		if errors.As(e, &big) {
			stop(http.StatusRequestEntityTooLarge)
		}
		return
	}
	var ask phoneAsk
	payload, ok := phoneOpen(key, id, op, body, &ask)
	if !ok || ask.Op != op {
		p.fail(ip)
		stop(http.StatusUnauthorized)
		return
	}
	reply := func(head phoneReply, payload []byte) {
		head.S, head.N = ask.S, ask.N
		rc.SetWriteDeadline(time.Now().Add(2 * time.Minute))
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Write(phoneSeal(key, id, op, head, payload))
	}
	if op == "hello" {
		if invited && !p.claim(id, key, r.UserAgent()) {
			stop(http.StatusUnauthorized)
			return
		}
		ask.S, ask.N = p.open(id), 0
		head, body := p.state(id, "", nil)
		head.R = ask.R
		reply(head, body)
		return
	}
	if !p.use(id, ask.S, ask.N) {
		stop(http.StatusConflict)
		return
	}
	h.mu.Lock()
	all, mine, files := h.cfg.policy, h.cfg.Phones[id].policy, h.cfg.shares(id)
	h.mu.Unlock()
	if op != "poll" && !(all.Enabled && mine.Enabled) || (op == "get" || op == "put" || op == "drop" || op == "undo") && !files {
		stop(http.StatusLocked)
		return
	}
	switch op {
	case "poll":
		head, body := p.wait(r.Context(), id, ask)
		if r.Context().Err() == nil {
			reply(head, body)
		}
	case "send":
		c := wire.NewText(string(payload), "", "")
		if ask.Kind == string(wire.KindImage) {
			c = wire.NewImage(payload, "", "")
		} else if ask.Kind != string(wire.KindText) {
			stop(http.StatusUnsupportedMediaType)
			return
		}
		if !validClip(c) {
			stop(http.StatusUnprocessableEntity)
			return
		}
		if !h.fromPhone(id, c) {
			stop(http.StatusLocked)
			return
		}
		reply(phoneReply{}, nil)
	case "get":
		f, size := h.shelf.read(ask.ID)
		if f == nil {
			stop(http.StatusGone)
			return
		}
		defer f.Close()
		if ask.Offset < 0 || ask.Offset > size {
			stop(http.StatusUnprocessableEntity)
			return
		}
		piece := make([]byte, min(int64(phonePiece), size-ask.Offset))
		if n, e := f.ReadAt(piece, ask.Offset); n < len(piece) && e != nil {
			stop(http.StatusGone)
			return
		}
		reply(phoneReply{Got: ask.Offset + int64(len(piece)), Done: ask.Offset+int64(len(piece)) >= size}, piece)
	case "put":
		got, done, code := p.upload(id, ask, payload)
		if code != 0 {
			stop(code)
			return
		}
		reply(phoneReply{Got: got, Done: done}, nil)
	case "drop", "undo":
		do := h.shelf.take
		if op == "undo" {
			do = func(id string) error { _, e := h.shelf.restore(id); return e }
		}
		if e := do(ask.ID); e != nil {
			stop(http.StatusGone)
			return
		}
		reply(phoneReply{Done: true}, nil)
	}
}

// claim turns a used invite into a phone this computer knows.
func (p *phoneServer) claim(id string, key []byte, agent string) bool {
	name := phoneName(agent)
	e := p.h.store.edit(false, func(c *config) error {
		if c.PhoneInvite == nil || c.PhoneInvite.ID != id || !c.PhoneOn {
			return errors.New("used")
		}
		c.PhoneInvite = nil
		if c.Phones == nil {
			c.Phones = map[string]phone{}
		}
		taken := map[string]bool{}
		for _, q := range c.Phones {
			taken[q.Name] = true
		}
		base := name
		for i := 2; taken[name]; i++ {
			name = base + " " + strconv.Itoa(i)
		}
		c.Phones[id] = phone{name, key, policy{Enabled: true, Text: true, Image: true}}
		return nil
	})
	if e != nil || p.h.reload() != nil {
		return false
	}
	if p.h.paired != nil {
		p.h.paired(id, name, "phone")
	}
	p.h.poke()
	return true
}
func phoneName(agent string) string {
	for _, k := range [][2]string{{"iPhone", "iPhone"}, {"iPad", "iPad"}, {"Android", "Android phone"}, {"Macintosh", "Mac browser"}, {"Windows", "Windows browser"}} {
		if strings.Contains(agent, k[0]) {
			return k[1]
		}
	}
	return "Phone"
}

func (p *phoneServer) open(id string) string {
	var b [16]byte
	rand.Read(b[:])
	s := hex.EncodeToString(b[:])
	p.mu.Lock()
	defer p.mu.Unlock()
	var mine []string
	for k, v := range p.sessions {
		if time.Since(v.used) > 15*time.Minute {
			delete(p.sessions, k)
		} else if v.phone == id {
			mine = append(mine, k)
		}
	}
	// A few open tabs are fine. More than that and the oldest makes way.
	slices.SortFunc(mine, func(a, b string) int { return p.sessions[a].used.Compare(p.sessions[b].used) })
	for len(mine) > 3 {
		delete(p.sessions, mine[0])
		mine = mine[1:]
	}
	p.sessions[s] = &phoneSession{phone: id, used: time.Now()}
	return s
}
func (p *phoneServer) use(id, s string, n uint64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	v := p.sessions[s]
	if v == nil || v.phone != id || !v.win.take(n) {
		return false
	}
	v.used = time.Now()
	return true
}

// offer holds the newest copy for phones. It is never written down.
func (p *phoneServer) offer(c wire.Clip) {
	p.mu.Lock()
	p.clip = &c
	p.mu.Unlock()
	p.stir()
}
func (p *phoneServer) stir() {
	p.mu.Lock()
	defer p.mu.Unlock()
	close(p.news)
	p.news = make(chan struct{})
}

// state is what the page shows now, leaving out a copy it already has.
func (p *phoneServer) state(id, since string, shelfSeen *uint64) (phoneReply, []byte) {
	h := p.h
	h.mu.Lock()
	c := h.cfg
	linked := c.Host == "" || len(h.links) > 0
	h.mu.Unlock()
	mine := c.Phones[id]
	sync, files := c.Enabled && mine.Enabled, c.shares(id)
	head := phoneReply{Name: c.Name, Linked: &linked, Sync: &sync, Files: &files}
	if ip := tailIPv4(); ip != "" {
		head.Away = "http://" + net.JoinHostPort(ip, strconv.Itoa(c.phonePort()))
	}
	if files && h.shelf != nil {
		items, v := h.shelf.view(h.me)
		if shelfSeen == nil || *shelfSeen != v {
			s := &phoneShelf{V: v, Items: []phoneShelfItem{}}
			for _, it := range items {
				s.Items = append(s.Items, phoneShelfItem{it.ID, it.Name, it.Size, it.From, it.Here})
			}
			head.Shelf = s
		}
	}
	p.mu.Lock()
	clip := p.clip
	p.mu.Unlock()
	if clip == nil || clip.ID == since || clip.OriginID == id || !c.allows(clip.Kind) || !mine.allows(clip.Kind) {
		return head, nil
	}
	head.Clip = &phoneClip{clip.ID, clip.Kind}
	if clip.Kind == wire.KindImage {
		return head, clip.ImageData
	}
	return head, []byte(*clip.Text)
}

// wait answers a page as soon as something changes, or after a while with nothing new.
func (p *phoneServer) wait(ctx context.Context, id string, ask phoneAsk) (phoneReply, []byte) {
	p.mu.Lock()
	first := p.waiting[id] == 0 && time.Since(p.seen[id]) > phoneGrace
	p.waiting[id]++
	p.seen[id] = time.Now()
	p.mu.Unlock()
	if first {
		p.h.poke()
	}
	defer func() {
		p.mu.Lock()
		p.waiting[id]--
		p.seen[id] = time.Now()
		p.mu.Unlock()
		time.AfterFunc(phoneGrace+200*time.Millisecond, p.h.poke)
	}()
	end := time.NewTimer(phoneWait)
	defer end.Stop()
	was, _ := p.state(id, ask.Since, ask.Shelf)
	for {
		p.mu.Lock()
		news := p.news
		p.mu.Unlock()
		head, body := p.state(id, ask.Since, ask.Shelf)
		// A page from before the shelf doesn't say which list it saw, so the list alone doesn't wake it.
		if head.Clip != nil || head.Shelf != nil && ask.Shelf != nil || *head.Sync != *was.Sync || *head.Linked != *was.Linked || *head.Files != *was.Files {
			return head, body
		}
		select {
		case <-news:
		case <-ctx.Done():
			return head, body
		case <-end.C:
			return p.state(id, ask.Since, ask.Shelf)
		}
	}
}
func (p *phoneServer) online() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := []string{}
	for id, t := range p.seen {
		if p.waiting[id] > 0 || time.Since(t) < phoneGrace {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// upload takes the next piece of a file from a phone, and puts the file on the shelf with the last.
func (p *phoneServer) upload(id string, ask phoneAsk, piece []byte) (got int64, done bool, code int) {
	if !shelfID.MatchString(ask.ID) || ask.Size < 0 || ask.Offset < 0 {
		return 0, false, http.StatusUnprocessableEntity
	}
	if ask.Size > maxShelfFile {
		return 0, false, http.StatusRequestEntityTooLarge
	}
	dir := filepath.Join(p.h.shelf.dir, ".sending")
	p.mu.Lock()
	locked := true
	defer func() {
		if locked {
			p.mu.Unlock()
		}
	}()
	for k, u := range p.uploads {
		if time.Since(u.used) > 3*time.Minute {
			p.dropUpload(k)
		}
	}
	u := p.uploads[ask.ID]
	if u == nil {
		if ask.Offset != 0 {
			return 0, false, http.StatusGone
		}
		if len(p.uploads) >= 6 {
			return 0, false, http.StatusTooManyRequests
		}
		os.MkdirAll(dir, 0700)
		f, e := os.OpenFile(filepath.Join(dir, ask.ID), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
		if e != nil {
			return 0, false, http.StatusInsufficientStorage
		}
		u = &phoneUpload{phone: id, name: ask.Name, f: f, size: ask.Size}
		p.uploads[ask.ID] = u
	}
	u.used = time.Now()
	if u.phone != id || u.size != ask.Size {
		return 0, false, http.StatusUnprocessableEntity
	}
	if u.done {
		return u.size, true, 0
	}
	if ask.Offset != u.got { // a piece it sent twice, or after one that got lost: say where we are
		return u.got, false, 0
	}
	if u.got+int64(len(piece)) > u.size || len(piece) == 0 && u.size != 0 {
		p.dropUpload(ask.ID)
		return 0, false, http.StatusUnprocessableEntity
	}
	if _, e := u.f.Write(piece); e != nil {
		p.dropUpload(ask.ID)
		return 0, false, http.StatusInsufficientStorage
	}
	if u.got += int64(len(piece)); u.got < u.size {
		return u.got, false, 0
	}
	path := u.f.Name()
	p.mu.Unlock()
	locked = false
	// The shelf reads the whole file through, which can take a moment.
	e := u.f.Close()
	if e == nil {
		_, e = p.h.shelf.put(path, u.name, id, p.h.phoneNamed(id), false)
	}
	os.Remove(path)
	p.mu.Lock()
	locked = true
	if u.done = e == nil; !u.done {
		delete(p.uploads, ask.ID)
	}
	switch {
	case errors.Is(e, errShelfFull), errors.Is(e, errTooBig):
		return 0, false, http.StatusInsufficientStorage
	case e != nil:
		return 0, false, http.StatusInternalServerError
	}
	return u.size, true, 0
}

// dropUpload forgets an upload and its file. Call it with the lock held.
func (p *phoneServer) dropUpload(id string) {
	if u := p.uploads[id]; u != nil {
		u.f.Close()
		os.Remove(u.f.Name())
		delete(p.uploads, id)
	}
}
func (h *hub) phoneNamed(id string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cfg.Phones[id].Name
}
