package archive

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"strconv"

	"github.com/PretendoNetwork/super-mario-maker/upstream"
)

const (
	maxMeta   = 1 << 20
	maxBin    = 4 << 20
	pickTries = 2000
	maxMaker  = 100
)

// BuildRank (re)builds what clear-rate and maker questions need: the levels that were attempted, in clear-rate order with
// positions 1..N (so any clear-rate range is one run of positions and a random pick costs a few lookups), and an index on
// the maker. Run it again after scanning more archives. It returns how many levels are ranked.
func (s *Store) BuildRank() (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}

	defer func() { _ = tx.Rollback() }()

	for _, q := range []string{
		`DROP TABLE IF EXISTS ranked`,
		`CREATE TABLE ranked (pos INTEGER PRIMARY KEY, rate REAL NOT NULL, id INTEGER NOT NULL, attempts INTEGER NOT NULL)`,
	} {
		if _, err := tx.Exec(q); err != nil {
			return 0, err
		}
	}

	// * rows get positions 1, 2, 3, ... in the order they are inserted
	r, err := tx.Exec(`INSERT INTO ranked (rate, id, attempts) SELECT CAST(clears AS REAL) / attempts, id, attempts
		FROM levels WHERE msize > 0 AND attempts > 0 ORDER BY 1, 2`)
	if err != nil {
		return 0, err
	}

	n, err := r.RowsAffected()
	if err != nil {
		return 0, err
	}

	for _, q := range []string{
		`CREATE INDEX ranked_rate ON ranked(rate)`,
		`CREATE INDEX IF NOT EXISTS levels_creator ON levels(creator)`,
	} {
		if _, err := tx.Exec(q); err != nil {
			return 0, err
		}
	}

	return n, tx.Commit()
}

