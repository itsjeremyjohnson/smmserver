package nex_datastore_super_mario_maker

import (
	"slices"

	"github.com/PretendoNetwork/nex-go/v2"
	"github.com/PretendoNetwork/nex-go/v2/types"
	datastore_super_mario_maker "github.com/PretendoNetwork/nex-protocols-go/v2/datastore/super-mario-maker"
	datastore_super_mario_maker_types "github.com/PretendoNetwork/nex-protocols-go/v2/datastore/super-mario-maker/types"
	datastore_types "github.com/PretendoNetwork/nex-protocols-go/v2/datastore/types"
	datastore_smm_db "github.com/PretendoNetwork/super-mario-maker/database/datastore/super-mario-maker"
	"github.com/PretendoNetwork/super-mario-maker/globals"
)

// EnsureMaker fetches a maker's courses from archive files or peers when there is no index.
var EnsureMaker func(pid uint64)

func FollowingsLatestCourseSearchObject(err error, packet nex.PacketInterface, callID uint32, param datastore_types.DataStoreSearchParam, extraData types.List[types.String]) (*nex.RMCMessage, *nex.Error) {
	if err != nil {
		globals.Logger.Error(err.Error())
		return nil, nex.NewError(nex.ResultCodes.DataStore.Unknown, err.Error())
	}

	// * one owner is the list of a maker's courses: get the ones this server does not have yet (the list of the players
	// * somebody follows names many, and is not worth that many downloads)
	single := len(param.OwnerIDs) == 1
	if single {
		pid := param.OwnerIDs[0]
		if Selector != nil && Selector.Index != nil {
			Selector.RegisterMaker(int64(pid), maxListLength)
		} else if EnsureMaker != nil {
			EnsureMaker(uint64(pid))
		}
	}

	pRankingResults := types.NewList[datastore_super_mario_maker_types.DataStoreCustomRankingResult]()

	// * With 0x20 ("return scores") the original server also checks extraData. The check is unknown.
	for i := range param.OwnerIDs {
		courseObjectIDs, nexError := datastore_smm_db.GetUserCourseObjectIDs(param.OwnerIDs[i])
		if nexError != nil {
			return nil, nexError
		}

		var results types.List[datastore_super_mario_maker_types.DataStoreCustomRankingResult]
		if single {
			// * As on a seed, newest IDs first. GetCoursesByIDs also keeps courses with no stars (no ranking row).
			ids := make([]int64, 0, len(courseObjectIDs))
			for _, id := range courseObjectIDs {
				if Selector == nil || Selector.Dead == nil || !Selector.Dead(int64(id)) {
					ids = append(ids, int64(id))
				}
			}

			slices.Sort(ids)
			slices.Reverse(ids)
			offset, length := clampRange(uint32(param.ResultRange.Offset), uint32(param.ResultRange.Length))
			ids = ids[min(uint32(offset), uint32(len(ids))):]
			results = datastore_smm_db.GetCoursesByIDs(0, ids[:min(length, len(ids))], 0)
		} else {
			results = datastore_smm_db.GetCustomRankingsByDataIDs(types.NewUInt32(0), courseObjectIDs)
		}

		for j := range results {
			// * This is kind of backwards.
			// * The database pulls this data
			// * by default, so it can be done
			// * in a single query. So instead
			// * of checking if a flag *IS*
			// * set, and conditionally *ADDING*
			// * the fields, we check if a flag
			// * is *NOT* set and conditionally
			// * *REMOVE* the field
			if param.ResultOption&0x1 == 0 {
				results[j].MetaInfo.Tags = types.NewList[types.String]()
			}

			if param.ResultOption&0x2 == 0 {
				results[j].MetaInfo.Ratings = types.NewList[datastore_types.DataStoreRatingInfoWithSlot]()
			}

			if param.ResultOption&0x4 == 0 {
				results[j].MetaInfo.MetaBinary = types.NewQBuffer(nil)
			}

			// TODO - If this flag is set, extraData is checked somehow
			if param.ResultOption&0x20 == 0 {
				results[j].Score = 0
			}

			pRankingResults = append(pRankingResults, results[j])
		}
	}

	globals.Tracef("FollowingsLatestCourseSearchObject owners=%v range=%d+%d option=%#x: %d courses", param.OwnerIDs, param.ResultRange.Offset, param.ResultRange.Length, param.ResultOption, len(pRankingResults))

	return writeCourseList(callID, datastore_super_mario_maker.MethodFollowingsLatestCourseSearchObject, pRankingResults), nil
}
