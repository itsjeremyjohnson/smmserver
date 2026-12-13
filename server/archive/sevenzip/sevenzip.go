// Package sevenzip reads the file list of a 7z archive whose files are stored without compression (method Copy), and
// reads single files out of it by position, without extracting anything.
//
// That is all the level archives need: the archive is a flat run of file bytes with a header at the end that says where
// each file starts. The header itself is usually LZMA-compressed; that is handled. Archives that compress the files are
// refused with an error, because their files cannot be read by position.
package sevenzip

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"unicode/utf16"

	"github.com/ulikunitz/xz/lzma"
)

const startHeaderSize = 32

var signature = []byte{'7', 'z', 0xBC, 0xAF, 0x27, 0x1C}

// Entry is one file of the archive.
type Entry struct {
	Name   string
	Off    int64 // position of the first byte in the archive file
	Size   int64
	CRC    uint32
	HasCRC bool
	Empty  bool // a directory or an empty file: no bytes in the archive
}

// Archive is an open archive.
type Archive struct {
	Path    string
	Size    int64
	Entries []Entry

	f *os.File
}

// Open reads the archive's file list.
func Open(path string) (*Archive, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}

	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}

	a := &Archive{Path: path, Size: st.Size(), f: f}

	if err := a.readHeader(); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}

	return a, nil
}

// Close closes the archive file.
func (a *Archive) Close() error { return a.f.Close() }

// ReadAt reads len(p) bytes at an archive position (safe for concurrent use).
func (a *Archive) ReadAt(p []byte, off int64) (int, error) { return a.f.ReadAt(p, off) }

// Section returns a reader over one file's bytes.
func (a *Archive) Section(e Entry) *io.SectionReader { return io.NewSectionReader(a.f, e.Off, e.Size) }

// Read returns one file's bytes. If the header has a CRC for it, the bytes are checked against it.
func (a *Archive) Read(e Entry) ([]byte, error) {
	b := make([]byte, e.Size)

	if _, err := a.f.ReadAt(b, e.Off); err != nil {
		return nil, err
	}

	if e.HasCRC && crc32.ChecksumIEEE(b) != e.CRC {
		return nil, fmt.Errorf("%s: CRC mismatch", e.Name)
	}

	return b, nil
}

func (a *Archive) readHeader() error {
	var sh [startHeaderSize]byte

	if _, err := a.f.ReadAt(sh[:], 0); err != nil {
		return fmt.Errorf("not a 7z archive: %w", err)
	}

	if !bytes.Equal(sh[:6], signature) {
		return errors.New("not a 7z archive (bad signature)")
	}

	if crc32.ChecksumIEEE(sh[12:32]) != binary.LittleEndian.Uint32(sh[8:12]) {
		return errors.New("start header CRC mismatch")
	}

	off := int64(binary.LittleEndian.Uint64(sh[12:20]))
	size := int64(binary.LittleEndian.Uint64(sh[20:28]))
	want := binary.LittleEndian.Uint32(sh[28:32])

	if size == 0 {
		return nil // an empty archive
	}

	if off < 0 || size < 0 || startHeaderSize+off+size > a.Size {
		return errors.New("header is outside the file (archive cut short?)")
	}

	hdr := make([]byte, size)
	if _, err := a.f.ReadAt(hdr, startHeaderSize+off); err != nil {
		return err
	}

	if crc32.ChecksumIEEE(hdr) != want {
		return errors.New("header CRC mismatch")
	}

	for depth := 0; depth < 4; depth++ {
		r := &reader{b: hdr}

		switch id := r.byte(); id {
		case 0x17: // the real header is packed in a stream
			si, err := parseStreams(r)
			if err != nil {
				return err
			}

			hdr, err = a.unpackHeader(si)
			if err != nil {
				return err
			}
		case 0x01:
			return a.parseHeader(r)
		default:
			return fmt.Errorf("unknown header type %#x", id)
		}
	}

	return errors.New("header is packed too deeply")
}

