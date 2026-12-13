package ledger

import (
	"database/sql"
	"errors"
	"fmt"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

// Fold computes the network's totals from the ledgers a server holds (design section 4.4), incrementally, because ledgers only
// grow. Nothing is merged centrally: every server gets the same numbers from the same ledgers, in any order they arrive.
//
//	attempts, clears   sum of the play entries
//	stars              distinct PNIDs (ignoring case) with a star entry
//	world record       the lowest clear time; tie: earliest entry time, then lower server ID, then lower entry number
//	first clear        the earliest play with a clear, same tie-break
//	uploads            upload entries (for a level in the writer's own ID range) without a later withdraw
//	players            the latest player entry per PNID (the latest time; tie: higher server ID, then higher entry number)
//
// The archived 2021 numbers are not in any ledger: a server shows archived + network.
type Fold struct{ db *sql.DB }

// FoldOptions says what to leave out: banned servers and players are counted as if their entries did not exist.
type FoldOptions struct {
	BannedServer func(server uint16) bool
	BannedPlayer func(pnidKey string) bool
}

// LevelTotals is what the ledgers add up to for one level.
type LevelTotals struct {
	DataID   int64
	Attempts int64
	Clears   int64
	Stars    int64

	// RecordMs is the world record in milliseconds (0 = nobody has cleared it); RecordPNID, RecordTime and RecordServer say who
	// set it, when, and on which server.
	RecordMs     int64
	RecordPNID   string
	RecordTime   int64
	RecordServer uint16

	FirstClearPNID   string
	FirstClearTime   int64
	FirstClearServer uint16
}

// Upload is a level uploaded on a server of the network.
type Upload struct {
	DataID    int64
	Server    uint16
	PNID      string
	Time      int64
	Blob      [32]byte // SHA-256 of the upload blob
	Withdrawn bool
}

// Player is a player's latest name and Mii.
type Player struct {
	PNID string
	Mii  [32]byte // SHA-256 of the Mii blob
	Time int64
}

// OpenFold opens (or creates) the totals database in the file at path.
func OpenFold(path string) (*Fold, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, err
	}

	db.SetMaxOpenConns(1)

	for _, q := range schema {
		if _, err := db.Exec(q); err != nil {
			_ = db.Close()
			return nil, err
		}
	}

	return &Fold{db: db}, nil
}

var schema = []string{
	`CREATE TABLE IF NOT EXISTS fold_progress (server INTEGER PRIMARY KEY, count INTEGER NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS net_levels (
		data_id INTEGER PRIMARY KEY, attempts INTEGER NOT NULL DEFAULT 0, clears INTEGER NOT NULL DEFAULT 0, stars INTEGER NOT NULL DEFAULT 0,
		wr_ms INTEGER NOT NULL DEFAULT 0, wr_pnid TEXT NOT NULL DEFAULT '', wr_time INTEGER NOT NULL DEFAULT 0, wr_server INTEGER NOT NULL DEFAULT 0, wr_n INTEGER NOT NULL DEFAULT 0,
		fc_pnid TEXT NOT NULL DEFAULT '', fc_time INTEGER NOT NULL DEFAULT 0, fc_server INTEGER NOT NULL DEFAULT 0, fc_n INTEGER NOT NULL DEFAULT 0)`,
	`CREATE TABLE IF NOT EXISTS net_stars (data_id INTEGER NOT NULL, pnid_key TEXT NOT NULL, PRIMARY KEY (data_id, pnid_key)) WITHOUT ROWID`,
	`CREATE TABLE IF NOT EXISTS net_uploads (
		data_id INTEGER PRIMARY KEY, server INTEGER NOT NULL, pnid TEXT NOT NULL, time INTEGER NOT NULL, blob BLOB NOT NULL, withdrawn INTEGER NOT NULL DEFAULT 0)`,
	`CREATE TABLE IF NOT EXISTS net_players (
		pnid_key TEXT PRIMARY KEY, pnid TEXT NOT NULL, mii BLOB NOT NULL, time INTEGER NOT NULL, server INTEGER NOT NULL, n INTEGER NOT NULL)`,
}

// Close closes the database.
func (f *Fold) Close() error { return f.db.Close() }

// Apply folds the entries every ledger in the store holds that were not folded yet. It returns how many entries it read.
func (f *Fold) Apply(st *Store, opt FoldOptions) (int64, error) {
	var total int64

	for _, id := range st.Servers() {
		if opt.BannedServer != nil && opt.BannedServer(id) {
			continue
		}

		l, err := st.Ledger(id)
		if err != nil {
			return total, err
		}

		n, err := f.applyLedger(l, opt)
		total += n

		if err != nil {
			return total, fmt.Errorf("ledger %04X: %w", id, err)
		}
	}

	return total, nil
}

