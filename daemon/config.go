package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/SrihariPHS/clipsync/daemon/internal/secure"
	"github.com/SrihariPHS/clipsync/daemon/internal/wire"
	"github.com/gofrs/flock"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type policy struct {
	Enabled bool `json:"enabled"`
	Text    bool `json:"text"`
	Image   bool `json:"image"`
}

func (p policy) allows(k wire.Kind) bool {
	return p.Enabled && (k == wire.KindText && p.Text || k == wire.KindImage && p.Image)
}
func (p *policy) set(what, value string) error {
	if value != "on" && value != "off" {
		return errors.New("expected on or off")
	}
	on := value == "on"
	switch what {
	case "sync":
		p.Enabled = on
	case "text":
		p.Text = on
	case "image":
		p.Image = on
	default:
		return errors.New("expected sync, text or image")
	}
	return nil
}

type device struct {
	Name   string `json:"name"`
	Public []byte `json:"public,omitempty"`
	policy
}
type config struct {
	Name            string
	Private, Public []byte
	Listen, Host    string
	Devices         map[string]device
	policy
	Code    string
	Expires time.Time
}

func (c config) id() secure.Identity   { id, _ := secure.IdentityFrom(c.Private, c.Public); return id }
func (c config) info() secure.Info     { return secure.Info{Name: c.Name} }
func (c config) active(id string) bool { return c.Enabled && c.Devices[id].Enabled }
func (c config) valid() error {
	if _, err := secure.IdentityFrom(c.Private, c.Public); err != nil {
		return err
	}
	if (c.Listen == "") == (c.Host == "") || c.Devices == nil || c.Host != "" && len(c.Devices) != 1 {
		return errors.New("invalid role or device list")
	}
	for id, d := range c.Devices {
		if len(d.Public) != 32 || secure.DeviceID(d.Public) != id || id == secure.DeviceID(c.Public) {
			return errors.New("invalid device key")
		}
	}
	return nil
}
func (c *config) add(r *secure.Result) {
	c.Devices[r.RemoteID] = device{r.Remote.Name, r.RemotePublic, policy{true, true, true}}
}
func address(s string) (string, error) {
	if !strings.Contains(s, ":") {
		s = net.JoinHostPort(s, "43821")
	}
	h, p, e := net.SplitHostPort(s)
	n, err := strconv.Atoi(p)
	if e != nil || err != nil || n < 1 || n > 65535 || strings.ContainsAny(h, " /@?#\t\n") {
		return "", errors.New("use hostname:port or [IPv6]:port")
	}
	return s, nil
}

type store string

func (s store) path(name string) string { return filepath.Join(string(s), name) }
func (s store) load() (config, error) {
	var c config
	b, e := os.ReadFile(s.path("config.json"))
	if e != nil {
		return c, e
	}
	if e = json.Unmarshal(b, &c); e != nil {
		return c, e
	}
	return c, c.valid()
}
func (s store) write(name string, v any) error {
	b, e := json.MarshalIndent(v, "", "  ")
	if e != nil {
		return e
	}
	f, e := os.CreateTemp(string(s), ".pending-*")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	_, e = f.Write(b)
	if e == nil {
		e = f.Sync()
	}
	ce := f.Close()
	if e != nil {
		return e
	}
	if ce != nil {
		return ce
	}
	return os.Rename(f.Name(), s.path(name))
}
func (s store) edit(create bool, fn func(*config) error) error {
	lock := flock.New(s.path("config.lock"))
	if e := lock.Lock(); e != nil {
		return e
	}
	defer lock.Unlock()
	c, e := s.load()
	if create {
		if e == nil {
			return errors.New("already configured; use status or a separate CLIPSYNC_DIR")
		}
		if !errors.Is(e, os.ErrNotExist) {
			return e
		}
		id, err := secure.NewIdentity()
		if err != nil {
			return err
		}
		c = config{Private: id.Key.Private, Public: id.Key.Public, Devices: map[string]device{}, policy: policy{true, true, true}}
	} else if e != nil {
		return e
	}
	if e = fn(&c); e != nil {
		return e
	}
	if e = c.valid(); e != nil {
		return fmt.Errorf("configuration: %w", e)
	}
	return s.write("config.json", c)
}