// unpackHeader decodes the first folder of an encoded header (Copy or LZMA).
func (a *Archive) unpackHeader(si *streams) ([]byte, error) {
	if len(si.folders) == 0 || len(si.packSizes) == 0 {
		return nil, errors.New("encoded header has no stream")
	}

	fo := si.folders[0]
	if len(fo.coders) != 1 {
		return nil, errors.New("encoded header uses several coders (unsupported)")
	}

	packOff := startHeaderSize + int64(si.packPos)
	packSize := int64(si.packSizes[0])

	if packOff+packSize > a.Size {
		return nil, errors.New("encoded header is outside the file")
	}

	pack := io.NewSectionReader(a.f, packOff, packSize)
	unpack := int64(fo.unpackSize())

	var out []byte

	switch c := fo.coders[0]; {
	case bytes.Equal(c.id, []byte{0x00}):
		out = make([]byte, unpack)
		if _, err := io.ReadFull(pack, out); err != nil {
			return nil, err
		}
	case bytes.Equal(c.id, []byte{0x03, 0x01, 0x01}): // LZMA
		if len(c.props) != 5 {
			return nil, errors.New("bad LZMA properties")
		}

		var hdr [13]byte
		copy(hdr[:5], c.props)
		binary.LittleEndian.PutUint64(hdr[5:], uint64(unpack))

		lr, err := lzma.NewReader(io.MultiReader(bytes.NewReader(hdr[:]), pack))
		if err != nil {
			return nil, err
		}

		out = make([]byte, unpack)
		if _, err := io.ReadFull(lr, out); err != nil {
			return nil, fmt.Errorf("unpacking the header: %w", err)
		}
	default:
		return nil, fmt.Errorf("encoded header uses coder %x (unsupported)", c.id)
	}

	if fo.hasCRC && crc32.ChecksumIEEE(out) != fo.crc {
		return nil, errors.New("unpacked header CRC mismatch")
	}

	return out, nil
}

func (a *Archive) parseHeader(r *reader) error {
	var si *streams

	var names []string

	var emptyStream []bool

	numFiles := 0

	for r.err == nil {
		switch t := r.byte(); t {
		case 0x00:
			return a.finish(si, numFiles, names, emptyStream, r.err)
		case 0x02: // archive properties
			for r.err == nil {
				if r.byte() == 0 {
					break
				}

				r.skip(r.number())
			}
		case 0x03: // additional streams: not used by the files we read
			if _, err := parseStreams(r); err != nil {
				return err
			}
		case 0x04:
			var err error

			if si, err = parseStreams(r); err != nil {
				return err
			}
		case 0x05:
			numFiles = int(r.number())
			if numFiles < 0 || numFiles > 1<<28 {
				return errors.New("implausible file count")
			}

			for r.err == nil {
				pt := r.byte()
				if pt == 0 {
					break
				}

				data := r.bytes(r.number())
				pr := &reader{b: data}

				switch pt {
				case 0x0E:
					emptyStream = pr.bits(numFiles)
				case 0x11:
					if pr.byte() != 0 {
						return errors.New("external file names (unsupported)")
					}

					names = readNames(pr.rest(), numFiles)
				}
			}
		default:
			return fmt.Errorf("unknown header property %#x", t)
		}
	}

	return r.err
}

// finish pairs the file records with the data streams.
func (a *Archive) finish(si *streams, numFiles int, names []string, emptyStream []bool, rerr error) error {
	if rerr != nil {
		return rerr
	}

	if numFiles == 0 {
		return nil
	}

	if len(names) != numFiles {
		return fmt.Errorf("file names: found %d for %d files", len(names), numFiles)
	}

	var subs []sub

	if si != nil {
		var err error

		if subs, err = si.substreams(); err != nil {
			return err
		}
	}

	next := 0

	for i := 0; i < numFiles; i++ {
		e := Entry{Name: names[i]}

		if i < len(emptyStream) && emptyStream[i] {
			e.Empty = true
		} else {
			if next >= len(subs) {
				return errors.New("more files than data streams")
			}

			s := subs[next]
			next++
			e.Off, e.Size, e.CRC, e.HasCRC = s.off, s.size, s.crc, s.hasCRC
		}

		a.Entries = append(a.Entries, e)
	}

	if next != len(subs) {
		return errors.New("more data streams than files")
	}

	return nil
}

func readNames(b []byte, n int) []string {
	out := make([]string, 0, n)

	var cur []uint16

	for i := 0; i+1 < len(b) && len(out) < n; i += 2 {
		u := binary.LittleEndian.Uint16(b[i:])
		if u == 0 {
			out = append(out, string(utf16.Decode(cur)))
			cur = cur[:0]

			continue
		}

		cur = append(cur, u)
	}

	return out
}

// ---- stream layout ----

type coder struct {
	id    []byte
	props []byte
}

type folder struct {
	coders      []coder
	unpackSizes []uint64
	crc         uint32
	hasCRC      bool
}

