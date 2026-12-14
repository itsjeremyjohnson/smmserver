package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/PretendoNetwork/super-mario-maker/archive"
	"github.com/PretendoNetwork/super-mario-maker/backfill"
	"github.com/PretendoNetwork/super-mario-maker/globals"
	"github.com/PretendoNetwork/super-mario-maker/hubclient"
	"github.com/PretendoNetwork/super-mario-maker/levelshare"
)

// archiveSeed lets a sharing server that holds the whole archive answer what a seed answers, from its archive files.
type archiveSeed struct{ active atomic.Bool }

func newArchiveSeed() *archiveSeed { return &archiveSeed{} }

func (a *archiveSeed) Active() bool {
	return a.active.Load() && archiveStore != nil && archiveStore.Ready()
}

func (a *archiveSeed) Span() (int64, int64, int64, error) { return archiveStore.Span() }

func (a *archiveSeed) Record(id int64) ([]byte, bool) { return archiveStore.SeedRecord(id) }

func (a *archiveSeed) Nth(n int64) ([]byte, bool, error) {
	rec, ok, err := archiveStore.SeedNth(n)

	return rec, ok, notReady(err)
}

func (a *archiveSeed) InRange(min, below float64, minAttempts int64) ([]byte, bool, error) {
	rec, ok, err := archiveStore.SeedInRange(min, below, minAttempts)

	return rec, ok, notReady(err)
}

func (a *archiveSeed) Maker(pid int64) (int64, [][]byte, error) {
	total, recs, err := archiveStore.SeedMaker(pid)

	return total, recs, notReady(err)
}

func (a *archiveSeed) IDs(after int64, limit int) ([]int64, error) {
	return archiveStore.IDsAfter(after, limit)
}

func notReady(err error) error {
	if errors.Is(err, archive.ErrNoRank) {
		return levelshare.ErrNotReady
	}

	return err
}

const (
	syncFirst = time.Minute      // after start: the directory's list and the announce come first
	syncEvery = 30 * time.Minute // how often a server checks that it still has what the seeds have
	syncRetry = 5 * time.Minute  // when no seed answered
)

// watchSynced makes this server a seed once it has the whole archive: it compares the number of levels in its archive files
// with the count in the admin-signed release (no seed has to be online), or else with what the seeds in the directory report,
// and while it has enough (see levelshare.Decide) it answers seed requests, keeps the list of who holds which level, and is
// announced as holding the whole archive. If it falls behind, it goes back to serving level files only.
func watchSynced(ctx context.Context, c *hubclient.Client, a *archiveSeed) {
	if archiveStore == nil {
		return
	}

	httpc := c.PinnedHTTPClient(60 * time.Second)

	wait := syncFirst

	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}

		wait = syncEvery

		own, _, _, err := archiveStore.Span()
		if err != nil {
			globals.Logger.Warningf("sharing: %v", err)

			continue
		}

		if !archiveStore.Ready() {
			if backfilling.Load() {
				continue // still collecting levels: it is ranked when the last one is in
			}

			globals.Logger.Warningf("sharing: the archive files are imported but not ranked; run smm-server import-archive again before this server can act as a seed")

			continue
		}

		// * SMM_ACT_AS_SEED=1: the owner says this server holds the whole archive (the first seed of a network, or a network
		// * with no release published yet), so there is nothing to compare
		if getenv("SMM_ACT_AS_SEED", "0") == "1" {
			if !a.active.Load() {
				a.active.Store(true)
				c.SetFullArchive(true)

				globals.Logger.Successf("SMM_ACT_AS_SEED=1: this server answers as a seed and is announced as holding the whole archive")
			}

			continue
		}

		_, ownMeta, err := archiveStore.Count()
		if err != nil {
			globals.Logger.Warningf("sharing: %v", err)

			continue
		}

		var release int64
		if r := c.Release(); r != nil {
			release = r.Levels
		}

		var counts []int64

		seeds := hubclient.LevelSeeds(c.Peers())
		rand.Shuffle(len(seeds), func(i, j int) { seeds[i], seeds[j] = seeds[j], seeds[i] })

		for _, s := range seeds {
			if s.ServerID == c.Status().ServerID {
				continue
			}

			if n, ok := seedLevels(ctx, httpc, c, s.Base); ok {
				counts = append(counts, n)
			}

			if len(counts) >= 5 {
				break
			}
		}

		synced, decided := levelshare.Decide(own, ownMeta, release, counts)
		if !decided {
			wait = syncRetry

			continue
		}

		if synced != a.active.Load() {
			a.active.Store(synced)
			c.SetFullArchive(synced)

			if synced {
				globals.Logger.Successf("This server has %d levels, as many as the seeds (%v): it now answers as a seed and is announced as holding the whole archive", own, counts)
			} else {
				globals.Logger.Warningf("This server has %d levels but a seed reports more (%v): it serves level files only until it has caught up", own, counts)
			}
		}
	}
}

