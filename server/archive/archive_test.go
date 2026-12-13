package archive

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/PretendoNetwork/super-mario-maker/upstream"
)

func meta(name string, creator, clears, attempts int64) []byte {
	return []byte(fmt.Sprintf(`{"course_name":%q,"creator_pid":%d,"clears":%d,"total_attempts":%d,"failures":3,"stars":2,"upload_time":%d,
		"world_record":{"time_milliseconds":12345,"best_time_pid":9,"first_complete_pid":9,"created_time":%d,"updated_time":%d},
		"miis":{"creator":{"nnid":"maker%d","mii_data":""},"world_record":{"nnid":"fast","mii_data":""},"first_complete":{"nnid":"fast","mii_data":""}}}`,
		name, creator, clears, attempts, packed(), packed(), packed(), creator))
}

// packed is 2016-01-02 03:04:05 as a Nintendo time.
func packed() int64 { return int64(2016)<<26 | 1<<22 | 2<<17 | 3<<12 | 4<<6 | 5 }

func makeArchive(t *testing.T, dir, name string, files map[string][]byte) {
	t.Helper()

	prog, err := exec.LookPath("7z")
	if err != nil {
		t.Skip("no 7z program on this machine")
	}

	src := t.TempDir()

	for n, b := range files {
		if err := os.WriteFile(filepath.Join(src, n), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if o, err := exec.Command(prog, "a", "-bd", "-m0=Copy", filepath.Join(dir, name), filepath.Join(src, "*")).CombinedOutput(); err != nil {
		t.Fatalf("7z: %v\n%s", err, o)
	}
}

func TestScanRankAndAnswer(t *testing.T) {
	dir := t.TempDir()

	makeArchive(t, dir, "a.7z", map[string][]byte{
		"course-100.bin": bytes.Repeat([]byte{1}, 300), "course-100-metadata.json": meta("easy", 7, 90, 100),
		"course-200.bin": bytes.Repeat([]byte{2}, 400), "course-200-metadata.json": meta("hard", 7, 1, 100),
		"course-300.bin": bytes.Repeat([]byte{3}, 500), // no metadata
		"notes.txt":      []byte("hi"),
	})
	makeArchive(t, dir, "b.7z", map[string][]byte{
		"course-400.bin": bytes.Repeat([]byte{4}, 350), "course-400-metadata.json": meta("mid", 8, 30, 100),
		"course-100.bin": bytes.Repeat([]byte{9}, 10), // a second copy of 100: the first one stays
	})

	st, err := Open(filepath.Join(t.TempDir(), FileName), "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	res, err := st.Scan(context.Background(), dir, Options{})
	if err != nil || res.Archives != 2 || res.Levels != 5 || res.Added != 4 || res.NoMeta != 2 || res.Ignored != 1 {
		t.Fatalf("scan: %+v %v", res, err)
	}

	// * scanning again does nothing
	if res, err = st.Scan(context.Background(), dir, Options{}); err != nil || res.Skipped != 2 || res.Archives != 0 {
		t.Fatalf("second scan: %+v %v", res, err)
	}

	if _, err := st.ByMaker(7); err != ErrNoRank {
		t.Fatalf("maker before rank: %v", err)
	}

	if n, err := st.BuildRank(); err != nil || n != 3 {
		t.Fatalf("rank: %d %v", n, err)
	}

	if b, ok := st.Bin(100); !ok || !bytes.Equal(b, bytes.Repeat([]byte{1}, 300)) {
		t.Fatalf("bin 100: %d bytes, %v", len(b), ok)
	}

	if _, ok := st.Bin(999); ok {
		t.Fatal("a level that is not there")
	}

	lvl, ok := st.Record(200)
	if !ok || lvl.LevelID != 200 || lvl.Name != "hard" || lvl.CreatorID != 7 || lvl.Clears != 1 || lvl.TotalAttempts != 100 {
		t.Fatalf("record 200: %+v %v", lvl, ok)
	}

	if _, ok := st.Record(300); ok {
		t.Fatal("a record for a level without metadata")
	}

	// 1 % hard, 30 % mid, 90 % easy
	for _, tc := range []struct {
		min, max float64
		want     int64
	}{{0, 0.1, 200}, {0.2, 0.5, 400}, {0.5, 1.01, 100}, {0.9, 1.01, 100}} {
		if l := st.RandomInRange(tc.min, tc.max, 1); l == nil || l.LevelID != tc.want {
			t.Errorf("range %v..%v: %+v, want %d", tc.min, tc.max, l, tc.want)
		}
	}

	if l := st.RandomInRange(0.95, 1.01, 1); l != nil {
		t.Errorf("nothing is that easy: %+v", l)
	}

	if l := st.RandomInRange(0, 1.01, 80); l == nil || l.TotalAttempts < 80 {
		t.Errorf("min attempts ignored: %+v", l)
	}

	if out, err := st.ByMaker(7); err != nil || len(out) != 2 || out[0].LevelID != 200 || out[1].LevelID != 100 {
		t.Fatalf("maker 7: %+v %v", out, err)
	}

	// * the drive letter changed: the folder is given again
	st2, err := Open(filepath.Join(t.TempDir(), FileName), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()

	if st2.Dir() != dir {
		t.Fatalf("dir %q", st2.Dir())
	}
}

type stub struct{ asked []string }

func (s *stub) RandomLevel(context.Context, int) (*upstream.Level, error) {
	s.asked = append(s.asked, "random")
	return nil, fmt.Errorf("inner")
}

func (s *stub) Level(_ context.Context, id int64) (*upstream.Level, error) {
	s.asked = append(s.asked, fmt.Sprint("level ", id))
	return &upstream.Level{LevelID: id, Name: "from inner"}, nil
}

func (s *stub) FetchBin(_ context.Context, u string) ([]byte, error) {
	s.asked = append(s.asked, "bin "+u)
	return []byte("inner bin"), nil
}

func TestSourceReadsTheArchivesFirstAndFallsBack(t *testing.T) {
	dir := t.TempDir()
	makeArchive(t, dir, "a.7z", map[string][]byte{"course-100.bin": bytes.Repeat([]byte{1}, 300), "course-100-metadata.json": meta("easy", 7, 90, 100)})

	st, err := Open(filepath.Join(t.TempDir(), FileName), "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := st.Scan(context.Background(), dir, Options{}); err != nil {
		t.Fatal(err)
	}

	if _, err := st.BuildRank(); err != nil {
		t.Fatal(err)
	}

	in := &stub{}
	src := &Source{Store: st, Inner: in}
	ctx := context.Background()

	if l, err := src.Level(ctx, 100); err != nil || l.Name != "easy" {
		t.Fatalf("level 100: %+v %v", l, err)
	}

	if l, err := src.Level(ctx, 555); err != nil || l.Name != "from inner" {
		t.Fatalf("level 555: %+v %v", l, err)
	}

	url := "https://d2sno3mhmk1ekx.cloudfront.net/10.WUP_AMAJ_datastore/ds/1/data/00000000100-00001?Signature=x"
	if b, err := src.FetchBin(ctx, url); err != nil || len(b) != 300 {
		t.Fatalf("bin 100: %d bytes, %v", len(b), err)
	}

	other := "https://x/data/00000000777-00001"
	if b, err := src.FetchBin(ctx, other); err != nil || string(b) != "inner bin" {
		t.Fatalf("bin 777: %q %v", b, err)
	}

	// * a level file that fails the caller's check is not used
	src.Check = func([]byte) error { return fmt.Errorf("bad") }
	if b, _ := src.FetchBin(ctx, url); string(b) != "inner bin" {
		t.Fatalf("a bad file from the archives was used: %d bytes", len(b))
	}

	if want := []string{"level 555", "bin https://x/data/00000000777-00001", "bin " + url}; fmt.Sprint(in.asked) != fmt.Sprint(want) {
		t.Fatalf("inner was asked %v, want %v", in.asked, want)
	}
}
