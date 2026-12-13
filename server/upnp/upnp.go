// Package upnp asks a home router to open a port, the way games and other peer-to-peer programs do (UPnP Internet Gateway
// Device, the protocol most routers answer). It does what the seed needs and nothing more: find the router, ask it to map
// one TCP port to this PC, read the public address, and remove the mapping again.
//
// Only the router's own answers are trusted: the device description must come from the address that answered the search,
// and that address, and every URL in the description, must be on the local network.
package upnp

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	ssdpAddr = "239.255.255.250:1900"
	searchST = "urn:schemas-upnp-org:device:InternetGatewayDevice:1"
	maxXML   = 256 << 10
)

// The services that map ports. A router offers one of them.
var wanServices = []string{
	"urn:schemas-upnp-org:service:WANIPConnection:2",
	"urn:schemas-upnp-org:service:WANIPConnection:1",
	"urn:schemas-upnp-org:service:WANPPPConnection:1",
}

// Gateway is a router that can map ports.
type Gateway struct {
	Control string // the service's control URL
	Service string // its service type
	Local   netip.Addr
	HTTP    *http.Client
}

func newHTTP() *http.Client {
	return &http.Client{
		Timeout:       10 * time.Second,
		Transport:     &http.Transport{Proxy: nil},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// Discover looks for a router for up to wait. ssdp is the search address (empty: the standard multicast address).
func Discover(ctx context.Context, wait time.Duration, ssdp string) (*Gateway, error) {
	if ssdp == "" {
		ssdp = ssdpAddr
	}

	dst, err := net.ResolveUDPAddr("udp4", ssdp)
	if err != nil {
		return nil, err
	}

	conn, err := net.ListenPacket("udp4", ":0")
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	deadline := time.Now().Add(wait)
	_ = conn.SetDeadline(deadline)

	msg := "M-SEARCH * HTTP/1.1\r\nHOST: " + ssdpAddr + "\r\nMAN: \"ssdp:discover\"\r\nMX: 2\r\nST: " + searchST + "\r\n\r\n"

	// * a second try after a moment: UDP is not reliable
	for _, d := range []time.Duration{0, 600 * time.Millisecond} {
		time.Sleep(d)

		if _, err := conn.WriteTo([]byte(msg), dst); err != nil {
			return nil, err
		}
	}

	seen := map[string]bool{}
	buf := make([]byte, 4096)

	for ctx.Err() == nil {
		n, from, err := conn.ReadFrom(buf)
		if err != nil {
			break
		}

		loc := header(string(buf[:n]), "location")
		if loc == "" || seen[loc] {
			continue
		}

		seen[loc] = true

		fa, ok := from.(*net.UDPAddr)
		if !ok {
			continue
		}

		if g, err := fromLocation(ctx, loc, fa.AddrPort().Addr()); err == nil {
			return g, nil
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return nil, errors.New("no router answered (UPnP may be off in its settings, or this PC is on another network)")
}

func header(resp, name string) string {
	for _, line := range strings.Split(resp, "\r\n") {
		if k, v, ok := strings.Cut(line, ":"); ok && strings.EqualFold(strings.TrimSpace(k), name) {
			return strings.TrimSpace(v)
		}
	}

	return ""
}

// onLAN says whether an address is on the local network (private, link-local or loopback).
func onLAN(a netip.Addr) bool {
	a = a.Unmap()

	return a.IsPrivate() || a.IsLinkLocalUnicast() || a.IsLoopback()
}

type device struct {
	Services []struct {
		Type    string `xml:"serviceType"`
		Control string `xml:"controlURL"`
	} `xml:"serviceList>service"`
	Devices []device `xml:"deviceList>device"`
}

func (d device) find(types []string) (typ, control string) {
	for _, want := range types {
		for _, s := range d.Services {
			if s.Type == want {
				return s.Type, s.Control
			}
		}

		for _, sub := range d.Devices {
			if t, c := sub.find([]string{want}); c != "" {
				return t, c
			}
		}
	}

	return "", ""
}

// fromLocation reads the router's description and finds its port-mapping service. responder is the address that sent the
// search answer: the description must be on that same address, which must be on the local network.
func fromLocation(ctx context.Context, loc string, responder netip.Addr) (*Gateway, error) {
	u, err := url.Parse(loc)
	if err != nil || u.Scheme != "http" {
		return nil, errors.New("not an http location")
	}

	host, err := netip.ParseAddr(u.Hostname())
	if err != nil || host.Unmap() != responder.Unmap() || !onLAN(host) {
		return nil, errors.New("the description is not on the router that answered")
	}

	hc := newHTTP()

	body, err := get(ctx, hc, loc)
	if err != nil {
		return nil, err
	}

	var root struct {
		Device device `xml:"device"`
	}

	if err := xml.Unmarshal(body, &root); err != nil {
		return nil, err
	}

	typ, control := root.Device.find(wanServices)
	if control == "" {
		return nil, errors.New("the router offers no port-mapping service")
	}

	cu, err := u.Parse(control)
	if err != nil || cu.Scheme != "http" {
		return nil, errors.New("bad control URL")
	}

	if ch, err := netip.ParseAddr(cu.Hostname()); err != nil || !onLAN(ch) {
		return nil, errors.New("the control URL is not on the local network")
	}

	// * the address this PC uses to reach the router: the one to map the port to
	c, err := net.Dial("udp4", net.JoinHostPort(host.String(), "1"))
	if err != nil {
		return nil, err
	}
	defer c.Close()

	local, _ := netip.ParseAddrPort(c.LocalAddr().String())

	return &Gateway{Control: cu.String(), Service: typ, Local: local.Addr(), HTTP: hc}, nil
}

func get(ctx context.Context, hc *http.Client, u string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}

	res, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()

	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", res.StatusCode)
	}

	return io.ReadAll(io.LimitReader(res.Body, maxXML))
}

// Error is a refusal from the router, with its UPnP error code (for example 718: the port is taken by another mapping).
type Error struct {
	Code int
	Text string
}

func (e *Error) Error() string {
	return fmt.Sprintf("the router refused (UPnP error %d: %s)", e.Code, e.Text)
}

func (g *Gateway) call(ctx context.Context, action string, args [][2]string) (map[string]string, error) {
	var b bytes.Buffer

	b.WriteString(`<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body>`)
	fmt.Fprintf(&b, `<u:%s xmlns:u="%s">`, action, g.Service)

	for _, a := range args {
		fmt.Fprintf(&b, "<%s>", a[0])
		_ = xml.EscapeText(&b, []byte(a[1]))
		fmt.Fprintf(&b, "</%s>", a[0])
	}

	fmt.Fprintf(&b, `</u:%s></s:Body></s:Envelope>`, action)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.Control, &b)
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("SOAPAction", `"`+g.Service+"#"+action+`"`)

	res, err := g.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()

	body, err := io.ReadAll(io.LimitReader(res.Body, maxXML))
	if err != nil {
		return nil, err
	}

	out := fields(body)

	if res.StatusCode != http.StatusOK {
		code, _ := strconv.Atoi(out["errorCode"])
		if code == 0 {
			return nil, fmt.Errorf("the router answered HTTP %d", res.StatusCode)
		}

		return nil, &Error{Code: code, Text: out["errorDescription"]}
	}

	return out, nil
}

// fields returns every leaf element of an XML document as name -> text.
func fields(b []byte) map[string]string {
	out := map[string]string{}
	d := xml.NewDecoder(bytes.NewReader(b))

	var name string

	for {
		t, err := d.Token()
		if err != nil {
			return out
		}

		switch t := t.(type) {
		case xml.StartElement:
			name = t.Name.Local
		case xml.CharData:
			if s := strings.TrimSpace(string(t)); s != "" && name != "" {
				out[name] = s
			}
		case xml.EndElement:
			name = ""
		}
	}
}

// ExternalIP is the router's address on the internet. It is not necessarily public (a provider's second NAT shows up as a
// private or 100.64.0.0/10 address): check with IsPublic.
func (g *Gateway) ExternalIP(ctx context.Context) (netip.Addr, error) {
	out, err := g.call(ctx, "GetExternalIPAddress", nil)
	if err != nil {
		return netip.Addr{}, err
	}

	a, err := netip.ParseAddr(out["NewExternalIPAddress"])
	if err != nil {
		return netip.Addr{}, fmt.Errorf("the router gave no address (%q)", out["NewExternalIPAddress"])
	}

	return a, nil
}

// Map asks the router to send TCP connections to its external port to this PC's port, for lease. Some routers only take
// permanent mappings (error 725); then it asks for one without a lease, which Unmap removes.
func (g *Gateway) Map(ctx context.Context, port int, desc string, lease time.Duration) error {
	do := func(secs int) error {
		_, err := g.call(ctx, "AddPortMapping", [][2]string{
			{"NewRemoteHost", ""}, {"NewExternalPort", strconv.Itoa(port)}, {"NewProtocol", "TCP"},
			{"NewInternalPort", strconv.Itoa(port)}, {"NewInternalClient", g.Local.String()}, {"NewEnabled", "1"},
			{"NewPortMappingDescription", desc}, {"NewLeaseDuration", strconv.Itoa(secs)},
		})

		return err
	}

	err := do(int(lease.Seconds()))

	var ue *Error
	if errors.As(err, &ue) && ue.Code == 725 {
		return do(0)
	}

	return err
}

// Unmap removes the mapping made by Map.
func (g *Gateway) Unmap(ctx context.Context, port int) error {
	_, err := g.call(ctx, "DeletePortMapping", [][2]string{
		{"NewRemoteHost", ""}, {"NewExternalPort", strconv.Itoa(port)}, {"NewProtocol", "TCP"},
	})

	return err
}

// IsPublic says whether an address is on the public internet.
func IsPublic(a netip.Addr) bool {
	a = a.Unmap()
	cgnat := netip.MustParsePrefix("100.64.0.0/10")

	return a.Is4() && a.IsValid() && !a.IsPrivate() && !a.IsLoopback() && !a.IsLinkLocalUnicast() && !a.IsMulticast() &&
		!a.IsUnspecified() && !cgnat.Contains(a) && a != netip.AddrFrom4([4]byte{255, 255, 255, 255})
}