func (f *Fold) applyLedger(l *Ledger, opt FoldOptions) (int64, error) {
	var done int64

	if err := f.db.QueryRow(`SELECT count FROM fold_progress WHERE server = ?`, l.Server).Scan(&done); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}

	count := l.Count()
	if count <= done {
		return 0, nil
	}

	tx, err := f.db.Begin()
	if err != nil {
		return 0, err
	}

	defer func() { _ = tx.Rollback() }()

	if err := l.Read(done, func(n int64, e Entry) error {
		if n >= count {
			return nil
		}

		return foldEntry(tx, l.Server, n, e, opt)
	}); err != nil {
		return 0, err
	}

	if _, err := tx.Exec(`INSERT INTO fold_progress (server, count) VALUES (?, ?) ON CONFLICT(server) DO UPDATE SET count = excluded.count`, l.Server, count); err != nil {
		return 0, err
	}

	return count - done, tx.Commit()
}

type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

func foldEntry(x execer, server uint16, n int64, e Entry, opt FoldOptions) error {
	if !e.Known() {
		return nil
	}

	key := PNIDKey(e.PNID)
	if opt.BannedPlayer != nil && e.PNID != "" && opt.BannedPlayer(key) {
		return nil
	}

	switch e.Action {
	case ActionPlayer:
		// * the latest entry per player wins: later time, then higher server ID, then higher entry number
		_, err := x.Exec(`INSERT INTO net_players (pnid_key, pnid, mii, time, server, n) VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT(pnid_key) DO UPDATE SET pnid = excluded.pnid, mii = excluded.mii, time = excluded.time, server = excluded.server, n = excluded.n
			WHERE (excluded.time, excluded.server, excluded.n) > (net_players.time, net_players.server, net_players.n)`,
			key, e.PNID, e.Hash[:], e.Time, server, n)

		return err
	case ActionPlay:
		if _, err := x.Exec(`INSERT INTO net_levels (data_id) VALUES (?) ON CONFLICT(data_id) DO NOTHING`, e.DataID); err != nil {
			return err
		}

		if _, err := x.Exec(`UPDATE net_levels SET attempts = attempts + ?, clears = clears + ? WHERE data_id = ?`, e.Attempts, e.Clears, e.DataID); err != nil {
			return err
		}

		if e.Clears == 0 {
			return nil
		}

		// * the first clear: the earliest play with a clear, ties by lower server ID then lower entry number
		if _, err := x.Exec(`UPDATE net_levels SET fc_pnid = ?, fc_time = ?, fc_server = ?, fc_n = ?
			WHERE data_id = ? AND (fc_pnid = '' OR (?, ?, ?) < (fc_time, fc_server, fc_n))`,
			e.PNID, e.Time, server, n, e.DataID, e.Time, server, n); err != nil {
			return err
		}

		// * the world record: the lowest time, ties by earliest entry, then lower server ID, then lower entry number
		if e.BestMs > 0 {
			_, err := x.Exec(`UPDATE net_levels SET wr_ms = ?, wr_pnid = ?, wr_time = ?, wr_server = ?, wr_n = ?
				WHERE data_id = ? AND (wr_ms = 0 OR (?, ?, ?, ?) < (wr_ms, wr_time, wr_server, wr_n))`,
				e.BestMs, e.PNID, e.Time, server, n, e.DataID, e.BestMs, e.Time, server, n)

			return err
		}

		return nil
	case ActionStar:
		res, err := x.Exec(`INSERT INTO net_stars (data_id, pnid_key) VALUES (?, ?) ON CONFLICT DO NOTHING`, e.DataID, key)
		if err != nil {
			return err
		}

		if added, _ := res.RowsAffected(); added == 0 {
			return nil // this player starred the level already
		}

		if _, err := x.Exec(`INSERT INTO net_levels (data_id) VALUES (?) ON CONFLICT(data_id) DO NOTHING`, e.DataID); err != nil {
			return err
		}

		_, err = x.Exec(`UPDATE net_levels SET stars = stars + 1 WHERE data_id = ?`, e.DataID)

		return err
	case ActionUpload:
		// * only for a level in the writer's own ID range; the first upload of an ID stands
		if uint64(server) != e.DataID>>32 {
			return nil
		}

		_, err := x.Exec(`INSERT INTO net_uploads (data_id, server, pnid, time, blob) VALUES (?, ?, ?, ?, ?) ON CONFLICT(data_id) DO NOTHING`,
			e.DataID, server, e.PNID, e.Time, e.Hash[:])

		return err
	case ActionWithdraw:
		if uint64(server) != e.DataID>>32 {
			return nil
		}

		_, err := x.Exec(`UPDATE net_uploads SET withdrawn = 1 WHERE data_id = ? AND server = ?`, e.DataID, server)

		return err
	}

	return nil
}

