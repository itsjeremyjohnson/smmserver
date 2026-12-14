package hubclient

import (
	"crypto/ed25519"
	"encoding/base64"
	"net"
	"testing"
	"time"
)

func TestAPeerThatDoesNotAnswerIsLeftAloneLongerEachTime(t *testing.T) {
	id := uint16(0x43FB)
	c, _ := newClient(t, t.TempDir(), "https://hub.smmhub-test.net", &id, nil)

	now := time.Unix(1_800_000_000, 0)
	c.cfg.Now = func() time.Time { return now }

	key := base64.StdEncoding.EncodeToString(vectorKey().Public().(ed25519.PublicKey))
	addr := "https://seed.smmhub-test.net:8443/levels/v1"
	c.setPeers([]Peer{{ServerID: "0A11", PublicKey: key, URL: &addr, FullArchive: true, AcceptsPush: true}})

	if p := c.Peers(); len(p) != 1 || p[0].URL == nil {
		t.Fatalf("a healthy peer: %+v", p)
	}

	base := "https://seed.smmhub-test.net:8443"

	if first, retry := c.PeerFailed(base); !first || retry != 30*time.Minute {
		t.Fatalf("first failure: first=%v retry=%v", first, retry)
	}

	p := c.Peers()
	if len(p) != 1 || p[0].URL != nil || p[0].AcceptsPush {
		t.Fatalf("a peer that did not answer is still offered: %+v", p)
	}

	if _, ok := c.KeyOf("0A11"); !ok {
		// * KeyOf asks for an address in the list, which the directory still has
		t.Fatal("the key of a listed peer was lost while it is left alone")
	}

	now = now.Add(31 * time.Minute)

	if p := c.Peers(); p[0].URL == nil {
		t.Fatal("the peer is still left alone after its time")
	}

	// * it fails again: warned about no more, and left alone longer
	for _, want := range []time.Duration{2 * time.Hour, 12 * time.Hour, 24 * time.Hour, 24 * time.Hour} {
		if first, retry := c.PeerFailed(base); first || retry != want {
			t.Fatalf("later failure: first=%v retry=%v, want %v", first, retry, want)
		}
	}

	c.PeerOK(base)

	if p := c.Peers(); p[0].URL == nil {
		t.Fatal("a peer that answered is still left alone")
	}

	if first, retry := c.PeerFailed(base); !first || retry != 30*time.Minute {
		t.Fatalf("after answering, the next failure starts again: first=%v retry=%v", first, retry)
	}
}

func TestUnreachableMeansNoConnection(t *testing.T) {
	if !Unreachable(&net.OpError{Op: "dial", Err: net.UnknownNetworkError("refused")}) {
		t.Fatal("a refused connection is unreachable")
	}

	if Unreachable(net.UnknownNetworkError("x")) {
		t.Fatal("an answer this server did not like is not unreachable")
	}
}
