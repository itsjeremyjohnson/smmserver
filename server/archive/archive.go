// Package archive lets a server use the Archive Team's level files (the 7z archives named course-<id>.bin and
// course-<id>-metadata.json) from where they are on disk, without unpacking or copying them.
//
// `smm-server import-archive <folder>` scans the archives once and stores, in data/archive.sqlite, where every level and
// its metadata file start inside its archive (the 7z files must be stored, not compressed: reading is by position), plus a
// few numbers from each metadata file (maker, clears, attempts). Source then answers the questions the server asks of a
// level seed: a level's record and file, a random level by clear rate, and the levels of a maker, ahead of the network and
// the public archive services.
package archive

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	slashpath "path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/PretendoNetwork/super-mario-maker/archive/sevenzip"

	_ "modernc.org/sqlite"
)

// FileName is the store's name inside the data folder.
const FileName = "archive.sqlite"

const batchSize = 5000

var nameRe = regexp.MustCompile(`^course-(\d+)(\.bin|-metadata\.json)$`)

// ErrNoRank is returned by the clear-rate and maker questions before the ranking is built.
var ErrNoRank = errors.New("the clear-rate ranking is not built (run: smm-server import-archive <folder>)")

// Store is the position index of the archives.
type Store struct {
	db *sql.DB

	fmu   sync.Mutex
	files map[string]*os.File
	dir   string

	pmu     sync.Mutex // one writer of the pack (see AddCollected)
	packDir string     // where the packs live (see PackDir)
}

// Open opens (and creates) the store at path. dir is where the 7z files are; empty means the folder the last scan used.
func Open(path, dir string) (*Store, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}

	// * one connection: one writer, and a transaction must stay on one connection
	db.SetMaxOpenConns(1)

	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS archives (
		name TEXT PRIMARY KEY, size INTEGER NOT NULL, entries INTEGER NOT NULL, levels INTEGER NOT NULL, scanned_at INTEGER NOT NULL
	);
	CREATE TABLE IF NOT EXISTS levels (
		id INTEGER PRIMARY KEY,
		archive TEXT NOT NULL, off INTEGER NOT NULL, size INTEGER NOT NULL,   -- the level file
		moff INTEGER NOT NULL DEFAULT 0, msize INTEGER NOT NULL DEFAULT 0,    -- its metadata file (msize 0: none)
		creator INTEGER NOT NULL DEFAULT 0, clears INTEGER NOT NULL DEFAULT 0, attempts INTEGER NOT NULL DEFAULT 0,
		name TEXT NOT NULL DEFAULT '', stars INTEGER NOT NULL DEFAULT 0, upload INTEGER NOT NULL DEFAULT 0 -- upload: unix seconds
	);
	CREATE TABLE IF NOT EXISTS kv (k TEXT PRIMARY KEY, v TEXT NOT NULL);`)
	if err != nil {
		_ = db.Close()
		return nil, err
	}

	// * a store made before names, stars and upload times were kept: add the columns (scan again to fill them in)
	for _, col := range []string{"name TEXT NOT NULL DEFAULT ''", "stars INTEGER NOT NULL DEFAULT 0", "upload INTEGER NOT NULL DEFAULT 0", "sha TEXT NOT NULL DEFAULT ''"} {
		var have int

		_ = db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('levels') WHERE name = ?`, strings.Fields(col)[0]).Scan(&have)

		if have == 0 {
			if _, err := db.Exec(`ALTER TABLE levels ADD COLUMN ` + col); err != nil {
				_ = db.Close()
				return nil, err
			}
		}
	}

	s := &Store{db: db, dir: dir, packDir: PackDir(path)}

	if s.dir == "" {
		_ = db.QueryRow(`SELECT v FROM kv WHERE k = 'folder'`).Scan(&s.dir)
	}

	return s, nil
}

// Close closes the store and the archive files it opened.
func (s *Store) Close() error {
	s.fmu.Lock()
	for _, f := range s.files {
		_ = f.Close()
	}

	s.files = nil
	s.fmu.Unlock()

	return s.db.Close()
}

// Dir is the folder the 7z files are read from.
func (s *Store) Dir() string { return s.dir }

// IDsAfter returns up to limit IDs of levels whose file the archives hold, in ascending order, starting after the given ID.
func (s *Store) IDsAfter(after int64, limit int) ([]int64, error) {
	rows, err := s.db.Query(`SELECT id FROM levels WHERE id > ? AND size > 0 ORDER BY id LIMIT ?`, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []int64

	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}

		ids = append(ids, id)
	}

	return ids, rows.Err()
}