func (f folder) unpackSize() uint64 {
	if len(f.unpackSizes) == 0 {
		return 0
	}

	return f.unpackSizes[len(f.unpackSizes)-1]
}

type streams struct {
	packPos   uint64
	packSizes []uint64
	folders   []folder

	numSub   []int
	subSizes [][]uint64 // per folder
	subCRC   [][]uint32
	subHas   [][]bool
}

type sub struct {
	off, size int64
	crc       uint32
	hasCRC    bool
}

// substreams lists every file stream in archive order, with its position. Only stored (Copy) folders can be read by position.
func (s *streams) substreams() ([]sub, error) {
	var out []sub

	packIdx := 0

	for fi, fo := range s.folders {
		if len(fo.coders) != 1 || !bytes.Equal(fo.coders[0].id, []byte{0x00}) {
			return nil, errors.New("this archive compresses its files; only stored (Copy) 7z archives are supported (create it with -m0=Copy)")
		}

		if packIdx >= len(s.packSizes) {
			return nil, errors.New("folder without a pack stream")
		}

		base := int64(startHeaderSize + s.packPos)
		for _, ps := range s.packSizes[:packIdx] {
			base += int64(ps)
		}

		packIdx++

		n := 1
		if fi < len(s.numSub) {
			n = s.numSub[fi]
		}

		off := base

		for j := 0; j < n; j++ {
			var size uint64

			switch {
			case fi < len(s.subSizes) && j < len(s.subSizes[fi]):
				size = s.subSizes[fi][j]
			case n == 1:
				size = fo.unpackSize()
			default:
				return nil, errors.New("missing stream sizes")
			}

			u := sub{off: off, size: int64(size)}

			switch {
			case fi < len(s.subHas) && j < len(s.subHas[fi]) && s.subHas[fi][j]:
				u.crc, u.hasCRC = s.subCRC[fi][j], true
			case n == 1 && fo.hasCRC:
				u.crc, u.hasCRC = fo.crc, true
			}

			out = append(out, u)
			off += int64(size)
		}
	}

	return out, nil
}

func parseStreams(r *reader) (*streams, error) {
	s := &streams{}

	for r.err == nil {
		switch t := r.byte(); t {
		case 0x00:
			return s, r.err
		case 0x06:
			s.packPos = r.number()
			n := int(r.number())

			if n < 0 || n > 1<<28 {
				return nil, errors.New("implausible pack stream count")
			}

			for r.err == nil {
				pt := r.byte()
				if pt == 0 {
					break
				}

				switch pt {
				case 0x09:
					s.packSizes = make([]uint64, n)
					for i := range s.packSizes {
						s.packSizes[i] = r.number()
					}
				case 0x0A:
					r.digests(n)
				default:
					return nil, fmt.Errorf("unknown pack info property %#x", pt)
				}
			}
		case 0x07:
			if err := parseUnpack(r, s); err != nil {
				return nil, err
			}
		case 0x08:
			if err := parseSub(r, s); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("unknown streams property %#x", t)
		}
	}

	return nil, r.err
}

func parseUnpack(r *reader, s *streams) error {
	if r.byte() != 0x0B {
		return errors.New("expected folder list")
	}

	n := int(r.number())
	if n < 0 || n > 1<<28 {
		return errors.New("implausible folder count")
	}

	if r.byte() != 0 {
		return errors.New("external folder list (unsupported)")
	}

	s.folders = make([]folder, n)
	outs := make([]int, n)

	for i := range s.folders {
		nc := int(r.number())
		if nc < 1 || nc > 32 {
			return errors.New("implausible coder count")
		}

		totalIn, totalOut := 0, 0

		for c := 0; c < nc; c++ {
			flag := r.byte()
			id := r.bytes(uint64(flag & 0x0F))
			nin, nout := 1, 1

			if flag&0x10 != 0 {
				nin, nout = int(r.number()), int(r.number())
			}

			var props []byte
			if flag&0x20 != 0 {
				props = r.bytes(r.number())
			}

			if flag&0x80 != 0 {
				return errors.New("alternative coder methods (unsupported)")
			}

			totalIn += nin
			totalOut += nout
			s.folders[i].coders = append(s.folders[i].coders, coder{id: id, props: props})
		}

		for b := 0; b < totalOut-1; b++ { // bind pairs
			r.number()
			r.number()
		}

		if packed := totalIn - (totalOut - 1); packed > 1 {
			for k := 0; k < packed; k++ {
				r.number()
			}
		}

		outs[i] = totalOut
	}

	if r.byte() != 0x0C {
		return errors.New("expected unpack sizes")
	}

	for i := range s.folders {
		for k := 0; k < outs[i]; k++ {
			s.folders[i].unpackSizes = append(s.folders[i].unpackSizes, r.number())
		}
	}

	for r.err == nil {
		t := r.byte()
		if t == 0 {
			break
		}

		if t != 0x0A {
			return fmt.Errorf("unknown unpack info property %#x", t)
		}

		crcs, has := r.digests(n)
		for i := range s.folders {
			s.folders[i].crc, s.folders[i].hasCRC = crcs[i], has[i]
		}
	}

	return r.err
}

