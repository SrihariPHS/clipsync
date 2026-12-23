package main

import (
	"encoding/base64"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
)

// phoneLinks makes the links one phone can open: by address and by name on this
// network, and over Tailscale for a phone that has it. What follows the # never
// leaves the phone.
func phoneLinks(id string, key []byte, port int) (lan, name, tail string) {
	make := func(host string) string {
		if host == "" {
			return ""
		}
		return "http://" + net.JoinHostPort(host, strconv.Itoa(port)) + "/#" + id + "." + base64.RawURLEncoding.EncodeToString(key)
	}
	names := machineNames()
	if len(names) > 0 {
		name = make(names[0] + ".local")
	}
	return make(lanIPv4()), name, make(tailIPv4())
}

func machineNames() []string {
	h, e := os.Hostname()
	if e != nil {
		return nil
	}
	label, _, _ := strings.Cut(strings.ToLower(h), ".")
	if label == "" || label == "localhost" {
		return nil
	}
	return []string{label}
}

// hostOK refuses a page that reached this address under a name someone else controls.
func hostOK(host string) bool {
	if h, _, e := net.SplitHostPort(host); e == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
	if ip, e := netip.ParseAddr(host); e == nil {
		return allowedIP(ip)
	}
	if host == "localhost" || strings.HasSuffix(host, ".ts.net") {
		return true
	}
	for _, n := range machineNames() {
		if host == n || host == n+".local" {
			return true
		}
	}
	return false
}
