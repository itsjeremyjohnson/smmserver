// Package ledger is the activity record of the SMM Hub network (design: smmhub docs/hub-design.md, section 4; reference
// code: smmhub protocol/ledger.ts, whose vectors the tests here check). Every home server writes what happens on it (players
// seen, plays, stars, uploads, deletions) into its own numbered, append-only ledger of fixed-length binary entries, signed in
// blocks. Servers copy each other's ledgers, and every server folds the ledgers it holds into network totals.
//
// Numbers are big-endian. An entry is 64 bytes; 256 entries make a block; every full block and the latest head are covered
// by a 160-byte record signed with the writing server's key, and the records form a hash chain.
package ledger

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Sizes and constants of the format.
const (
	EntrySize        = 64
	RecordSize       = 160
	RecordSignedSize = 96 // the signature covers bytes 0-95
	EntriesPerBlock  = 256
	BlockSize        = EntrySize * EntriesPerBlock
	FormatVersion    = 1
	PNIDSize         = 16
	MiiSize          = 140
	UploadBlobSize   = 148
	MetaBinarySize   = 44
	CourseNameChars  = 32
	MaxDataID        = 1<<48 - 1
)

// Actions (entry byte 0). Readers skip codes they do not know.
const (
	ActionPlayer   uint8 = 1
	ActionPlay     uint8 = 2
	ActionStar     uint8 = 3
	ActionUpload   uint8 = 4
	ActionWithdraw uint8 = 5
	ActionComment  uint8 = 6 // reserved for later
)

// Entry is one ledger entry. Which fields count depends on the action:
//
//	player    PNID, Hash (SHA-256 of the 140-byte Mii blob)
//	play      PNID, DataID, Attempts, Clears, BestMs (fastest clear of the session in ms, 0 = none)
//	star      PNID, DataID
//	upload    PNID (the creator), DataID, Hash (SHA-256 of the upload blob)
//	withdraw  PNID (the creator), DataID
//
// An entry whose action or format version this code does not know has Raw set: it is kept and passed on, not interpreted.
type Entry struct {
	Action   uint8
	Time     uint32 // unix seconds; never lower than the previous entry's in the same ledger
	PNID     string
	DataID   uint64
	Attempts uint16
	Clears   uint16
	BestMs   uint32
	Hash     [32]byte
	Raw      *[EntrySize]byte
}

// Known reports whether the entry's action is one this code understands.
func (e Entry) Known() bool { return e.Raw == nil }

var (
	pnidShape = regexp.MustCompile(`^[A-Za-z0-9._-]{6,16}$`)
	pnidEdge  = regexp.MustCompile(`^[._-]|[._-]$|[._-]{2}`)
)

// IsValidPNID applies Pretendo's username rules: 6-16 characters from A-Z a-z 0-9 _ - ., not starting or ending with _ - .,
// and never two of those in a row.
func IsValidPNID(s string) bool { return pnidShape.MatchString(s) && !pnidEdge.MatchString(s) }

// PNIDKey is what players are compared and indexed by: PNIDs are unique ignoring case.
func PNIDKey(s string) string { return strings.ToLower(s) }

// EncodeEntry writes the 64 bytes of an entry. An entry with Raw set is written as it was read.
func EncodeEntry(e Entry) ([EntrySize]byte, error) {
	var b [EntrySize]byte

	if e.Raw != nil {
		return *e.Raw, nil
	}

	b[0], b[1] = e.Action, FormatVersion
	binary.BigEndian.PutUint32(b[4:], e.Time)

	switch e.Action {
	case ActionPlayer:
		if err := putPNID(b[8:24], e.PNID); err != nil {
			return b, err
		}

		copy(b[32:], e.Hash[:])
	case ActionPlay:
		if err := putPNID(b[8:24], e.PNID); err != nil {
			return b, err
		}

		if err := putDataID(b[24:32], e.DataID); err != nil {
			return b, err
		}

		if e.Clears == 0 && e.BestMs != 0 {
			return b, errors.New("a clear time without a clear")
		}

		binary.BigEndian.PutUint16(b[32:], e.Attempts)
		binary.BigEndian.PutUint16(b[34:], e.Clears)
		binary.BigEndian.PutUint32(b[36:], e.BestMs)
	case ActionStar, ActionWithdraw:
		if err := putPNID(b[8:24], e.PNID); err != nil {
			return b, err
		}

		if err := putDataID(b[24:32], e.DataID); err != nil {
			return b, err
		}
	case ActionUpload:
		if err := putPNID(b[8:24], e.PNID); err != nil {
			return b, err
		}

		if err := putDataID(b[24:32], e.DataID); err != nil {
			return b, err
		}

		copy(b[32:], e.Hash[:])
	default:
		return b, fmt.Errorf("cannot write action %d", e.Action)
	}

	return b, nil
}

