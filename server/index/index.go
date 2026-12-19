// Package index is a compact, read-only list of every archived level (about 385 bytes each), laid out so that the
// operations a Super Mario Maker server needs are fast at ten million levels:
//
//   - a random level in a clear-rate range is ONE primary-key lookup (every level has a dense position inside its
//     clear-rate bucket), about 30 microseconds, instead of a scan;
//   - the same seed always gives the same levels (see rng.go), so players can run the same challenge;
//   - newest, most-starred, creator and by-ID lookups use ordinary indexes.
//
// The index only describes levels. Level files are fetched from the Wayback Machine when needed (package pool).
package index

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"sync"
	"time"

	"github.com/PretendoNetwork/super-mario-maker/difficulty"
	"github.com/PretendoNetwork/super-mario-maker/upstream"
)

// coinScale is the resolution of the acceptance coin in Sample: a candidate with confidence c is accepted when a number drawn
// from [0, coinScale) is below c × coinScale.
const coinScale = 1 << 24

// Level is one row of the index.
type Level struct {
	ID       int64
	Name     string
	Creator  int64
	Clears   int64
	Attempts int64
	Stars    int64
	Upload   time.Time
	Bucket   int // clear rate in whole percent
	URL      string
}

// Upstream converts a level to the form the importer uses.
func (l Level) Upstream() upstream.Level {
	return upstream.Level{
		URL: l.URL, Name: l.Name, LevelID: l.ID, CreatorID: l.Creator, Clears: l.Clears, Failures: l.Attempts - l.Clears,
		TotalAttempts: l.Attempts, ClearRate: float64(l.Clears) / float64(l.Attempts), UploadTime: l.Upload, Stars: l.Stars,
	}
}

// Index is safe for concurrent use. Swap replaces its contents with another index file while it is in use.
type Index struct {
	mu          sync.RWMutex
	db          *sql.DB
	counts      [101]int64
	total       int64
	fingerprint string
	prior       string           // the difficulty prior of the buckets, as a setting
	pv          difficulty.Prior // the same, parsed: it also decides how confident a level is of its range (see Sample)
	prefixes    map[int64]string
	keypairs    map[int64]string
}

const levelColumns = `bucket, id, name, creator, clears, attempts, stars, upload, expires, rev, sig, sigraw, pfx, kp`

// Open opens an index file for reading. Older files get a creator index if writable.
func Open(path string) (*Index, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}

	db, err := sql.Open("sqlite", path+"?_pragma=query_only(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}

	x := &Index{db: db, prefixes: map[int64]string{}, keypairs: map[int64]string{}}

	fail := func(err error) (*Index, error) {
		db.Close()
		return nil, fmt.Errorf("index %s: %w", path, err)
	}

	rows, err := db.Query(`SELECT bucket, n FROM bucket_counts`)
	if err != nil {
		return fail(err)
	}

	for rows.Next() {
		var b int

		var n int64
		if err := rows.Scan(&b, &n); err != nil {
			rows.Close()
			return fail(err)
		}

		if b < 0 || b > 100 {
			rows.Close()
			return fail(fmt.Errorf("bucket %d out of range", b))
		}

		x.counts[b], x.total = n, x.total+n
	}

	rows.Close()

	for _, t := range []struct {
		q string
		m map[int64]string
	}{{`SELECT id, prefix FROM prefixes`, x.prefixes}, {`SELECT id, keypair FROM keypairs`, x.keypairs}} {
		r, err := db.Query(t.q)
		if err != nil {
			return fail(err)
		}

		for r.Next() {
			var id int64

			var s string
			if err := r.Scan(&id, &s); err != nil {
				r.Close()
				return fail(err)
			}

			t.m[id] = s
		}

		r.Close()
	}

	if err := db.QueryRow(`SELECT value FROM meta WHERE key = 'fingerprint'`).Scan(&x.fingerprint); err != nil {
		return fail(err)
	}

	// * an index built before the difficulty prior existed sorted levels by their raw clear rate
	x.prior = "off"
	_ = db.QueryRow(`SELECT value FROM meta WHERE key = 'difficulty_prior'`).Scan(&x.prior)

	if pv, err := difficulty.Parse(x.prior); err == nil {
		x.pv = pv
	}

	if x.total == 0 {
		return fail(errors.New("it contains no levels"))
	}

	// * The hub rebuilds with the current builder. Only older files need this one-time upgrade.
	// * Keep the reader query-only. A read-only volume can still answer maker queries by scanning.
	var one int
	switch err := db.QueryRow(`SELECT 1 FROM sqlite_schema WHERE type = 'index' AND name = 'levels_creator'`).Scan(&one); err {
	case nil:
	case sql.ErrNoRows:
		writer, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
		if err == nil {
			_, err = writer.Exec(creatorIndex)
			writer.Close()
		}
		if err != nil {
			log.Printf("index %s: could not add levels_creator, maker queries will scan levels: %v", path, err)
		} else {
			log.Printf("index %s: added levels_creator", path)
		}
	default:
		log.Printf("index %s: could not check levels_creator: %v", path, err)
	}

	return x, nil
}

