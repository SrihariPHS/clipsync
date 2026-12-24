package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Where this computer can be reached: the network it is on, and Tailscale.

var tailnet4 = netip.MustParsePrefix("100.64.0.0/10")
var tailnet6 = netip.MustParsePrefix("fd7a:115c:a1e0::/48")

func isTailnet(ip netip.Addr) bool {
	ip = ip.Unmap()
	return tailnet4.Contains(ip) || tailnet6.Contains(ip)
}

// allowedIP is true for this computer, the network it is on, and Tailscale.
// Anything from the wider internet is turned away before it is read.
func allowedIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || isTailnet(ip)
}
func remoteIP(a net.Addr) (netip.Addr, bool) {
	ap, e := netip.ParseAddrPort(a.String())
	return ap.Addr().Unmap().WithZone(""), e == nil
}
func allowedRemote(a net.Addr) bool {
	ip, ok := remoteIP(a)
	return ok && allowedIP(ip)
}

// guardListener only hands on connections from allowed addresses.
type guardListener struct{ net.Listener }

func (g guardListener) Accept() (net.Conn, error) {
	for {
		c, e := g.Listener.Accept()
		if e != nil || allowedRemote(c.RemoteAddr()) {
			return c, e
		}
		c.Close()
	}
}

// addresses lists this computer's own IPv4 addresses: the usual one first.
func addresses() (lan, tail []netip.Addr) {
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 {
			continue
		}
		as, _ := i.Addrs()
		for _, a := range as {
			p, e := netip.ParsePrefix(a.String())
			if e != nil || !p.Addr().Unmap().Is4() {
				continue
			}
			ip := p.Addr().Unmap()
			switch {
			case isTailnet(ip):
				tail = append(tail, ip)
			// Addresses containers and virtual machines use reach nobody else.
			case ip.IsPrivate() && i.Flags&net.FlagPointToPoint == 0 && !virtual(i.Name):
				lan = append(lan, ip)
			}
		}
	}
	// The one used for everything else. Nothing is sent to find out.
	if c, e := net.Dial("udp4", "192.0.2.1:9"); e == nil {
		if ip, ok := remoteIP(c.LocalAddr()); ok {
			if i := slices.Index(lan, ip); i > 0 {
				lan[0], lan[i] = lan[i], lan[0]
			}
		}
		c.Close()
	}
	return
}
func virtual(name string) bool {
	for _, p := range []string{"docker", "br-", "veth", "virbr", "bridge", "vmnet", "vEthernet"} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}
func lanIPv4() string {
	lan, _ := addresses()
	if len(lan) == 0 {
		return ""
	}
	return lan[0].String()
}
func tailIPv4() string {
	_, tail := addresses()
	if len(tail) == 0 {
		return ""
	}
	return tail[0].String()
}

// hubAddresses is what a hub tells its clients, so they find it at home and away.
func hubAddresses(listen string) []string {
	host, port, e := net.SplitHostPort(listen)
	if e != nil {
		return nil
	}
	if ip := net.ParseIP(host); host != "" && (ip == nil || !ip.IsUnspecified()) {
		return nil // bound to one address on purpose
	}
	lan, tail := addresses()
	var out []string
	for _, ip := range append(lan, tail...) {
		if len(out) < 6 {
			out = append(out, net.JoinHostPort(ip.String(), port))
		}
	}
	return out
}

// goodHosts keeps the addresses worth trying out of what a hub sent.
func goodHosts(in []string) []string {
	var out []string
	for _, a := range in {
		if ap, e := netip.ParseAddrPort(a); e == nil && allowedIP(ap.Addr()) && !ap.Addr().IsLoopback() && ap.Port() != 0 && !slices.Contains(out, a) && len(out) < 6 {
			out = append(out, a)
		}
	}
	return out
}

