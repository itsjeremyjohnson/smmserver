package pool

import (
	"context"
	"time"

	"github.com/PretendoNetwork/super-mario-maker/database"
	"github.com/PretendoNetwork/super-mario-maker/levelimport"
	"github.com/PretendoNetwork/super-mario-maker/upstream"
)

// MakerSource is a source that can say which levels a player uploaded. Level seeds can; the public API cannot.
type MakerSource interface {
	ByMaker(ctx context.Context, pid int64) []upstream.Level
}

const (
	makerTimeout = 2 * time.Minute  // for downloading all levels of one maker
	makerAgain   = 10 * time.Minute // a maker looked up this recently is not looked up again
)

// FetchMaker brings the levels a player uploaded into the catalog, for the game's list of a maker's courses. It returns
// when they are all there or when ctx ends, whichever comes first; the download goes on after that, so the next look at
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
	ch chan struct{} // closed when the download is over
	at time.Time     // when it was over (read only after ch is closed)
}

func (p *Pool) importMaker(src MakerSource, pid int64) {
	ctx, cancel := context.WithTimeout(context.Background(), makerTimeout)
	defer cancel()

	added := 0

	for _, lvl := range src.ByMaker(ctx, pid) {
		id := int64(lvl.LevelID)
		if ctx.Err() != nil {
			break
		}

		if id <= 0 || p.known(id) {
			continue
		}

		bin, err := p.Src.FetchBin(ctx, lvl.URL)
		if err != nil {
			p.logf("pool: level %d of maker %d could not be downloaded: %v", id, pid, err)
			continue
		}

		p.mu.Lock()
		if !p.known(id) {
			if err := levelimport.Import(p.DB, lvl, bin, p.Import); err != nil {
				p.logf("pool: level %d of maker %d was not imported: %v", id, pid, err)
			} else {
				added++
			}
		}
		p.mu.Unlock()
	}

	if added > 0 {
		p.logf("pool: added %d levels of maker %d", added, pid)
	}
}
