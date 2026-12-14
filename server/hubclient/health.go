package hubclient

import (
	"context"
	"errors"
	"net"
	"net/url"
	"strings"
	"time"
)

// A peer listed by the directory may be gone (its owner closed the program, or its router now sends the port somewhere else)
// while the directory still lists it. Every part of the server that connects to peers reports here when a peer did not answer
// (PeerFailed) or did (PeerOK). A peer that did not answer is left out of Peers for a while, which grows with each failure in a
// row, so a dead address is not tried every few minutes, and it is warned about once instead of every time.

// peerBackoff is how long a peer is left alone after its first, second, third ... failure in a row. The last step repeats.
var peerBackoff = []time.Duration{30 * time.Minute, 2 * time.Hour, 12 * time.Hour, 24 * time.Hour}

type peerHealth struct {
	fails int       // failures in a row
	until time.Time // not tried before this
}

// peerKey is how a peer is named in the health list: its share address without the path (LevelSeed.Base).
func peerKey(address string) string {
	return strings.TrimSuffix(strings.TrimRight(address, "/"), "/levels/v1")
}

// PeerFailed records that the peer at base (a LevelSeed.Base) did not answer. first says whether it answered the last time it
// was tried (so this is the one failure worth a warning), and retryIn says how long it is left alone.
func (c *Client) PeerFailed(base string) (first bool, retryIn time.Duration) {
	key := peerKey(base)

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.health == nil {
		c.health = map[string]*peerHealth{}
	}

	h := c.health[key]
	if h == nil {
		h = &peerHealth{}
		c.health[key] = h
	}

	h.fails++
	retryIn = peerBackoff[min(h.fails, len(peerBackoff))-1]
	h.until = c.cfg.Now().Add(retryIn)

	return h.fails == 1, retryIn
}

// PeerOK records that the peer at base answered, so it is used as usual again.
func (c *Client) PeerOK(base string) {
	c.mu.Lock()
	delete(c.health, peerKey(base))
	c.mu.Unlock()
}

// backedOff says whether a peer is being left alone. The caller holds c.mu.
func (c *Client) backedOff(address string) bool {
	h := c.health[peerKey(address)]

	return h != nil && c.cfg.Now().Before(h.until)
}

// Unreachable says whether an error means the peer could not be connected to (refused, timed out, no route), as opposed to the
// peer answering with something this server did not like.
func Unreachable(err error) bool {
	var op *net.OpError

	return errors.As(err, &op) || errors.Is(err, context.DeadlineExceeded)
}

// ServerAt names the listed server that has this host (an IP address) in its share address, such as "server 39F2" (for the logs,
// which show a server by its ID and not by its address).
func (c *Client) ServerAt(host string) (string, bool) {
	for _, p := range c.listedPeers() {
		if p.URL == nil {
			continue
		}

		if u, err := url.Parse(*p.URL); err == nil && u.Hostname() == host {
			return "server " + strings.ToUpper(p.ServerID), true
		}
	}

	return "", false
}