func (x *Index) Close() error {
	x.mu.Lock()
	defer x.mu.Unlock()

	return x.db.Close()
}

// Swap makes x use the index file at path from now on (calls in progress finish on the old one first) and closes the old
// file. The new file is opened and checked before anything changes: on an error x is unchanged.
func (x *Index) Swap(path string) error {
	n, err := Open(path)
	if err != nil {
		return err
	}

	x.mu.Lock()
	old := x.db
	x.db, x.counts, x.total, x.fingerprint, x.prior, x.pv, x.prefixes, x.keypairs = n.db, n.counts, n.total, n.fingerprint, n.prior, n.pv, n.prefixes, n.keypairs
	x.mu.Unlock()

	return old.Close()
}

// Prior is the difficulty prior the index's buckets were made with, as a setting ("off", or "MEAN,STRENGTH").
func (x *Index) Prior() string {
	x.mu.RLock()
	defer x.mu.RUnlock()

	return x.prior
}

// Total is the number of levels in the index.
func (x *Index) Total() int64 {
	x.mu.RLock()
	defer x.mu.RUnlock()

	return x.total
}

// Counts returns how many levels each clear-rate percent (0..100) holds.
func (x *Index) Counts() [101]int64 {
	x.mu.RLock()
	defer x.mu.RUnlock()

	return x.counts
}

// Fingerprint identifies the set of levels: the same fingerprint plus the same seed means the same levels.
func (x *Index) Fingerprint() string {
	x.mu.RLock()
	defer x.mu.RUnlock()

	return x.fingerprint
}

// Each calls fn for every level in data ID order, stopping at the first error fn returns.
func (x *Index) Each(fn func(Level) error) error {
	x.mu.RLock()
	defer x.mu.RUnlock()

	rows, err := x.db.Query(`SELECT ` + levelColumns + ` FROM levels ORDER BY id`)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		l, err := x.scan(rows)
		if err != nil {
			return err
		}

		if err := fn(l); err != nil {
			return err
		}
	}

	return rows.Err()
}

type scanner interface{ Scan(dest ...any) error }

func (x *Index) scan(s scanner) (Level, error) {
	var (
		l            Level
		upload       int64
		c            capture
		sigRaw       int
		pfx, kp      int64
		expires, rev int64
		sig          []byte
	)

	if err := s.Scan(&l.Bucket, &l.ID, &l.Name, &l.Creator, &l.Clears, &l.Attempts, &l.Stars, &upload, &expires, &rev, &sig, &sigRaw, &pfx, &kp); err != nil {
		return Level{}, err
	}

	c = capture{Prefix: x.prefixes[pfx], ID: l.ID, Rev: rev, Expires: expires, Sig: sig, SigRaw: sigRaw == 1, KeyPair: x.keypairs[kp]}
	l.Upload = time.Unix(upload, 0).UTC()
	l.URL = c.URL()

	return l, nil
}

