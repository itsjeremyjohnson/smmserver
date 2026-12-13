package backfill

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/PretendoNetwork/super-mario-maker/archive"
)

type fakePeer struct {
	ids   []int64
	bins  map[int64][]byte
	lie   bool
	calls int
}

func (p *fakePeer) IDs(_ context.Context, after int64, n int) ([]int64, error) {
	var out []int64

	for _, id := range p.ids {
		if id > after && len(out) < n {
			out = append(out, id)
		}
	}

	return out, nil
}

func (p *fakePeer) Record(_ context.Context, id int64) ([]byte, error) {
	p.calls++

	bin, ok := p.bins[id]
	if !ok {
		return nil, errors.New("not found")
	}

	sum := sha256.Sum256(bin)

	return []byte(fmt.Sprintf(`{"url":"https://x/%d","name":"L%d","creator":"M","levelid":%d,"creatorid":9,"clears":1,"total_attempts":4,"stars":0,"sha256":"%s"}`,
		id, id, id, hex.EncodeToString(sum[:]))), nil
}

func (p *fakePeer) Level(_ context.Context, id int64) ([]byte, error) {
	if p.lie {
		return []byte("not the level"), nil
	}

	return p.bins[id], nil
}

func TestBackfillTakesEveryLevelAndThenIsDone(t *testing.T) {
	st, err := archive.Open(filepath.Join(t.TempDir(), archive.FileName), "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	bins := map[int64][]byte{}

	var ids []int64

	for i := int64(1); i <= 7; i++ {
		ids = append(ids, i*10)
		bins[i*10] = []byte(fmt.Sprintf("level file %d", i))
	}

	liar := &fakePeer{ids: ids, bins: bins, lie: true}
	honest := &fakePeer{ids: ids, bins: bins}

	// * a level this server already holds is not asked for
	pre := []byte("level file 3")
	if err := st.AddCollected(30, mustRecord(t, honest, 30), pre); err != nil {
		t.Fatal(err)
	}

	honest.calls = 0

	var doneWith int64

	err = Run(context.Background(), Config{
		Store: st, Seeds: func() []Peer { return []Peer{liar, honest} }, Retry: time.Millisecond,
		Done: func(n int64) { doneWith = n },
	})
	if err != nil {
		t.Fatal(err)
	}

	if doneWith != 7 {
		t.Fatalf("done with %d levels, want 7", doneWith)
	}

	// * the liar's files were refused, the honest seed's taken; 6 asked for, not 7
	if honest.calls != 6 {
		t.Fatalf("the honest seed was asked for %d records, want 6", honest.calls)
	}

	for id, want := range bins {
		if got, ok := st.Bin(id); !ok || string(got) != string(want) {
			t.Fatalf("level %d: %q %v", id, got, ok)
		}
	}
}

func mustRecord(t *testing.T, p *fakePeer, id int64) []byte {
	t.Helper()

	rec, err := p.Record(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}

	return rec
}

func TestBackfillWaitsWhenNoSeedAnswers(t *testing.T) {
	st, _ := archive.Open(filepath.Join(t.TempDir(), archive.FileName), "")
	defer st.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	if err := Run(ctx, Config{Store: st, Seeds: func() []Peer { return nil }, Retry: 5 * time.Millisecond}); err == nil {
		t.Fatal("finished with no seed to ask")
	}
}
