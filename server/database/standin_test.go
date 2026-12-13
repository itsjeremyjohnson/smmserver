package database_test

import (
	"path/filepath"
	"testing"

	"github.com/PretendoNetwork/super-mario-maker/database"
)

func TestOwnerPID(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "catalog.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	a, err := database.OwnerPID(db, "Maker.One")
	if err != nil || a != database.StandInFirst {
		t.Fatalf("first stand-in: %d %v", a, err)
	}

	b, _ := database.OwnerPID(db, "Maker.Two")
	if b != a+1 {
		t.Fatalf("second stand-in: %d", b)
	}

	// * the same name (in any case) gets the same number
	if again, _ := database.OwnerPID(db, "maker.ONE"); again != a {
		t.Fatalf("same player, new number: %d", again)
	}

	// * a player with an account here is their real PID
	if _, err := db.Exec(`INSERT INTO datastore.accounts (nnid, pid) VALUES ('Local.Player', 1500000000)`); err != nil {
		t.Fatal(err)
	}

	if pid, _ := database.OwnerPID(db, "local.player"); pid != 1500000000 {
		t.Fatalf("local player: %d", pid)
	}
}
