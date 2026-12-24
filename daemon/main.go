package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/SrihariPHS/clipsync/daemon/internal/secure"
	"github.com/gofrs/flock"
	"golang.org/x/term"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const usage = `ClipSync · private clipboard sync

  clipsync init NAME [ADDRESS]      Hub on tailscale, IP:PORT or default loopback
  clipsync listen ADDRESS           Change hub binding while stopped
  clipsync tray                     Sync with desktop menu controls
  clipsync mcp                      Read-only model tools over stdio
  clipsync run [--relay]            Start sync, or forward only on a hub
  clipsync invite                   Issue one code for 5 minutes on the hub
  clipsync join NAME HOST[:PORT]    Read the code from stdin on another device
  clipsync status                   JSON settings and live connections
  clipsync set local|ID sync|text|image|files on|off
  clipsync endpoint HOST[:PORT]     Change the pinned hub's address
  clipsync forget ID                Revoke a device on the hub
  clipsync shelf [--json]           Files every device sees
  clipsync shelf on|off             Share the shelf from this computer (off to begin with)
  clipsync shelf add FILE...        Put files on it; also get ID|NAME [FOLDER], remove ID|NAME
  clipsync nearby                   Computers showing an invite, on this network or Tailscale
  clipsync phone on|off [PORT]      Let phones on this network or Tailscale use the ClipSync page
  clipsync phone invite             Link and QR code for one phone, good for 5 minutes
  clipsync phone forget ID          Stop trusting a phone
  clipsync host [--take-over]       Run for another app: JSON lines on stdin and stdout

Use CLIPSYNC_DIR for an isolated profile. See docs/cross-device.md.`

