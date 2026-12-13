package archive

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// What a seed answers, from the archive files: the same records and picks the level API gave, as JSON.

// Ready says whether the ranking is built (clear-rate picks and maker lists need it).
func (s *Store) Ready() bool { return s.ranked() }

// Span returns how many levels the archives hold, and the lowest and highest level ID.
func (s *Store) Span() (levels, first, last int64, err error) {
	err = s.db.QueryRow(`SELECT COUNT(*), COALESCE(MIN(id), 0), COALESCE(MAX(id), 0) FROM levels WHERE size > 0`).Scan(&levels, &first, &last)

	return
}

// SHA returns the hex SHA-256 of a level file, kept after the first time it is worked out.
func (s *Store) SHA(id int64) (string, bool) {
	var sum string

	if err := s.db.QueryRow(`SELECT sha FROM levels WHERE id = ? AND size > 0`, id).Scan(&sum); err != nil {
		return "", false
	}

	if sum != "" {
		return sum, true
	}

	bin, ok := s.Bin(id)
	if !ok {
		return "", false
	}

	h := sha256.Sum256(bin)
	sum = hex.EncodeToString(h[:])

	_, _ = s.db.Exec(`UPDATE levels SET sha = ? WHERE id = ?`, sum, id)

	return sum, true
}

// SeedRecord is the record of a level as a seed answers it: the API-style record, plus the hash of the level file so a server
// that downloads the file from someone else can check it.
func (s *Store) SeedRecord(id int64) ([]byte, bool) {
	rec, ok := s.recordRaw(id)
	if !ok {
		return nil, false
	}

	sum, ok := s.SHA(id)
	if !ok {
		return nil, false
	}

	var m map[string]json.RawMessage
	if json.Unmarshal(rec, &m) != nil {
		return nil, false
	}

	m["sha256"], _ = json.Marshal(sum)

	out, err := json.Marshal(m)

	return out, err == nil
}

// SeedNth is the record of the n-th level of the clear-rate ranking (see Nth).
func (s *Store) SeedNth(n int64) ([]byte, bool, error) {
	if !s.ranked() {
		return nil, false, ErrNoRank
	}

	var total int64
	if s.db.QueryRow(`SELECT COUNT(*) FROM ranked`).Scan(&total) != nil || total == 0 {
		return nil, false, nil
	}

	// * a level may have no readable record: take the next one that has
	for i := int64(0); i < 50 && i < total; i++ {
		var id int64
		if s.db.QueryRow(`SELECT id FROM ranked WHERE pos = ?`, (n+i)%total+1).Scan(&id) != nil {
			return nil, false, nil
		}

		if rec, ok := s.SeedRecord(id); ok {
			return rec, true, nil
		}
	}

	return nil, false, nil
}

// SeedInRange is the record of a random level in a clear-rate range (see RandomInRange).
func (s *Store) SeedInRange(min, max float64, minAttempts int64) ([]byte, bool, error) {
	if !s.ranked() {
		return nil, false, ErrNoRank
	}

	for range 10 {
		id, ok := s.pickInRange(min, max, minAttempts)
		if !ok {
			return nil, false, nil
		}

		if rec, ok := s.SeedRecord(id); ok {
			return rec, true, nil
		}
	}

	return nil, false, nil
}

// SeedMaker is the records of a player's levels, newest first, at most 100, and how many levels the player has in all.
func (s *Store) SeedMaker(pid int64) (total int64, records [][]byte, err error) {
	if !s.ranked() {
		return 0, nil, ErrNoRank
	}

	if err := s.db.QueryRow(`SELECT COUNT(*) FROM levels WHERE creator = ? AND msize > 0`, pid).Scan(&total); err != nil {
		return 0, nil, err
	}

	rows, err := s.db.Query(`SELECT id FROM levels WHERE creator = ? AND msize > 0 ORDER BY id DESC LIMIT ?`, pid, maxMaker)
	if err != nil {
		return 0, nil, err
	}

	var ids []int64

	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, nil, err
		}

		ids = append(ids, id)
	}

	if err := rows.Close(); err != nil {
		return 0, nil, err
	}

	for _, id := range ids {
		if rec, ok := s.SeedRecord(id); ok {
			records = append(records, rec)
		}
	}

	return total, records, nil
}

// Has says whether the archives hold the level's file.
func (s *Store) Has(id int64) bool {
	var one int

	return s.db.QueryRow(`SELECT 1 FROM levels WHERE id = ? AND size > 0`, id).Scan(&one) == nil
}
