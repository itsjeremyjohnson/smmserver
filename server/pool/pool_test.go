package pool_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/PretendoNetwork/nex-go/v2/types"
	"github.com/PretendoNetwork/plogger-go"
	"github.com/PretendoNetwork/super-mario-maker/database"
	datastore_db "github.com/PretendoNetwork/super-mario-maker/database/datastore"
	"github.com/PretendoNetwork/super-mario-maker/globals"
	"github.com/PretendoNetwork/super-mario-maker/levelimport"
	"github.com/PretendoNetwork/super-mario-maker/difficulty"
	"github.com/PretendoNetwork/super-mario-maker/pool"
	"github.com/PretendoNetwork/super-mario-maker/upstream"
)

// fake is an in-memory upstream: 200 levels (ids 1000-1199) whose clear rates sweep 0.5%..99.5% twice.
type fake struct {
	mu                                sync.Mutex
	levels                            []*upstream.Level
	good                              []byte
	garbageFor                        map[string]bool // URLs whose capture is not a level
	missingFor                        map[string]bool // URLs with no capture at all
	randomErr, levelErr               error
	randomCalls, levelCalls, binCalls int
	drawDelay, binDelay               time.Duration // how long a draw or a file download takes (0 = no time at all)
	indexes                           []int         // every index RandomLevel was asked for
}

func newFake(t *testing.T) *fake {
	t.Helper()

	good, err := os.ReadFile("../levelimport/testdata/sample.bin")
	if os.IsNotExist(err) {
		t.Skip("no sample level file: see ../levelimport/testdata/README.md")
	}

	if err != nil {
		t.Fatal(err)
	}

	f := &fake{good: good, garbageFor: map[string]bool{}, missingFor: map[string]bool{}}

	for i := 0; i < 200; i++ {
		rate := float64(i%100)/100 + 0.005
		f.levels = append(f.levels, &upstream.Level{
			URL: fmt.Sprintf("https://cdn.example/data/%011d-00001", 1000+i), Name: fmt.Sprintf("Level %d", 1000+i),
			LevelID: int64(1000 + i), CreatorID: 5000 + int64(i), Clears: int64(rate * 200), Failures: 200 - int64(rate*200),
			TotalAttempts: 200, ClearRate: rate, UploadTime: time.Date(2015, 10, 1, 0, 0, 0, 0, time.UTC), Stars: int64(i % 7),
		})
	}

	return f
}

func (f *fake) RandomLevel(ctx context.Context, n int) (*upstream.Level, error) {
	time.Sleep(f.drawDelay)

	f.mu.Lock()
	defer f.mu.Unlock()

	f.randomCalls++
	f.indexes = append(f.indexes, n)

	if f.randomErr != nil {
		return nil, f.randomErr
	}

	if n%2 == 1 { // half of all indexes are empty, like the real API
		return nil, nil
	}

	l := *f.levels[(n/2)%len(f.levels)]

	return &l, nil
}

func (f *fake) Level(ctx context.Context, id int64) (*upstream.Level, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.levelCalls++

	if f.levelErr != nil {
		return nil, f.levelErr
	}

	for _, l := range f.levels {
		if l.LevelID == id {
			c := *l
			return &c, nil
		}
	}

	return nil, nil
}

func (f *fake) FetchBin(ctx context.Context, u string) ([]byte, error) {
	time.Sleep(f.binDelay)

	f.mu.Lock()
	defer f.mu.Unlock()

	f.binCalls++

	switch {
	case f.missingFor[u]:
		return nil, upstream.ErrNotFound
	case f.garbageFor[u]:
		return []byte("<Error><Code>AccessDenied</Code></Error>"), nil
	}

	return f.good, nil
}

func setup(t *testing.T, f *fake) (*pool.Pool, *sql.DB) {
	t.Helper()

	globals.Logger = plogger.NewLogger()

	db, err := database.Open(filepath.Join(t.TempDir(), "catalog.sqlite"))
	if err != nil {
		t.Fatal(err)
	}

	database.DB = db
	t.Cleanup(func() { db.Close(); database.OnMissing = nil })

	n := 0

	return &pool.Pool{
		DB: db, Src: f, TargetPerBand: 3, MaxDraws: 3000, ErrorBackoff: time.Millisecond,
		Import: levelimport.Options{CoursesDir: filepath.Join(t.TempDir(), "courses")},
		Rand:   func(int) int { n++; return n }, // sweeps the fake's indexes in order
	}, db
}

