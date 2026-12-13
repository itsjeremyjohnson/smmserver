package ledger

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
)

// Kinds of signed record.
const (
	KindBlock uint8 = 0
	KindHead  uint8 = 1
)

var recordMagic = [4]byte{'S', 'M', 'L', 'B'}

// Record is the content of a 160-byte signed record: a full block, or the head of the ledger.
type Record struct {
	Kind      uint8
	Server    uint16 // 1..65535
	Count     uint64 // block k: (k+1) × 256; head: the ledger's entry count
	SignedAt  uint32
	Entries   [32]byte // SHA-256 of the entries this record covers that no earlier block covers
	PrevBlock [32]byte // SHA-256 of the previous full block's 160-byte record; zeros when there is none
	Signature [64]byte
}

// Encode writes the 160 bytes of a record, with the signature it carries.
func (r Record) Encode() [RecordSize]byte {
	var b [RecordSize]byte

	copy(b[:4], recordMagic[:])
	b[4], b[5] = FormatVersion, r.Kind
	binary.BigEndian.PutUint16(b[6:], r.Server)
	binary.BigEndian.PutUint64(b[8:], r.Count)
	binary.BigEndian.PutUint32(b[16:], r.SignedAt)
	copy(b[32:], r.Entries[:])
	copy(b[64:], r.PrevBlock[:])
	copy(b[RecordSignedSize:], r.Signature[:])

	return b
}

// Sign returns the record's 160 bytes signed with the server's key.
func (r Record) Sign(key ed25519.PrivateKey) [RecordSize]byte {
	r.Signature = [64]byte{}
	b := r.Encode()
	copy(b[RecordSignedSize:], ed25519.Sign(key, b[:RecordSignedSize]))

	return b
}

// DecodeRecord reads 160 bytes (the signature is not checked here; see VerifyRecord).
func DecodeRecord(b []byte) (Record, error) {
	if len(b) != RecordSize {
		return Record{}, fmt.Errorf("record is %d bytes, want %d", len(b), RecordSize)
	}

	if [4]byte(b[:4]) != recordMagic {
		return Record{}, errors.New("bad record magic")
	}

	if b[4] != FormatVersion {
		return Record{}, fmt.Errorf("record version %d", b[4])
	}

	if b[5] != KindBlock && b[5] != KindHead {
		return Record{}, fmt.Errorf("record kind %d", b[5])
	}

	if !allZero(b[20:32]) {
		return Record{}, errors.New("record reserved bytes are not zero")
	}

	r := Record{Kind: b[5], Server: binary.BigEndian.Uint16(b[6:]), Count: binary.BigEndian.Uint64(b[8:]), SignedAt: binary.BigEndian.Uint32(b[16:])}
	copy(r.Entries[:], b[32:64])
	copy(r.PrevBlock[:], b[64:96])
	copy(r.Signature[:], b[RecordSignedSize:])

	return r, nil
}

// VerifyRecord checks a record's signature with the server's public key.
func VerifyRecord(raw []byte, pub ed25519.PublicKey) bool {
	return len(raw) == RecordSize && len(pub) == ed25519.PublicKeySize && ed25519.Verify(pub, raw[:RecordSignedSize], raw[RecordSignedSize:])
}

// Sum is SHA-256.
func Sum(b []byte) [32]byte { return sha256.Sum256(b) }
