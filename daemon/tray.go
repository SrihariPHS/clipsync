package main

import (
	"context"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"slices"
	"time"

	"fyne.io/systray"
)

//go:embed tray.png
var logo []byte

//go:embed tray-template.png
var menuGlyph []byte

func trayIcon() []byte {
	if runtime.GOOS != "windows" {
		return logo
	}
	// Windows ICO directory with a single embedded 256px PNG.
	header := []byte{0, 0, 1, 0, 1, 0, 0, 0, 0, 0, 1, 0, 32, 0, 0, 0, 0, 0, 22, 0, 0, 0}
	binary.LittleEndian.PutUint32(header[14:], uint32(len(logo)))
	return append(header, logo...)
}

func desktop(parent context.Context, s store) error {
	if _, e := s.load(); e != nil {
		return fmt.Errorf("configure with init or join first: %w", e)
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	done := make(chan error, 1)
	systray.Run(func() {
		systray.SetTemplateIcon(menuGlyph, trayIcon())
		systray.SetTooltip("ClipSync")
		go func() { done <- run(ctx, s, false); systray.Quit() }()
		menu(ctx, s, cancel)
	}, cancel)
	return <-done
}

type toggle struct {
	id, kind string
	item     *systray.MenuItem
}

func menu(ctx context.Context, s store, stop context.CancelFunc) {
	title := systray.AddMenuItem("ClipSync", "")
	title.Disable()
	actions := make(chan toggle, 32)
	var controls []toggle
	add := func(id, kind, label string, parent *systray.MenuItem) {
		var item *systray.MenuItem
		if parent == nil {
			item = systray.AddMenuItemCheckbox(label, "", false)
		} else {
			item = parent.AddSubMenuItemCheckbox(label, "", false)
		}
		t := toggle{id, kind, item}
		controls = append(controls, t)
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-item.ClickedCh:
					select {
					case actions <- t:
					case <-ctx.Done():
						return
					}
				}
			}
		}()
	}
	add("local", "sync", "Sync clipboard", nil)
	add("local", "text", "Text", nil)
	add("local", "image", "Images", nil)
	add("local", "files", "Shared shelf", nil)
	systray.AddSeparator()
	devices := systray.AddMenuItem("Devices", "")
	rows := map[string]*systray.MenuItem{}
	labels := map[*systray.MenuItem]string{}
	setTitle := func(item *systray.MenuItem, v string) {
		if labels[item] != v {
			item.SetTitle(v)
			labels[item] = v
		}
	}
	systray.AddSeparator()
	quit := systray.AddMenuItem("Quit ClipSync", "")
	refresh := func() {
		c, e := s.load()
		if e != nil {
			setTitle(title, "Settings unavailable")
			return
		}
		var live presence
		if b, e := os.ReadFile(s.path("live.json")); e == nil {
			json.Unmarshal(b, &live)
		}
		label := fmt.Sprintf("%s · %d connected", c.Name, len(live.Online))
		if !c.Enabled {
			label = c.Name + " · Paused"
		}
		setTitle(title, label)
		if len(c.Devices) == 0 && !devices.Disabled() {
			devices.Disable()
		} else if len(c.Devices) > 0 && devices.Disabled() {
			devices.Enable()
		}
		for id, row := range rows {
			if _, ok := c.Devices[id]; !ok {
				row.Hide()
			}
		}
		for id, d := range c.Devices {
			row := rows[id]
			if row == nil {
				row = devices.AddSubMenuItem(d.Name, "")
				rows[id] = row
				add(id, "sync", "Sync device", row)
				add(id, "text", "Text", row)
				add(id, "image", "Images", row)
				add(id, "files", "Files", row)
			}
			state := "Offline"
			if slices.Contains(live.Online, id) {
				state = "Online"
			}
			if !d.Enabled {
				state = "Paused"
			}
			setTitle(row, fmt.Sprintf("%s · %s · %s", d.Name, id[:6], state))
		}
		for _, t := range controls {
			p := c.policy
			if t.id != "local" {
				p = c.Devices[t.id].policy
			}
			on := p.Enabled
			if t.kind == "text" {
				on = p.Text
			} else if t.kind == "image" {
				on = p.Image
			} else if t.kind == "files" {
				on = !p.NoFiles
				if t.id == "local" {
					on = c.Shelf
				}
			}
			if t.item.Checked() != on {
				if on {
					t.item.Check()
				} else {
					t.item.Uncheck()
				}
			}
		}
	}
	refresh()
	go func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-quit.ClickedCh:
				stop()
				return
			case t := <-actions:
				value := "on"
				if t.item.Checked() {
					value = "off"
				}
				if e := command(ctx, s, []string{"set", t.id, t.kind, value}); e != nil {
					setTitle(title, "Could not save change")
					continue
				}
				refresh()
			case <-tick.C:
				refresh()
			}
		}
	}()
}
