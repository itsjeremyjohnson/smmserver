package levelshare

import (
	"crypto/ed25519"
	"database/sql"
	"encoding/json"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	_ "modernc.org/sqlite" // registers the "sqlite" driver

	"github.com/PretendoNetwork/super-mario-maker/hubclient"
)

// A server that is a seed also keeps the list of who holds which level, the way a torrent tracker does: servers report the
// levels they hold (signed with their key) and a server that needs a level asks who has it. Only server IDs are kept, never
// addresses: an address comes from the directory's list, which each holder's own key vouches for.

const (
	maxHoldersPerLevel = 20
	maxHaveBatch       = 5000
	maxHoldersAnswered = 8
	holderAge          = 14 * 24 * time.Hour // how long a report counts
)

// Directory says which servers are online and what their keys are.
type Directory interface {
	KeyOf(server string) (ed25519.PublicKey, bool)
}

// Tracker is the holders list of a seed.
type Tracker struct {
	db   *sql.DB
	Keys Directory
	Held func(id int64) bool // whether this server holds the level itself (reports for other levels are ignored)
}

// OpenTracker opens (or creates) the holders list in the file at path.
func OpenTracker(path string, keys Directory, held func(id int64) bool) (*Tracker, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, err
	}

	db.SetMaxOpenConns(1)

	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS holders (
		level  INTEGER NOT NULL,
		server TEXT    NOT NULL,
		at     INTEGER NOT NULL, -- unix seconds of the last report
		PRIMARY KEY (level, server)
	) WITHOUT ROWID`); err != nil {
		_ = db.Close()
		return nil, err
	}

	return &Tracker{db: db, Keys: keys, Held: held}, nil
}

// Close closes the list.
func (t *Tracker) Close() error { return t.db.Close() }

// Add records that a server holds these levels. Levels this server does not hold itself are ignored (a list for a level
// nobody asks about is not needed, and it keeps a bad server from filling the table). It returns how many were kept.
func (t *Tracker) Add(server string, ids []int64, now int64) (int, error) {
	if len(ids) > maxHaveBatch {
		ids = ids[:maxHaveBatch]
	}

	tx, err := t.db.Begin()
	if err != nil {
		return 0, err
	}

	defer func() { _ = tx.Rollback() }()

	n := 0

	for _, id := range ids {
		if id <= 0 || (t.Held != nil && !t.Held(id)) {
			continue
		}

		if _, err := tx.Exec(`INSERT INTO holders (level, server, at) VALUES (?, ?, ?)
			ON CONFLICT(level, server) DO UPDATE SET at = excluded.at`, id, server, now); err != nil {
			return 0, err
		}

		// * the newest reports are the likeliest to still be online
		if _, err := tx.Exec(`DELETE FROM holders WHERE level = ? AND server NOT IN
			(SELECT server FROM holders WHERE level = ? ORDER BY at DESC, server LIMIT ?)`, id, id, maxHoldersPerLevel); err != nil {
			return 0, err
		}

		n++
	}

	return n, tx.Commit()
}

// Where returns the servers that reported the level recently and are online now, in random order, at most eight.
func (t *Tracker) Where(id int64, now time.Time) ([]string, error) {
	rows, err := t.db.Query(`SELECT server FROM holders WHERE level = ? AND at >= ? ORDER BY at DESC, server`, id, now.Add(-holderAge).Unix())
	if err != nil {
		return nil, err
	}

	defer rows.Close()

	out := []string{}

	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}

		if _, listed := t.Keys.KeyOf(s); listed {
			out = append(out, s)
		}
	}

	rand.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })

	if len(out) > maxHoldersAnswered {
		out = out[:maxHoldersAnswered]
	}

	return out, rows.Err()
}

// serveWhere answers GET /levels/v1/where/<id>.
func (h *Handler) serveWhere(w http.ResponseWriter, r *http.Request, arg string) {
	id, ok := parseID(arg)
	if !ok {
		http.NotFound(w, r)
		return
	}

	holders, err := h.Tracker.Where(id, time.Now())
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	b, _ := json.Marshal(map[string]any{"holders": holders})
	write(w, b, "no-store")
}

// serveHave takes a server's signed report of the levels it holds: POST /levels/v1/have {"levels":[ids]}.
func (h *Handler) serveHave(w http.ResponseWriter, r *http.Request) {
	server := strings.ToUpper(r.Header.Get(hubclient.HeaderServer))

	key, ok := h.Tracker.Keys.KeyOf(server)
	if !ok {
		http.Error(w, "this server is not in the directory's list", http.StatusForbidden)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 256<<10))
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	if err := hubclient.VerifyRequest(key, r.Method, r.URL.RequestURI(), r.Header, body, time.Now()); err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}

	var req struct {
		Levels []int64 `json:"levels"`
	}

	if json.Unmarshal(body, &req) != nil || len(req.Levels) == 0 {
		http.Error(w, "send {\"levels\":[ids]}", http.StatusBadRequest)
		return
	}

	n, err := h.Tracker.Add(server, req.Levels, time.Now().Unix())
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	b, _ := json.Marshal(map[string]int{"kept": n})
	write(w, b, "no-store")
}
