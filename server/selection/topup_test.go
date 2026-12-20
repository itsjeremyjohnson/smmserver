package selection_test

import (
	"sort"
	"testing"

	"github.com/PretendoNetwork/super-mario-maker/selection"
	"github.com/PretendoNetwork/super-mario-maker/upstream"
)

// * a difficulty list is always as long as asked for, when the catalog holds that many levels: the game refuses a short
// * challenge list ("This service is currently unavailable")

func TestAShortDifficultyListIsToppedUpWithTheNearestLevels(t *testing.T) {
	e := newEnv(t, false)
	stockLevels(t, e, 60) // clear rates from 50 % to 79 %, nothing above

	// * a range far above everything: the 20 levels nearest to it are the 20 easiest
	q := selection.Query{Kind: selection.Random, App: diffApp, Min: 95, Max: 100, Length: 20, NNID: "A"}

	for round := 0; round < 10; round++ {
		ids := e.ids(t, q)
		if len(ids) != 20 {
			t.Fatalf("round %d: %d levels, want 20", round, len(ids))
		}

		seen := map[int64]bool{}
		for _, id := range ids {
			if seen[id] {
				t.Fatalf("round %d: level %d is listed twice", round, id)
			}

			seen[id] = true
		}
	}

	var values []int64

	var all []int64

	for i := 0; i < 60; i++ { // the ids stockLevels makes
		all = append(all, int64(7000+i))
		values = append(values, rankingOf(t, e, int64(7000+i)))
	}

	sort.Slice(values, func(i, j int) bool { return values[i] > values[j] })

	threshold := values[19]
	got := map[int64]bool{}

	for _, id := range e.ids(t, q) {
		got[id] = true

		if v := rankingOf(t, e, id); v < threshold {
			t.Fatalf("level %d with a clear rate of %d %% was listed although %d %% levels exist", id, v, threshold)
		}
	}

	for _, id := range all {
		if rankingOf(t, e, id) > threshold && !got[id] {
			t.Fatalf("level %d (above the threshold of %d %%) is missing from the list", id, threshold)
		}
	}
}

func TestAListIsNotLongerThanTheCatalogAndAFullListIsUnchanged(t *testing.T) {
	e := newEnv(t, false)
	stockLevels(t, e, 12)

	q := selection.Query{Kind: selection.Random, App: diffApp, Min: 95, Max: 100, Length: 50, NNID: "A"}
	if ids := e.ids(t, q); len(ids) != 12 {
		t.Fatalf("%d levels listed from a catalog of 12, want all 12", len(ids))
	}

	// * a ceiling is kept: nothing above it is added to fill a list
	e.sel.Ceiling = 55

	for _, id := range e.ids(t, q) {
		if v := rankingOf(t, e, id); v > 55 {
			t.Fatalf("level %d with a clear rate of %d %% was added to fill a list under a ceiling of 55", id, v)
		}
	}
}

func TestPoolDrawAndTopUpExcludeMakerStubs(t *testing.T) {
	e := newEnv(t, false)
	addLevels(t, e, 7000, 1, 50, 100)
	for _, l := range []upstream.Level{
		{LevelID: 7001, CreatorID: 1, URL: "u", TotalAttempts: 100, ClearRate: 0.5, Clears: 50},
		{LevelID: 7002, CreatorID: 1, URL: "v", TotalAttempts: 100, ClearRate: 0.9, Clears: 90},
	} {
		if err := e.sel.Stub(l); err != nil {
			t.Fatal(err)
		}
	}
	q := selection.Query{Kind: selection.Random, App: diffApp, Min: 40, Max: 60, Length: 3}
	if ids := e.ids(t, q); len(ids) != 1 || ids[0] != 7000 {
		t.Errorf("challenge: %v, want only the downloaded level 7000", ids)
	}
	if ids, err := e.sel.InRange(0, 100, 3); err != nil || len(ids) != 1 || ids[0] != 7000 {
		t.Errorf("castle candidates: %v (%v), want only 7000", ids, err)
	}
}
