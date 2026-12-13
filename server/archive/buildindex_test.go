package archive

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"testing"

	"github.com/PretendoNetwork/super-mario-maker/index"
	"github.com/PretendoNetwork/super-mario-maker/upstream"
)

func TestIndexBuiltFromTheArchiveFilesDescribesEveryPlayedLevel(t *testing.T) {
	dir := t.TempDir()

	makeArchive(t, dir, "a.7z", map[string][]byte{
		"course-100.bin": bytes.Repeat([]byte{1}, 300), "course-100-metadata.json": meta("easy", 7, 90, 100),
		"course-200.bin": bytes.Repeat([]byte{2}, 400), "course-200-metadata.json": meta("hard", 8, 1, 100),
		"course-300.bin": bytes.Repeat([]byte{3}, 400), "course-300-metadata.json": meta("unplayed", 8, 0, 0),
	})

	st, err := Open(filepath.Join(t.TempDir(), FileName), "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := st.Scan(context.Background(), dir, Options{}); err != nil {
		t.Fatal(err)
	}

	if n, err := st.MissingDetails(); err != nil || n != 0 {
		t.Fatalf("missing details: %d %v", n, err)
	}

	path := filepath.Join(t.TempDir(), "index.sqlite")

	stats, err := st.BuildIndex(path, nil)
	if err != nil || stats.Added != 2 || stats.Total != 2 {
		t.Fatalf("build: %+v %v", stats, err)
	}

	if st.IndexBuiltAt().IsZero() {
		t.Fatal("the build was not remembered")
	}

	x, err := index.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer x.Close()

	l, err := x.ByID(200)
	if err != nil || l == nil || l.Name != "hard" || l.Creator != 8 || l.Clears != 1 || l.Attempts != 100 || l.Stars != 2 || l.Upload.Year() != 2016 {
		t.Fatalf("level 200 in the index: %+v %v", l, err)
	}

	// * the file of a level the index describes is read from the archive: its stand-in address carries the level's number
	src := &Source{Store: st, Inner: &stub{}}

	u := l.Upstream()

	b, err := src.FetchBin(context.Background(), u.URL)
	if err != nil || !bytes.Equal(b, bytes.Repeat([]byte{2}, 400)) {
		t.Fatalf("bin from the stand-in address %q: %d bytes, %v", u.URL, len(b), err)
	}

	var _ upstream.Level = u
}

func TestIDsAfterPagesThroughTheLevelsTheArchivesHold(t *testing.T) {
	dir := t.TempDir()

	makeArchive(t, dir, "a.7z", map[string][]byte{
		"course-30.bin": []byte("c"), "course-10.bin": []byte("a"), "course-20.bin": []byte("b"), "course-40.bin": []byte("d"),
	})

	st, err := Open(filepath.Join(t.TempDir(), FileName), "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := st.Scan(context.Background(), dir, Options{}); err != nil {
		t.Fatal(err)
	}

	var got []int64

	for after := int64(0); ; {
		ids, err := st.IDsAfter(after, 3)
		if err != nil {
			t.Fatal(err)
		}

		if len(ids) == 0 {
			break
		}

		got, after = append(got, ids...), ids[len(ids)-1]
	}

	if len(got) != 4 || got[0] != 10 || got[1] != 20 || got[2] != 30 || got[3] != 40 {
		t.Fatalf("got %v", got)
	}
}

func TestTheStoreAnswersWhatASeedAnswers(t *testing.T) {
	dir := t.TempDir()

	makeArchive(t, dir, "a.7z", map[string][]byte{
		"course-100.bin": bytes.Repeat([]byte{1}, 300), "course-100-metadata.json": meta("easy", 7, 90, 100),
		"course-200.bin": bytes.Repeat([]byte{2}, 400), "course-200-metadata.json": meta("hard", 7, 1, 100),
		"course-300.bin": bytes.Repeat([]byte{3}, 400), "course-300-metadata.json": meta("other", 8, 40, 100),
	})

	st, err := Open(filepath.Join(t.TempDir(), FileName), "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := st.Scan(context.Background(), dir, Options{}); err != nil {
		t.Fatal(err)
	}

	if _, _, err := st.SeedNth(0); err != ErrNoRank {
		t.Fatalf("before ranking: %v", err)
	}

	if _, err := st.BuildRank(); err != nil {
		t.Fatal(err)
	}

	if n, first, last, err := st.Span(); err != nil || n != 3 || first != 100 || last != 300 {
		t.Fatalf("span: %d %d %d %v", n, first, last, err)
	}

	rec, ok := st.SeedRecord(200)
	if !ok {
		t.Fatal("no record")
	}

	lvl, err := upstream.ParseRecord(rec)
	if err != nil || lvl.LevelID != 200 || lvl.Name != "hard" || lvl.SHA256 == "" {
		t.Fatalf("record %s: %+v %v", rec, lvl, err)
	}

	// * the hash is the level file's, and is kept
	sum := sha256.Sum256(bytes.Repeat([]byte{2}, 400))
	if again, _ := st.SHA(200); again != hex.EncodeToString(sum[:]) || lvl.SHA256 != again {
		t.Fatalf("sha %q, record has %q", again, lvl.SHA256)
	}

	if rec, found, err := st.SeedInRange(0, 0.05, 1); err != nil || !found || !bytes.Contains(rec, []byte(`"levelid":200`)) {
		t.Fatalf("in range: %s %v %v", rec, found, err)
	}

	if _, found, _ := st.SeedInRange(0.95, 0, 1); found {
		t.Fatal("nothing is that easy")
	}

	if rec, found, err := st.SeedNth(1); err != nil || !found || len(rec) == 0 {
		t.Fatalf("nth: %v %v", found, err)
	}

	if total, recs, err := st.SeedMaker(7); err != nil || total != 2 || len(recs) != 2 {
		t.Fatalf("maker: %d %d %v", total, len(recs), err)
	}
}
