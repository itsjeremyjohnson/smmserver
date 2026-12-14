package hubclient

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
)

// Everything a home server learns from the network (peer URLs, error messages) comes from strangers. These helpers keep it
// from turning the server against its own network or its owner's log.

// privateSuffixes are hostnames that only mean something inside a home or company network (as in the directory's check).
var privateSuffixes = []string{".local", ".lan", ".home", ".internal", ".intranet", ".corp", ".localdomain", ".home.arpa", ".localhost", ".test", ".invalid", ".example"}

// IsPublicShareURL says whether a peer's share URL may be used. Two forms:
//   - https://host[:port][/path], where host is a public DNS name (not localhost or a home-network name) or a public IP;
//   - quic://IP:port, a public IP with a port and nothing else (the peer protocol over QUIC, hub design section 5.3).
//
// No domain name is needed: peers are identified by their keys. The directory checks the same; this is checked again in
// case it did not, and PeerHTTPClient checks the address actually dialled.
func IsPublicShareURL(s string) bool {
	u, err := url.Parse(s)
	if err != nil || len(s) > 300 || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return false
	}

	host := strings.ToLower(u.Hostname())

	if u.Scheme == "quic" {
		port, err := strconv.Atoi(u.Port())

		return err == nil && port >= 1 && port <= 65535 && (u.Path == "" || u.Path == "/") && isPublicIPLiteral(host)
	}

	if u.Scheme != "https" {
		return false
	}

	if _, err := netip.ParseAddr(host); err == nil {
		return isPublicIPLiteral(host)
	}

	if host == "" || host == "localhost" || !strings.Contains(host, ".") || strings.HasPrefix(host, "0x") {
		return false
	}

	if strings.Trim(host, "0123456789.") == "" {
		return false // all digits and dots: an IP address in some spelling
	}

	for _, p := range privateSuffixes {
		if strings.HasSuffix(host, p) {
			return false
		}
	}

	for _, r := range host {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' || r == '-') {
			return false
		}
	}

	return true
}

// isPublicIPLiteral says whether a URL host is a public IP written plainly: four decimal parts for IPv4 (netip refuses
// leading zeros and short forms such as 127.1), or an IPv6 global unicast address (2000::/3, which also refuses IPv4-mapped
// addresses), and public by IsPublicAddr. Mirrors isPublicIpLiteral in the directory.
func isPublicIPLiteral(host string) bool {
	a, err := netip.ParseAddr(host)
	if err != nil || a.Zone() != "" {
		return false
	}

	if a.Is6() && !globalUnicast.Contains(a) {
		return false
	}

	return IsPublicAddr(a)
}

var globalUnicast = netip.MustParsePrefix("2000::/3")

// IsPublicAddr says whether an address is on the public internet: not loopback, private (RFC 1918, fc00::/7), link-local,
// carrier-grade NAT (100.64/10), multicast, unspecified or otherwise reserved.
func IsPublicAddr(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() || a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() ||
		a.IsInterfaceLocalMulticast() || a.IsMulticast() || a.IsUnspecified() {
		return false
	}

	for _, p := range reservedPrefixes {
		if p.Contains(a) {
			return false
		}
	}

	return true
}

var reservedPrefixes = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24",
		"240.0.0.0/4", "255.255.255.255/32", "64:ff9b:1::/48", "100::/64", "2001:db8::/32", "2001:2::/48",
	} {
		out = append(out, netip.MustParsePrefix(s))
	}

	return out
}()

// ErrNotPublic is returned when a peer's address is inside a private network.
var ErrNotPublic = errors.New("the peer's address is not a public internet address")

// PeerHTTPClient is the HTTP client for talking to other home servers. It only connects to public addresses, checked on
// the address actually dialled (after DNS), so a peer whose name resolves to a router or NAS on this LAN, at first or
// later (DNS rebinding), is refused. It follows no redirects and gives up after timeout.
func PeerHTTPClient(timeout time.Duration) *http.Client {
	dialer := publicOnlyDialer()

	tr := &http.Transport{
		Proxy:                  nil, // never through a proxy that could reach the LAN on the peer's behalf
		DialContext:            func(ctx context.Context, n, a string) (net.Conn, error) { return dialer.DialContext(ctx, n, a) },
		ForceAttemptHTTP2:      true,
		TLSHandshakeTimeout:    10 * time.Second,
		ResponseHeaderTimeout:  20 * time.Second,
		MaxResponseHeaderBytes: 64 << 10,
		MaxIdleConnsPerHost:    2,
	}

	return &http.Client{Transport: tr, Timeout: timeout, CheckRedirect: noRedirects}
}

func publicOnlyDialer() *net.Dialer {
	return &net.Dialer{
		Timeout: 10 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil || !IsPublicAddr(ap.Addr()) {
				return fmt.Errorf("%w: %s", ErrNotPublic, address)
			}

			return nil
		},
	}
}

