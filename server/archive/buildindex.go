package archive

import (
	"fmt"
	"time"

	"github.com/PretendoNetwork/super-mario-maker/index"
)

// The index describes each level with a capture URL, which is what the Wayback Machine held. A level read from the archive
// files has none, so the index gets a plain stand-in of the same shape: the level is found by the number in it, and the stand-in
// is never asked for (the archive files come before the Wayback Machine). The prefix and key pair are the same for every
// level, so they are stored once and the index stays small.
const captureFmt = "https://archive.invalid/10.WUP_AMAJ_datastore/ds/1/data/%011d-00001?Expires=0&Signature=AAAA&Key-Pair-Id=ARCHIVEFILES"

// KeyIndexBuilt is the kv key that remembers the index file this store built (so a later build may replace it, and an index
// of someone else's is left alone).
const keyIndexBuilt = "index_built"

// IndexBuiltAt returns when this store last built the index at path, or the zero time.
func (s *Store) IndexBuiltAt() time.Time {
	var v string
	if s.db.QueryRow(`SELECT v FROM kv WHERE k = ?`, keyIndexBuilt).Scan(&v) != nil {
		return time.Time{}
	}

	t, _ := time.Parse(time.RFC3339, v)

	return t
}

// MissingDetails returns how many levels have a metadata file but no upload time kept: they were scanned before names, stars
// and upload times were kept, so a scan with --again is needed before the index can describe them.
func (s *Store) MissingDetails() (n int64, err error) {
	err = s.db.QueryRow(`SELECT COUNT(*) FROM levels WHERE msize > 0 AND upload = 0`).Scan(&n)

	return
}

// BuildIndex writes the whole-archive index of the levels that have a metadata file and were attempted at least once (a level
// nobody played has no clear rate to sort by). It writes to path and replaces it only when it is finished.
func (s *Store) BuildIndex(path string, logf func(format string, a ...any)) (index.Stats, error) {
	b, err := index.Create(path)
	if err != nil {
		return index.Stats{}, err
	}

	rows, err := s.db.Query(`SELECT id, name, creator, clears, attempts, stars, upload FROM levels WHERE msize > 0 AND attempts > 0 ORDER BY id`)
	if err != nil {
		b.Abort()
		return index.Stats{}, err
	}

	n := 0

	for rows.Next() {
		var (
			r      index.Record
			upload int64
		)

		if err := rows.Scan(&r.ID, &r.Name, &r.Creator, &r.Clears, &r.Attempts, &r.Stars, &upload); err != nil {
			rows.Close()
			b.Abort()

			return index.Stats{}, err
		}

		r.Upload = time.Unix(upload, 0).UTC()
		r.URL = fmt.Sprintf(captureFmt, r.ID)

		if err := b.Add(r); err != nil {
			if _, skip := err.(*index.SkipError); !skip {
				rows.Close()
				b.Abort()

				return index.Stats{}, err
			}
		}

		if n++; n%1000000 == 0 && logf != nil {
			logf("index: %d levels read", n)
		}
	}

	if err := rows.Close(); err != nil {
		b.Abort()
		return index.Stats{}, err
	}

	st, err := b.Finish()
	if err != nil {
		return st, err
	}

	_, err = s.db.Exec(`INSERT INTO kv (k, v) VALUES (?, ?) ON CONFLICT(k) DO UPDATE SET v = excluded.v`, keyIndexBuilt, time.Now().UTC().Format(time.RFC3339))

	return st, err
}
