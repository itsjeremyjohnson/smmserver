package ledger

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

const server = 0x43fb

func testKey() ed25519.PrivateKey {
	seed := make([]byte, 32)
	for i := range seed {
		seed[i] = byte(i + 1) // the seed of the TypeScript vectors (testdata/vectors.json, made by smmhub protocol/ledger.ts)
	}

	return ed25519.NewKeyFromSeed(seed)
}

func vectorEntries(t *testing.T) []Entry {
	t.Helper()

	mii := sha256.Sum256([]byte{1, 2, 3})
	id := uint64(server)<<32 + 1

	es := []Entry{
		{Action: ActionPlayer, Time: 1764115200, PNID: "ExamplePlayer", Hash: mii},
		{Action: ActionStar, Time: 1764115201, PNID: "a.b-c_d", DataID: 26297453},
		{Action: ActionUpload, Time: 1764115202, PNID: "ExamplePlayer", DataID: id, Hash: mii},
		{Action: ActionWithdraw, Time: 1764115203, PNID: "ExamplePlayer", DataID: id},
	}

	for i := 0; i < 296; i++ {
		clears := uint16(i % 2)
		es = append(es, Entry{Action: ActionPlay, Time: uint32(1764115204 + i), PNID: "ExamplePlayer", DataID: 26297453, Attempts: 3, Clears: clears, BestMs: uint32(clears) * 41200})
	}

	return es
}

type vectors struct {
	FirstFour  []string `json:"firstFour"`
	EntriesSha string   `json:"entriesSha"`
	Count      int      `json:"count"`
	Block0     string   `json:"block0"`
	Head       string   `json:"head"`
}

func loadVectors(t *testing.T) vectors {
	t.Helper()

	b, err := os.ReadFile("testdata/vectors.json")
	if err != nil {
		t.Fatal(err)
	}

	var v vectors
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}

	return v
}

// The files the TypeScript reference writes, byte for byte: entries, block record and head (Ed25519 is deterministic).
func TestMatchesTheTypeScriptReference(t *testing.T) {
	v := loadVectors(t)
	es := vectorEntries(t)

	for i, want := range v.FirstFour {
		b, err := EncodeEntry(es[i])
		if err != nil || hex.EncodeToString(b[:]) != want {
			t.Fatalf("entry %d: %x %v, want %s", i, b, err, want)
		}

		back, err := DecodeEntry(b[:])
		if err != nil || back != es[i] {
			t.Fatalf("entry %d does not round-trip: %+v %v", i, back, err)
		}
	}

	l, err := OpenLedger(t.TempDir(), server)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	if err := l.Append(testKey(), es, 1764200000); err != nil {
		t.Fatal(err)
	}

	if err := l.SignHead(testKey(), 1764200000); err != nil {
		t.Fatal(err)
	}

	all, _ := l.Entries(0, 4096)
	if sum := sha256.Sum256(all); hex.EncodeToString(sum[:]) != v.EntriesSha || l.Count() != int64(v.Count) {
		t.Fatalf("entries: sha %x, %d entries", sum, l.Count())
	}

	blocks, _ := l.Blocks(0, 10)
	if got := base64.StdEncoding.EncodeToString(blocks[:RecordSize]); got != v.Block0 || len(blocks) != RecordSize {
		t.Fatalf("block 0 differs from the reference:\n%s\n%s", got, v.Block0)
	}

	if got := base64.StdEncoding.EncodeToString(l.Head()); got != v.Head {
		t.Fatalf("head differs from the reference:\n%s\n%s", got, v.Head)
	}

	// * and the reference's records decode and verify with the same key
	pub := testKey().Public().(ed25519.PublicKey)
	if n, err := l.Verify(pub); err != nil || n != 300 {
		t.Fatalf("verify: %d %v", n, err)
	}
}