// seedLevels asks a seed how many levels it holds.
func seedLevels(ctx context.Context, httpc *http.Client, c *hubclient.Client, base string) (int64, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/levels/v1/info", nil)
	if err != nil {
		return 0, false
	}

	res, err := httpc.Do(req)
	if err != nil {
		if hubclient.Unreachable(err) {
			c.PeerFailed(base)
		}

		return 0, false
	}
	defer res.Body.Close()

	c.PeerOK(base)

	var info struct {
		Kind   string `json:"kind"`
		Levels int64  `json:"levels"`
	}

	b, _ := io.ReadAll(io.LimitReader(res.Body, 4096))

	if res.StatusCode != http.StatusOK || json.Unmarshal(b, &info) != nil || info.Kind != "smm-level-seed" || info.Levels <= 0 {
		return 0, false
	}

	return info.Levels, true
}

var backfilling atomic.Bool // the backfill is still taking levels

// startBackfill collects the whole archive from the network's seeds, slowly (SMM_BACKFILL=1), into the archive store's pack. When it
// has every level the seeds list it ranks them, and watchSynced then makes this server a seed like any other.
func startBackfill(ctx context.Context, c *hubclient.Client) {
	if getenv("SMM_BACKFILL", "0") != "1" || archiveStore == nil {
		return
	}

	if archiveStore.Marker("backfill_done") != "" {
		return
	}

	pause := 500 * time.Millisecond

	if v := getenv("SMM_BACKFILL_PAUSE", ""); v != "" {
		if d, err := time.ParseDuration(v); err != nil || d < 0 {
			globals.Logger.Warningf("SMM_BACKFILL_PAUSE must be a time such as 500ms or 2s; using 500ms")
		} else {
			pause = d
		}
	}

	httpc := c.PinnedHTTPClient(60 * time.Second)
	backfilling.Store(true)

	go func() {
		err := backfill.Run(ctx, backfill.Config{
			Store: archiveStore,
			Seeds: func() []backfill.Peer {
				var out []backfill.Peer

				seeds := hubclient.LevelSeeds(c.Peers())
				rand.Shuffle(len(seeds), func(i, j int) { seeds[i], seeds[j] = seeds[j], seeds[i] })

				for _, s := range seeds {
					if s.ServerID != c.Status().ServerID {
						out = append(out, backfill.HTTP{Base: s.Base, Client: httpc})
					}
				}

				return out
			},
			Pause: pause,
			Done: func(held int64) {
				n, err := archiveStore.BuildRank()
				if err != nil {
					globals.Logger.Warningf("backfill: cannot rank the levels: %v", err)

					return
				}

				_ = archiveStore.SetMarker("backfill_done", time.Now().UTC().Format(time.RFC3339))
				globals.Logger.Successf("Backfill finished: %d levels held, %d ranked. This server becomes a seed at its next check against the other seeds", held, n)
			},
			Logf: func(f string, a ...any) { globals.Logger.Infof(f, a...) },
		})
		if err != nil {
			globals.Logger.Infof("backfill stopped: %v", err)
		}

		backfilling.Store(false)
	}()

	globals.Logger.Infof("Backfill is on (SMM_BACKFILL=1): this server collects the levels the seeds hold, one every %s, until it has them all", pause)
}
