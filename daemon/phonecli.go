package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"

	qrcode "github.com/skip2/go-qrcode"
)

// invitePhone makes a link one phone can use, once, in the next five minutes.
func invitePhone(s store) (phoneInvite, error) {
	inv := phoneInvite{Key: make([]byte, 32), Expires: time.Now().Add(5 * time.Minute)}
	id := make([]byte, 16)
	rand.Read(id)
	rand.Read(inv.Key)
	inv.ID = hex.EncodeToString(id)
	return inv, s.edit(false, func(c *config) error {
		if !c.PhoneOn {
			return errors.New("Turn on phones first.")
		}
		c.PhoneInvite = &inv
		return nil
	})
}
func phoneCommand(_ context.Context, s store, a []string, out io.Writer) error {
	n := len(a)
	switch {
	case (n == 1 || n == 2) && (a[0] == "on" || a[0] == "off"):
		port := 0
		if n == 2 {
			var e error
			if port, e = strconv.Atoi(a[1]); e != nil || port < 1 || port > 65535 || a[0] == "off" {
				return errors.New("use clipsync phone on [PORT], with a port from 1 to 65535")
			}
		}
		return s.change(func(c *config) error {
			c.PhoneOn = a[0] == "on"
			if port != 0 {
				c.PhonePort = port
			}
			return nil
		})
	case n == 1 && a[0] == "invite":
		inv, e := invitePhone(s)
		if e != nil {
			return e
		}
		s.nudge()
		c, e := s.load()
		if e != nil {
			return e
		}
		url, _, away := phoneLinks(inv.ID, inv.Key, c.phonePort())
		if url == "" && away == "" {
			return errors.New("This computer is not on a network a phone could reach.")
		}
		show := func(what, link string) error {
			q, e := qrcode.New(link, qrcode.Medium)
			if e != nil {
				return e
			}
			fmt.Fprintf(out, "%s\n%s%s\n", what, q.ToSmallString(false), link)
			return nil
		}
		if url != "" {
			if e := show("Point your phone's camera at this. It has to be on the same Wi-Fi:", url); e != nil {
				return e
			}
		}
		if away != "" {
			if e := show("\nOr this one, if your phone has Tailscale on. It works from anywhere:", away); e != nil {
				return e
			}
		}
		fmt.Fprintf(out, "\nWorks once, until %s. Keep it to yourself.\n", inv.Expires.Format("15:04"))
		return nil
	case n == 2 && a[0] == "forget":
		return s.change(func(c *config) error {
			if _, ok := c.Phones[a[1]]; !ok {
				return errors.New("unknown phone ID")
			}
			return c.forget(a[1])
		})
	}
	return errors.New(usage)
}
