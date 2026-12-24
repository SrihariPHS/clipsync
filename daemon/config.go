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
	// Stored the other way round so that devices paired before the shelf existed get it too.
	NoFiles bool `json:"noFiles,omitempty"`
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
	case "files":
		p.NoFiles = !on
	default:
		return errors.New("expected sync, text, image or files")
	}
	return nil
}

type device struct {
	Name   string `json:"name"`
	Public []byte `json:"public,omitempty"`
	policy
}
type phone struct {
	Name string `json:"name"`
	Key  []byte `json:"key,omitempty"`
	policy
}
type phoneInvite struct {
	ID      string
	Key     []byte
	Expires time.Time
}
type config struct {
	Name            string
	Private, Public []byte
	Listen, Host    string
	Devices         map[string]device
	policy
	Code    string
	Expires time.Time
	// Phones are kept apart from Devices: they never speak the Noise link, and
	// an older config without these fields loads unchanged.
	PhoneOn     bool             `json:",omitempty"`
	PhonePort   int              `json:",omitempty"`
	Phones      map[string]phone `json:",omitempty"`
	PhoneInvite *phoneInvite     `json:",omitempty"`
	// Shelf shares files as well as copies. Off until asked for.
	Shelf bool `json:",omitempty"`
	// Hosts are the hub's other addresses, as the hub itself told this client:
	// one for home, one for Tailscale. The hub's key stays pinned whichever answers.
	Hosts []string `json:",omitempty"`
}

func (c config) id() secure.Identity   { id, _ := secure.IdentityFrom(c.Private, c.Public); return id }
func (c config) info() secure.Info     { return secure.Info{Name: c.Name} }
func (c config) active(id string) bool { return c.Enabled && c.Devices[id].Enabled }

// shares says whether files may pass between this computer and that device or phone.
func (c config) shares(id string) bool {
	p := c.Devices[id].policy
	if ph, ok := c.Phones[id]; ok {
		p = ph.policy
	}
	return c.Shelf && c.Enabled && p.Enabled && !p.NoFiles
}

const defaultPhonePort = 43822

func (c config) phonePort() int {
	if c.PhonePort == 0 {
		return defaultPhonePort
	}
	return c.PhonePort
}

// dropExpired forgets invites nobody used in time.
func (c *config) dropExpired() {
	if c.PhoneInvite != nil && !time.Now().Before(c.PhoneInvite.Expires) {
		c.PhoneInvite = nil
	}
	if c.Code != "" && !time.Now().Before(c.Expires) {
		c.Code = ""
	}
}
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
	if c.PhonePort < 0 || c.PhonePort > 65535 {
		return errors.New("invalid phone port")
	}
	for id, p := range c.Phones {
		if len(id) != 32 || len(p.Key) != 32 {
			return errors.New("invalid phone key")
		}
	}
	return nil
}
func (c *config) add(r *secure.Result) {
	c.Devices[r.RemoteID] = device{r.Remote.Name, r.RemotePublic, policy{Enabled: true, Text: true, Image: true}}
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
func (s store) read(name string, v any) error {
	b, e := os.ReadFile(s.path(name))
	if e != nil {
		return e
	}
	return json.Unmarshal(b, v)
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
		if c, e = freshConfig(); e != nil {
			return e
		}
	} else if e != nil {
		return e
	}
	c.dropExpired()
	if e = fn(&c); e != nil {
		return e
	}
	if e = c.valid(); e != nil {
		return fmt.Errorf("configuration: %w", e)
	}
	return s.write("config.json", c)
}

// change edits settings and tells the ClipSync that is using them.
func (s store) change(fn func(*config) error) error {
	e := s.edit(false, fn)
	if e == nil {
		s.nudge()
	}
	return e
}
func freshConfig() (config, error) {
	id, e := secure.NewIdentity()
	if e != nil {
		return config{}, e
	}
	return config{Private: id.Key.Private, Public: id.Key.Public, Devices: map[string]device{}, policy: policy{Enabled: true, Text: true, Image: true}}, nil
}

// replace puts a finished setup in place of the one there, if any.
func (s store) replace(c config) error {
	lock := flock.New(s.path("config.lock"))
	if e := lock.Lock(); e != nil {
		return e
	}
	defer lock.Unlock()
	if e := c.valid(); e != nil {
		return e
	}
	return s.write("config.json", c)
}

// erase forgets every device, this computer's own identity and the shelf.
func (s store) erase() error {
	lock := flock.New(s.path("config.lock"))
	if e := lock.Lock(); e != nil {
		return e
	}
	defer lock.Unlock()
	if e := os.Remove(s.path("config.json")); e != nil && !errors.Is(e, os.ErrNotExist) {
		return e
	}
	clearShelf(s)
	return nil
}

// written is when the settings last changed.
func (s store) written() time.Time {
	fi, e := os.Stat(s.path("config.json"))
	if e != nil {
		return time.Time{}
	}
	return fi.ModTime()
}

func (c *config) setDevice(id, what, value string) error {
	if id == "local" {
		if what == "files" {
			if value != "on" && value != "off" {
				return errors.New("expected on or off")
			}
			c.Shelf = value == "on"
			return nil
		}
		if what == "sync" && value == "off" {
			c.Code, c.PhoneInvite = "", nil
		}
		return c.set(what, value)
	}
	if d, ok := c.Devices[id]; ok {
		if e := d.set(what, value); e != nil {
			return e
		}
		c.Devices[id] = d
		return nil
	}
	if p, ok := c.Phones[id]; ok {
		if e := p.set(what, value); e != nil {
			return e
		}
		c.Phones[id] = p
		return nil
	}
	return errors.New("unknown device ID")
}
func (c *config) forget(id string) error {
	if _, ok := c.Phones[id]; ok {
		delete(c.Phones, id)
		return nil
	}
	if _, ok := c.Devices[id]; !ok || c.Listen == "" {
		return errors.New("specify a paired device ID on the hub")
	}
	delete(c.Devices, id)
	return nil
}