// ranged is a fake that, like a level seed, can be asked for a clear-rate range.
type ranged struct {
	*fake
	asked [][2]float64
}

func (r *ranged) RandomInRange(_ context.Context, min, max float64, _ int) *upstream.Level {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.asked = append(r.asked, [2]float64{min, max})

	// * a different one each time, spread over the range
	var in []*upstream.Level

	for _, l := range r.levels {
		if l.ClearRate >= min && l.ClearRate < max {
			in = append(in, l)
		}
	}

	if len(in) == 0 {
		return nil
	}

	c := *in[len(r.asked)*7%len(in)]

	return &c
}

func TestFillAsksARangeSourceForTheBandsItNeeds(t *testing.T) {
	f := &ranged{fake: newFake(t)}
	p, _ := setup(t, f.fake)
	p.Src = f

	st, err := p.Fill(context.Background())
	if err != nil {
		t.Fatalf("%v %+v", err, st)
	}

	if f.randomCalls != 0 {
		t.Errorf("%d blind draws, want none", f.randomCalls)
	}

	bands := map[[2]float64]bool{}
	for _, a := range f.asked {
		bands[a] = true
	}

	if len(bands) != len(pool.DefaultBands) {
		t.Errorf("ranges asked for: %v", bands)
	}
}

func TestFillStocksEveryBandAndDownloadsOnlyWhatItKeeps(t *testing.T) {
	f := newFake(t)
	p, db := setup(t, f)

	st, err := p.Fill(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	counts, _ := p.Counts()
	for i, c := range counts {
		if c != 3 {
			t.Fatalf("band %d holds %d, want 3 (all: %v)", i, c, counts)
		}
	}

	if st.Imported != 12 || f.binCalls != 12 {
		t.Fatalf("imported %d, downloaded %d files; only kept levels may be downloaded (stats %+v)", st.Imported, f.binCalls, st)
	}

	if st.BandFull == 0 || st.Empty == 0 {
		t.Fatalf("expected skipped draws for full bands and empty indexes: %+v", st)
	}

	// * the catalog really holds them, with files on disk
	var n int
	db.QueryRow(`SELECT COUNT(*) FROM datastore.objects WHERE data_id BETWEEN 1000 AND 1199`).Scan(&n)

	files, _ := filepath.Glob(filepath.Join(p.Import.CoursesDir, "*.bin"))
	if n != 12 || len(files) != 12 {
		t.Fatalf("%d objects, %d files", n, len(files))
	}
}

func TestFillResumesAndAFullPoolCostsNothing(t *testing.T) {
	f := newFake(t)
	p, _ := setup(t, f)

	if _, err := p.Fill(context.Background()); err != nil {
		t.Fatal(err)
	}

	randomBefore, binBefore := f.randomCalls, f.binCalls
	st, err := p.Fill(context.Background())

	if err != nil || st.Draws != 0 || f.randomCalls != randomBefore || f.binCalls != binBefore {
		t.Fatalf("second fill did work: %+v err=%v (calls %d->%d, bins %d->%d)", st, err, randomBefore, f.randomCalls, binBefore, f.binCalls)
	}

	// * raising the target tops the pool up by exactly the difference, never re-importing known levels
	p.TargetPerBand = 5

	st, err = p.Fill(context.Background())
	if err != nil || st.Imported != 8 {
		t.Fatalf("top-up imported %d (err %v), want 8 (4 bands x 2)", st.Imported, err)
	}
}

func TestFillSkipsLevelsWithoutUsableCapturesWithoutLosingCount(t *testing.T) {
	f := newFake(t)

	// * make a third of the levels unusable in different ways
	for i, l := range f.levels {
		switch i % 3 {
		case 0:
			f.garbageFor[l.URL] = true
		case 1:
			if i%2 == 0 {
				f.missingFor[l.URL] = true
			}
		}
	}

	p, _ := setup(t, f)

	st, err := p.Fill(context.Background())
	if err != nil {
		t.Fatalf("%v (%+v)", err, st)
	}

	counts, _ := p.Counts()
	for i, c := range counts {
		if c != 3 {
			t.Fatalf("band %d holds %d (%v)", i, c, counts)
		}
	}

	if st.Invalid == 0 || st.FetchFailed == 0 {
		t.Fatalf("expected both kinds of failure to be counted: %+v", st)
	}

	// * nothing unusable was imported
	var bad int
	for url := range f.garbageFor {
		var n int
		p.DB.QueryRow(`SELECT COUNT(*) FROM datastore.level_sources WHERE url = $1`, url).Scan(&n)
		bad += n
	}

	if bad != 0 {
		t.Fatalf("%d garbage captures were imported", bad)
	}
}

func TestFillIgnoresLevelsNobodyPlayed(t *testing.T) {
	f := newFake(t)
	for _, l := range f.levels {
		l.TotalAttempts, l.Clears, l.Failures, l.ClearRate = 0, 0, 0, 0
	}

	p, _ := setup(t, f)
	p.MaxDraws = 50

	st, err := p.Fill(context.Background())
	if !errors.Is(err, pool.ErrMaxDraws) || st.Imported != 0 || st.NoAttempts == 0 || f.binCalls != 0 {
		t.Fatalf("err=%v stats=%+v bins=%d", err, st, f.binCalls)
	}
}

func TestFillGivesUpAtItsDrawBudget(t *testing.T) {
	f := newFake(t)
	f.levels = nil // an archive with nothing in it

	p, _ := setup(t, f)
	p.MaxDraws = 40
	p.Rand = func(int) int { return 2 } // always an even index, which maps to no level

	f.levels = []*upstream.Level{{LevelID: 1, TotalAttempts: 0}} // keep the fake's modulo happy

	st, err := p.Fill(context.Background())
	if !errors.Is(err, pool.ErrMaxDraws) || st.Draws != 40 {
		t.Fatalf("err=%v draws=%d", err, st.Draws)
	}
}

func TestFillStopsWhenCancelled(t *testing.T) {
	f := newFake(t)
	p, _ := setup(t, f)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := p.Fill(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}

func TestFillAbortsWhenUpstreamKeepsFailing(t *testing.T) {
	f := newFake(t)
	f.randomErr = errors.New("503 from upstream")

	p, _ := setup(t, f)

	start := time.Now()

	st, err := p.Fill(context.Background())
	if err == nil || errors.Is(err, pool.ErrMaxDraws) || st.APIErrors < 18 || time.Since(start) > 5*time.Second {
		t.Fatalf("err=%v errors=%d after %v", err, st.APIErrors, time.Since(start))
	}
}

func TestEnsureFetchesOnDemandRemembersMissesAndProtectsLocalUploads(t *testing.T) {
	f := newFake(t)
	p, db := setup(t, f)
	ctx := context.Background()

	// * unknown to the catalog, known to the archive
	ok, err := p.Ensure(ctx, 1042)
	if err != nil || !ok {
		t.Fatalf("ensure: %v %v", ok, err)
	}

	var name string
	if err := db.QueryRow(`SELECT name FROM datastore.objects WHERE data_id = 1042`).Scan(&name); err != nil || name != "Level 1042" {
		t.Fatalf("%q %v", name, err)
	}

	// * a second ask is served from the catalog, no upstream traffic
	calls := f.levelCalls
	if ok, _ := p.Ensure(ctx, 1042); !ok || f.levelCalls != calls {
		t.Fatalf("known level went upstream again (%d -> %d calls)", calls, f.levelCalls)
	}

	// * not in the archive: false, and remembered
	if ok, err := p.Ensure(ctx, 4242424); ok || err != nil {
		t.Fatalf("%v %v", ok, err)
	}

	calls = f.levelCalls
	if ok, _ := p.Ensure(ctx, 4242424); ok || f.levelCalls != calls {
		t.Fatalf("a remembered miss went upstream again")
	}

	// * a transient upstream error is NOT remembered as a miss
	f.levelErr = errors.New("timeout")
	if ok, err := p.Ensure(ctx, 1043); ok || err == nil {
		t.Fatalf("%v %v", ok, err)
	}

	f.levelErr = nil
	if ok, err := p.Ensure(ctx, 1043); !ok || err != nil {
		t.Fatalf("level should be fetchable once upstream recovers: %v %v", ok, err)
	}

	// * an archive level never replaces something a player uploaded under the same ID
	if _, err := db.Exec(`INSERT INTO datastore.objects (data_id, upload_completed, owner, name, data_type) VALUES (1044, 1, 9, 'mine', 3)`); err != nil {
		t.Fatal(err)
	}

	if ok, _ := p.Ensure(ctx, 1044); !ok { // it exists in the catalog, so it is "available"; the point is it stays untouched
		t.Fatal("existing object reported unavailable")
	}

	db.QueryRow(`SELECT name FROM datastore.objects WHERE data_id = 1044`).Scan(&name)
	if name != "mine" || f.binCalls != 2 {
		t.Fatalf("local object changed to %q or extra downloads happened (%d)", name, f.binCalls)
	}
}

func TestEnsureRemembersCapturesThatDoNotExistOrAreNotLevels(t *testing.T) {
	f := newFake(t)
	f.missingFor[f.levels[7].URL] = true
	f.garbageFor[f.levels[8].URL] = true

	p, _ := setup(t, f)

	for _, id := range []int64{1007, 1008} {
		if ok, err := p.Ensure(context.Background(), id); ok || err == nil {
			t.Fatalf("level %d: %v %v", id, ok, err)
		}
	}

	// * both are now negative-cached: asking again costs nothing
	levels, bins := f.levelCalls, f.binCalls

	for _, id := range []int64{1007, 1008} {
		p.Ensure(context.Background(), id)
	}

	if f.levelCalls != levels || f.binCalls != bins {
		t.Fatalf("remembered failures went upstream again: levels %d->%d bins %d->%d", levels, f.levelCalls, bins, f.binCalls)
	}
}

func TestOnMissingHookMakesLookupsFetchOnDemandThroughTheServersOwnFunctions(t *testing.T) {
	f := newFake(t)
	p, _ := setup(t, f)

	id := types.NewUInt64(1100)

	// * without the hook the level does not exist
	if err := datastore_db.IsObjectAvailable(id); err == nil {
		t.Fatal("level should not exist yet")
	}

	database.OnMissing = p.OnMissing

	if err := datastore_db.IsObjectAvailable(id); err != nil {
		t.Fatalf("on-demand fetch did not make the level available: %s", err.Message)
	}

	info, nexErr := datastore_db.GetObjectInfoByDataID(id)
	if nexErr != nil || string(info.Name) != "Level 1100" || len(info.MetaBinary) != 44 {
		t.Fatalf("%v %q", nexErr, info.Name)
	}

	// * the password variant used by GetMeta goes through the same hook
	if err := datastore_db.IsObjectAvailableWithPassword(types.NewUInt64(1101), 0); err != nil {
		t.Fatalf("password variant: %s", err.Message)
	}

	// * IDs the archive does not have stay NotFound, and one lookup asks upstream only once
	calls := f.levelCalls
	if err := datastore_db.IsObjectAvailable(types.NewUInt64(999999)); err == nil {
		t.Fatal("unknown id reported available")
	}

	if f.levelCalls != calls+1 {
		t.Fatalf("one failed lookup made %d upstream calls", f.levelCalls-calls)
	}

	// * impossible IDs never reach upstream
	calls = f.levelCalls
	for _, bad := range []uint64{0, 1 << 31, 1 << 40} {
		if p.OnMissing(bad) {
			t.Fatalf("%d accepted", bad)
		}
	}

	if f.levelCalls != calls {
		t.Fatal("implausible ids were looked up")
	}
}

func TestOnMissingNeverLoopsWhenTheImportedLevelIsStillUnavailable(t *testing.T) {
	f := newFake(t)
	p, db := setup(t, f)
	database.OnMissing = p.OnMissing

	// * the fetch succeeds but the object ends up hidden (deleted), so the retry still finds nothing
	hook := database.OnMissing
	database.OnMissing = func(id uint64) bool {
		ok := hook(id)
		db.Exec(`UPDATE datastore.objects SET deleted = 1 WHERE data_id = $1`, id)

		return ok
	}

	done := make(chan *struct{}, 1)

	go func() {
		datastore_db.IsObjectAvailable(types.NewUInt64(1150))
		done <- nil
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("lookup did not terminate")
	}
}

func TestBandsCoverEveryClearRateExactlyOnce(t *testing.T) {
	p := &pool.Pool{}

	for r := 0.0; r <= 1.0; r += 0.001 {
		n := 0

		for _, b := range pool.DefaultBands {
			if r >= b.Min && r < b.Max {
				n++
			}
		}

		if n != 1 {
			t.Fatalf("clear rate %.3f falls in %d bands", r, n)
		}
	}

	_ = p
}

func runMaintain(t *testing.T, p *pool.Pool, g pool.Growth) (cancel context.CancelFunc, done <-chan struct{}) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan struct{})

	go func() {
		p.Maintain(ctx, g)
		close(ch)
	}()

	t.Cleanup(cancel)

	return cancel, ch
}