func TestBadEntriesAreRefused(t *testing.T) {
	good := Entry{Action: ActionPlay, Time: 1, PNID: "ExamplePlayer", DataID: 5, Attempts: 3, Clears: 1, BestMs: 10}

	for name, e := range map[string]Entry{
		"space in a PNID":      {Action: ActionPlay, PNID: "has space", DataID: 5},
		"17-character PNID":    {Action: ActionPlay, PNID: "xxxxxxxxxxxxxxxxx", DataID: 5},
		"data ID too big":      {Action: ActionPlay, PNID: "ExamplePlayer", DataID: 1 << 48},
		"time without a clear": {Action: ActionPlay, PNID: "ExamplePlayer", DataID: 5, BestMs: 5},
		"no level":             {Action: ActionStar, PNID: "ExamplePlayer"},
	} {
		if _, err := EncodeEntry(e); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}

	b, _ := EncodeEntry(good)
	b[40] = 1 // padding

	if _, err := DecodeEntry(b[:]); err == nil {
		t.Error("a play with data in its padding was accepted")
	}

	// * an action or version this code does not know is kept as it is
	var raw [EntrySize]byte

	raw[0], raw[1], raw[4+3] = 99, 1, 7

	e, err := DecodeEntry(raw[:])
	if err != nil || e.Known() || e.Time != 7 {
		t.Fatalf("unknown action: %+v %v", e, err)
	}

	if back, _ := EncodeEntry(e); back != raw {
		t.Error("an unknown entry did not survive a round trip")
	}

	for _, ok := range []string{"abcdef", "Example.Player", "a_b-c.d", "Player123"} {
		if !IsValidPNID(ok) {
			t.Errorf("%q should be valid", ok)
		}
	}

	for _, bad := range []string{"abcde", "_abcdef", "abcdef.", "ab..cd", "ab_-cd", "émile1", ""} {
		if IsValidPNID(bad) {
			t.Errorf("%q should be invalid", bad)
		}
	}
}

// A copy of a ledger is built in pieces from what another server sends, and ends identical to the original.
func TestACopyGrowsInPiecesAndVerifies(t *testing.T) {
	key, pub := testKey(), testKey().Public().(ed25519.PublicKey)

	src, err := OpenLedger(t.TempDir(), server)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()

	dst, err := OpenLedger(t.TempDir(), server)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()

	es := vectorEntries(t)

	for _, upTo := range []int{100, 256, 257, 300} {
		from := int(src.Count())

		if err := src.Append(key, es[from:upTo], 1764200000); err != nil {
			t.Fatal(err)
		}

		if err := src.SignHead(key, 1764200000+uint32(upTo)); err != nil {
			t.Fatal(err)
		}

		// * what the copy asks for: entries from its own count, the block records it lacks, the head
		n := dst.Count()
		entries, _ := src.Entries(n, 4096)
		blocks, _ := src.Blocks(dst.nblocks, 1024)

		if err := dst.Extend(pub, n, entries, blocks, src.Head()); err != nil {
			t.Fatalf("up to %d: %v", upTo, err)
		}

		if dst.Count() != int64(upTo) {
			t.Fatalf("up to %d: the copy has %d", upTo, dst.Count())
		}

		if n, err := dst.Verify(pub); err != nil || n != int64(upTo) {
			t.Fatalf("up to %d: verify %d %v", upTo, n, err)
		}
	}

	a, _ := src.Entries(0, 4096)
	b, _ := dst.Entries(0, 4096)

	if !bytes.Equal(a, b) || !bytes.Equal(src.Head(), dst.Head()) {
		t.Fatal("the copy is not the original")
	}

	// * it survives being opened again
	dir := dst.dir
	_ = dst.Close()

	again, err := OpenLedger(dir, server)
	if err != nil || again.Count() != 300 || again.SignedCount() != 300 {
		t.Fatalf("reopened: %v", err)
	}

	defer again.Close()

	if _, err := again.Verify(pub); err != nil {
		t.Fatal(err)
	}
}

