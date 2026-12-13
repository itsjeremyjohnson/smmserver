package archive

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/PretendoNetwork/super-mario-maker/upstream"
)

func collectedRecord(id int64, name string, clears, attempts int, bin []byte) []byte {
	sum := sha256.Sum256(bin)

	return []byte(fmt.Sprintf(`{"url":"https://x/%d","name":%q,"creator":"Maker","levelid":%d,"creatorid":1000000042,"clears":%d,"failures":0,"total_attempts":%d,"uploadTime":"2016-01-02T03:04:05Z","stars":3,"sha256":"%s"}`,
		id, name, id, clears, attempts, hex.EncodeToString(sum[:])))
}

func TestPacksAreStartedWhenFull(t *testing.T) {
	old := PackSize
	PackSize = 100

	defer func() { PackSize = old }()

	dir := t.TempDir()

	s, err := Open(filepath.Join(dir, FileName), "")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	for id := int64(1); id <= 6; id++ {
		bin := []byte(fmt.Sprintf("level file number %d with some padding to fill a pack", id))
		if err := s.AddCollected(id, collectedRecord(id, "L", 1, 2, bin), bin); err != nil {
			t.Fatal(err)
		}
	}

	files, _ := filepath.Glob(filepath.Join(dir, "collected", "collected-*.pack"))
	if len(files) < 3 {
		t.Fatalf("%d pack files, want several", len(files))
	}

	for id := int64(1); id <= 6; id++ {
		if b, ok := s.Bin(id); !ok || string(b) != fmt.Sprintf("level file number %d with some padding to fill a pack", id) {
			t.Fatalf("level %d: %q %v", id, b, ok)
		}
	}
}

func TestCollectedLevelsAreServedLikeArchivedOnes(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), FileName), "")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	bin1, bin2 := []byte("first level file"), []byte("second level file!")

	if err := s.AddCollected(100, collectedRecord(100, "One", 5, 20, bin1), bin1); err != nil {
		t.Fatal(err)
	}

	if err := s.AddCollected(200, collectedRecord(200, "Two", 1, 10, bin2), bin2); err != nil {
		t.Fatal(err)
	}

	// * held again: nothing changes
	if err := s.AddCollected(100, collectedRecord(100, "One", 5, 20, bin1), bin1); err != nil {
		t.Fatal(err)
	}

	if n, withMeta, _ := s.Count(); n != 2 || withMeta != 2 {
		t.Fatalf("count %d %d", n, withMeta)
	}

	if b, ok := s.Bin(200); !ok || string(b) != string(bin2) {
		t.Fatalf("bin %q %v", b, ok)
	}

	rec, ok := s.SeedRecord(100)
	if !ok {
		t.Fatal("no record")
	}

	lvl, err := parseForTest(rec)
	if err != nil || lvl.Name != "One" || lvl.Clears != 5 || lvl.TotalAttempts != 20 {
		t.Fatalf("record %s: %+v %v", rec, lvl, err)
	}

	if n, err := s.BuildRank(); err != nil || n != 2 {
		t.Fatalf("rank %d %v", n, err)
	}

	if ids, _ := s.IDsAfter(100, 10); len(ids) != 1 || ids[0] != 200 {
		t.Fatalf("ids after 100: %v", ids)
	}

	// * a record that is not for the file, or for another ID, is refused
	if err := s.AddCollected(300, collectedRecord(300, "Bad", 1, 1, bin1), bin2); err == nil {
		t.Fatal("a file that does not match the record's hash was added")
	}

	if err := s.AddCollected(301, collectedRecord(300, "Bad", 1, 1, bin1), bin1); err == nil {
		t.Fatal("a record for another level was added")
	}

	if s.Has(300) || s.Has(301) {
		t.Fatal("a refused level is held")
	}
}

func parseForTest(rec []byte) (*upstream.Level, error) { return upstream.ParseRecord(rec) }
