package ledger

import (
	"crypto/ed25519"
	"path/filepath"
	"testing"
)

func writeLedger(t *testing.T, st *Store, id uint16, es ...Entry) {
	t.Helper()

	_, key, _ := ed25519.GenerateKey(nil)

	l, err := st.Ledger(id)
	if err != nil {
		t.Fatal(err)
	}

	if err := l.Append(key, es, 1); err != nil {
		t.Fatal(err)
	}
}

func play(pnid string, level uint64, tm uint32, attempts, clears uint16, ms uint32) Entry {
	return Entry{Action: ActionPlay, Time: tm, PNID: pnid, DataID: level, Attempts: attempts, Clears: clears, BestMs: ms}
}

func open(t *testing.T) (*Store, *Fold) {
	t.Helper()

	st, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	f, err := OpenFold(filepath.Join(t.TempDir(), "net.sqlite"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { f.Close(); st.Close() })

	return st, f
}

func level(t *testing.T, f *Fold, id int64) LevelTotals {
	t.Helper()

	l, ok, err := f.Level(id)
	if err != nil || !ok {
		t.Fatalf("level %d: %v %v", id, ok, err)
	}

	return l
}

func TestTotalsFromLedgers(t *testing.T) {
	st, f := open(t)

	writeLedger(t, st, 0x0001,
		play("Alice.One", 100, 10, 3, 1, 41000),
		play("Alice.One", 100, 20, 2, 0, 0),
		Entry{Action: ActionStar, Time: 21, PNID: "Alice.One", DataID: 100},
		Entry{Action: ActionStar, Time: 22, PNID: "Alice.One", DataID: 100}, // the same player stars once
	)
	writeLedger(t, st, 0x0002,
		play("BobBobBob", 100, 5, 1, 1, 39000),
		Entry{Action: ActionStar, Time: 6, PNID: "alice.one", DataID: 100}, // case does not make another player
		Entry{Action: ActionStar, Time: 7, PNID: "BobBobBob", DataID: 100},
		play("BobBobBob", 100, 8, 4, 1, 39000), // same time as his record: the earlier entry keeps it
	)

	if n, err := f.Apply(st, FoldOptions{}); err != nil || n != 8 {
		t.Fatalf("apply: %d %v", n, err)
	}

	l := level(t, f, 100)
	if l.Attempts != 10 || l.Clears != 3 || l.Stars != 2 {
		t.Fatalf("totals %+v", l)
	}

	if l.RecordMs != 39000 || l.RecordPNID != "BobBobBob" || l.RecordTime != 5 || l.RecordServer != 2 {
		t.Fatalf("record %+v", l)
	}

	if l.FirstClearPNID != "BobBobBob" || l.FirstClearTime != 5 {
		t.Fatalf("first clear %+v", l)
	}

	// * applying again reads nothing; new entries are folded on top
	if n, _ := f.Apply(st, FoldOptions{}); n != 0 {
		t.Fatalf("second apply read %d", n)
	}

	writeLedger(t, st, 0x0001, play("Alice.One", 100, 30, 1, 1, 38000))

	if n, _ := f.Apply(st, FoldOptions{}); n != 1 {
		t.Fatalf("third apply read %d", n)
	}

	if l := level(t, f, 100); l.Attempts != 11 || l.RecordMs != 38000 || l.RecordPNID != "Alice.One" {
		t.Fatalf("after a new record: %+v", l)
	}
}

// The order in which ledgers arrive does not change the result.
func TestFoldIsTheSameInAnyOrder(t *testing.T) {
	a := []Entry{play("Alice.One", 100, 10, 3, 1, 41000), {Action: ActionStar, Time: 11, PNID: "Alice.One", DataID: 100}, {Action: ActionPlayer, Time: 12, PNID: "Alice.One"}}
	b := []Entry{play("BobBobBob", 100, 10, 1, 1, 41000), {Action: ActionStar, Time: 11, PNID: "alice.one", DataID: 100}, {Action: ActionPlayer, Time: 12, PNID: "AliceOne.X"}}

	run := func(order []uint16) (LevelTotals, Player) {
		st, f := open(t)

		for _, id := range order {
			es := a
			if id == 2 {
				es = b
			}

			writeLedger(t, st, id, es...)

			if _, err := f.Apply(st, FoldOptions{}); err != nil { // fold as each ledger arrives
				t.Fatal(err)
			}
		}

		p, _, _ := f.Player("alice.one")

		return level(t, f, 100), p
	}

	l1, _ := run([]uint16{1, 2})
	l2, _ := run([]uint16{2, 1})

	if l1 != l2 {
		t.Fatalf("different results:\n%+v\n%+v", l1, l2)
	}

	// * a tie of record time and entry time goes to the lower server ID
	if l1.RecordServer != 1 || l1.RecordPNID != "Alice.One" || l1.FirstClearServer != 1 {
		t.Fatalf("tie-break: %+v", l1)
	}

	if l1.Stars != 1 {
		t.Fatalf("stars %d", l1.Stars)
	}
}

func TestPlayersUploadsAndWithdrawals(t *testing.T) {
	st, f := open(t)

	oldMii, newMii := Sum([]byte("old")), Sum([]byte("new"))
	id := uint64(7)<<32 + 1

	writeLedger(t, st, 7,
		Entry{Action: ActionPlayer, Time: 10, PNID: "Alice.One", Hash: oldMii},
		Entry{Action: ActionUpload, Time: 11, PNID: "Alice.One", DataID: id, Hash: Sum([]byte("blob"))},
		Entry{Action: ActionUpload, Time: 12, PNID: "Alice.One", DataID: uint64(8)<<32 + 1}, // another server's range: not valid here
		Entry{Action: ActionPlayer, Time: 20, PNID: "Alice.One", Hash: newMii},
	)
	writeLedger(t, st, 8, Entry{Action: ActionWithdraw, Time: 30, PNID: "Alice.One", DataID: id}) // not the writer's level: ignored

	if _, err := f.Apply(st, FoldOptions{}); err != nil {
		t.Fatal(err)
	}

	if p, ok, _ := f.Player("ALICE.one"); !ok || p.Mii != newMii || p.PNID != "Alice.One" {
		t.Fatalf("player %+v %v", p, ok)
	}

	if u, ok, _ := f.Upload(int64(id)); !ok || u.Withdrawn || u.PNID != "Alice.One" || u.Server != 7 {
		t.Fatalf("upload %+v %v", u, ok)
	}

	if _, ok, _ := f.Upload(int64(uint64(8)<<32 + 1)); ok {
		t.Fatal("an upload outside the writer's ID range was folded")
	}

	writeLedger(t, st, 7, Entry{Action: ActionWithdraw, Time: 40, PNID: "Alice.One", DataID: id})

	if _, err := f.Apply(st, FoldOptions{}); err != nil {
		t.Fatal(err)
	}

	if u, _, _ := f.Upload(int64(id)); !u.Withdrawn {
		t.Fatal("the withdrawal did not count")
	}

	if list, _ := f.Uploads(10, 0); len(list) != 0 {
		t.Fatalf("a withdrawn level is listed: %+v", list)
	}
}

func TestBansAreARecount(t *testing.T) {
	st, f := open(t)

	writeLedger(t, st, 1, play("Alice.One", 100, 10, 3, 1, 41000))
	writeLedger(t, st, 2, play("BobBobBob", 100, 10, 5, 1, 30000), Entry{Action: ActionStar, Time: 11, PNID: "BobBobBob", DataID: 100})
	writeLedger(t, st, 3, play("Alice.One", 100, 12, 7, 0, 0))

	if _, err := f.Apply(st, FoldOptions{}); err != nil {
		t.Fatal(err)
	}

	if l := level(t, f, 100); l.Attempts != 15 || l.RecordPNID != "BobBobBob" {
		t.Fatalf("before the ban: %+v", l)
	}

	// * server 2 is banned
	opt := FoldOptions{BannedServer: func(s uint16) bool { return s == 2 }}
	if err := f.Rebuild(st, opt); err != nil {
		t.Fatal(err)
	}

	if l := level(t, f, 100); l.Attempts != 10 || l.Stars != 0 || l.RecordPNID != "Alice.One" {
		t.Fatalf("after banning server 2: %+v", l)
	}

	// * a player is banned
	opt = FoldOptions{BannedPlayer: func(k string) bool { return k == "alice.one" }}
	if err := f.Rebuild(st, opt); err != nil {
		t.Fatal(err)
	}

	if l := level(t, f, 100); l.Attempts != 5 || l.RecordPNID != "BobBobBob" || l.Stars != 1 {
		t.Fatalf("after banning a player: %+v", l)
	}
}
