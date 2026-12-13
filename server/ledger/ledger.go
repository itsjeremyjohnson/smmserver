package ledger

import (
	"bytes"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
)

// Errors a copy of a ledger can refuse new data with.
var (
	ErrGap  = errors.New("ledger: the new entries do not continue this copy")
	ErrFork = errors.New("ledger: the new records do not continue the chain this copy holds (the server rewrote history)")
)

// Ledger is one server's ledger on disk: entries.bin, blocks.bin and head.bin in a folder. The server's own ledger is written
// with Append and SignHead; copies of other servers' ledgers grow with Extend, which checks everything against the writer's key.
// Only what the latest signed head covers is handed out to other servers.
type Ledger struct {
	Server uint16

	mu        sync.Mutex
	dir       string
	entries   *os.File
	blocks    *os.File
	count     int64  // entries stored (some may be past the head: written, not signed yet)
	nblocks   int64  // block records stored
	head      []byte // the latest signed head record, or nil
	headCount int64
	lastTime  uint32
}

// OpenLedger opens (or creates) the ledger of a server in dir.
func OpenLedger(dir string, server uint16) (*Ledger, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}

	l := &Ledger{Server: server, dir: dir}

	var err error

	if l.entries, err = os.OpenFile(filepath.Join(dir, "entries.bin"), os.O_RDWR|os.O_CREATE, 0o644); err != nil {
		return nil, err
	}

	if l.blocks, err = os.OpenFile(filepath.Join(dir, "blocks.bin"), os.O_RDWR|os.O_CREATE, 0o644); err != nil {
		_ = l.entries.Close()
		return nil, err
	}

	fail := func(err error) (*Ledger, error) {
		_ = l.Close()
		return nil, err
	}

	// * a write that was cut off leaves half an entry or record: drop it
	if l.count, err = trimTo(l.entries, EntrySize); err != nil {
		return fail(err)
	}

	if l.nblocks, err = trimTo(l.blocks, RecordSize); err != nil {
		return fail(err)
	}

	if l.nblocks > l.count/EntriesPerBlock {
		return fail(fmt.Errorf("ledger %04X: %d block records for %d entries", server, l.nblocks, l.count))
	}

	if l.count > 0 {
		last, err := readAt(l.entries, (l.count-1)*EntrySize, EntrySize)
		if err != nil {
			return fail(err)
		}

		e, err := DecodeEntry(last)
		if err != nil {
			return fail(err)
		}

		l.lastTime = e.Time
	}

	if b, err := os.ReadFile(filepath.Join(dir, "head.bin")); err == nil && len(b) == RecordSize {
		if r, err := DecodeRecord(b); err == nil && r.Kind == KindHead && r.Server == server && int64(r.Count) <= l.count {
			l.head, l.headCount = b, int64(r.Count)
		}
	}

	return l, nil
}

// Close closes the files.
func (l *Ledger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()

	return errors.Join(l.entries.Close(), l.blocks.Close())
}

// Count is the number of entries stored.
// NumBlocks is the number of block records held.
func (l *Ledger) NumBlocks() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.nblocks
}

func (l *Ledger) Count() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.count
}

// SignedCount is the number of entries the latest signed head covers: what other servers may fetch.
func (l *Ledger) SignedCount() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.headCount
}

// Head returns the latest signed head record (nil if there is none yet).
func (l *Ledger) Head() []byte {
	l.mu.Lock()
	defer l.mu.Unlock()

	return append([]byte(nil), l.head...)
}

// Entries returns the raw bytes of entries from..from+count-1, only as far as the signed head covers (at most 4096).
func (l *Ledger) Entries(from, count int64) ([]byte, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if from < 0 || count <= 0 || from >= l.headCount {
		return nil, nil
	}

	count = min(count, 4096, l.headCount-from)

	return readAt(l.entries, from*EntrySize, int(count)*EntrySize)
}

// Blocks returns the raw block records from..from+count-1 (at most 1024).
func (l *Ledger) Blocks(from, count int64) ([]byte, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	// * only blocks the signed head covers
	have := min(l.nblocks, l.headCount/EntriesPerBlock)

	if from < 0 || count <= 0 || from >= have {
		return nil, nil
	}

	count = min(count, 1024, have-from)

	return readAt(l.blocks, from*RecordSize, int(count)*RecordSize)
}

// Append adds entries to the server's own ledger and signs every block they complete. The head is signed by SignHead. An
// entry's time is raised to the previous entry's when it is lower (clocks can step back; entry times never do).
func (l *Ledger) Append(key ed25519.PrivateKey, entries []Entry, now uint32) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if len(entries) == 0 {
		return nil
	}

	var buf bytes.Buffer

	last := l.lastTime

	for _, e := range entries {
		if e.Time < last {
			e.Time = last
		}

		last = e.Time

		b, err := EncodeEntry(e)
		if err != nil {
			return err
		}

		buf.Write(b[:])
	}

	if _, err := l.entries.WriteAt(buf.Bytes(), l.count*EntrySize); err != nil {
		return err
	}

	l.count += int64(len(entries))
	l.lastTime = last

	// * sign the blocks that are full now
	for l.nblocks < l.count/EntriesPerBlock {
		k := l.nblocks

		covered, err := readAt(l.entries, k*BlockSize, BlockSize)
		if err != nil {
			return err
		}

		prev, err := l.prevHash(k)
		if err != nil {
			return err
		}

		rec := Record{Kind: KindBlock, Server: l.Server, Count: uint64((k + 1) * EntriesPerBlock), SignedAt: now, Entries: Sum(covered), PrevBlock: prev}.Sign(key)

		if _, err := l.blocks.WriteAt(rec[:], k*RecordSize); err != nil {
			return err
		}

		l.nblocks++
	}

	return nil
}