// Rebuild forgets every total and folds the ledgers again: what to do when a server or a player has been banned, or after a
// change of the rules.
func (f *Fold) Rebuild(st *Store, opt FoldOptions) error {
	for _, t := range []string{"fold_progress", "net_levels", "net_stars", "net_uploads", "net_players"} {
		if _, err := f.db.Exec(`DELETE FROM ` + t); err != nil {
			return err
		}
	}

	_, err := f.Apply(st, opt)

	return err
}

// Level returns the network's totals for a level (false when no entry mentions it).
func (f *Fold) Level(dataID int64) (LevelTotals, bool, error) {
	var t LevelTotals

	var wrServer, fcServer, wrN, fcN int64

	err := f.db.QueryRow(`SELECT data_id, attempts, clears, stars, wr_ms, wr_pnid, wr_time, wr_server, wr_n, fc_pnid, fc_time, fc_server, fc_n FROM net_levels WHERE data_id = ?`, dataID).
		Scan(&t.DataID, &t.Attempts, &t.Clears, &t.Stars, &t.RecordMs, &t.RecordPNID, &t.RecordTime, &wrServer, &wrN, &t.FirstClearPNID, &t.FirstClearTime, &fcServer, &fcN)
	if errors.Is(err, sql.ErrNoRows) {
		return LevelTotals{}, false, nil
	}

	t.RecordServer, t.FirstClearServer = uint16(wrServer), uint16(fcServer)

	return t, err == nil, err
}

// Upload returns an uploaded level.
func (f *Fold) Upload(dataID int64) (Upload, bool, error) {
	var (
		u      Upload
		server int64
		blob   []byte
		w      int
	)

	err := f.db.QueryRow(`SELECT data_id, server, pnid, time, blob, withdrawn FROM net_uploads WHERE data_id = ?`, dataID).Scan(&u.DataID, &server, &u.PNID, &u.Time, &blob, &w)
	if errors.Is(err, sql.ErrNoRows) {
		return Upload{}, false, nil
	}

	if err != nil {
		return Upload{}, false, err
	}

	u.Server, u.Withdrawn = uint16(server), w != 0
	copy(u.Blob[:], blob)

	return u, true, nil
}

// Uploads lists the uploaded levels that were not withdrawn, newest first, from the given position (an offset).
func (f *Fold) Uploads(limit, offset int) ([]Upload, error) {
	rows, err := f.db.Query(`SELECT data_id FROM net_uploads WHERE withdrawn = 0 ORDER BY time DESC, data_id DESC LIMIT ? OFFSET ?`, limit, offset)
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

	var out []Upload

	for _, id := range ids {
		if u, ok, err := f.Upload(id); err != nil {
			return nil, err
		} else if ok {
			out = append(out, u)
		}
	}

	return out, nil
}

// Player returns a player's latest name and Mii, found by PNID in any letter case.
func (f *Fold) Player(pnid string) (Player, bool, error) {
	var (
		p   Player
		mii []byte
	)

	err := f.db.QueryRow(`SELECT pnid, mii, time FROM net_players WHERE pnid_key = ?`, PNIDKey(pnid)).Scan(&p.PNID, &mii, &p.Time)
	if errors.Is(err, sql.ErrNoRows) {
		return Player{}, false, nil
	}

	if err != nil {
		return Player{}, false, err
	}

	copy(p.Mii[:], mii)

	return p, true, nil
}

// WantedBlobs lists the blobs the shared (not withdrawn) uploads need: their upload blobs and their creators' Miis.
func (f *Fold) WantedBlobs() ([][32]byte, error) {
	rows, err := f.db.Query(`SELECT blob FROM net_uploads WHERE withdrawn = 0
		UNION SELECT mii FROM net_players WHERE pnid_key IN (SELECT lower(pnid) FROM net_uploads WHERE withdrawn = 0)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out [][32]byte

	for rows.Next() {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			return nil, err
		}

		if len(b) == 32 && [32]byte(b) != ([32]byte{}) {
			out = append(out, [32]byte(b))
		}
	}

	return out, rows.Err()
}

// Withdrawn lists the levels whose uploader withdrew them.
func (f *Fold) Withdrawn() ([]int64, error) {
	rows, err := f.db.Query(`SELECT data_id FROM net_uploads WHERE withdrawn = 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []int64

	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}

		out = append(out, id)
	}

	return out, rows.Err()
}