func parseSub(r *reader, s *streams) error {
	n := len(s.folders)
	s.numSub = make([]int, n)

	for i := range s.numSub {
		s.numSub[i] = 1
	}

	s.subSizes = make([][]uint64, n)
	s.subCRC = make([][]uint32, n)
	s.subHas = make([][]bool, n)

	for r.err == nil {
		switch t := r.byte(); t {
		case 0x00:
			return r.err
		case 0x0D:
			for i := range s.numSub {
				s.numSub[i] = int(r.number())
			}
		case 0x09:
			for i, fo := range s.folders {
				if s.numSub[i] == 0 {
					continue
				}

				var sum uint64

				for j := 0; j < s.numSub[i]-1; j++ {
					v := r.number()
					s.subSizes[i] = append(s.subSizes[i], v)
					sum += v
				}

				if sum > fo.unpackSize() {
					return errors.New("stream sizes exceed the folder")
				}

				s.subSizes[i] = append(s.subSizes[i], fo.unpackSize()-sum)
			}
		case 0x0A:
			// digests for the streams whose CRC the folder doesn't already give
			count := 0

			for i, fo := range s.folders {
				if s.numSub[i] == 1 && fo.hasCRC {
					continue
				}

				count += s.numSub[i]
			}

			crcs, has := r.digests(count)
			k := 0

			for i, fo := range s.folders {
				if s.numSub[i] == 1 && fo.hasCRC {
					continue
				}

				for j := 0; j < s.numSub[i]; j++ {
					s.subCRC[i] = append(s.subCRC[i], crcs[k])
					s.subHas[i] = append(s.subHas[i], has[k])
					k++
				}
			}
		default:
			return fmt.Errorf("unknown substreams property %#x", t)
		}
	}

	return r.err
}

// ---- byte reader ----

type reader struct {
	b   []byte
	pos int
	err error
}

var errShort = errors.New("header is truncated")

func (r *reader) byte() byte {
	if r.pos >= len(r.b) {
		r.err = errShort
		return 0
	}

	v := r.b[r.pos]
	r.pos++

	return v
}

func (r *reader) bytes(n uint64) []byte {
	if r.err != nil || n > uint64(len(r.b)-r.pos) {
		r.err = errShort
		return nil
	}

	v := r.b[r.pos : r.pos+int(n)]
	r.pos += int(n)

	return v
}

func (r *reader) skip(n uint64) { r.bytes(n) }

func (r *reader) rest() []byte {
	v := r.b[r.pos:]
	r.pos = len(r.b)

	return v
}

// number reads 7z's variable-length integer: the leading one bits of the first byte say how many bytes follow.
func (r *reader) number() uint64 {
	first := r.byte()
	mask := byte(0x80)

	var val uint64

	for i := 0; i < 8; i++ {
		if first&mask == 0 {
			return val | uint64(first&(mask-1))<<(8*uint(i))
		}

		val |= uint64(r.byte()) << (8 * uint(i))
		mask >>= 1
	}

	return val
}

// bits reads n flags, most significant bit first.
func (r *reader) bits(n int) []bool {
	out := make([]bool, n)

	var cur byte

	for i := 0; i < n; i++ {
		if i%8 == 0 {
			cur = r.byte()
		}

		out[i] = cur&(0x80>>uint(i%8)) != 0
	}

	return out
}

// digests reads a CRC list for n items: which are defined, then the CRCs of those.
func (r *reader) digests(n int) ([]uint32, []bool) {
	has := make([]bool, n)

	if r.byte() != 0 {
		for i := range has {
			has[i] = true
		}
	} else {
		has = r.bits(n)
	}

	crcs := make([]uint32, n)

	for i := range crcs {
		if has[i] {
			b := r.bytes(4)
			if len(b) == 4 {
				crcs[i] = binary.LittleEndian.Uint32(b)
			}
		}
	}

	return crcs, has
}
