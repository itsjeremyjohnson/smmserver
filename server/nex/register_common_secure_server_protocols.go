package nex

import (
	"os"

	"github.com/PretendoNetwork/nex-go/v2"
	"github.com/PretendoNetwork/nex-go/v2/types"
	datastorecommon "github.com/PretendoNetwork/nex-protocols-common-go/v2/datastore"
	securecommon "github.com/PretendoNetwork/nex-protocols-common-go/v2/secure-connection"
	datastoresmm "github.com/PretendoNetwork/nex-protocols-go/v2/datastore/super-mario-maker"
	datastore_types "github.com/PretendoNetwork/nex-protocols-go/v2/datastore/types"
	secure "github.com/PretendoNetwork/nex-protocols-go/v2/secure-connection"
	datastore_db "github.com/PretendoNetwork/super-mario-maker/database/datastore"
	"github.com/PretendoNetwork/super-mario-maker/coursecode"
	"github.com/PretendoNetwork/super-mario-maker/database"
	"github.com/PretendoNetwork/super-mario-maker/globals"
	nex_datastore_super_mario_maker "github.com/PretendoNetwork/super-mario-maker/nex/datastore/super-mario-maker"
)

func registerCommonSecureProtocols() {
	secureProtocol := secure.NewProtocol()
	globals.SecureEndpoint.RegisterServiceProtocol(secureProtocol)
	commonSecureProtocol := securecommon.NewCommonProtocol(secureProtocol)
	// Register (not RegisterEx) is what the retail client sends.
	commonSecureProtocol.EnableInsecureRegister()
	commonSecureProtocol.CreateReportDBRecord = func(pid types.PID, reportID types.UInt32, reportData types.QBuffer) error {
		return nil
	}

	smmDatastore := datastoresmm.NewProtocol(globals.SecureEndpoint)

	smmDatastore.GetObjectInfos = nex_datastore_super_mario_maker.GetObjectInfos
	smmDatastore.RateCustomRanking = nex_datastore_super_mario_maker.RateCustomRanking
	smmDatastore.GetCustomRankingByDataID = nex_datastore_super_mario_maker.GetCustomRankingByDataID
	smmDatastore.AddToBufferQueues = nex_datastore_super_mario_maker.AddToBufferQueues
	smmDatastore.GetBufferQueue = nex_datastore_super_mario_maker.GetBufferQueue
	smmDatastore.CompleteAttachFile = nex_datastore_super_mario_maker.CompleteAttachFile
	smmDatastore.PrepareAttachFile = nex_datastore_super_mario_maker.PrepareAttachFile
	smmDatastore.GetApplicationConfig = nex_datastore_super_mario_maker.GetApplicationConfig
	smmDatastore.FollowingsLatestCourseSearchObject = nex_datastore_super_mario_maker.FollowingsLatestCourseSearchObject
	smmDatastore.RecommendedCourseSearchObject = nex_datastore_super_mario_maker.RecommendedCourseSearchObject
	smmDatastore.SuggestedCourseSearchObject = nex_datastore_super_mario_maker.SuggestedCourseSearchObject
	smmDatastore.UploadCourseRecord = nex_datastore_super_mario_maker.UploadCourseRecord
	smmDatastore.GetCourseRecord = nex_datastore_super_mario_maker.GetCourseRecord
	smmDatastore.GetApplicationConfigString = nex_datastore_super_mario_maker.GetApplicationConfigString
	smmDatastore.GetDeletionReason = nex_datastore_super_mario_maker.GetDeletionReason
	smmDatastore.GetMetasWithCourseRecord = nex_datastore_super_mario_maker.GetMetasWithCourseRecord
	smmDatastore.CheckRateCustomRankingCounter = nex_datastore_super_mario_maker.CheckRateCustomRankingCounter
	smmDatastore.CTRPickUpCourseSearchObject = nex_datastore_super_mario_maker.CTRPickUpCourseSearchObject
	smmDatastore.LatestCourseSearchObject = nex_datastore_super_mario_maker.LatestCourseSearchObject
	smmDatastore.GetCustomRanking = nex_datastore_super_mario_maker.GetCustomRanking
	smmDatastore.BestScoreRateCourseSearchObject = nex_datastore_super_mario_maker.BestScoreRateCourseSearchObject
	smmDatastore.ScoreRangeCascadedSearchObject = nex_datastore_super_mario_maker.ScoreRangeCascadedSearchObject

	globals.SecureEndpoint.RegisterServiceProtocol(smmDatastore)

	commonDataStoreProtocol := datastorecommon.NewCommonProtocol(smmDatastore)

	commonDataStoreProtocol.SetMinIOClient(globals.MinIOClient)
	commonDataStoreProtocol.S3Bucket = os.Getenv("PN_SMM_CONFIG_S3_BUCKET")
	commonDataStoreProtocol.SetDataKeyBase(os.Getenv("PN_SMM_CONFIG_S3_KEY_BASE"))

	commonDataStoreProtocol.GetObjectInfoByDataID = datastore_db.GetObjectInfoByDataID
	commonDataStoreProtocol.GetObjectInfoByPersistenceTargetWithPassword = datastore_db.GetObjectInfoByPersistenceTargetWithPassword
	commonDataStoreProtocol.GetObjectInfoByDataIDWithPassword = func(dataID, password types.UInt64) (datastore_types.DataStoreMetaInfo, *nex.Error) {
		// * the event course list may have been replaced while the server runs: the game asks about it first, then downloads it
		if dataID == 900000 {
			database.RefreshEventCourseList()
		}

		// * PrepareGetObject / GetMeta of a level that is only listed so far (whole-archive index): download it first
		if nex_datastore_super_mario_maker.EnsureFetched != nil {
			nex_datastore_super_mario_maker.EnsureFetched(uint64(dataID))
		}

		meta, e := datastore_db.GetObjectInfoByDataIDWithPassword(dataID, password)
		if e != nil {
			globals.Tracef("GetMeta/PrepareGet by data id %d: %s", dataID, e.Message)
		} else {
			if meta.DataType > 2 && meta.DataType < 50 { // a level: also show the course ID the game displays for it
				globals.Tracef("GetMeta/PrepareGet by data id %d (course ID %s): owner %d type %d", dataID, coursecode.Format(uint64(dataID)), meta.OwnerID, meta.DataType)
			} else {
				globals.Tracef("GetMeta/PrepareGet by data id %d: owner %d type %d", dataID, meta.OwnerID, meta.DataType)
			}
		}

		return meta, e
	}
	// * a level the player downloads counts as played: that player's random lists offer other levels first from now on
	commonDataStoreProtocol.OnAfterPrepareGetObject = nex_datastore_super_mario_maker.NoteDownload

	commonDataStoreProtocol.GetObjectOwnerByDataID = datastore_db.GetObjectOwnerByDataID
	commonDataStoreProtocol.GetObjectSizeByDataID = datastore_db.GetObjectSizeByDataID

	commonDataStoreProtocol.UpdateObjectPeriodByDataIDWithPassword = datastore_db.UpdateObjectPeriodByDataIDWithPassword
	commonDataStoreProtocol.UpdateObjectMetaBinaryByDataIDWithPassword = datastore_db.UpdateObjectMetaBinaryByDataIDWithPassword
	commonDataStoreProtocol.UpdateObjectDataTypeByDataIDWithPassword = datastore_db.UpdateObjectDataTypeByDataIDWithPassword
	commonDataStoreProtocol.UpdateObjectUploadCompletedByDataID = datastore_db.UpdateObjectUploadCompletedByDataID

	commonDataStoreProtocol.InitializeObjectByPreparePostParam = datastore_db.InitializeObjectByPreparePostParam
	commonDataStoreProtocol.InitializeObjectRatingWithSlot = datastore_db.InitializeObjectRatingWithSlot
	commonDataStoreProtocol.RateObjectWithPassword = datastore_db.RateObjectWithPassword

	// * what the network's activity ledger watches (nil hooks do nothing; see nex/datastore/super-mario-maker/activity.go)
	commonDataStoreProtocol.OnAfterRateObject = func(packet nex.PacketInterface, target datastore_types.DataStoreRatingTarget, param datastore_types.DataStoreRateObjectParam, _ types.Bool) {
		if hook := nex_datastore_super_mario_maker.OnRate; hook != nil {
			hook(uint32(packet.Sender().PID()), uint64(target.DataID), uint8(target.Slot), int32(param.RatingValue))
		}
	}
	commonDataStoreProtocol.OnAfterCompletePostObject = func(packet nex.PacketInterface, param datastore_types.DataStoreCompletePostParam) {
		if hook := nex_datastore_super_mario_maker.OnUpload; hook != nil && bool(param.IsSuccess) {
			hook(uint32(packet.Sender().PID()), uint64(param.DataID))
		}
	}
	commonDataStoreProtocol.OnAfterDeleteObject = func(packet nex.PacketInterface, param datastore_types.DataStoreDeleteParam) {
		if hook := nex_datastore_super_mario_maker.OnDelete; hook != nil {
			hook(uint32(packet.Sender().PID()), uint64(param.DataID))
		}
	}
	commonDataStoreProtocol.OnAfterRateObjects = func(packet nex.PacketInterface, targets types.List[datastore_types.DataStoreRatingTarget], params types.List[datastore_types.DataStoreRateObjectParam], _ types.Bool, _ types.Bool) {
		hook := nex_datastore_super_mario_maker.OnRate
		if hook == nil {
			return
		}

		for i := range targets {
			if i < len(params) {
				hook(uint32(packet.Sender().PID()), uint64(targets[i].DataID), uint8(targets[i].Slot), int32(params[i].RatingValue))
			}
		}
	}
	commonDataStoreProtocol.DeleteObjectByDataID = datastore_db.DeleteObjectByDataID

	globals.DatastoreCommon = commonDataStoreProtocol
}