func TestTamperingWithACopyIsCaught(t *testing.T) {
	key, pub := testKey(), testKey().Public().(ed25519.PublicKey)

	src, _ := OpenLedger(t.TempDir(), server)
	defer src.Close()

	if err := src.Append(key, vectorEntries(t), 1764200000); err != nil {
		t.Fatal(err)
	}

	if err := src.SignHead(key, 1764200000); err != nil {
		t.Fatal(err)
	}

	entries, _ := src.Entries(0, 4096)
	blocks, _ := src.Blocks(0, 1024)
	head := src.Head()

	fresh := func() *Ledger {
		l, err := OpenLedger(t.TempDir(), server)
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() { l.Close() })

		return l
	}

	flip := func(b []byte, i int) []byte {
		c := append([]byte(nil), b...)
		c[i] ^= 1

		return c
	}

	other, _, _ := ed25519.GenerateKey(nil)

	for name, run := range map[string]func() error{
		"an entry changed in a full block":     func() error { return fresh().Extend(pub, 0, flip(entries, 33), blocks, head) },
		"an entry changed in the open block":   func() error { return fresh().Extend(pub, 0, flip(entries, 256*EntrySize+33), blocks, head) },
		"the last entry removed":               func() error { return fresh().Extend(pub, 0, entries[:len(entries)-EntrySize], blocks, head) },
		"a block record changed":               func() error { return fresh().Extend(pub, 0, entries, flip(blocks, 40), head) },
		"the wrong key":                        func() error { return fresh().Extend(other, 0, entries, blocks, head) },
		"entries that do not start at the end": func() error { return fresh().Extend(pub, 5, entries, blocks, head) },
		"a missing block record":               func() error { return fresh().Extend(pub, 0, entries, nil, head) },
	} {
		if err := run(); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}

	// * a chain that does not continue what the copy holds is a fork
	l := fresh()

	if err := l.Extend(pub, 0, entries[:256*EntrySize], blocks[:RecordSize], func() []byte {
		// * a head for the first 256 entries
		h := Record{Kind: KindHead, Server: server, Count: 256, SignedAt: 1, Entries: Sum(nil), PrevBlock: Sum(blocks[:RecordSize])}.Sign(key)
		return h[:]
	}()); err != nil {
		t.Fatal(err)
	}

	forged, _ := OpenLedger(t.TempDir(), server)
	defer forged.Close()

	other2 := append([]Entry(nil), vectorEntries(t)...)
	other2[10].Attempts = 99

	if err := forged.Append(key, other2, 1764200000); err != nil {
		t.Fatal(err)
	}

	_ = forged.SignHead(key, 1764200000)

	e2, _ := forged.Entries(256, 4096)
	b2, _ := forged.Blocks(1, 1024)

	if err := l.Extend(pub, 256, e2, b2[:0], forged.Head()); !errors.Is(err, ErrFork) {
		t.Errorf("a rewritten history was accepted: %v", err)
	}
}

func TestOwnLedgerClampsTimesAndKeepsUnsignedEntriesBack(t *testing.T) {
	key := testKey()

	l, _ := OpenLedger(t.TempDir(), server)
	defer l.Close()

	es := []Entry{
		{Action: ActionStar, Time: 100, PNID: "ExamplePlayer", DataID: 5},
		{Action: ActionStar, Time: 50, PNID: "ExamplePlayer", DataID: 6}, // the clock stepped back
	}

	if err := l.Append(key, es, 100); err != nil {
		t.Fatal(err)
	}

	if got, _ := l.Entries(0, 10); got != nil {
		t.Fatal("entries were handed out before a head was signed")
	}

	if err := l.SignHead(key, 100); err != nil {
		t.Fatal(err)
	}

	got, _ := l.Entries(0, 10)

	second, _ := DecodeEntry(got[EntrySize:])
	if second.Time != 100 {
		t.Fatalf("time %d, want 100", second.Time)
	}

	if _, err := l.Verify(key.Public().(ed25519.PublicKey)); err != nil {
		t.Fatal(err)
	}
}

func TestBlobsAreKeptByTheirHash(t *testing.T) {
	s, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	mii := bytes.Repeat([]byte{7}, MiiSize)

	sum, err := s.PutBlob(mii)
	if err != nil {
		t.Fatal(err)
	}

	if got, ok := s.Blob(sum); !ok || !bytes.Equal(got, mii) {
		t.Fatal("blob not found")
	}

	if _, ok := s.Blob(Sum([]byte("nothing"))); ok {
		t.Fatal("a blob that was never stored")
	}

	if _, err := s.PutBlob(make([]byte, 1000)); err == nil {
		t.Fatal("a big blob was accepted")
	}

	// * a file that does not match its name is not believed
	if err := os.WriteFile(filepath.Join(s.dir, "blobs", hex.EncodeToString(sum[:])), []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, ok := s.Blob(sum); ok {
		t.Fatal("a changed blob was believed")
	}

	if _, err := s.Ledger(0); err == nil {
		t.Fatal("server 0000 has no ledger")
	}

	if _, err := s.Ledger(0x0102); err != nil {
		t.Fatal(err)
	}

	if got := s.Servers(); len(got) != 1 || got[0] != 0x0102 {
		t.Fatalf("servers %v", got)
	}
}
