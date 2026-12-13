package uploadsync

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"

	"github.com/PretendoNetwork/super-mario-maker/database"
	"github.com/PretendoNetwork/super-mario-maker/ledger"
)

func TestUploadsOfOtherServersBecomeLevels(t *testing.T) {
	bin, err := os.ReadFile("../levelimport/testdata/sample.bin")
	if err != nil {
		t.Skip("no sample level file")
	}

	db, err := database.Open(filepath.Join(t.TempDir(), "catalog.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	st, err := ledger.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	fold, err := ledger.OpenFold(filepath.Join(t.TempDir(), "net.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer fold.Close()

	mii := append([]byte("BPFC"), make([]byte, ledger.MiiSize-4)...)
	miiSum, _ := st.PutBlob(mii)

	up := ledger.UploadBlob{FileSize: uint32(len(bin)), FileSHA256: sha256.Sum256(bin), Name: "Remote Castle"}
	blobSum, _ := st.PutBlob(up.Encode())

	id := uint64(7)<<32 + 5
	own := uint64(1)<<32 + 9

	_, key, _ := ed25519.GenerateKey(nil)
	l7, _ := st.Ledger(7)

	if err := l7.Append(key, []ledger.Entry{
		{Action: ledger.ActionPlayer, Time: 10, PNID: "Remote.Maker", Hash: miiSum},
		{Action: ledger.ActionUpload, Time: 11, PNID: "Remote.Maker", DataID: id, Hash: blobSum},
	}, 12); err != nil {
		t.Fatal(err)
	}

	l1, _ := st.Ledger(1)
	_ = l1.Append(key, []ledger.Entry{{Action: ledger.ActionUpload, Time: 11, PNID: "Home.Maker", DataID: own, Hash: blobSum}}, 12)

	if _, err := fold.Apply(st, ledger.FoldOptions{}); err != nil {
		t.Fatal(err)
	}

	asked := 0
	file := bin

	cfg := Config{DB: db, Store: st, Fold: fold, Own: 1, CoursesDir: t.TempDir(),
		Fetch: func(_ context.Context, level int64, uploader uint16) ([]byte, error) {
			asked++

			if level != int64(id) || uploader != 7 {
				t.Errorf("asked for %d from %04X", level, uploader)
			}

			return file, nil
		}}

	// * a file that is not the one the upload blob names is not imported
	file = append([]byte(nil), bin...)
	file[len(file)-1] ^= 1

	if n, _, err := Run(context.Background(), cfg); err != nil || n != 0 {
		t.Fatalf("a wrong file was imported: %d %v", n, err)
	}

	file = bin

	if n, _, err := Run(context.Background(), cfg); err != nil || n != 1 {
		t.Fatalf("run: %d %v", n, err)
	}

	var owner int64
	var name string

	if err := db.QueryRow(`SELECT owner, name FROM datastore.objects WHERE data_id = $1`, id).Scan(&owner, &name); err != nil {
		t.Fatal(err)
	}

	if owner != database.StandInFirst || name != "Remote Castle" {
		t.Fatalf("owner %d, name %q", owner, name)
	}

	// * its creator got a profile (with the Mii) under the stand-in number
	var profiles int
	if err := db.QueryRow(`SELECT COUNT(*) FROM datastore.objects WHERE owner = $1 AND data_type = 1`, owner).Scan(&profiles); err != nil || profiles != 1 {
		t.Fatalf("profiles: %d %v", profiles, err)
	}

	// * the server's own upload is not imported, and a level already held is not fetched again
	before := asked

	if n, _, _ := Run(context.Background(), cfg); n != 0 || asked != before {
		t.Fatalf("second run imported %d, asked %d times more", n, asked-before)
	}

	// * withdrawn: hidden
	if err := l7.Append(key, []ledger.Entry{{Action: ledger.ActionWithdraw, Time: 20, PNID: "Remote.Maker", DataID: id}}, 21); err != nil {
		t.Fatal(err)
	}

	if _, err := fold.Apply(st, ledger.FoldOptions{}); err != nil {
		t.Fatal(err)
	}

	if _, hidden, err := Run(context.Background(), cfg); err != nil || hidden != 1 {
		t.Fatalf("hidden %d %v", hidden, err)
	}

	var deleted bool
	if err := db.QueryRow(`SELECT deleted FROM datastore.objects WHERE data_id = $1`, id).Scan(&deleted); err != nil || !deleted {
		t.Fatalf("deleted %v %v", deleted, err)
	}

}