func waitDone(t *testing.T, done <-chan struct{}, d time.Duration, what string) {
	t.Helper()

	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s did not finish within %v", what, d)
	}
}

func TestMaintainGrowsEveryBandToTheCapThenStops(t *testing.T) {
	f := newFake(t)
	p, _ := setup(t, f)
	p.TargetPerBand = 2

	_, done := runMaintain(t, p, pool.Growth{Every: 5 * time.Millisecond, By: 1, Max: 4})
	waitDone(t, done, 60*time.Second, "growth to the cap")

	counts, _ := p.Counts()
	for i, c := range counts {
		if c != 4 {
			t.Fatalf("band %d holds %d, want the cap of 4 (%v)", i, c, counts)
		}
	}

	if f.binCalls != 16 {
		t.Fatalf("downloaded %d files for a pool of 16; growth must not fetch anything it does not keep", f.binCalls)
	}
}

func TestMaintainWithoutGrowthStopsAfterTheInitialFill(t *testing.T) {
	f := newFake(t)
	p, _ := setup(t, f)
	p.TargetPerBand = 2

	_, done := runMaintain(t, p, pool.Growth{}) // growth disabled
	waitDone(t, done, 30*time.Second, "initial fill")

	counts, _ := p.Counts()
	for _, c := range counts {
		if c != 2 {
			t.Fatalf("counts %v", counts)
		}
	}
}

