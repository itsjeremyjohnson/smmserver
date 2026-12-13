package archive

import (
	"encoding/json"
	"fmt"
	"time"
	_ "time/tzdata" // the zone database, so converting times works on a machine without one
)

type miiJSON struct {
	NNID string `json:"nnid"`
	Mii  string `json:"mii_data"`
}

type fullMeta struct {
	WR struct {
		BestPID  int64 `json:"best_time_pid"`
		FirstPID int64 `json:"first_complete_pid"`
		Ms       int64 `json:"time_milliseconds"`
		Created  int64 `json:"created_time"`
		Updated  int64 `json:"updated_time"`
	} `json:"world_record"`
	Miis struct {
		Creator       miiJSON `json:"creator"`
		WorldRecord   miiJSON `json:"world_record"`
		FirstComplete miiJSON `json:"first_complete"`
	} `json:"miis"`
	Upload   int64  `json:"upload_time"`
	Name     string `json:"course_name"`
	Creator  int64  `json:"creator_pid"`
	Clears   int64  `json:"clears"`
	Attempts int64  `json:"total_attempts"`
	Failures int64  `json:"failures"`
	Stars    int64  `json:"stars"`
}

func parseSummary(raw []byte, out *metaSummary) error { return json.Unmarshal(raw, out) }

// The archive's times are packed Nintendo times (year<<26 | month<<22 | day<<17 | hour<<12 | minute<<6 | second) in
// Central European time; the API gives UTC.
func nintendoTime(v int64) string {
	return nintendoMoment(v).UTC().Format("2006-01-02T15:04:05.000Z")
}

// nintendoUnix is the same moment as unix seconds (0 for no time).
func nintendoUnix(v int64) int64 {
	if v == 0 {
		return 0
	}

	return nintendoMoment(v).Unix()
}

func nintendoMoment(v int64) time.Time {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		loc = time.UTC
	}

	return time.Date(int(v>>26), time.Month((v>>22)&0xF), int((v>>17)&0x1F), int((v>>12)&0x1F), int((v>>6)&0x3F), int(v&0x3F), 0, loc)
}

// recordFromMeta builds an API-style record (the shape upstream.ParseRecord reads) from a level's metadata file. The
// download address is the plain one: the real ones were signed and expired, and the level file is found by its number.
func recordFromMeta(id int64, raw []byte) ([]byte, error) {
	var m fullMeta
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}

	rate := 0.0
	if m.Attempts > 0 {
		rate = float64(m.Clears) / float64(m.Attempts)
	}

	return json.Marshal(map[string]any{
		"url":                                    fmt.Sprintf("https://d2sno3mhmk1ekx.cloudfront.net/10.WUP_AMAJ_datastore/ds/1/data/%011d-00001", id),
		"name":                                   m.Name,
		"creator":                                m.Miis.Creator.NNID,
		"levelid":                                id,
		"creatorid":                              m.Creator,
		"clears":                                 m.Clears,
		"failures":                               m.Failures,
		"total_attempts":                         m.Attempts,
		"clearrate":                              rate,
		"uploadTime":                             nintendoTime(m.Upload),
		"world_record_ms":                        m.WR.Ms,
		"world_record_holder_nnid":               m.Miis.WorldRecord.NNID,
		"world_record_best_time_ms":              m.WR.Ms,
		"world_record_best_time_player_pid":      m.WR.BestPID,
		"world_record_best_time_player_nnid":     m.Miis.WorldRecord.NNID,
		"world_record_best_time_player_mii_data": m.Miis.WorldRecord.Mii,
		"world_record_first_complete_player_pid": m.WR.FirstPID,
		"world_record_first_complete_player_nnid":     m.Miis.FirstComplete.NNID,
		"world_record_first_complete_player_mii_data": m.Miis.FirstComplete.Mii,
		"creator_mii_data":                            m.Miis.Creator.Mii,
		"world_record_created_time":                   nintendoTime(m.WR.Created),
		"world_record_updated_time":                   nintendoTime(m.WR.Updated),
		"stars":                                       m.Stars,
	})
}