// DecodeEntry reads 64 bytes. An action or format version it does not know comes back with Raw set; a layout that is wrong
// for a known action is an error.
func DecodeEntry(b []byte) (Entry, error) {
	if len(b) != EntrySize {
		return Entry{}, fmt.Errorf("entry is %d bytes, want %d", len(b), EntrySize)
	}

	e := Entry{Action: b[0], Time: binary.BigEndian.Uint32(b[4:])}

	unknown := func() (Entry, error) {
		var raw [EntrySize]byte

		copy(raw[:], b)
		e.Raw = &raw

		return e, nil
	}

	if b[1] != FormatVersion {
		return unknown()
	}

	if b[2] != 0 || b[3] != 0 {
		return Entry{}, errors.New("reserved bytes 2-3 are not zero")
	}

	data := b[32:]
	id := binary.BigEndian.Uint64(b[24:])

	switch e.Action {
	case ActionPlayer:
		if !allZero(b[24:32]) {
			return Entry{}, errors.New("level of a player entry is not zero")
		}

		pnid, err := getPNID(b[8:24])
		if err != nil {
			return Entry{}, err
		}

		e.PNID = pnid
		copy(e.Hash[:], data)
	case ActionPlay:
		if !allZero(data[8:]) {
			return Entry{}, errors.New("play padding is not zero")
		}

		pnid, err := getPNID(b[8:24])
		if err != nil {
			return Entry{}, err
		}

		if err := checkDataID(id); err != nil {
			return Entry{}, err
		}

		e.PNID, e.DataID = pnid, id
		e.Attempts, e.Clears, e.BestMs = binary.BigEndian.Uint16(data), binary.BigEndian.Uint16(data[2:]), binary.BigEndian.Uint32(data[4:])

		if e.Clears == 0 && e.BestMs != 0 {
			return Entry{}, errors.New("a clear time without a clear")
		}
	case ActionStar, ActionWithdraw:
		if !allZero(data) {
			return Entry{}, errors.New("action data is not zero")
		}

		pnid, err := getPNID(b[8:24])
		if err != nil {
			return Entry{}, err
		}

		if err := checkDataID(id); err != nil {
			return Entry{}, err
		}

		e.PNID, e.DataID = pnid, id
	case ActionUpload:
		pnid, err := getPNID(b[8:24])
		if err != nil {
			return Entry{}, err
		}

		if err := checkDataID(id); err != nil {
			return Entry{}, err
		}

		e.PNID, e.DataID = pnid, id
		copy(e.Hash[:], data)
	default:
		return unknown()
	}

	return e, nil
}

func putPNID(dst []byte, pnid string) error {
	if !IsValidPNID(pnid) {
		return fmt.Errorf("not a valid PNID: %q", pnid)
	}

	copy(dst, pnid)

	return nil
}

func getPNID(b []byte) (string, error) {
	end := bytes.IndexByte(b, 0)
	if end < 0 {
		end = len(b)
	}

	if !allZero(b[end:]) {
		return "", errors.New("PNID padding is not zero")
	}

	s := string(b[:end])
	if !IsValidPNID(s) {
		return "", fmt.Errorf("not a valid PNID: %q", s)
	}

	return s, nil
}

func putDataID(dst []byte, id uint64) error {
	if err := checkDataID(id); err != nil {
		return err
	}

	binary.BigEndian.PutUint64(dst, id)

	return nil
}

func checkDataID(id uint64) error {
	if id < 1 || id > MaxDataID {
		return fmt.Errorf("data ID %d out of range", id)
	}

	return nil
}

func allZero(b []byte) bool {
	for _, x := range b {
		if x != 0 {
			return false
		}
	}

	return true
}