func TestMaintainStopsPromptlyWhenCancelled(t *testing.T) {
	f := newFake(t)
	p, _ := setup(t, f)
	p.TargetPerBand = 1

	cancel, done := runMaintain(t, p, pool.Growth{Every: 5 * time.Millisecond, By: 1, Max: 1000})

	time.Sleep(150 * time.Millisecond)
	cancel()
	waitDone(t, done, 5*time.Second, "cancelled growth")
}

func TestOneBandThatCannotBeFilledDoesNotInflateTheOthers(t *testing.T) {
	f := newFake(t)

	// * the archive has nothing below 5%
	var kept []*upstream.Level
	for _, l := range f.levels {
		if l.ClearRate >= 0.05 {
			kept = append(kept, l)
		}
	}

	f.levels = kept

	p, _ := setup(t, f)
	p.TargetPerBand = 0

	cancel, done := runMaintain(t, p, pool.Growth{Every: 5 * time.Millisecond, By: 1, Max: 50})

	time.Sleep(400 * time.Millisecond)
	cancel()
	waitDone(t, done, 5*time.Second, "growth with an empty band")

	// * the lowest band never gets past 0, so the target stays at 1: the other bands hold exactly one level each
	counts, _ := p.Counts()
	if counts[0] != 0 || counts[1] != 1 || counts[2] != 1 || counts[3] != 1 {
		t.Fatalf("counts %v; an unfillable band must hold the others at the same target", counts)
	}
}

