package levelimport_test

import (
	"slices"
	"testing"

	"github.com/PretendoNetwork/super-mario-maker/levelimport"
)

func TestUnreportedLevelsPagesThroughFetchedLevels(t *testing.T) {
	db := openDB(t)

	for _, r := range []struct {
		id      int64
		fetched string
	}{{30, "2026-12-01 10:00:00"}, {10, "2026-12-01 10:00:00"}, {20, "2026-12-01 11:00:00"}, {40, ""}} {
		if r.fetched == "" {
			if _, err := db.Exec(`INSERT INTO datastore.level_sources (data_id, url) VALUES ($1, 'u')`, r.id); err != nil { // a stub
				t.Fatal(err)
			}

			continue
		}

		if _, err := db.Exec(`INSERT INTO datastore.level_sources (data_id, url, fetched) VALUES ($1, 'u', $2)`, r.id, r.fetched); err != nil {
			t.Fatal(err)
		}
	}

	var (
		got     []int64
		fetched string
		id      int64
	)

	for {
		ids, f, i, err := levelimport.UnreportedLevels(db, fetched, id, 2)
		if err != nil {
			t.Fatal(err)
		}

		if len(ids) == 0 {
			break
		}

		got, fetched, id = append(got, ids...), f, i
	}

	// * in the order fetched, ties by ID, no stub, nothing twice
	if want := []int64{10, 30, 20}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
