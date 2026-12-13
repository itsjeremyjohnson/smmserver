package levelshare

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
)

// ErrNotReady is what a SeedSource returns while it cannot answer yet (the archive ranking is not built).
var ErrNotReady = errors.New("not ready")

// SeedSource lets a server that holds the whole archive answer what a seed answers: records, random levels by clear rate and
// a maker's levels. The records are the API-style JSON the level seeds use, with the hash of the level file in "sha256".
type SeedSource interface {
	// Active says whether this server counts as a seed now. When it does not, only level files are served.
	Active() bool
	Span() (levels, first, last int64, err error)
	Record(id int64) ([]byte, bool)
	Nth(n int64) ([]byte, bool, error)
	InRange(min, below float64, minAttempts int64) ([]byte, bool, error)
	Maker(pid int64) (total int64, records [][]byte, err error)
	// IDs lists up to limit IDs of levels this server holds, in ascending order, after the given one (how a server that wants to
	// become a seed learns what to ask for).
	IDs(after int64, limit int) ([]int64, error)
}

// MaxIDs is the most IDs one ids request returns.
const MaxIDs = 1000

func (h *Handler) seedOn() bool { return h.Seed != nil && h.Seed.Active() }

// serveSeed answers the seed requests (record, random, maker, and info with the counts). It reports false for a request that
// is not one of them.
func (h *Handler) serveSeed(w http.ResponseWriter, r *http.Request, rest string) bool {
	if !h.seedOn() {
		return false
	}

	kind, arg, _ := strings.Cut(rest, "/")

	switch {
	case kind == "info" && arg == "":
		levels, first, last, err := h.Seed.Span()
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return true
		}

		b, _ := json.Marshal(map[string]any{"kind": "smm-level-seed", "version": 1, "levels": levels, "first": first, "last": last})
		write(w, b, "no-store")
	case kind == "ids" && arg == "":
		after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)

		count, err := strconv.Atoi(r.URL.Query().Get("count"))
		if err != nil || count <= 0 || count > MaxIDs {
			count = MaxIDs
		}

		ids, err := h.Seed.IDs(max(after, 0), count)
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return true
		}

		if ids == nil {
			ids = []int64{}
		}

		b, _ := json.Marshal(map[string]any{"ids": ids})
		write(w, b, "no-store")
	case kind == "where" && h.Tracker != nil:
		h.serveWhere(w, r, arg)
	case kind == "have" && arg == "" && h.Tracker != nil && r.Method == http.MethodPost:
		h.serveHave(w, r)
	case kind == "record":
		id, ok := parseID(arg)
		if !ok {
			http.NotFound(w, r)
			return true
		}

		rec, found := h.Seed.Record(id)
		if !found {
			http.NotFound(w, r)
			return true
		}

		write(w, rec, "public, max-age=86400")
	case kind == "random" && arg == "":
		min, below, minAttempts, ok := parseRange(r)
		if !ok {
			http.Error(w, "use min and max (clear rate in percent, 0 to 100) and min_attempts", http.StatusBadRequest)
			return true
		}

		rec, found, err := h.Seed.InRange(min, below, minAttempts)
		h.answer(w, r, rec, found, err, "no-store")
	case kind == "random":
		n, err := strconv.ParseInt(arg, 10, 64)
		if err != nil || n < 0 {
			http.NotFound(w, r)
			return true
		}

		rec, found, err := h.Seed.Nth(n)
		h.answer(w, r, rec, found, err, "no-store")
	case kind == "maker":
		pid, ok := parseID(arg)
		if !ok {
			http.NotFound(w, r)
			return true
		}

		total, records, err := h.Seed.Maker(pid)
		if errors.Is(err, ErrNotReady) {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return true
		}

		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return true
		}

		list := make([]json.RawMessage, 0, len(records))
		for _, rec := range records {
			list = append(list, rec)
		}

		b, _ := json.Marshal(map[string]any{"total": total, "levels": list})
		write(w, b, "public, max-age=3600")
	default:
		return false
	}

	return true
}

func (h *Handler) answer(w http.ResponseWriter, r *http.Request, rec []byte, found bool, err error, cache string) {
	switch {
	case errors.Is(err, ErrNotReady):
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
	case err != nil:
		http.Error(w, "internal error", http.StatusInternalServerError)
	case !found:
		http.NotFound(w, r)
	default:
		write(w, rec, cache)
	}
}

func write(w http.ResponseWriter, b []byte, cache string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", cache)
	_, _ = w.Write(b)
}

func parseID(s string) (int64, bool) {
	id, err := strconv.ParseInt(s, 10, 64)

	return id, err == nil && id > 0 && strconv.FormatInt(id, 10) == s
}

// parseRange reads ?min=<percent>&max=<percent>&min_attempts=<n> as a seed does: min and below are fractions of 1, below 0
// meaning no upper limit (max=100).
func parseRange(r *http.Request) (min, below float64, minAttempts int64, ok bool) {
	for name, v := range r.URL.Query() {
		switch name {
		case "min", "max":
			p, err := strconv.ParseFloat(v[0], 64)
			if err != nil || !(p >= 0 && p <= 100) {
				return 0, 0, 0, false
			}

			switch {
			case name == "min":
				min = p / 100
			case p == 0:
				return 0, 0, 0, false // nothing is under 0 %
			case p < 100:
				below = p / 100
			}
		case "min_attempts":
			n, err := strconv.ParseInt(v[0], 10, 64)
			if err != nil {
				return 0, 0, 0, false
			}

			minAttempts = n
		default:
			return 0, 0, 0, false
		}
	}

	return min, below, minAttempts, true
}

// Synced says whether a server holding own levels has what the seeds it compared itself with hold: at least 99.9 % of the
// largest of their counts (a few levels the archives lack on one side, such as a placeholder file, do not matter). With no
// seed to compare with it is not synced.
func Synced(own int64, seeds []int64) bool {
	if len(seeds) == 0 || own <= 0 {
		return false
	}

	most := int64(0)
	for _, n := range seeds {
		most = max(most, n)
	}

	return most > 0 && own*1000 >= most*999
}

// Decide says whether a server that holds ownBins level files and ownMeta level records is synced, from what it can compare
// itself with. The signed release says how many levels the archive has (it is made by the admin, so no seed has to be online);
// without one, the counts the seeds report are used. decided is false when there is nothing to compare with: the server
// keeps its state.
func Decide(ownBins, ownMeta, release int64, seeds []int64) (synced, decided bool) {
	if release > 0 {
		return Synced(ownMeta, []int64{release}) && Synced(ownBins, []int64{release}), true
	}

	if len(seeds) > 0 {
		return Synced(ownBins, seeds), true
	}

	return false, false
}