func TestParseBands(t *testing.T) {
	got, err := pool.ParseBands(" 5, 20 ,50")
	if err != nil {
		t.Fatal(err)
	}

	want := []pool.Band{{"0-5%", 0, 0.05}, {"5-20%", 0.05, 0.20}, {"20-50%", 0.20, 0.50}, {"50-100%", 0.50, 1.0000001}}
	if len(got) != len(want) {
		t.Fatalf("got %d bands, want %d: %v", len(got), len(want), got)
	}

	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("band %d = %+v, want %+v", i, got[i], want[i])
		}
	}

	if one, err := pool.ParseBands("40"); err != nil || len(one) != 2 || one[0].Max != 0.4 || one[1].Min != 0.4 {
		t.Fatalf("a single edge gives two bands: %v %v", one, err)
	}

	// * the last number is the top of the top band: below 100 it is a ceiling
	if four, err := pool.ParseBands("10,30,60,85"); err != nil || len(four) != 4 || four[3].Min != 0.6 || four[3].Max < 0.85 || four[3].Max > 0.8501 {
		t.Fatalf("10,30,60,85 gives four bands, the last 60-85: %v %v", four, err)
	}

	if full, err := pool.ParseBands("10,30,60,100"); err != nil || len(full) != 4 || full[3].Max < 1 {
		t.Fatalf("10,30,60,100 gives four bands to 100: %v %v", full, err)
	}

	// * decimal edges, up to two places
	if fine, err := pool.ParseBands("0.5,2.25,10"); err != nil || len(fine) != 4 || fine[0].Max != 0.005 || fine[1].Min != 0.005 ||
		fine[1].Max != 0.0225 || fine[0].Name != "0-0.5%" || fine[1].Name != "0.5-2.25%" || fine[3].Name != "10-100%" {
		t.Fatalf("0.5,2.25,10: %+v %v", fine, err)
	}

	for _, bad := range []string{"", "  ", "x", "5,5", "20,5", "0,10", "101", "5,,20", "-3", "1,2,3,4,5,6,7,8,9,10",
		"0.125,5,20", "0.00,5", "1e1,20,50", "NaN", "Inf", "100.01", "5,5.00", ".", "0x10"} {
		if b, err := pool.ParseBands(bad); err == nil {
			t.Fatalf("%q was accepted: %v", bad, b)
		}
	}
}