// SignHead signs a head covering every entry stored, if there is anything new to cover.
func (l *Ledger) SignHead(key ed25519.PrivateKey, now uint32) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.count == 0 || (l.head != nil && l.headCount == l.count) {
		return nil
	}

	full := l.count / EntriesPerBlock

	tail, err := readAt(l.entries, full*BlockSize, int(l.count-full*EntriesPerBlock)*EntrySize)
	if err != nil {
		return err
	}

	prev, err := l.prevHash(full)
	if err != nil {
		return err
	}

	rec := Record{Kind: KindHead, Server: l.Server, Count: uint64(l.count), SignedAt: now, Entries: Sum(tail), PrevBlock: prev}.Sign(key)

	if err := l.syncFiles(); err != nil {
		return err
	}

	return l.setHead(rec[:], l.count)
}

// prevHash is the hash of the record of block k-1 (zeros for k = 0).
func (l *Ledger) prevHash(k int64) ([32]byte, error) {
	if k == 0 {
		return [32]byte{}, nil
	}

	rec, err := readAt(l.blocks, (k-1)*RecordSize, RecordSize)
	if err != nil {
		return [32]byte{}, err
	}

	return Sum(rec), nil
}

func (l *Ledger) setHead(rec []byte, count int64) error {
	tmp := filepath.Join(l.dir, "head.bin.tmp")

	if err := os.WriteFile(tmp, rec, 0o644); err != nil {
		return err
	}

	if err := os.Rename(tmp, filepath.Join(l.dir, "head.bin")); err != nil {
		return err
	}

	l.head, l.headCount = append([]byte(nil), rec...), count

	return nil
}

func (l *Ledger) syncFiles() error { return errors.Join(l.entries.Sync(), l.blocks.Sync()) }

// Extend adds what another server sent of this ledger: the entries from number "from" on (which must be the next one this copy
// needs), the block records for the blocks they complete, and a signed head covering all of it. Everything is checked against
// the writer's public key before anything is stored: the record signatures and chain, the hash of every block, the layout and
// order of the entries.
func (l *Ledger) Extend(pub ed25519.PublicKey, from int64, entries, blocks, headRec []byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if from != l.count {
		return fmt.Errorf("%w: have %d entries, got entries from %d", ErrGap, l.count, from)
	}

	if len(entries)%EntrySize != 0 || len(blocks)%RecordSize != 0 {
		return errors.New("ledger: entries or records are not whole")
	}

	n := int64(len(entries) / EntrySize)
	m := from + n

	// * without a head the entries must end on a block boundary: the block records alone vouch for them
	var hd Record

	if headRec == nil {
		if m%EntriesPerBlock != 0 {
			return errors.New("ledger: without a head the entries must end at a block boundary")
		}
	} else {
		var err error

		if hd, err = DecodeRecord(headRec); err != nil {
			return err
		}

		if hd.Kind != KindHead || hd.Server != l.Server || int64(hd.Count) != m || !VerifyRecord(headRec, pub) {
			return errors.New("ledger: the head record is not this server's signed head for these entries")
		}
	}

	// * the entries: layout, and times that never go backwards
	last := l.lastTime

	for i := int64(0); i < n; i++ {
		e, err := DecodeEntry(entries[i*EntrySize : (i+1)*EntrySize])
		if err != nil {
			return fmt.Errorf("entry %d: %w", from+i, err)
		}

		if e.Time < last {
			return fmt.Errorf("entry %d: time goes backwards", from+i)
		}

		last = e.Time
	}

	// * the entries of the unfinished block this copy holds, then the new ones: together they cover every block to check
	base := l.nblocks * EntriesPerBlock

	held, err := readAt(l.entries, base*EntrySize, int(l.count-base)*EntrySize)
	if err != nil {
		return err
	}

	all := append(held, entries...)

	newBlocks := m/EntriesPerBlock - l.nblocks
	if newBlocks < 0 || int64(len(blocks)/RecordSize) != newBlocks {
		return fmt.Errorf("ledger: %d block records for %d new full blocks", len(blocks)/RecordSize, newBlocks)
	}

	prev, err := l.prevHash(l.nblocks)
	if err != nil {
		return err
	}

	for i := int64(0); i < newBlocks; i++ {
		raw := blocks[i*RecordSize : (i+1)*RecordSize]

		r, err := DecodeRecord(raw)
		if err != nil {
			return err
		}

		k := l.nblocks + i

		if r.Kind != KindBlock || r.Server != l.Server || int64(r.Count) != (k+1)*EntriesPerBlock {
			return fmt.Errorf("ledger: block record %d is not this server's record for that block", k)
		}

		if !VerifyRecord(raw, pub) {
			return fmt.Errorf("ledger: block record %d has a bad signature", k)
		}

		if r.PrevBlock != prev {
			return fmt.Errorf("%w (block %d)", ErrFork, k)
		}

		if r.Entries != Sum(all[i*BlockSize:(i+1)*BlockSize]) {
			return fmt.Errorf("ledger: the entries of block %d do not match its record", k)
		}

		prev = Sum(raw)
	}

	if headRec != nil {
		if hd.PrevBlock != prev {
			return fmt.Errorf("%w (head)", ErrFork)
		}

		if hd.Entries != Sum(all[newBlocks*BlockSize:]) {
			return errors.New("ledger: the entries after the last full block do not match the head")
		}
	}

	// * checked: store it (entries and records first, the head last)
	if _, err := l.entries.WriteAt(entries, l.count*EntrySize); err != nil {
		return err
	}

	if _, err := l.blocks.WriteAt(blocks, l.nblocks*RecordSize); err != nil {
		return err
	}

	if err := l.syncFiles(); err != nil {
		return err
	}

	l.count, l.nblocks, l.lastTime = m, l.nblocks+newBlocks, last

	if headRec == nil {
		return nil
	}

	return l.setHead(headRec, m)
}