// ByID returns the level with that ID, or (nil, nil) if the index does not have it.
func (x *Index) ByID(id int64) (*Level, error) {
	x.mu.RLock()
	defer x.mu.RUnlock()

	l, err := x.scan(x.db.QueryRow(`SELECT `+levelColumns+` FROM levels WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	return &l, nil
}

func (x *Index) list(n int, skip func(int64) bool, query string, args ...any) ([]Level, error) {
	if n <= 0 {
		return nil, nil
	}

	x.mu.RLock()
	defer x.mu.RUnlock()

	rows, err := x.db.Query(`SELECT `+levelColumns+` FROM levels `+query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Level

	for rows.Next() {
		l, err := x.scan(rows)
		if err != nil {
			return nil, err
		}

		if skip != nil && skip(l.ID) {
			continue
		}

		out = append(out, l)
		if len(out) == n {
			break
		}
	}

	return out, rows.Err()
}

// Newest returns levels by upload time, newest first.
func (x *Index) Newest(offset, n int) ([]Level, error) {
	return x.list(n, nil, `ORDER BY upload DESC, id LIMIT ? OFFSET ?`, n, max(offset, 0))
}

// TopStars returns levels by star count, most first.
func (x *Index) TopStars(offset, n int) ([]Level, error) {
	return x.list(n, nil, `ORDER BY stars DESC, id LIMIT ? OFFSET ?`, n, max(offset, 0))
}

// ByCreator returns up to n courses of one maker, newest ID first, skipping unavailable levels.
func (x *Index) ByCreator(pid int64, n int, skip func(int64) bool) ([]Level, error) {
	// * Sort just this maker's IDs. Unary + keeps SQLite from walking levels_id backwards
	// * across the whole archive looking for another match on a legacy read-only file.
	return x.list(n, skip, `WHERE creator = ? ORDER BY +id DESC`, pid)
}

// Sample draws up to n distinct levels whose clear rate is between lo and hi percent (inclusive). skip may exclude levels
// (for example ones known to have no capture).
//
// In an index built without a difficulty prior this is uniform over all levels in the range. In one built with a prior it is
// weighted by confidence: candidates are drawn uniformly from the range widened by difficulty.Margin points on each side,
// and each is accepted with the probability that its true clear rate lies in lo..hi (difficulty.Prior.InRange). A level
// with many attempts is almost always in its own range and almost never in the next; a level with few attempts is placed in
// a wider range, in proportion to how little is known about it. A whole-scale request (0..100) is not weighted.
//
// It uses one algorithm for every n, so with the same Source a longer request starts with exactly the levels of a shorter
// one: asking for 32 and then for 100 gives the same first 32. If the range holds fewer than n levels it returns all of them.
func (x *Index) Sample(src Source, lo, hi, n int, skip func(id int64) bool) ([]Level, error) {
	return x.sample(src, lo, hi, nil, 0, n, skip)
}

// Range is a request for SampleRange: Lo..Hi in whole percent as for Sample, optionally narrowed to an exact range (Fine,
// see SampleFine) and cut off below a floor.
type Range struct {
	Lo, Hi int
	Fine   *[2]float64 // nil: Lo..Hi
	Floor  float64     // fraction: no level whose score is below it is offered, however confident (0 = none)
}

// SampleRange is Sample or SampleFine with a floor: a level whose difficulty score is below r.Floor is never offered, and
// the draw does not look at buckets wholly below it. With no floor it gives exactly what Sample or SampleFine gives.
func (x *Index) SampleRange(src Source, r Range, n int, skip func(id int64) bool) ([]Level, error) {
	return x.sample(src, r.Lo, r.Hi, r.Fine, r.Floor, n, skip)
}

// SampleFine is Sample for an exact score range [from, to) given as fractions (0.005 = 0.5 %; a to of 1 or more includes 1),
// the form a pool band with decimal edges takes. Candidates come from the whole-percent buckets that cover the range; with a
// prior each is accepted with the probability that its true clear rate lies in [from, to) (difficulty.Prior.InFraction),
// without one only levels whose score lies in it are kept.
func (x *Index) SampleFine(src Source, from, to float64, n int, skip func(id int64) bool) ([]Level, error) {
	lo := int(math.Round(math.Max(from, 0) * 100))
	hi := int(math.Round(math.Min(to, 1) * 100))

	return x.sample(src, lo, hi, &[2]float64{from, to}, 0, n, skip)
}

func (x *Index) sample(src Source, lo, hi int, fine *[2]float64, floor float64, n int, skip func(id int64) bool) ([]Level, error) {
	lo, hi = max(lo, 0), min(hi, 100)
	if lo > hi || n <= 0 {
		return nil, nil
	}

	x.mu.RLock()
	defer x.mu.RUnlock()

	// * the weighted draw looks beyond the range, at levels whose rate is only probably (or possibly) inside it
	soft := x.pv.Strength > 0 && (fine != nil || !(lo <= 0 && hi >= 100))
	cLo, cHi, budget := lo, hi, n*40+200

	if soft {
		cLo, cHi = difficulty.Window(lo, hi)
		budget = n*80 + 400
	}

	// * buckets wholly below the floor hold no level that may be offered (a bucket is the score rounded to whole percent)
	if floor > 0 {
		cLo = max(cLo, int(math.Round(floor*100)))
		if cLo > cHi {
			return nil, nil
		}
	}

	var total int64
	for b := cLo; b <= cHi; b++ {
		total += x.counts[b]
	}

	if total == 0 {
		return nil, nil
	}

	out := make([]Level, 0, n)
	seen := make(map[int64]bool, n)

	for attempts := 0; len(out) < n && attempts < budget; attempts++ {
		k := int64(src.IntN(int(total)))

		// * one coin per candidate, drawn whether or not it is needed, so the stream never depends on the levels met
		var coin int

		if soft {
			coin = src.IntN(coinScale)
		}

		bucket := cLo
		for ; bucket < cHi && k >= x.counts[bucket]; bucket++ {
			k -= x.counts[bucket]
		}

		l, err := x.scan(x.db.QueryRow(`SELECT `+levelColumns+` FROM levels WHERE bucket = ? AND seq = ?`, bucket, k))
		if err != nil {
			return nil, fmt.Errorf("index: bucket %d position %d: %w", bucket, k, err)
		}

		rate, plays := float64(l.Clears)/float64(l.Attempts), float64(l.Attempts)

		switch {
		case soft && fine != nil:
			if float64(coin) >= x.pv.InFraction(rate, plays, fine[0], fine[1])*coinScale {
				continue
			}
		case soft:
			if float64(coin) >= x.pv.InRange(rate, plays, lo, hi)*coinScale {
				continue
			}
		case fine != nil:
			// * no prior: the exact edges, inside the whole-percent buckets that cover them
			if s := x.pv.Score(rate, plays); s < fine[0] || (s >= fine[1] && fine[1] < 1) {
				continue
			}
		}

		// * the floor is hard: a level below it is never offered, however likely its true rate is above
		if floor > 0 && x.pv.Score(rate, plays) < floor {
			continue
		}

		if seen[l.ID] || (skip != nil && skip(l.ID)) {
			continue
		}

		seen[l.ID] = true
		out = append(out, l)
	}

	return out, nil
}