func TestACustomBandListIsStockedAndCounted(t *testing.T) {
	f := newFake(t)
	p, _ := setup(t, f)

	bands, err := pool.ParseBands("50")
	if err != nil {
		t.Fatal(err)
	}

	p.Bands = bands
	p.TargetPerBand = 3

	if _, err := p.Fill(context.Background()); err != nil {
		t.Fatal(err)
	}

	counts, err := p.Counts()
	if err != nil || len(counts) != 2 {
		t.Fatalf("counts %v err %v, want two bands", counts, err)
	}

	for i, c := range counts {
		if c < 3 {
			t.Fatalf("band %d holds %d levels, want at least 3 (%v)", i, c, counts)
		}
	}
}

func TestWithCeilingCutsTheTopBandOff(t *testing.T) {
	cut, err := pool.WithCeiling(pool.DefaultBands, 80)
	if err != nil {
		t.Fatal(err)
	}

	last := cut[len(cut)-1]
	if last.Min != 0.5 || last.Max < 0.8 || last.Max > 0.80001 || last.Name != "50-80%" {
		t.Fatalf("top band = %+v", last)
	}

	if pool.DefaultBands[3].Max != 1.0000001 {
		t.Fatal("WithCeiling changed the default bands")
	}

	for _, pct := range []int{100, 250} {
		same, err := pool.WithCeiling(pool.DefaultBands, pct)
		if err != nil || same[3] != pool.DefaultBands[3] {
			t.Fatalf("ceiling %d changed the bands: %v %v", pct, same, err)
		}
	}

	for _, pct := range []int{50, 49, 1} {
		if _, err := pool.WithCeiling(pool.DefaultBands, pct); err == nil {
			t.Fatalf("a ceiling of %d is not above the top band's start but was accepted", pct)
		}
	}
}