// Verify checks the whole ledger against the writer's key, from entry 0: every block record, the head, the entry layout and
// the order of the times. It returns the number of entries.
func (l *Ledger) Verify(pub ed25519.PublicKey) (int64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	var prev [32]byte

	for k := int64(0); k < l.nblocks; k++ {
		raw, err := readAt(l.blocks, k*RecordSize, RecordSize)
		if err != nil {
			return 0, err
		}

		covered, err := readAt(l.entries, k*BlockSize, BlockSize)
		if err != nil {
			return 0, err
		}

		r, err := DecodeRecord(raw)
		if err != nil {
			return 0, err
		}

		if r.Kind != KindBlock || r.Server != l.Server || int64(r.Count) != (k+1)*EntriesPerBlock || r.PrevBlock != prev ||
			r.Entries != Sum(covered) || !VerifyRecord(raw, pub) {
			return 0, fmt.Errorf("ledger: block %d does not verify", k)
		}

		prev = Sum(raw)
	}

	if l.head != nil {
		r, _ := DecodeRecord(l.head)
		full := l.headCount / EntriesPerBlock

		tail, err := readAt(l.entries, full*BlockSize, int(l.headCount-full*EntriesPerBlock)*EntrySize)
		if err != nil {
			return 0, err
		}

		want, err := l.prevHash(full) // the chain the head extends ends at block full-1
		if err != nil {
			return 0, err
		}

		if r.PrevBlock != want || r.Entries != Sum(tail) || !VerifyRecord(l.head, pub) {
			return 0, errors.New("ledger: the head does not verify")
		}
	}

	var lastTime uint32

	for n := int64(0); n < l.count; n++ {
		b, err := readAt(l.entries, n*EntrySize, EntrySize)
		if err != nil {
			return 0, err
		}

		e, err := DecodeEntry(b)
		if err != nil {
			return 0, fmt.Errorf("entry %d: %w", n, err)
		}

		if e.Time < lastTime {
			return 0, fmt.Errorf("entry %d: time goes backwards", n)
		}

		lastTime = e.Time
	}

	return l.count, nil
}

// Read calls fn for each entry from number "from" on, as far as it is stored.
func (l *Ledger) Read(from int64, fn func(n int64, e Entry) error) error {
	for n := from; ; {
		l.mu.Lock()
		count := l.count
		l.mu.Unlock()

		if n >= count {
			return nil
		}

		chunk := min(count-n, 1024)

		l.mu.Lock()
		b, err := readAt(l.entries, n*EntrySize, int(chunk)*EntrySize)
		l.mu.Unlock()

		if err != nil {
			return err
		}

		for i := int64(0); i < chunk; i++ {
			e, err := DecodeEntry(b[i*EntrySize : (i+1)*EntrySize])
			if err != nil {
				return fmt.Errorf("entry %d: %w", n+i, err)
			}

			if err := fn(n+i, e); err != nil {
				return err
			}
		}

		n += chunk
	}
}

func readAt(f *os.File, off int64, n int) ([]byte, error) {
	b := make([]byte, n)

	if _, err := f.ReadAt(b, off); err != nil && !(errors.Is(err, io.EOF) && len(b) == 0) {
		return nil, err
	}

	return b, nil
}

// trimTo cuts a file to a whole number of records of the given size and returns how many there are.
func trimTo(f *os.File, size int64) (int64, error) {
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}

	if st.Size()%size != 0 {
		if err := f.Truncate(st.Size() - st.Size()%size); err != nil {
			return 0, err
		}
	}

	return st.Size() / size, nil
}