func main() {
	if len(os.Args) < 2 || os.Args[1] == "help" || os.Args[1] == "--help" {
		fmt.Println(usage)
		return
	}
	dir := os.Getenv("CLIPSYNC_DIR")
	if dir == "" {
		root, e := os.UserConfigDir()
		if e != nil {
			fail(e)
		}
		dir = filepath.Join(root, "ClipSync-v2")
	}
	if e := os.MkdirAll(dir, 0700); e != nil {
		fail(e)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if e := command(ctx, store(dir), os.Args[1:]); e != nil {
		fail(e)
	}
}
func fail(e error) {
	fmt.Fprintln(os.Stderr, "clipsync:", e)
	if errors.Is(e, errBusy) {
		os.Exit(3)
	}
	os.Exit(1)
}
func listenAddress(ctx context.Context, value string) (string, error) {
	if value == "tailscale" {
		raw, err := tailscale(ctx, "ip", "-4")
		value = strings.TrimSpace(string(raw))
		if err != nil || net.ParseIP(value).To4() == nil {
			return "", errors.New("cannot read Tailscale IPv4 address; connect Tailscale or specify the IP directly")
		}
	}
	addr, err := address(value)
	if err != nil {
		return "", err
	}
	_, err = net.ResolveTCPAddr("tcp", addr)
	return addr, err
}

func command(ctx context.Context, s store, a []string) error {
	n := len(a)
	switch {
	case a[0] == "run" && (n == 1 || n == 2 && a[1] == "--relay"):
		return run(ctx, s, n == 2)
	case a[0] == "tray" && n == 1:
		return desktop(ctx, s)
	case a[0] == "host" && (n == 1 || n == 2 && a[1] == "--take-over"):
		return host(ctx, s, n == 2, os.Stdin, os.Stdout)
	case a[0] == "shelf":
		return shelfCommand(s, a[1:], os.Stdout)
	case a[0] == "phone" && n > 1:
		return phoneCommand(ctx, s, a[1:], os.Stdout)
	case a[0] == "nearby" && n == 1:
		own := ""
		if c, e := s.load(); e == nil {
			own = secure.DeviceID(c.Public)
		}
		list := nearby(ctx, 43821, own)
		for _, f := range list {
			fmt.Printf("%s\t%s\t%s\n", f.Name, f.Address, f.Via)
		}
		if len(list) == 0 {
			fmt.Println("No computer is showing an invite. On the main one, run clipsync invite.")
		}
		return nil
	case a[0] == "mcp" && n == 1:
		return serveModels(ctx, s)
	case a[0] == "status" && n == 1:
		v, e := s.status()
		if e != nil {
			return e
		}
		return json.NewEncoder(os.Stdout).Encode(v)
	case (a[0] == "init" && (n == 2 || n == 3)) || (a[0] == "join" && n == 3):
		if e := hostName(a[1]); e != nil {
			return e
		}
		return s.edit(true, func(c *config) error {
			c.Name = a[1]
			addr := "127.0.0.1:43821"
			if n == 3 {
				addr = a[2]
			}
			if a[0] == "init" {
				listen, e := listenAddress(ctx, addr)
				if e != nil {
					return e
				}
				c.Listen = listen
				return nil
			}
			addr, e := address(addr)
			if e != nil {
				return e
			}
			if strings.HasPrefix(addr, ":") {
				return errors.New("missing hub hostname")
			}
			c.Host = addr
			var code string
			if fd := int(os.Stdin.Fd()); term.IsTerminal(fd) {
				fmt.Fprint(os.Stderr, "Pairing code (hidden)  ")
				b, err := term.ReadPassword(fd)
				fmt.Fprintln(os.Stderr)
				if err != nil {
					return err
				}
				code = string(b)
			} else {
				input := bufio.NewScanner(os.Stdin)
				if input.Scan() {
					code = input.Text()
				}
			}
			if !secure.ValidPairingCode(code) {
				return errors.New("expected a 20-digit hexadecimal code")
			}
			return join(ctx, c, code)
		})
	case a[0] == "invite" && n == 1:
		code := secure.NewPairingCode()
		e := s.change(func(c *config) error {
			if c.Listen == "" || !c.Enabled {
				return errors.New("enable sync on the hub first")
			}
			c.Code = code
			c.Expires = time.Now().Add(5 * time.Minute)
			return nil
		})
		if e == nil {
			fmt.Println(secure.FormatCode(code))
		}
		return e
	case a[0] == "set" && n == 4:
		return s.change(func(c *config) error { return c.setDevice(a[1], a[2], a[3]) })
	case a[0] == "forget" && n == 2:
		return s.change(func(c *config) error { return c.forget(a[1]) })
	case a[0] == "listen" && n == 2:
		addr, e := listenAddress(ctx, a[1])
		if e != nil {
			return e
		}
		lock := flock.New(s.path("run.lock"))
		ok, e := lock.TryLock()
		if e != nil {
			return e
		}
		if !ok {
			return errors.New("stop the hub before changing its listener")
		}
		defer lock.Unlock()
		return s.edit(false, func(c *config) error {
			if c.Listen == "" {
				return errors.New("listen is only for hubs")
			}
			c.Listen = addr
			return nil
		})
	case a[0] == "endpoint" && n == 2:
		return s.edit(false, func(c *config) error {
			addr, e := address(a[1])
			if e != nil {
				return e
			}
			if c.Host == "" || strings.HasPrefix(addr, ":") {
				return errors.New("specify the hub hostname on a client")
			}
			c.Host, c.Hosts = addr, nil
			return nil
		})
	}
	return errors.New(usage)
}

func (s store) status() (map[string]any, error) {
	c, e := s.load()
	if e != nil {
		return nil, e
	}
	for id, d := range c.Devices {
		d.Public = nil
		c.Devices[id] = d
	}
	phones := map[string]phone{}
	for id, p := range c.Phones {
		p.Key = nil
		phones[id] = p
	}
	lock := flock.New(s.path("run.lock"))
	idle, e := lock.TryLock()
	if e != nil {
		return nil, e
	}
	var live *presence
	if idle {
		lock.Unlock()
	} else if b, e := os.ReadFile(s.path("live.json")); e == nil {
		if e = json.Unmarshal(b, &live); e != nil {
			return nil, e
		}
	}
	return map[string]any{"name": c.Name, "id": secure.DeviceID(c.Public), "listen": c.Listen, "host": c.Host, "local": c.policy, "devices": c.Devices, "shelf": c.Shelf, "phone": map[string]any{"on": c.PhoneOn, "port": c.phonePort()}, "phones": phones, "running": !idle, "live": live}, nil
}
