// Package backfill lets a server that does not have the archive files collect the levels from the network, slowly, until it has
// them all. The levels go into the archive store's pack (archive.Store.AddCollected); when the last one is in, the server is a seed
// like any other (the sync check in the main package sees that it holds as many levels as the others).
package backfill

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/PretendoNetwork/super-mario-maker/archive"
	"github.com/PretendoNetwork/super-mario-maker/levelshare"
)

// Peer is a seed to take levels from.
type Peer interface {
	// IDs lists up to n level IDs after the given one, ascending; an empty list means there are no more.
	IDs(ctx context.Context, after int64, n int) ([]int64, error)
	Record(ctx context.Context, id int64) ([]byte, error)
	Level(ctx context.Context, id int64) ([]byte, error)
}

// Config describes a run.
type Config struct {
	Store *archive.Store
	// Seeds returns the seeds to ask now (it is called often: the list changes).
	Seeds func() []Peer
	// Pause is the time between two levels; it is what makes the backfill slow.
	Pause time.Duration
	// Retry is how long to wait when no seed answered.
	Retry time.Duration
	// Done is called once, when every level a seed listed is held.
	Done func(held int64)
	Logf func(format string, args ...any)
}

func (c Config) logf(f string, a ...any) {
	if c.Logf != nil {
		c.Logf(f, a...)
	}
}

// Run takes the levels the seeds hold that this store lacks, one every Pause, until a seed says there are no more IDs. It returns
// when that happens or ctx ends.
func Run(ctx context.Context, c Config) error {
	if c.Retry <= 0 {
		c.Retry = 10 * time.Minute
	}

	after := int64(0)
	added := int64(0)

	for ctx.Err() == nil {
		ids, p, err := listIDs(ctx, c, after)
		if err != nil {
			c.logf("backfill: %v", err)

			if !sleep(ctx, c.Retry) {
				return ctx.Err()
			}

			continue
		}

		if len(ids) == 0 {
			held, _, _, _ := c.Store.Span()
			c.logf("backfill: this server holds every level the seeds listed (%d, %d of them taken from other servers)", held, added)

			if c.Done != nil {
				c.Done(held)
			}

			return nil
		}

		for _, id := range ids {
			after = id

			if c.Store.Has(id) {
				continue
			}

			if err := take(ctx, c, p, id); err != nil {
				c.logf("backfill: level %d: %v", id, err)

				if !sleep(ctx, c.Retry/10) {
					return ctx.Err()
				}

				continue
			}

			added++

			if !sleep(ctx, c.Pause) {
				return ctx.Err()
			}
		}
	}

	return ctx.Err()
}

// listIDs asks the seeds in turn for the IDs after the given one; the seed that answered is the one levels are asked of first.
func listIDs(ctx context.Context, c Config, after int64) ([]int64, Peer, error) {
	seeds := c.Seeds()
	if len(seeds) == 0 {
		return nil, nil, errors.New("no seed to ask (the directory lists none)")
	}

	var last error

	for _, p := range seeds {
		ids, err := p.IDs(ctx, after, levelshare.MaxIDs)
		if err == nil {
			return ids, p, nil
		}

		last = err
	}

	return nil, nil, last
}

// take gets one level: its record and file from the seed that listed it (or, if that fails, any other seed), checks the file
// against the hash in the record, and adds it to the store.
func take(ctx context.Context, c Config, first Peer, id int64) error {
	peers := append([]Peer{first}, c.Seeds()...)

	var last error

	for _, p := range peers {
		rec, err := p.Record(ctx, id)
		if err != nil {
			last = err

			continue
		}

		bin, err := p.Level(ctx, id)
		if err != nil {
			last = err

			continue
		}

		// * AddCollected checks the hash and the ID; a seed that lies is skipped
		if err := c.Store.AddCollected(id, rec, bin); err != nil {
			last = err

			continue
		}

		return nil
	}

	return last
}

func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}

	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// HTTP is a seed reached over the level-sharing routes.
type HTTP struct {
	Base   string // https://host[:port], without /levels/v1
	Client *http.Client
}

func (h HTTP) get(ctx context.Context, path string, max int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(h.Base, "/")+"/levels/v1/"+path, nil)
	if err != nil {
		return nil, err
	}

	res, err := h.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()

	b, err := io.ReadAll(io.LimitReader(res.Body, max+1))
	if err != nil {
		return nil, err
	}

	if res.StatusCode != http.StatusOK || int64(len(b)) > max || len(b) == 0 {
		return nil, fmt.Errorf("%s: HTTP %d", h.Base, res.StatusCode)
	}

	return b, nil
}

func (h HTTP) IDs(ctx context.Context, after int64, n int) ([]int64, error) {
	b, err := h.get(ctx, fmt.Sprintf("ids?after=%d&count=%d", after, n), 1<<20)
	if err != nil {
		return nil, err
	}

	var r struct {
		IDs []int64 `json:"ids"`
	}

	if err := json.Unmarshal(b, &r); err != nil {
		return nil, err
	}

	return r.IDs, nil
}

func (h HTTP) Record(ctx context.Context, id int64) ([]byte, error) {
	return h.get(ctx, fmt.Sprintf("record/%d", id), 1<<20)
}

func (h HTTP) Level(ctx context.Context, id int64) ([]byte, error) {
	b, err := h.get(ctx, fmt.Sprintf("level/%d", id), 4<<20)
	if err != nil {
		return nil, err
	}

	return b, nil
}
