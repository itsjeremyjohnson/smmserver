// Package redact keeps other people's IP addresses out of the logs. Every log message passes through Message: a public IP
// address in it (alone, with a port, or inside a URL) is replaced by "server 39F2" when it belongs to a server listed by the hub, and
// otherwise by a short code ("visitor 3fa1") that stays the same during one run, so lines about the same address can still be
// matched. Addresses of this PC's own network (192.168.x.x and the like) are left alone: the console setup needs them.
package redact

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/netip"
	"regexp"
	"sync"
)

var (
	mu     sync.RWMutex
	lookup func(host string) (name string, ok bool) // the hub's list: which server owns an address
	self   string                                   // this PC's address on the internet

	salt = func() []byte { b := make([]byte, 16); _, _ = rand.Read(b); return b }()
)

// SetLookup says how to name the servers listed by the hub (nil: none are known).
func SetLookup(f func(host string) (string, bool)) {
	mu.Lock()
	lookup = f
	mu.Unlock()
}

// SetSelf says this PC's own address on the internet, which is then shown as "this PC's address".
func SetSelf(ip string) {
	mu.Lock()
	self = ip
	mu.Unlock()
}

// An IPv4 address, with an optional port and an optional scheme in front (so a URL becomes just the name), or an IPv6 address in brackets.
var addr = regexp.MustCompile(`(?:(?:https?|quic)://)?(?:\b(?:\d{1,3}\.){3}\d{1,3}\b|\[[0-9A-Fa-f:]{3,}\])(?::\d{1,5}\b)?`)

var scheme = regexp.MustCompile(`^(?:https?|quic)://`)

// Message replaces the public addresses in a log message.
func Message(s string) string {
	return addr.ReplaceAllStringFunc(s, func(m string) string {
		host := scheme.ReplaceAllString(m, "")

		if i := lastColonPort(host); i >= 0 {
			host = host[:i]
		}

		if len(host) > 1 && host[0] == '[' {
			host = host[1 : len(host)-1]
		}

		a, err := netip.ParseAddr(host)
		if err != nil || !public(a) {
			return m
		}

		return Name(a.String())
	})
}

// lastColonPort returns the index of the ":port" at the end of an address, or -1.
func lastColonPort(h string) int {
	if len(h) > 0 && h[len(h)-1] == ']' {
		return -1
	}

	for i := len(h) - 1; i >= 0; i-- {
		switch {
		case h[i] == ':':
			if h[0] == '[' {
				return -1
			}

			return i
		case h[i] < '0' || h[i] > '9':
			return -1
		}
	}

	return -1
}

// Name is what the logs call a public address.
func Name(ip string) string {
	mu.RLock()
	f, mine := lookup, self
	mu.RUnlock()

	if mine != "" && ip == mine {
		return "this PC's address"
	}

	if f != nil {
		if n, ok := f(ip); ok {
			return n
		}
	}

	h := sha256.Sum256(append(append([]byte(nil), salt...), ip...))

	return "visitor " + hex.EncodeToString(h[:2])
}

var cgnat = netip.MustParsePrefix("100.64.0.0/10")

func public(a netip.Addr) bool {
	a = a.Unmap()

	if a.Is4() && a.As4()[0] == 0 {
		return false // 0.x.x.x is not an address on the internet (a version number such as 0.2.0.1 looks like one)
	}

	return a.IsValid() && !a.IsPrivate() && !a.IsLoopback() && !a.IsLinkLocalUnicast() && !a.IsLinkLocalMulticast() &&
		!a.IsMulticast() && !a.IsUnspecified() && !cgnat.Contains(a)
}