func (s *Store) ranked() bool {
	var n int

	_ = s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'ranked'`).Scan(&n)

	return n > 0
}

func (s *Store) openArchive(name string) (*os.File, error) {
	dir := s.dir
	if isPack(name) {
		dir = s.packDir
	}

	if name == "" || name != filepath.Base(name) || dir == "" {
		return nil, os.ErrNotExist
	}

	s.fmu.Lock()
	defer s.fmu.Unlock()

	if f, ok := s.files[name]; ok {
		return f, nil
	}

	f, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		return nil, err
	}

	if s.files == nil {
		s.files = map[string]*os.File{}
	}

	s.files[name] = f

	return f, nil
}

// Bin returns a level file. found is false when the store does not hold the level or its archive cannot be read (the drive
// is not plugged in).
func (s *Store) Bin(id int64) (bin []byte, found bool) {
	var (
		name      string
		off, size int64
	)

	if s.db.QueryRow(`SELECT archive, off, size FROM levels WHERE id = ?`, id).Scan(&name, &off, &size) != nil || size <= 0 || size > maxBin {
		return nil, false
	}

	f, err := s.openArchive(name)
	if err != nil {
		return nil, false
	}

	b := make([]byte, size)
	if _, err := f.ReadAt(b, off); err != nil {
		return nil, false
	}

	return b, true
}

// Record returns a level's metadata as an upstream level.
func (s *Store) Record(id int64) (*upstream.Level, bool) {
	rec, ok := s.recordRaw(id)
	if !ok {
		return nil, false
	}

	lvl, err := upstream.ParseRecord(rec)
	if err != nil {
		return nil, false
	}

	return lvl, true
}

// recordRaw returns a level's metadata as an API-style record (JSON).
func (s *Store) recordRaw(id int64) ([]byte, bool) {
	var (
		name      string
		off, size int64
	)

	if s.db.QueryRow(`SELECT archive, off, size FROM levels WHERE id = ? AND msize > 0`, id).Scan(&name, &off, &size) != nil {
		return nil, false
	}

	// the metadata file is in the same archive as the level file, at its own position
	var moff, msize int64

	if s.db.QueryRow(`SELECT moff, msize FROM levels WHERE id = ?`, id).Scan(&moff, &msize) != nil || msize <= 0 || msize > maxMeta {
		return nil, false
	}

	f, err := s.openArchive(name)
	if err != nil {
		return nil, false
	}

	raw := make([]byte, msize)
	if _, err := f.ReadAt(raw, moff); err != nil {
		return nil, false
	}

	// * a level from the pack keeps the record as a seed answered it
	if isPack(name) {
		return raw, true
	}

	rec, err := recordFromMeta(id, raw)
	if err != nil {
		return nil, false
	}

	return rec, true
}

// RandomInRange picks a level whose clear rate (a fraction) is at least min and below max, with at least minAttempts
// attempts. A max of 1 or more means no upper limit. It returns nil when there is none, or when the ranking is not built.
func (s *Store) RandomInRange(min, max float64, minAttempts int64) *upstream.Level {
	// * a drawn level may have no metadata record that can be read: draw again
	for range 10 {
		id, ok := s.pickInRange(min, max, minAttempts)
		if !ok {
			return nil
		}

		if lvl, ok := s.Record(id); ok {
			return lvl
		}
	}

	return nil
}

// pickInRange draws the ID of a level in the clear-rate range (see RandomInRange); false when there is none.
func (s *Store) pickInRange(min, max float64, minAttempts int64) (int64, bool) {
	if !s.ranked() {
		return 0, false
	}

	var first, last int64

	err := s.db.QueryRow(`SELECT pos FROM ranked WHERE rate >= ? ORDER BY rate, pos LIMIT 1`, min).Scan(&first)
	if err != nil {
		return 0, false
	}

	if max > 0 && max < 1 {
		err = s.db.QueryRow(`SELECT pos FROM ranked WHERE rate < ? ORDER BY rate DESC, pos DESC LIMIT 1`, max).Scan(&last)
	} else {
		err = s.db.QueryRow(`SELECT MAX(pos) FROM ranked`).Scan(&last)
	}

	if err != nil || last < first {
		return 0, false
	}

	for range pickTries {
		var id, attempts int64

		if s.db.QueryRow(`SELECT id, attempts FROM ranked WHERE pos = ?`, first+rand.Int64N(last-first+1)).Scan(&id, &attempts) != nil {
			return 0, false
		}

		if attempts >= minAttempts {
			return id, true
		}
	}

	return 0, false
}

// Nth returns the n-th level of the clear-rate ranking (n wraps around), so any number reaches every level evenly.
func (s *Store) Nth(n int) (*upstream.Level, bool) {
	if !s.ranked() || n < 0 {
		return nil, false
	}

	var total int64
	if s.db.QueryRow(`SELECT COUNT(*) FROM ranked`).Scan(&total) != nil || total == 0 {
		return nil, false
	}

	var id int64
	if s.db.QueryRow(`SELECT id FROM ranked WHERE pos = ?`, int64(n)%total+1).Scan(&id) != nil {
		return nil, false
	}

	return s.Record(id)
}

// ByMaker returns the levels a player uploaded, newest first, at most 100.
func (s *Store) ByMaker(pid int64) ([]upstream.Level, error) {
	if !s.ranked() {
		return nil, ErrNoRank
	}

	rows, err := s.db.Query(`SELECT id FROM levels WHERE creator = ? AND msize > 0 ORDER BY id DESC LIMIT ?`, pid, maxMaker)
	if err != nil {
		return nil, err
	}

	var ids []int64

	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}

		ids = append(ids, id)
	}

	if err := rows.Close(); err != nil {
		return nil, err
	}

	var out []upstream.Level

	for _, id := range ids {
		if lvl, ok := s.Record(id); ok {
			out = append(out, *lvl)
		}
	}

	return out, nil
}

// ---- the source the pool asks ----

// Inner is what a Source falls back to (the peer client and the upstream client both satisfy it).
type Inner interface {
	RandomLevel(ctx context.Context, n int) (*upstream.Level, error)
	Level(ctx context.Context, id int64) (*upstream.Level, error)
	FetchBin(ctx context.Context, originalURL string) ([]byte, error)
}

type rangeInner interface {
	RandomInRange(ctx context.Context, min, max float64, minAttempts int) *upstream.Level
}

type makerInner interface {
	ByMaker(ctx context.Context, pid int64) []upstream.Level
}

// Source answers from the archive files first, and asks Inner for what they do not hold. It has the same methods as the peer
// client, so the pool uses it in the same places.
type Source struct {
	Store *Store
	Inner Inner
	Check func([]byte) error // judges a level file read from an archive (nil accepts anything)
	Logf  func(format string, args ...any)
}

var dataID = regexp.MustCompile(`/data/0*(\d+)-\d+`)

func (c *Source) RandomLevel(ctx context.Context, n int) (*upstream.Level, error) {
	if lvl, ok := c.Store.Nth(n); ok {
		return lvl, nil
	}

	return c.Inner.RandomLevel(ctx, n)
}

func (c *Source) Level(ctx context.Context, id int64) (*upstream.Level, error) {
	if lvl, ok := c.Store.Record(id); ok {
		return lvl, nil
	}

	return c.Inner.Level(ctx, id)
}

func (c *Source) FetchBin(ctx context.Context, originalURL string) ([]byte, error) {
	if m := dataID.FindStringSubmatch(originalURL); m != nil {
		if id, err := strconv.ParseInt(m[1], 10, 64); err == nil {
			if bin, ok := c.Store.Bin(id); ok {
				if c.Check == nil || c.Check(bin) == nil {
					return bin, nil
				}

				if c.Logf != nil {
					c.Logf("level %d in the archive files is not a valid level; asking elsewhere", id)
				}
			}
		}
	}

	return c.Inner.FetchBin(ctx, originalURL)
}

func (c *Source) RandomInRange(ctx context.Context, min, max float64, minAttempts int) *upstream.Level {
	if lvl := c.Store.RandomInRange(min, max, int64(minAttempts)); lvl != nil {
		return lvl
	}

	if ri, ok := c.Inner.(rangeInner); ok {
		return ri.RandomInRange(ctx, min, max, minAttempts)
	}

	return nil
}

func (c *Source) ByMaker(ctx context.Context, pid int64) []upstream.Level {
	if out, err := c.Store.ByMaker(pid); err == nil && len(out) > 0 {
		return out
	} else if err != nil && !errors.Is(err, ErrNoRank) && c.Logf != nil {
		c.Logf("archive files: %v", err)
	}

	if mi, ok := c.Inner.(makerInner); ok {
		return mi.ByMaker(ctx, pid)
	}

	return nil
}

// Describe is a line for the log.
func (s *Store) Describe() string {
	n, withMeta, err := s.Count()
	if err != nil {
		return err.Error()
	}

	return fmt.Sprintf("%d levels (%d with metadata) in %s", n, withMeta, s.dir)
}