// Count returns how many levels are indexed, and how many have metadata.
func (s *Store) Count() (levels, withMeta int64, err error) {
	err = s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(msize > 0), 0) FROM levels`).Scan(&levels, &withMeta)

	return
}

// Options says how to scan.
type Options struct {
	Force bool                          // scan archives again even if they were scanned before
	Logf  func(format string, a ...any) // progress (nil for none)
}

// Result is what a scan did.
type Result struct {
	Archives, Skipped int // archives scanned, and ones scanned completely before
	Levels            int // levels found
	Added             int // levels new to the store
	NoMeta            int // levels without a readable metadata file
	Ignored           int // entries that are not levels or metadata
}

type pair struct{ bin, meta *sevenzip.Entry }

type metaSummary struct {
	Creator  int64  `json:"creator_pid"`
	Clears   int64  `json:"clears"`
	Attempts int64  `json:"total_attempts"`
	Stars    int64  `json:"stars"`
	Upload   int64  `json:"upload_time"` // a packed Nintendo time
	Name     string `json:"course_name"`
}

// Scan adds every .7z file of dir to the store. It carries on where an earlier scan stopped, and remembers dir.
func (s *Store) Scan(ctx context.Context, dir string, opt Options) (Result, error) {
	var res Result

	logf := opt.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}

	files, err := filepath.Glob(filepath.Join(dir, "*.7z"))
	if err != nil {
		return res, err
	}

	if len(files) == 0 {
		return res, fmt.Errorf("no .7z files in %s", dir)
	}

	sort.Strings(files)

	abs, err := filepath.Abs(dir)
	if err != nil {
		return res, err
	}

	if _, err := s.db.Exec(`INSERT INTO kv (k, v) VALUES ('folder', ?) ON CONFLICT(k) DO UPDATE SET v = excluded.v`, abs); err != nil {
		return res, err
	}

	s.dir = abs

	for _, path := range files {
		if err := ctx.Err(); err != nil {
			return res, err
		}

		if err := s.scanOne(ctx, path, opt, logf, &res); err != nil {
			return res, err
		}
	}

	return res, nil
}

func (s *Store) scanOne(ctx context.Context, path string, opt Options, logf func(string, ...any), res *Result) error {
	name := filepath.Base(path)

	a, err := sevenzip.Open(path)
	if err != nil {
		return fmt.Errorf("%s: %w (the archives must be stored, not compressed)", name, err)
	}
	defer a.Close()

	if !opt.Force {
		var size int64
		if err := s.db.QueryRow(`SELECT size FROM archives WHERE name = ?`, name).Scan(&size); err == nil && size == a.Size {
			res.Skipped++
			logf("%s: scanned before", name)

			return nil
		}
	}

	byID := map[int64]*pair{}

	for i := range a.Entries {
		e := &a.Entries[i]

		sub := nameRe.FindStringSubmatch(slashpath.Base(strings.ReplaceAll(e.Name, `\`, "/")))
		if sub == nil || e.Empty {
			res.Ignored++
			continue
		}

		id, err := strconv.ParseInt(sub[1], 10, 64)
		if err != nil || id <= 0 {
			res.Ignored++
			continue
		}

		p := byID[id]
		if p == nil {
			p = &pair{}
			byID[id] = p
		}

		if sub[2] == ".bin" {
			p.bin = e
		} else {
			p.meta = e
		}
	}

	ids := make([]int64, 0, len(byID))

	for id, p := range byID {
		if p.bin != nil {
			ids = append(ids, id)
		}
	}

	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	logf("%s: %d levels", name, len(ids))

	for start := 0; start < len(ids); start += batchSize {
		end := min(start+batchSize, len(ids))

		if err := ctx.Err(); err != nil {
			return err
		}

		added, nometa, err := s.storeBatch(a, name, ids[start:end], byID)
		if err != nil {
			return err
		}

		res.Added += added
		res.NoMeta += nometa

		if (start/batchSize)%20 == 19 || end == len(ids) {
			logf("%s: %d / %d", name, end, len(ids))
		}
	}

	res.Archives++
	res.Levels += len(ids)

	_, err = s.db.Exec(`INSERT INTO archives (name, size, entries, levels, scanned_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET size = excluded.size, entries = excluded.entries, levels = excluded.levels, scanned_at = excluded.scanned_at`,
		name, a.Size, len(a.Entries), len(ids), time.Now().Unix())

	return err
}

func (s *Store) storeBatch(a *sevenzip.Archive, name string, ids []int64, byID map[int64]*pair) (added, noMeta int, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, 0, err
	}

	defer func() { _ = tx.Rollback() }()

	// * a level that is in two archives keeps its first place; the metadata is filled in if the first had none
	// * scanning again (--again) fills in what an older scan did not keep (names, stars, upload times)
	st, err := tx.Prepare(`INSERT INTO levels (id, archive, off, size, moff, msize, creator, clears, attempts, name, stars, upload) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET moff = excluded.moff, msize = excluded.msize, creator = excluded.creator, clears = excluded.clears,
			attempts = excluded.attempts, name = excluded.name, stars = excluded.stars, upload = excluded.upload
			WHERE excluded.msize > 0 AND levels.archive = excluded.archive`)
	if err != nil {
		return 0, 0, err
	}
	defer st.Close()

	for _, id := range ids {
		p := byID[id]

		var (
			moff, msize int64
			ms          metaSummary
		)

		if p.meta != nil {
			if raw, err := a.Read(*p.meta); err == nil && parseSummary(raw, &ms) == nil {
				moff, msize = p.meta.Off, p.meta.Size
			}
		}

		if msize == 0 {
			noMeta++
		}

		r, err := st.Exec(id, name, p.bin.Off, p.bin.Size, moff, msize, ms.Creator, ms.Clears, ms.Attempts, ms.Name, ms.Stars, nintendoUnix(ms.Upload))
		if err != nil {
			return 0, 0, err
		}

		if n, _ := r.RowsAffected(); n > 0 {
			added++
		}
	}

	return added, noMeta, tx.Commit()
}
