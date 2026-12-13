package hubclient

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"math/big"
	"net"
	"slices"
	"testing"
	"time"
)

func TestLevelSeeds(t *testing.T) {
	u := func(s string) *string { return &s }

	pub, _, _ := ed25519.GenerateKey(nil)
	k := base64.StdEncoding.EncodeToString(pub)

	got := LevelSeeds([]Peer{
		{ServerID: "0001", PublicKey: k, FullArchive: true, URL: u("https://seed.example.com/levels/v1")},
		{ServerID: "0002", PublicKey: k, FullArchive: true, URL: u("https://seed2.example.com:8443/x/levels/v1")},
		{ServerID: "0003", PublicKey: k, FullArchive: true, URL: u("https://other.example.com/p2p/v1")},         // another protocol
		{ServerID: "0004", PublicKey: k, FullArchive: false, URL: u("https://home.example.com/levels/v1")},      // not a seed
		{ServerID: "0005", PublicKey: k, FullArchive: true, URL: nil},                                           // outbound only
		{ServerID: "0006", PublicKey: k, FullArchive: true, URL: u("https://192.168.1.5/levels/v1")},            // private
		{ServerID: "0007", PublicKey: k, FullArchive: true, URL: u("http://seed3.example.com/levels/v1")},       // not https
		{ServerID: "0008", PublicKey: "nope", FullArchive: true, URL: u("https://seed4.example.com/levels/v1")}, // bad key
		{ServerID: "0009", PublicKey: k, FullArchive: true, URL: u("https://203.0.114.7:8443/levels/v1")},
	})

	var bases, hostports []string
	for _, s := range got {
		bases, hostports = append(bases, s.Base), append(hostports, s.HostPort)
	}

	if want := []string{"https://seed.example.com", "https://seed2.example.com:8443/x", "https://203.0.114.7:8443"}; !slices.Equal(bases, want) {
		t.Fatalf("seeds = %v, want %v", bases, want)
	}

	if want := []string{"seed.example.com:443", "seed2.example.com:8443", "203.0.114.7:8443"}; !slices.Equal(hostports, want) {
		t.Fatalf("host:ports = %v, want %v", hostports, want)
	}
}

// selfSigned is the certificate a seed makes from its hub key (as smmarchive's hub.Certificate does).
func selfSigned(t *testing.T, key ed25519.PrivateKey) tls.Certificate {
	t.Helper()

	tmpl := &x509.Certificate{SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "smm hub server"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}

	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func TestPinnedTLSConfigAcceptsOnlyThePinnedKey(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	otherPub, _, _ := ed25519.GenerateKey(rand.Reader)

	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{selfSigned(t, priv)}, MinVersion: tls.VersionTLS13})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}

			go func() { defer c.Close(); _, _ = c.Write([]byte("hi")); _ = c.(*tls.Conn).Handshake() }()
		}
	}()

	dial := func(key ed25519.PublicKey) error {
		raw, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			return err
		}
		defer raw.Close()

		return tls.Client(raw, pinnedTLSConfig(key)).Handshake()
	}

	if err := dial(pub); err != nil {
		t.Fatalf("the right key was refused: %v", err)
	}

	if err := dial(otherPub); err == nil {
		t.Fatal("a certificate with another key was accepted")
	}
}