func TestWithFloorStartsTheBottomBandHigher(t *testing.T) {
	cut, err := pool.WithFloor(mustBands(t, "2,5,20"), 0.4)
	if err != nil {
		t.Fatal(err)
	}

	if cut[0].Min != 0.004 || cut[0].Max != 0.02 || cut[0].Name != "0.4-2%" || cut[1] != mustBands(t, "2,5,20")[1] {
		t.Fatalf("bottom band = %+v", cut[0])
	}

	if same, err := pool.WithFloor(pool.DefaultBands, 0); err != nil || same[0] != pool.DefaultBands[0] {
		t.Fatalf("a floor of 0 changed the bands: %v %v", same, err)
	}

	for _, pct := range []float64{5, 7.5, 100} {
		if _, err := pool.WithFloor(pool.DefaultBands, pct); err == nil {
			t.Fatalf("a floor of %v is not below the bottom band's top but was accepted", pct)
		}
	}

	for raw, want := range map[string]float64{"0": 0, "0.4": 0.4, " 1.25 ": 1.25, "99.99": 99.99} {
		if got, err := pool.ParseFloor(raw); err != nil || got != want {
			t.Errorf("ParseFloor(%q) = %v, %v", raw, got, err)
		}
	}

	for _, bad := range []string{"", "-1", "100", "0.125", "x", "NaN"} {
		if _, err := pool.ParseFloor(bad); err == nil {
			t.Errorf("ParseFloor(%q) was accepted", bad)
		}
	}
}

// * a level below the floor belongs to no band, so the pool never keeps one
func TestAFloorStopsThePoolFromKeepingTooHardLevels(t *testing.T) {
	f := newFake(t)
	p, db := setup(t, f)

	bands, err := pool.WithFloor(pool.DefaultBands, 2)
	if err != nil {
		t.Fatal(err)
	}

	p.Bands = bands
	p.TargetPerBand = 6

	if _, err := p.Fill(context.Background()); err != nil {
		t.Fatal(err)
	}

	var below int

	score := difficulty.Current.SQL("clear_rate", "attempts")
	if err := db.QueryRow(`SELECT COUNT(*) FROM datastore.level_sources WHERE attempts > 0 AND ` + score + ` < 0.02`).Scan(&below); err != nil {
		t.Fatal(err)
	}

	if below != 0 {
		t.Fatalf("%d levels below the floor were kept", below)
	}
}

func TestACeilingStopsThePoolFromKeepingTooEasyLevels(t *testing.T) {
	f := newFake(t)
	p, db := setup(t, f)

	bands, err := pool.WithCeiling(pool.DefaultBands, 90)
	if err != nil {
		t.Fatal(err)
	}

	// * the bands 0-5, 5-20, 20-50 and 50-90: a level easier than 90 % belongs to none and is never downloaded
	p.Bands = bands
	p.TargetPerBand = 6

	if _, err := p.Fill(context.Background()); err != nil {
		t.Fatal(err)
	}

	var above int

	score := difficulty.Current.SQL("clear_rate", "attempts")
	if err := db.QueryRow(`SELECT COUNT(*) FROM datastore.level_sources WHERE attempts > 0 AND `+score+` > 0.9000001`).Scan(&above); err != nil {
		t.Fatal(err)
	}

	if above != 0 {
		t.Fatalf("%d levels above the ceiling were kept", above)
	}
}

