package ledger

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"slices"
	"sync"
	"time"
)

// Recorder writes this server's own ledger from what happens in the game. Plays are written once per session on a level: the
// counts of a player on a level are gathered and written when the player has been quiet for a while (a 100 Mario Challenge
// writes about one entry per level). Everything is recorded by PNID, never by player ID: PIDs stay on the home server.
type Recorder struct {
	Ledger *Ledger
	Key    ed25519.PrivateKey
	Now    func() time.Time // defaults to time.Now
	Idle   time.Duration    // how long a player is quiet on a level before the session is written (default 2 minutes)
	Logf   func(format string, args ...any)

	mu       sync.Mutex
	sessions map[sessionKey]*session
	players  map[string][32]byte // PNID key -> the Mii hash last written for the player
	loaded   bool
	pending  []Entry
}

type sessionKey struct {
	pnid  string // PNID key (lower case)
	level uint64
}

type session struct {
	pnid     string
	attempts int64
	clears   int64
	bestMs   int64
	last     time.Time
}

func (r *Recorder) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}

	return time.Now()
}

func (r *Recorder) logf(f string, a ...any) {
	if r.Logf != nil {
		r.Logf(f, a...)
	}
}

// Load reads the ledger to learn which players it names already. Call it before the hooks start so the first game event does not
// wait for it; it is also done on first use if not.
func (r *Recorder) Load() {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.load()
}

// load learns which players this ledger has an entry for already, so a restart does not write them again.
func (r *Recorder) load() {
	if r.loaded {
		return
	}

	r.loaded = true
	r.sessions, r.players = map[sessionKey]*session{}, map[string][32]byte{}

	if err := r.Ledger.Read(0, func(_ int64, e Entry) error {
		if e.Known() && e.Action == ActionPlayer {
			r.players[PNIDKey(e.PNID)] = e.Hash
		}

		return nil
	}); err != nil {
		r.logf("activity: cannot read the ledger: %v", err)
	}
}

// Player says a player is on this server, with the SHA-256 of their Mii blob (zeros if it is not known): written the first
// time a player is seen and whenever the Mii changes.
func (r *Recorder) Player(pnid string, mii [32]byte) {
	if !IsValidPNID(pnid) {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	r.load()

	key := PNIDKey(pnid)

	if have, ok := r.players[key]; ok && (have == mii || mii == [32]byte{}) {
		return
	}

	r.players[key] = mii
	r.pending = append(r.pending, Entry{Action: ActionPlayer, Time: uint32(r.now().Unix()), PNID: pnid, Hash: mii})
}

// Attempts adds a player's attempts and clears on a level to their session.
func (r *Recorder) Attempts(pnid string, level uint64, attempts, clears int64) {
	if attempts <= 0 && clears <= 0 {
		return
	}

	r.touch(pnid, level, func(s *session) {
		s.attempts += max(attempts, 0)
		s.clears += max(clears, 0)
	})
}

// ClearTime says a player cleared a level in the given milliseconds; the session keeps the fastest.
func (r *Recorder) ClearTime(pnid string, level uint64, ms int64) {
	if ms <= 0 {
		return
	}

	r.touch(pnid, level, func(s *session) {
		if s.bestMs == 0 || ms < s.bestMs {
			s.bestMs = ms
		}
	})
}

// add queues an entry for the next flush, stamped with the current time.
func (r *Recorder) add(e Entry) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.load()

	e.Time = uint32(r.now().Unix())
	r.pending = append(r.pending, e)
}

// Star says a player starred a level.
func (r *Recorder) Star(pnid string, level uint64) {
	if IsValidPNID(pnid) && checkDataID(level) == nil {
		r.add(Entry{Action: ActionStar, PNID: pnid, DataID: level})
	}
}

// Upload says a player uploaded a level on this server (the level's ID is in this server's range); blob is the SHA-256 of the
// upload blob, which the caller keeps in the store.
func (r *Recorder) Upload(pnid string, level uint64, blob [32]byte) {
	if IsValidPNID(pnid) && level>>32 == uint64(r.Ledger.Server) {
		r.add(Entry{Action: ActionUpload, PNID: pnid, DataID: level, Hash: blob})
	}
}

// Withdraw says the creator deleted a level of this server in the game.
func (r *Recorder) Withdraw(pnid string, level uint64) {
	if IsValidPNID(pnid) && level>>32 == uint64(r.Ledger.Server) {
		r.add(Entry{Action: ActionWithdraw, PNID: pnid, DataID: level})
	}
}

func (r *Recorder) touch(pnid string, level uint64, fn func(*session)) {
	if !IsValidPNID(pnid) || checkDataID(level) != nil {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	r.load()

	k := sessionKey{PNIDKey(pnid), level}

	s := r.sessions[k]
	if s == nil {
		s = &session{pnid: pnid}
		r.sessions[k] = s
	}

	fn(s)

	s.last = r.now()
}

// Flush writes what is pending: entries for stars, players and uploads, and the sessions that have been quiet for the idle
// time (all of them with all = true, as when the server stops). It signs the head if anything was written. It returns how many
// entries it wrote.
func (r *Recorder) Flush(all bool) (int, error) {
	r.mu.Lock()
	r.load()

	idle := r.Idle
	if idle <= 0 {
		idle = 2 * time.Minute
	}

	now := r.now()
	out := r.pending
	r.pending = nil

	for k, s := range r.sessions {
		if !all && now.Sub(s.last) < idle {
			continue
		}

		delete(r.sessions, k)

		// * a clear time without a counted clear still means a clear (and so at least one attempt)
		if s.bestMs > 0 && s.clears == 0 {
			s.clears = 1
		}

		s.attempts = max(s.attempts, s.clears)

		if s.attempts == 0 {
			continue
		}

		// * a session is a u16 count: a longer one is written as several entries
		attempts, clears, best := s.attempts, s.clears, s.bestMs

		for attempts > 0 || clears > 0 {
			a, c := min(attempts, 0xffff), min(clears, 0xffff)
			attempts, clears = attempts-a, clears-c

			e := Entry{Action: ActionPlay, Time: uint32(s.last.Unix()), PNID: s.pnid, DataID: k.level, Attempts: uint16(a), Clears: uint16(c)}
			if c > 0 && best > 0 {
				e.BestMs, best = uint32(min(best, 0xffffffff)), 0
			}

			out = append(out, e)
		}
	}

	r.mu.Unlock()

	if len(out) == 0 {
		return 0, nil
	}

	// * entries are written in time order
	slices.SortStableFunc(out, func(a, b Entry) int { return cmp.Compare(a.Time, b.Time) })

	now32 := uint32(now.Unix())

	if err := r.Ledger.Append(r.Key, out, now32); err != nil {
		r.mu.Lock()
		r.pending = append(out, r.pending...) // keep them for the next try
		r.mu.Unlock()

		return 0, err
	}

	return len(out), r.Ledger.SignHead(r.Key, now32)
}

// Run flushes every half minute until ctx ends, then writes everything that is left.
func (r *Recorder) Run(ctx context.Context, every time.Duration) {
	if every <= 0 {
		every = 30 * time.Second
	}

	t := time.NewTicker(every)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			if _, err := r.Flush(true); err != nil {
				r.logf("activity: %v", err)
			}

			return
		case <-t.C:
			if _, err := r.Flush(false); err != nil {
				r.logf("activity: %v", err)
			}
		}
	}
}
