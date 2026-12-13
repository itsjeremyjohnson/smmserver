package archive

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/PretendoNetwork/super-mario-maker/upstream"
)

// Levels this server got from other servers (see AddCollected) are kept in pack files in the "collected" folder next to the store, named
// collected-000001.pack, collected-000002.pack, ...: level files and their records, one after the other. A new pack is started when the
// current one reaches PackSize, so the whole archive is hundreds of files of about a gigabyte, not one huge file. A level in a pack
// is read like one in a 7z file; the difference is that its record is kept as the seed answered it (API-style JSON), not as an
// Archive Team metadata file.

// PackSize is when a pack is full (a variable so tests can use small ones).
var PackSize int64 = 1 << 30

// PackDir is the folder of the packs, next to the store at storePath.
func PackDir(storePath string) string { return filepath.Join(filepath.Dir(storePath), "collected") }

func isPack(name string) bool {
	return strings.HasPrefix(name, "collected-") && strings.HasSuffix(name, ".pack")
}

// currentPack returns the name of the pack to append to: the last one, or the next one when that is full.
func (s *Store) currentPack() (string, error) {
	n, _ := strconv.Atoi(s.Marker("pack"))
	n = max(n, 1)

	name := func(n int) string { return fmt.Sprintf("collected-%06d.pack", n) }

	if st, err := os.Stat(filepath.Join(s.packDir, name(n))); err == nil && st.Size() >= PackSize {
		n++
	}

	if err := s.SetMarker("pack", strconv.Itoa(n)); err != nil {
		return "", err
	}

	return name(n), nil
}

// AddCollected adds a level a seed gave us: its record (the seed's JSON, with the file's hash in "sha256") and its file. The file
// must be the one the record's hash names, and the record must be for id. A level already held is left alone.
func (s *Store) AddCollected(id int64, rec, bin []byte) error {
	if len(bin) == 0 || len(bin) > maxBin || len(rec) == 0 || len(rec) > maxMeta {
		return errors.New("archive: the level or its record has a bad size")
	}

	lvl, err := upstream.ParseRecord(rec)
	if err != nil {
		return fmt.Errorf("archive: %w", err)
	}

	sum := sha256.Sum256(bin)
	hexSum := hex.EncodeToString(sum[:])

	if lvl.LevelID != id || !strings.EqualFold(lvl.SHA256, hexSum) {
		return errors.New("archive: the record is not for this file")
	}

	s.pmu.Lock()
	defer s.pmu.Unlock()

	if s.Has(id) {
		return nil
	}

	pack, err := s.currentPack()
	if err != nil {
		return err
	}

	if err := os.MkdirAll(s.packDir, 0o755); err != nil {
		return err
	}

	f, err := os.OpenFile(filepath.Join(s.packDir, pack), os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return err
	}

	off := st.Size()

	if _, err := f.Write(append(append([]byte(nil), bin...), rec...)); err != nil {
		return err
	}

	// * the data is on disk before the index says it is there
	if err := f.Sync(); err != nil {
		return err
	}

	_, err = s.db.Exec(`INSERT OR IGNORE INTO levels (id, archive, off, size, moff, msize, creator, clears, attempts, name, stars, upload, sha)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, pack, off, len(bin), off+int64(len(bin)), len(rec), lvl.CreatorID, lvl.Clears, lvl.TotalAttempts, lvl.Name, lvl.Stars, lvl.UploadTime.Unix(), hexSum)

	return err
}

// Marker returns a small note kept in the store (see SetMarker), or "".
func (s *Store) Marker(key string) string {
	var v string

	_ = s.db.QueryRow(`SELECT v FROM kv WHERE k = ?`, key).Scan(&v)

	return v
}

// SetMarker keeps a small note in the store.
func (s *Store) SetMarker(key, value string) error {
	_, err := s.db.Exec(`INSERT INTO kv (k, v) VALUES (?, ?) ON CONFLICT(k) DO UPDATE SET v = excluded.v`, key, value)

	return err
}