func tailscale(ctx context.Context, args ...string) ([]byte, error) {
	path, e := exec.LookPath("tailscale")
	if e != nil {
		switch runtime.GOOS {
		case "darwin":
			path = "/Applications/Tailscale.app/Contents/MacOS/Tailscale"
		case "windows":
			path = os.Getenv("ProgramFiles") + `\Tailscale\tailscale.exe`
		}
		if _, e := os.Stat(path); path == "" || e != nil {
			return nil, errors.New("Tailscale is not on this computer.")
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	hideWindow(cmd)
	return cmd.Output()
}

type tailPeer struct {
	Name string
	OS   string
	IP   netip.Addr
}

// tailPeers lists the computers on your tailnet that are on now.
func tailPeers(ctx context.Context) []tailPeer {
	raw, e := tailscale(ctx, "status", "--json")
	if e != nil {
		return nil
	}
	return parseTailPeers(raw)
}
func parseTailPeers(raw []byte) []tailPeer {
	var st struct {
		Peer map[string]struct {
			HostName, OS string
			Online       bool
			TailscaleIPs []string
		}
	}
	if json.Unmarshal(raw, &st) != nil {
		return nil
	}
	var out []tailPeer
	for _, p := range st.Peer {
		if !p.Online || p.OS == "iOS" || p.OS == "android" || p.OS == "tvOS" {
			continue
		}
		for _, s := range p.TailscaleIPs {
			if ip, e := netip.ParseAddr(s); e == nil && ip.Is4() && isTailnet(ip) {
				out = append(out, tailPeer{p.HostName, p.OS, ip})
				break
			}
		}
	}
	slices.SortFunc(out, func(a, b tailPeer) int { return a.IP.Compare(b.IP) })
	return out[:min(len(out), 64)]
}

// Finding the computer that is waiting to be joined. It answers only while it
// has an unused code on show, so at other times nobody can tell it is there.

const askNearby = "clipsync/2 who is waiting to be joined?"

type found struct {
	Name    string `json:"name"`
	Address string `json:"address"`
	Via     string `json:"via"` // network or tailscale
	id      string
}
type answer struct {
	ClipSync int    `json:"clipsync"`
	Name     string `json:"name"`
	ID       string `json:"id"`
}

func (h *hub) answerNearby(ctx context.Context, listen string) {
	pc, e := (&net.ListenConfig{}).ListenPacket(ctx, "udp4", listen)
	if e != nil {
		return // someone else has the port; joining by address still works
	}
	go func() { <-ctx.Done(); pc.Close() }()
	buf := make([]byte, 1500)
	for {
		n, from, e := pc.ReadFrom(buf)
		if e != nil {
			return
		}
		if h.heardWaiting(buf[:n], from) {
			continue
		}
		// Asking has to cost at least as much as the answer, so this can't be used to flood anyone.
		if !allowedRemote(from) || n < 512 || !strings.HasPrefix(string(buf[:n]), askNearby) {
			continue
		}
		c, e := h.store.load()
		if e != nil || !c.Enabled || c.Code == "" || !time.Now().Before(c.Expires) {
			continue
		}
		b, _ := json.Marshal(answer{2, c.Name, h.id()})
		if len(b) <= 512 {
			pc.WriteTo(b, from)
		}
	}
}

// nearby asks the network and the tailnet who is waiting, for about a second.
func nearby(ctx context.Context, port int, own string) []found {
	pc, e := net.ListenPacket("udp4", ":0")
	if e != nil {
		return []found{}
	}
	defer pc.Close()
	ask := make([]byte, 512)
	copy(ask, askNearby)
	done, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	go callOut(done, pc, port, ask, 400*time.Millisecond)
	end, _ := done.Deadline()
	pc.SetReadDeadline(end)
	best := map[string]found{}
	buf := make([]byte, 1500)
	for {
		n, from, e := pc.ReadFrom(buf)
		if e != nil {
			break
		}
		var a answer
		ip, ok := remoteIP(from)
		if !ok || !allowedIP(ip) || json.Unmarshal(buf[:n], &a) != nil || a.ClipSync != 2 || a.ID == own || len(a.ID) != 32 || hostName(a.Name) != nil {
			continue
		}
		f := found{a.Name, net.JoinHostPort(ip.String(), strconv.Itoa(port)), "network", a.ID}
		if isTailnet(ip) {
			f.Via = "tailscale"
		}
		// The same computer often answers both ways. The nearer one is faster, and it says its others itself.
		if old, ok := best[a.ID]; !ok || old.Via == "tailscale" && f.Via == "network" {
			best[a.ID] = f
		}
	}
	out := []found{}
	for _, f := range best {
		out = append(out, f)
	}
	slices.SortFunc(out, func(a, b found) int {
		return strings.Compare(strings.ToLower(a.Name)+a.id, strings.ToLower(b.Name)+b.id)
	})
	return out
}

// callOut says something to everyone on this network and the tailnet, again and again until it is told to stop, because one
// packet is easily lost.
func callOut(ctx context.Context, pc net.PacketConn, port int, what []byte, every time.Duration) {
	targets := append([]netip.Addr{netip.MustParseAddr("255.255.255.255"), netip.MustParseAddr("127.0.0.1")}, broadcasts()...)
	peers := make(chan []tailPeer, 1)
	go func() { peers <- tailPeers(ctx) }()
	send := func(to []netip.Addr) {
		for _, ip := range to {
			pc.WriteTo(what, net.UDPAddrFromAddrPort(netip.AddrPortFrom(ip, uint16(port))))
		}
	}
	send(targets)
	for {
		select {
		case <-ctx.Done():
			return
		case found := <-peers:
			for _, p := range found {
				targets = append(targets, p.IP)
			}
			send(targets)
		case <-time.After(every):
			send(targets)
		}
	}
}

// While a code is on show, the others are told, so the one you want to add can offer to connect. What they hear is only a
// name and that a code is waiting: the code itself is read off this computer's screen by you.

const sayWaiting = "clipsync/2 waiting "

func (h *hub) announce(ctx context.Context, code string) {
	c, e := h.store.load()
	if e != nil || c.Listen == "" {
		return
	}
	_, p, _ := net.SplitHostPort(c.Listen)
	port, _ := strconv.Atoi(p)
	pc, e := net.ListenPacket("udp4", ":0")
	if e != nil {
		return
	}
	defer pc.Close()
	b, _ := json.Marshal(answer{2, c.Name, h.id()})
	ctx, cancel := context.WithDeadline(ctx, c.Expires)
	defer cancel()
	go callOut(ctx, pc, port, append([]byte(sayWaiting), b...), 3*time.Second)
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
			if c, e := h.store.load(); e != nil || c.Code != code {
				return // used, or another is on show
			}
		}
	}
}

