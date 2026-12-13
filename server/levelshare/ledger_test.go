package levelshare

import (
	"context"
	"crypto/ed25519"
	"net/http/httptest"
	"testing"

	"github.com/PretendoNetwork/super-mario-maker/ledger"
)

func playsFor(n int, level uint64) []ledger.Entry {
	var es []ledger.Entry

	for i := 0; i < n; i++ {
		es = append(es, ledger.Entry{Action: ledger.ActionPlay, Time: uint32(1000 + i), PNID: "ExamplePlayer", DataID: level, Attempts: 1, Clears: uint16(i % 2), BestMs: uint32(i%2) * 40000})
	}

	return es
}

// One server's ledger is copied by another through the HTTP routes, in pieces, and checked on the way.
func TestALedgerIsCopiedOverHTTP(t *testing.T) {
	pub, key, _ := ed25519.GenerateKey(nil)

	// * the server with a ledger of 5000 entries (more than one 4096 piece, and not on a block boundary)
	src, err := ledger.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()

	l, _ := src.Ledger(0x0042)

	if err := l.Append(key, playsFor(5000, 77), 5000); err != nil {
		t.Fatal(err)
	}

	if err := l.SignHead(key, 5000); err != nil {
		t.Fatal(err)
	}

	blob, _ := src.PutBlob(make([]byte, ledger.MiiSize+1))

	srv := httptest.NewServer(&Handler{Ledgers: src})
	defer srv.Close()

	// * the copy
	dst, err := ledger.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()

	c := &ledger.Client{Base: srv.URL, HTTP: srv.Client()}
	keys := func(id uint16) (ed25519.PublicKey, bool) { return pub, id == 0x0042 }

	n, err := dst.Pull(context.Background(), c, keys, 0x0001)
	if err != nil || n != 5000 {
		t.Fatalf("pull: %d %v", n, err)
	}

	copied, _ := dst.Ledger(0x0042)
	if _, err := copied.Verify(pub); err != nil || copied.Count() != 5000 {
		t.Fatalf("the copy: %d entries, %v", copied.Count(), err)
	}

	// * pulling again changes nothing; new entries are fetched
	if n, err := dst.Pull(context.Background(), c, keys, 0x0001); err != nil || n != 0 {
		t.Fatalf("second pull: %d %v", n, err)
	}

	_ = l.Append(key, playsFor(10, 77), 5001)
	_ = l.SignHead(key, 5001)

	if n, err := dst.Pull(context.Background(), c, keys, 0x0001); err != nil || n != 10 {
		t.Fatalf("third pull: %d %v", n, err)
	}

	// * a server's own ledger is never replaced by a copy; a ledger whose key is not known is skipped
	if n, _ := dst.Pull(context.Background(), c, keys, 0x0042); n != 0 {
		t.Fatalf("pulled its own ledger: %d", n)
	}

	other, _ := ledger.OpenStore(t.TempDir())
	defer other.Close()

	if n, _ := other.Pull(context.Background(), c, func(uint16) (ed25519.PublicKey, bool) { return nil, false }, 0x0001); n != 0 {
		t.Fatalf("pulled a ledger it cannot check: %d", n)
	}

	// * a wrong key: nothing is stored
	wrong, _, _ := ed25519.GenerateKey(nil)
	third, _ := ledger.OpenStore(t.TempDir())
	defer third.Close()

	if n, err := third.Pull(context.Background(), c, func(uint16) (ed25519.PublicKey, bool) { return wrong, true }, 0x0001); err == nil || n != 0 {
		t.Fatalf("a ledger signed by another key was accepted: %d %v", n, err)
	}

	// * blobs are served by hash
	if b, err := c.Blob(context.Background(), blob); err != nil || len(b) != ledger.MiiSize+1 {
		t.Fatalf("blob: %d %v", len(b), err)
	}

	if _, err := c.Blob(context.Background(), ledger.Sum([]byte("never stored"))); err == nil {
		t.Fatal("a blob that is not there")
	}
}

// A server that nobody can connect to pushes its own ledger to a peer that accepts it.
func TestALedgerCanBePushed(t *testing.T) {
	pub, key, _ := ed25519.GenerateKey(nil)

	own, err := ledger.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer own.Close()

	l, _ := own.Ledger(0x0042)

	if err := l.Append(key, playsFor(5000, 77), 5000); err != nil {
		t.Fatal(err)
	}

	if err := l.SignHead(key, 5000); err != nil {
		t.Fatal(err)
	}

	recv, err := ledger.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer recv.Close()

	srv := httptest.NewServer(&Handler{Ledgers: recv, LedgerKey: func(id uint16) (ed25519.PublicKey, bool) { return pub, id == 0x0042 }})
	defer srv.Close()

	c := &ledger.Client{Base: srv.URL, HTTP: srv.Client()}

	if n, err := c.Push(context.Background(), l); err != nil || n != 5000 {
		t.Fatalf("push: %d %v", n, err)
	}

	copied, ok := recv.Existing(0x0042)
	if !ok {
		t.Fatal("nothing stored")
	}

	if n, err := copied.Verify(pub); err != nil || n != 5000 {
		t.Fatalf("the pushed copy: %d %v", n, err)
	}

	// * more entries later: only the new ones are sent
	_ = l.Append(key, playsFor(7, 77), 5001)
	_ = l.SignHead(key, 5001)

	if n, err := c.Push(context.Background(), l); err != nil || n != 7 {
		t.Fatalf("second push: %d %v", n, err)
	}

	// * nothing new: nothing sent
	if n, err := c.Push(context.Background(), l); err != nil || n != 0 {
		t.Fatalf("third push: %d %v", n, err)
	}

	// * a server the receiver has no key for, and a ledger signed with another key, are refused
	_, otherKey, _ := ed25519.GenerateKey(nil)

	forged, _ := ledger.OpenStore(t.TempDir())
	defer forged.Close()

	fl, _ := forged.Ledger(0x0042)
	_ = fl.Append(otherKey, playsFor(10, 77), 1)
	_ = fl.SignHead(otherKey, 1)

	empty, _ := ledger.OpenStore(t.TempDir())
	defer empty.Close()

	srv2 := httptest.NewServer(&Handler{Ledgers: empty, LedgerKey: func(id uint16) (ed25519.PublicKey, bool) { return pub, id == 0x0042 }})
	defer srv2.Close()

	if _, err := (&ledger.Client{Base: srv2.URL, HTTP: srv2.Client()}).Push(context.Background(), fl); err == nil {
		t.Fatal("a ledger signed by another key was accepted")
	}

	if _, ok := empty.Existing(0x0042); ok {
		if x, _ := empty.Ledger(0x0042); x.Count() != 0 {
			t.Fatal("something was stored from a forged ledger")
		}
	}

	srv3 := httptest.NewServer(&Handler{Ledgers: empty}) // pushes are not accepted
	defer srv3.Close()

	if _, err := (&ledger.Client{Base: srv3.URL, HTTP: srv3.Client()}).Push(context.Background(), l); err == nil {
		t.Fatal("a push was accepted by a server that does not take them")
	}
}