// * draws and downloads happen at the same time: with a draw taking 4 ms and a download 40 ms, a loop that does one thing at a
// * time needs the sum of both, and the fill must need clearly less. (Draws are cheap here on purpose: when the rare band is
// * waiting for a lucky draw, the draws set the pace and no amount of overlap can speed that part up.)
func TestDrawsAndDownloadsOverlap(t *testing.T) {
	f := newFake(t)
	f.drawDelay = 4 * time.Millisecond
	f.binDelay = 40 * time.Millisecond

	p, _ := setup(t, f)
	p.TargetPerBand = 5

	start := time.Now()

	st, err := p.Fill(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	elapsed := time.Since(start)
	oneAtATime := time.Duration(st.Draws)*f.drawDelay + time.Duration(st.Imported)*f.binDelay

	if st.Imported != 20 {
		t.Fatalf("imported %d, want 20 (4 bands x 5)", st.Imported)
	}

	if elapsed > oneAtATime*8/10 {
		t.Fatalf("the fill took %v for %d draws and %d downloads; one at a time would take about %v", elapsed, st.Draws, st.Imported, oneAtATime)
	}

	t.Logf("fill took %v, one at a time would take about %v", elapsed.Round(time.Millisecond), oneAtATime.Round(time.Millisecond))
}

// * on the real archive the first part of the random index holds no levels and is not drawn from; a pool with its own random
// * space (tests, small archives) is drawn from as before
func TestTheRealArchiveIsDrawnFromAboveTheEmptyPartOfItsIndex(t *testing.T) {
	f := newFake(t)
	p, _ := setup(t, f)
	p.TargetPerBand = 1
	p.MaxDraws = 4

	var bounds []int

	p.Rand = func(n int) int { bounds = append(bounds, n); return 0 }

	p.Fill(context.Background()) //nolint:errcheck // the same level again and again: the budget ends it

	if len(bounds) == 0 || bounds[0] != upstream.RandomSpace-upstream.RandomLow {
		t.Fatalf("random bound %v, want %d", bounds, upstream.RandomSpace-upstream.RandomLow)
	}

	f.mu.Lock()
	first := f.indexes[0]
	f.mu.Unlock()

	if first != upstream.RandomLow {
		t.Fatalf("the first draw asked for index %d, want the start of the valid part, %d", first, upstream.RandomLow)
	}

	// * a pool with its own space is not shifted
	f2 := newFake(t)
	p2, _ := setup(t, f2)
	p2.RandomSpace = 400
	p2.TargetPerBand = 1
	p2.MaxDraws = 3
	p2.Rand = func(n int) int {
		if n != 400 {
			t.Errorf("a pool with its own space of 400 was asked for a bound of %d", n)
		}

		return 0
	}

	p2.Fill(context.Background()) //nolint:errcheck

	f2.mu.Lock()
	defer f2.mu.Unlock()

	if len(f2.indexes) == 0 || f2.indexes[0] != 0 {
		t.Fatalf("a pool with its own space was shifted: %v", f2.indexes)
	}
}

func TestButtonRangesFollowTheBands(t *testing.T) {
	names := func(b [4]pool.Band) [4]string { return [4]string{b[0].Name, b[1].Name, b[2].Name, b[3].Name} }

	// * the default bands: one button each, exactly the bands
	got, err := pool.ButtonRanges(pool.DefaultBands)
	if err != nil || got != [4]pool.Band(pool.DefaultBands) {
		t.Fatalf("default bands: %v, %v", got, err)
	}

	// * the last number is the top of Easy
	if got, err := pool.ButtonRanges(mustBands(t, "10,30,60,85")); err != nil || names(got) != [4]string{"0-10%", "10-30%", "30-60%", "60-85%"} {
		t.Fatalf("10,30,60,85: %v, %v", got, err)
	}

	// * more bands are shared out evenly, lowest bands to Super Expert, highest to Easy
	if got, _ := pool.ButtonRanges(mustBands(t, "10,20,30,40,50,100")); names(got) != [4]string{"0-10%", "10-30%", "30-40%", "40-100%"} {
		t.Fatalf("six bands: %v", got)
	}

	if got, _ := pool.ButtonRanges(mustBands(t, "0.5,2.5,7.75")); names(got) != [4]string{"0-0.5%", "0.5-2.5%", "2.5-7.75%", "7.75-100%"} {
		t.Fatalf("decimal bands: %v", got)
	}

	// * every range starts where the one below ends, and they cover 0-100
	for _, s := range []string{"5,20,50", "10,30,60,100", "10,20,30,40,50,60,70,80,100", "1,2,3", "0.25,0.5,1.75"} {
		r, err := pool.ButtonRanges(mustBands(t, s))
		if err != nil {
			t.Fatalf("%s: %v", s, err)
		}

		if r[0].Min != 0 || r[3].Max < 1 {
			t.Errorf("%s: does not cover 0-100: %v", s, r)
		}

		for k := 1; k < 4; k++ {
			if r[k].Min != r[k-1].Max {
				t.Errorf("%s: gap or overlap between buttons %d and %d: %v", s, k-1, k, r)
			}
		}
	}

	// * fewer than four bands cannot give each button its own
	for _, s := range []string{"50", "30,60"} {
		if _, err := pool.ButtonRanges(mustBands(t, s)); err == nil {
			t.Errorf("%s: accepted", s)
		}
	}
}

func mustBands(t *testing.T, s string) []pool.Band {
	t.Helper()

	b, err := pool.ParseBands(s)
	if err != nil {
		t.Fatal(err)
	}

	return b
}
