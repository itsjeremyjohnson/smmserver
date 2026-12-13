package upnp

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRouter answers like an IGD: a description, and the three SOAP actions.
type fakeRouter struct {
	mu        sync.Mutex
	mapped    map[string]string
	permanent bool // refuses leases (error 725)
	ip        string
}

func (f *fakeRouter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if r.Method == http.MethodGet {
		fmt.Fprint(w, `<root><device><deviceList><device><deviceList><device><serviceList><service>
<serviceType>urn:schemas-upnp-org:service:WANIPConnection:1</serviceType><controlURL>/ctl/ip</controlURL></service></serviceList>
</device></deviceList></device></deviceList></device></root>`)

		return
	}

	b, _ := io.ReadAll(r.Body)
	body := string(b)
	action := r.Header.Get("SOAPAction")

	switch {
	case strings.Contains(action, "#GetExternalIPAddress"):
		fmt.Fprintf(w, `<s:Envelope xmlns:s="x"><s:Body><u:R xmlns:u="y"><NewExternalIPAddress>%s</NewExternalIPAddress></u:R></s:Body></s:Envelope>`, f.ip)
	case strings.Contains(action, "#AddPortMapping"):
		if f.permanent && !strings.Contains(body, "<NewLeaseDuration>0</NewLeaseDuration>") {
			w.WriteHeader(500)
			fmt.Fprint(w, `<s:Envelope xmlns:s="x"><s:Body><s:Fault><detail><UPnPError><errorCode>725</errorCode><errorDescription>OnlyPermanentLeasesSupported</errorDescription></UPnPError></detail></s:Fault></s:Body></s:Envelope>`)

			return
		}

		f.mapped["8443"] = body
		fmt.Fprint(w, `<s:Envelope xmlns:s="x"><s:Body><u:R xmlns:u="y"/></s:Body></s:Envelope>`)
	case strings.Contains(action, "#DeletePortMapping"):
		delete(f.mapped, "8443")
		fmt.Fprint(w, `<s:Envelope xmlns:s="x"><s:Body><u:R xmlns:u="y"/></s:Body></s:Envelope>`)
	default:
		w.WriteHeader(404)
	}
}

func gateway(t *testing.T, f *fakeRouter) *Gateway {
	t.Helper()

	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)

	host := netip.MustParseAddrPort(strings.TrimPrefix(srv.URL, "http://")).Addr()

	g, err := fromLocation(context.Background(), srv.URL+"/desc.xml", host)
	if err != nil {
		t.Fatal(err)
	}

	return g
}

func TestMapAskReleaseAgainstARouter(t *testing.T) {
	f := &fakeRouter{mapped: map[string]string{}, ip: "203.0.113.9"}
	g := gateway(t, f)
	ctx := context.Background()

	if g.Service != "urn:schemas-upnp-org:service:WANIPConnection:1" || !strings.HasSuffix(g.Control, "/ctl/ip") {
		t.Fatalf("gateway: %+v", g)
	}

	if ip, err := g.ExternalIP(ctx); err != nil || ip.String() != "203.0.113.9" {
		t.Fatalf("external IP %v, %v", ip, err)
	}

	if err := g.Map(ctx, 8443, "smmarchive seed", time.Hour); err != nil {
		t.Fatal(err)
	}

	m := f.mapped["8443"]
	for _, want := range []string{"<NewExternalPort>8443</NewExternalPort>", "<NewProtocol>TCP</NewProtocol>", "<NewInternalPort>8443</NewInternalPort>",
		"<NewInternalClient>" + g.Local.String() + "</NewInternalClient>", "<NewLeaseDuration>3600</NewLeaseDuration>"} {
		if !strings.Contains(m, want) {
			t.Errorf("mapping request lacks %s:\n%s", want, m)
		}
	}

	if err := g.Unmap(ctx, 8443); err != nil || len(f.mapped) != 0 {
		t.Fatalf("unmap: %v, left %v", err, f.mapped)
	}
}

func TestPermanentOnlyRouterIsAskedAgainWithoutALease(t *testing.T) {
	f := &fakeRouter{mapped: map[string]string{}, permanent: true, ip: "203.0.113.9"}
	g := gateway(t, f)

	if err := g.Map(context.Background(), 8443, "x", time.Hour); err != nil || !strings.Contains(f.mapped["8443"], "<NewLeaseDuration>0</NewLeaseDuration>") {
		t.Fatalf("map: %v, %v", err, f.mapped)
	}
}

func TestADescriptionFromElsewhereIsRefused(t *testing.T) {
	srv := httptest.NewServer(&fakeRouter{mapped: map[string]string{}})
	defer srv.Close()

	// * the search answer came from 192.168.1.1 but points at another host
	if _, err := fromLocation(context.Background(), srv.URL+"/desc.xml", netip.MustParseAddr("192.168.1.1")); err == nil {
		t.Fatal("accepted a description on another address")
	}

	// * a "router" outside the local network
	if _, err := fromLocation(context.Background(), "http://8.8.8.8/desc.xml", netip.MustParseAddr("8.8.8.8")); err == nil {
		t.Fatal("accepted a router on the internet")
	}
}

func TestIsPublic(t *testing.T) {
	for s, want := range map[string]bool{"203.0.114.1": true, "8.8.8.8": true, "192.168.1.5": false, "10.1.1.1": false, "100.64.3.4": false,
		"127.0.0.1": false, "169.254.1.1": false, "0.0.0.0": false, "2001:db8::1": false} {
		if got := IsPublic(netip.MustParseAddr(s)); got != want {
			t.Errorf("IsPublic(%s) = %v", s, got)
		}
	}
}

func TestDiscoverFindsARouterThatAnswersTheSearch(t *testing.T) {
	desc := httptest.NewServer(&fakeRouter{mapped: map[string]string{}, ip: "203.0.113.9"})
	defer desc.Close()

	// * a stand-in for the multicast group: a UDP socket that answers every search with the description's address
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Skip(err)
	}
	defer pc.Close()

	go func() {
		buf := make([]byte, 2048)

		for {
			_, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}

			_, _ = pc.WriteTo([]byte("HTTP/1.1 200 OK\r\nLOCATION: "+desc.URL+"/desc.xml\r\nST: "+searchST+"\r\n\r\n"), from)
		}
	}()

	g, err := Discover(context.Background(), 2*time.Second, pc.LocalAddr().String())
	if err != nil || !strings.HasSuffix(g.Control, "/ctl/ip") {
		t.Fatalf("discover: %v %+v", err, g)
	}
}