// heardWaiting says whether a packet was one of those, and passes it on if this computer has nothing it would lose by joining.
func (h *hub) heardWaiting(b []byte, from net.Addr) bool {
	if len(b) > 512 || !strings.HasPrefix(string(b), sayWaiting) {
		return false
	}
	var a answer
	ip, ok := remoteIP(from)
	if !ok || !allowedIP(ip) || json.Unmarshal(b[len(sayWaiting):], &a) != nil || a.ClipSync != 2 || a.ID == h.id() || len(a.ID) != 32 || hostName(a.Name) != nil {
		return true
	}
	c, e := h.store.load()
	if e != nil || h.waiting == nil || !c.Enabled || len(c.Devices) > 0 || len(c.Phones) > 0 {
		return true
	}
	// Once each, not every few seconds, and never more than a few different ones.
	now := time.Now()
	for id, at := range h.offered {
		if now.Sub(at) > 5*time.Minute {
			delete(h.offered, id)
		}
	}
	if _, told := h.offered[a.ID]; told || len(h.offered) >= 4 {
		return true
	}
	if h.offered == nil {
		h.offered = map[string]time.Time{}
	}
	h.offered[a.ID] = now
	_, port, _ := net.SplitHostPort(c.Listen)
	f := found{a.Name, net.JoinHostPort(ip.String(), port), "network", a.ID}
	if isTailnet(ip) {
		f.Via = "tailscale"
	}
	h.waiting(f)
	return true
}

// broadcasts is the "everyone here" address of each network this computer is on.
func broadcasts() (out []netip.Addr) {
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagBroadcast == 0 || virtual(i.Name) {
			continue
		}
		as, _ := i.Addrs()
		for _, a := range as {
			n, ok := a.(*net.IPNet)
			if !ok || n.IP.To4() == nil || !n.IP.IsPrivate() {
				continue
			}
			ip, mask := n.IP.To4(), n.Mask
			if len(mask) == 16 {
				mask = mask[12:]
			}
			var b [4]byte
			for k := range b {
				b[k] = ip[k] | ^mask[k]
			}
			out = append(out, netip.AddrFrom4(b))
		}
	}
	return
}
