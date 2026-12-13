package ledger

import (
	"crypto/ed25519"
	"testing"
	"time"
)

func newRecorder(t *testing.T, now *time.Time) *Recorder {
	t.Helper()

	l, err := OpenLedger(t.TempDir(), 0x0042)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { l.Close() })

	_, key, _ := ed25519.GenerateKey(nil)

	return &Recorder{Ledger: l, Key: key, Now: func() time.Time { return *now }, Idle: time.Minute}
}

func entriesOf(t *testing.T, l *Ledger) []Entry {
	t.Helper()

	var out []Entry

	if err := l.Read(0, func(_ int64, e Entry) error { out = append(out, e); return nil }); err != nil {
		t.Fatal(err)
	}

	return out
}

func TestASessionIsOneEntry(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	r := newRecorder(t, &now)

	r.Player("Alice.One", [32]byte{1})
	r.Player("alice.one", [32]byte{1}) // the same player and Mii: once

	r.Attempts("Alice.One", 100, 3, 0)
	r.Attempts("Alice.One", 100, 1, 1)
	r.ClearTime("Alice.One", 100, 41200)
	r.ClearTime("Alice.One", 100, 39000)
	r.Star("Alice.One", 100)
	r.Attempts("BobBobBob", 100, 2, 0)

	// * nothing is quiet yet: only the player and the star are written
	if n, err := r.Flush(false); err != nil || n != 2 {
		t.Fatalf("first flush: %d %v", n, err)
	}

	now = now.Add(90 * time.Second)

	if n, err := r.Flush(false); err != nil || n != 2 {
		t.Fatalf("second flush: %d %v", n, err)
	}

	got := entriesOf(t, r.Ledger)

	var plays []Entry

	for _, e := range got {
		if e.Action == ActionPlay {
			plays = append(plays, e)
		}
	}

	if len(plays) != 2 {
		t.Fatalf("%d plays: %+v", len(plays), got)
	}

	for _, p := range plays {
		switch p.PNID {
		case "Alice.One":
			if p.Attempts != 4 || p.Clears != 1 || p.BestMs != 39000 {
				t.Errorf("alice: %+v", p)
			}
		case "BobBobBob":
			if p.Attempts != 2 || p.Clears != 0 || p.BestMs != 0 {
				t.Errorf("bob: %+v", p)
			}
		default:
			t.Errorf("unexpected play: %+v", p)
		}
	}

	if r.Ledger.SignedCount() != int64(len(got)) {
		t.Fatalf("the head covers %d of %d entries", r.Ledger.SignedCount(), len(got))
	}

	// * after a restart the players already written are not written again, and the Mii changing is
	r2 := &Recorder{Ledger: r.Ledger, Key: r.Key, Now: r.Now}
	r2.Player("Alice.One", [32]byte{1})
	r2.Player("Alice.One", [32]byte{9})

	if n, _ := r2.Flush(true); n != 1 {
		t.Fatalf("after a restart %d entries, want 1 (the new Mii)", n)
	}
}

func TestRecorderIgnoresWhatCannotBeRecorded(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	r := newRecorder(t, &now)

	r.Attempts("has space", 100, 1, 0) // not a PNID
	r.Attempts("Alice.One", 0, 1, 0)   // no level
	r.Attempts("Alice.One", 100, 0, 0) // nothing happened
	r.Star("Alice.One", 0)
	r.Upload("Alice.One", 100, [32]byte{}) // not in this server's ID range
	r.Withdraw("Alice.One", 100)

	if n, err := r.Flush(true); err != nil || n != 0 {
		t.Fatalf("flush wrote %d (%v)", n, err)
	}

	// * a clear time with no counted clear still counts as a clear
	r.ClearTime("Alice.One", 100, 50000)

	if n, _ := r.Flush(true); n != 1 {
		t.Fatalf("flush wrote %d", n)
	}

	e := entriesOf(t, r.Ledger)[0]
	if e.Clears != 1 || e.BestMs != 50000 {
		t.Fatalf("%+v", e)
	}

	// * uploads and withdrawals of this server's own levels are written
	id := uint64(0x0042)<<32 + 5
	r.Upload("Alice.One", id, Sum([]byte("blob")))
	r.Withdraw("Alice.One", id)

	if n, _ := r.Flush(true); n != 2 {
		t.Fatalf("flush wrote %d", n)
	}
}

func TestLongSessionsAreSplit(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	r := newRecorder(t, &now)

	r.Attempts("Alice.One", 100, 70000, 3)
	r.ClearTime("Alice.One", 100, 40000)

	if n, _ := r.Flush(true); n != 2 {
		t.Fatalf("flush wrote %d, want 2", n)
	}

	var attempts, clears int64

	for _, e := range entriesOf(t, r.Ledger) {
		attempts += int64(e.Attempts)
		clears += int64(e.Clears)
	}

	if attempts != 70000 || clears != 3 {
		t.Fatalf("attempts %d clears %d", attempts, clears)
	}
}
