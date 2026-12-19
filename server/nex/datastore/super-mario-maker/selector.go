package nex_datastore_super_mario_maker

import (
	"math"
	"strconv"

	"github.com/PretendoNetwork/nex-go/v2"
	"github.com/PretendoNetwork/nex-go/v2/types"
	datastore_super_mario_maker_types "github.com/PretendoNetwork/nex-protocols-go/v2/datastore/super-mario-maker/types"
	datastore_types "github.com/PretendoNetwork/nex-protocols-go/v2/datastore/types"
	datastore_smm_db "github.com/PretendoNetwork/super-mario-maker/database/datastore/super-mario-maker"
	"github.com/PretendoNetwork/super-mario-maker/globals"
	"github.com/PretendoNetwork/super-mario-maker/selection"
)

// Selector decides which levels the course lists contain (whole-archive index, challenge seeds). nil keeps the
// original behavior: plain SQL queries over the catalog.
var Selector *selection.Selector

// NNIDForPID maps a player's PID to their NNID, so a per-player challenge seed can be applied. Optional.
var NNIDForPID func(pid uint32) string

// EnsureFetched makes sure a level's file is in the catalog, downloading it if needed. It must not
// block for long. Optional.
var EnsureFetched func(dataID uint64) bool

// Settle gives the levels of a list a moment to finish downloading before the list is sent (index mode, optional;
// see SMM_LIST_WAIT). Levels that are not done in time are listed as they are and finish in the background.
var Settle func(ids []int64)

// EnsureRecord makes sure the archived world record / first clear of a level is in the catalog before the game asks
// for it (nil = nothing to look up). Set by the home server when fetching is on.
var EnsureRecord func(dataID uint64)

// Played is told when a player downloads a level to play it (nnid is "" when the player is unknown), so that player's
// random lists offer other levels first (nil = nothing to tell). Set by the home server.
var Played func(nnid string, dataID uint64)

// NoteDownload is the PrepareGetObject hook: the game asks for a download URL only for a level it is about to play.
func NoteDownload(packet nex.PacketInterface, param datastore_types.DataStorePrepareGetParam) {
	if Played == nil || param.DataID == 0 {
		return
	}

	Played(requester(packet), uint64(param.DataID))
}

// requester returns the NNID of the player who made the call ("" when unknown).
func requester(packet nex.PacketInterface) string {
	if NNIDForPID == nil || packet == nil || packet.Sender() == nil {
		return ""
	}

	return NNIDForPID(uint32(packet.Sender().PID()))
}

// selectedList returns the list the Selector picked for q, rendered with scores from ranking scoreApp.
// ok is false when the caller should run its normal query.
func selectedList(q selection.Query, scoreApp uint32, firstOrder int) (types.List[datastore_super_mario_maker_types.DataStoreCustomRankingResult], bool) {
	if Selector == nil {
		return nil, false
	}

	ids, handled, err := Selector.IDs(q)
	if err != nil {
		globals.Logger.Errorf("Selecting levels failed, using the catalog instead: %v", err)
		return nil, false
	}

	if !handled || len(ids) == 0 {
		return nil, false
	}

	if Settle != nil {
		Settle(ids)
	}

	list := datastore_smm_db.GetCoursesByIDs(scoreApp, ids, firstOrder)
	if len(list) == 0 {
		return nil, false
	}

	return list, true
}

// ChallengeRanges is what the four difficulty buttons ask for, in the order Super Expert, Expert, Normal, Easy: each the
// difficulty-score range [min, max) as fractions (0.05 = 5 %), Easy's max a little above its top so the top is included. The
// home server sets it from the pool's bands (SMM_POOL_BANDS), so the buttons and the pool's stock agree. nil leaves the game's
// own ranges (with NarrowNormal).
var ChallengeRanges *[4][2]float64

// buttonRange turns button k's range into a query range. Whole-percent edges give the inclusive whole-percent range of
// before (5-20 % is 5-19, Easy's top is included); a decimal edge gives the buckets that cover it plus the exact range.
func buttonRange(k int, r [2]float64) (int64, int64, *selection.Fine) {
	lo, hi := math.Round(r[0]*100), math.Round(r[1]*100)

	if math.Abs(r[0]*100-lo) < 1e-6 && math.Abs(r[1]*100-hi) < 1e-4 {
		if k < 3 {
			hi-- // the edge belongs to the button above
		}

		return int64(lo), int64(min(hi, 100)), nil
	}

	return selection.FineQuery(r[0], r[1])
}

// button says which difficulty button a request is, by the failure-rate range the game sends: 0 Super Expert (96-100),
// 1 Expert (75-95), 2 Normal (0-74 in the 100 Mario Challenge, 35-74 in Course World), 3 Easy (0-34). -1 is any other range.
func button(minFail, maxFail int64) int {
	switch {
	case minFail == 96 && maxFail == 100:
		return 0
	case minFail == 75 && maxFail == 95:
		return 1
	case (minFail == 0 || minFail == 35) && maxFail == 74:
		return 2
	case minFail == 0 && maxFail == 34:
		return 3
	}

	return -1
}

// NarrowNormal makes the 100 Mario Challenge's Normal request, which the game sends as the failure rates 0-74 and so reaches
// down into Easy (0-34), ask for 35-74 only. Without it a Normal run is a mix of Easy and Normal levels (a 96 % win rate level
// is a legitimate answer to 0-74). On by default. Only used while ChallengeRanges is nil: the bands make it unnecessary.
var NarrowNormal = true

// recommendedRange reads the difficulty filter of RecommendedCourseSearchObject as a clear-rate range in percent.
// The client sends ["1", min, max, "0", "0"] with min and max as a FAILURE rate (Easy 0-34 ... Super Expert 96-100),
// or empty strings for "All". fine is set when a button's band has a decimal edge.
func recommendedRange(extra types.List[types.String]) (lo, hi int64, fine *selection.Fine) {
	if len(extra) >= 3 && string(extra[0]) == "1" {
		minFail, errMin := strconv.ParseInt(string(extra[1]), 10, 64)
		maxFail, errMax := strconv.ParseInt(string(extra[2]), 10, 64)

		if errMin == nil && errMax == nil {
			if r := ChallengeRanges; r != nil {
				if b := button(minFail, maxFail); b >= 0 {
					return buttonRange(b, r[b])
				}
			}

			if NarrowNormal && minFail == 0 && maxFail == 74 {
				minFail = 35 // Normal starts where Easy (0-34) ends
			}

			lo, hi = selection.FailureToClear(minFail, maxFail)

			return lo, hi, nil
		}
	}

	return 0, 100, nil
}
