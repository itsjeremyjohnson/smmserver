package ledger

import (
	"context"
	"encoding/binary"
	"errors"
	"unicode/utf16"
)

// UploadBlob is what an `upload` entry's hash names: the details a server needs to list a level before it has the file. Layout
// (hub design 4.2): u8 version 1, 3 zero bytes, u32 file size, 32 bytes SHA-256 of the .bin file, 44 bytes meta_binary, 64 bytes
// course name (UTF-16BE, 32 characters, zero padded).
type UploadBlob struct {
	FileSize   uint32
	FileSHA256 [32]byte
	MetaBinary [44]byte
	Name       string
}

const courseNameChars = 32

// Encode writes the blob; a name longer than 32 UTF-16 units is cut, and NULs in it are dropped.
func (u UploadBlob) Encode() []byte {
	b := make([]byte, UploadBlobSize)
	b[0] = 1
	binary.BigEndian.PutUint32(b[4:], u.FileSize)
	copy(b[8:], u.FileSHA256[:])
	copy(b[40:], u.MetaBinary[:])

	n := 0

	for _, c := range utf16.Encode([]rune(u.Name)) {
		if c != 0 && n < courseNameChars {
			binary.BigEndian.PutUint16(b[84+2*n:], c)
			n++
		}
	}

	return b
}

// DecodeUploadBlob reads a blob; anything that is not exactly the layout is refused.
func DecodeUploadBlob(b []byte) (UploadBlob, error) {
	var u UploadBlob

	if len(b) != UploadBlobSize || b[0] != 1 || b[1]|b[2]|b[3] != 0 {
		return u, errors.New("ledger: not an upload blob")
	}

	u.FileSize = binary.BigEndian.Uint32(b[4:])
	copy(u.FileSHA256[:], b[8:40])
	copy(u.MetaBinary[:], b[40:84])

	var units []uint16

	for i := 0; i < courseNameChars; i++ {
		c := binary.BigEndian.Uint16(b[84+2*i:])
		if c == 0 {
			for _, z := range b[84+2*i:] {
				if z != 0 {
					return u, errors.New("ledger: the course name is not zero padded")
				}
			}

			break
		}

		units = append(units, c)
	}

	u.Name = string(utf16.Decode(units))

	return u, nil
}

// validBlob says whether b is something a ledger names: an upload blob or a Mii ("BPFC" block).
func validBlob(b []byte) bool {
	if len(b) == MiiSize {
		return string(b[:4]) == "BPFC"
	}

	_, err := DecodeUploadBlob(b)

	return err == nil
}

// FetchBlobs gets the blobs in want that this store lacks from a peer, and keeps those that check out (the peer's answer must
// hash to the name asked for, and be an upload blob or a Mii). It returns how many it kept.
func (s *Store) FetchBlobs(ctx context.Context, peer Fetcher, want [][32]byte) int {
	kept := 0

	for _, sum := range want {
		if ctx.Err() != nil {
			break
		}

		if _, ok := s.Blob(sum); ok {
			continue
		}

		b, err := peer.Blob(ctx, sum)
		if err != nil {
			continue
		}

		if !validBlob(b) {
			continue
		}

		if _, err := s.PutBlob(b); err == nil {
			kept++
		}
	}

	return kept
}
