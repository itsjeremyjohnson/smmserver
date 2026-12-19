package pool

import (
	"context"
	"time"

	"github.com/PretendoNetwork/super-mario-maker/database"
	"github.com/PretendoNetwork/super-mario-maker/upstream"
)

// MakerSource is a source that can say which levels a player uploaded. Level seeds can; the public API cannot.
type MakerSource interface {
	ByMaker(ctx context.Context, pid int64) []upstream.Level
}

const (
	makerTimeout = 2 * time.Minute  // for looking up one maker
	makerAgain   = 10 * time.Minute // a maker looked up this recently is not looked up again
)

// FetchMaker brings the levels a player uploaded into the catalog, for the game's list of a maker's courses. It returns
// when they are all there or when ctx ends, whichever comes first; the lookup goes on after that, so the next look at
// the list shows the rest. It does nothing without a source that knows makers, and for players of this server.
func (p *Pool) FetchMaker(ctx context.Context, pid int64) {
	src, ok := p.Src.(MakerSource)
	if !ok {
		return
	}

	archived, ok := database.MakerPID(p.DB, pid)
	if !ok {
		return
	}

	p.makerMu.Lock()
	done, running := p.makers[pid]

	if running {
		select {
		case <-done.ch:
			running = time.Since(done.at) < makerAgain
		default:
		}
	}

	if !running {
		if p.makers == nil {
			p.makers = map[int64]*makerRun{}
		}

		done = &makerRun{ch: make(chan struct{})}
		p.makers[pid] = done

		go func() {
			defer close(done.ch)

			p.importMaker(src, archived)
			done.at = time.Now()
		}()
	}
	p.makerMu.Unlock()

	select {
	case <-done.ch:
	case <-ctx.Done():
	}
}

type makerRun struct {
	ch chan struct{} // closed when the lookup is over
	at time.Time     // when it was over (read only after ch is closed)
}

func (p *Pool) importMaker(src MakerSource, pid int64) {
	ctx, cancel := context.WithTimeout(context.Background(), makerTimeout)
	defer cancel()

	// A seed already returned the metadata needed to list every course. Fetch the files on play.
	levels := src.ByMaker(ctx, pid)
	p.logf("pool: received %d levels of maker %d", len(levels), pid)
	for _, lvl := range levels {
		if ctx.Err() != nil {
			return
		}
		if err := p.Stub(lvl); err != nil {
			p.logf("pool: level %d of maker %d was not listed: %v", lvl.LevelID, pid, err)
		}
	}
}