// PinnedPeerHTTPClient is PeerHTTPClient for peers that serve HTTPS with a certificate made from their hub key (no domain
// name, no certificate authority; hub design section 5.3). pin gives the key listed in the directory for a "host:port" (nil
// when none is listed). A server with a pinned key is only talked to if the key in the certificate it presents is that key;
// any other host (such as a Cloudflare Tunnel name) gets ordinary certificate checking.
func PinnedPeerHTTPClient(timeout time.Duration, pin func(hostPort string) ed25519.PublicKey) *http.Client {
	dialer := publicOnlyDialer()

	tr := &http.Transport{
		Proxy: nil,
		DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			raw, err := dialer.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}

			var cfg *tls.Config

			if key := pin(addr); key != nil {
				cfg = pinnedTLSConfig(key)
			} else {
				host, _, _ := net.SplitHostPort(addr)
				cfg = &tls.Config{MinVersion: tls.VersionTLS13, ServerName: host}
			}

			conn := tls.Client(raw, cfg)
			if err := conn.HandshakeContext(ctx); err != nil {
				raw.Close()
				return nil, err
			}

			return conn, nil
		},
		TLSHandshakeTimeout:    10 * time.Second,
		ResponseHeaderTimeout:  20 * time.Second,
		MaxResponseHeaderBytes: 64 << 10,
		MaxIdleConnsPerHost:    2,
	}

	return &http.Client{Transport: tr, Timeout: timeout, CheckRedirect: noRedirects}
}

// pinnedTLSConfig accepts a server only if the key in its certificate is key (the certificate itself, its name and its dates
// mean nothing: it is made by the server for its own key).
func pinnedTLSConfig(key ed25519.PublicKey) *tls.Config {
	return &tls.Config{
		MinVersion:         tls.VersionTLS13,
		InsecureSkipVerify: true, // * replaced by the key check below
		VerifyPeerCertificate: func(certs [][]byte, _ [][]*x509.Certificate) error {
			if len(certs) == 0 {
				return errors.New("the peer sent no certificate")
			}

			c, err := x509.ParseCertificate(certs[0])
			if err != nil {
				return err
			}

			if k, ok := c.PublicKey.(ed25519.PublicKey); !ok || !k.Equal(key) {
				return errors.New("the peer's key is not the one the directory lists for it")
			}

			return nil
		},
	}
}

// noRedirects stops a client from following a redirect: a signed request must not be forwarded to another host, and a peer
// must not bounce a fetch to somewhere else.
func noRedirects(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// clean makes text from the network safe for one log line: control characters (line breaks, terminal escapes) become
// spaces, and it is cut to max characters.
func clean(s string, max int) string {
	out := []rune(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == ' ' || r == ' ' {
			return ' '
		}

		return r
	}, s))

	if len(out) > max {
		return string(out[:max]) + "..."
	}

	return string(out)
}

// LevelPeers picks, from the directory's peer list, the servers that serve levels at <base>/levels/v1 (the protocol of
// smmarchive serve and of a server that shares its levels), as the addresses a level peer client asks. Other servers speak
// /p2p/v1 and are left out. A server with an address that is not public, or a key that is not one, is left out too.
func LevelPeers(list []Peer) []LevelSeed {
	var out []LevelSeed

	for _, p := range list {
		if p.URL == nil || !strings.HasPrefix(*p.URL, "https://") || !strings.HasSuffix(*p.URL, "/levels/v1") || !IsPublicShareURL(*p.URL) {
			continue
		}

		key, err := ParsePublicKey(p.PublicKey)
		if err != nil {
			continue
		}

		base := strings.TrimSuffix(*p.URL, "/levels/v1")

		u, err := url.Parse(base)
		if err != nil {
			continue
		}

		port := u.Port()
		if port == "" {
			port = "443"
		}

		out = append(out, LevelSeed{ServerID: p.ServerID, FullArchive: p.FullArchive, Base: base, HostPort: net.JoinHostPort(u.Hostname(), port), Key: key})
	}

	return out
}

// LevelSeeds is LevelPeers without the servers that do not hold the whole archive.
func LevelSeeds(list []Peer) []LevelSeed {
	var out []LevelSeed

	for _, s := range LevelPeers(list) {
		if s.FullArchive {
			out = append(out, s)
		}
	}

	return out
}

// LevelSeed is a seed found through the directory: where it is, and the key its certificate must carry.
type LevelSeed struct {
	ServerID    string
	FullArchive bool
	Base        string // https://host[:port][/path], without /levels/v1
	HostPort    string // host:port, as a connection to it is made
	Key         ed25519.PublicKey
}

// PinnedHTTPClient is a PinnedPeerHTTPClient that pins each address to the key the directory lists for it.
func (c *Client) PinnedHTTPClient(timeout time.Duration) *http.Client {
	return PinnedPeerHTTPClient(timeout, func(hostPort string) ed25519.PublicKey {
		for _, s := range LevelPeers(c.listedPeers()) {
			if s.HostPort == hostPort {
				return s.Key
			}
		}

		return nil
	})
}
