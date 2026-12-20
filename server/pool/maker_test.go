package pool_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/PretendoNetwork/super-mario-maker/upstream"
)

// makers is a fake that, like a level seed, can be asked for a player's levels.
type makers struct {
	*fake
	asked []int64
}

func (m *makers) ByMaker(_ context.Context, pid int64) []upstream.Level {
	m.asked = append(m.asked, pid)

	var out []upstream.Level

	for _, l := range m.levels {
		if l.CreatorID == pid {
			out = append(out, *l)
		}
	}

	return out
}

func TestFetchMakerImportsTheMakersLevels(t *testing.T) {
	src := &makers{fake: newFake(t)}
	p, db := setup(t, src.fake)
	p.Src = src

	for _, l := range src.levels[:3] { // three levels by one maker
		l.CreatorID = 2000
	}

	if _, err := db.Exec(`INSERT INTO datastore.accounts (nnid, pid, created) VALUES ('me', 700, $1)`, time.Now()); err != nil {
		t.Fatal(err)
	}

	p.FetchMaker(context.Background(), 700) // a player of this server has nothing in the archive
	p.FetchMaker(context.Background(), 2000)
	p.FetchMaker(context.Background(), 2000) // looked up a moment ago

	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM datastore.objects WHERE owner = 2000 AND data_type = 3`).Scan(&n); err != nil || n != 3 {
		t.Fatalf("%d levels of the maker in the catalog (%v), want 3", n, err)
	}

	// * an archived player who shares a number with a player of this server was moved to another one
	if _, err := db.Exec(`INSERT INTO datastore.pid_remap (archived_pid, local_pid, moved) VALUES (700, 3000, $1)`, time.Now()); err != nil {
		t.Fatal(err)
	}

	p.FetchMaker(context.Background(), 3000)

	if !slices.Equal(src.asked, []int64{2000, 700}) {
		t.Fatalf("asked the seed about %v, want [2000 700]", src.asked)
	}
}

func TestFetchMakerRetriesEmptyLookup(t *testing.T) {
	src := &makers{fake: &fake{}}
	p, _ := setup(t, src.fake)
	p.Src = src
	p.FetchMaker(context.Background(), 2000)
	src.levels = []*upstream.Level{{LevelID: 1000, CreatorID: 2000, URL: "https://cdn.example/data/1000-1"}}
	p.FetchMaker(context.Background(), 2000)
	if stubs, _, err := p.Stubs(); err != nil || stubs != 1 {
		t.Fatalf("after retry: %d stubs, want 1 (%v)", stubs, err)
	}
}
