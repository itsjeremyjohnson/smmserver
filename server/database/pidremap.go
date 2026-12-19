package database

import (
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// Archived people and local players share one number space. Archived levels carry their creators' and record holders'
// Nintendo PIDs (1.74-1.8 billion), Pretendo picks each new PID at random between 1,000,000,000 and 1,799,999,999, and the
// home account service makes PIDs up from names between 1,000,000,000 and 1,999,999,999. So a local player can have the PID
// of some 2021 creator. Everything here is keyed by PID alone, and the player would then get that creator's profile, see their
// courses as their own (and be allowed to delete them), and hold their records.
//
// When that happens the archived person is moved to a number of their own, from RemapFirst up, which no real or made-up PID
// uses, and pid_remap remembers it so every later import of that person goes to the same number. The exception is a player
// who really is that person: someone who adopted their original Nintendo account file has their old PID, and the archive
// names them with the same NNID. They keep their courses.

// RemapFirst and RemapLast bound the numbers archived people are moved to. Below 2^31, in case the game treats PIDs as signed;
// above every PID Pretendo or the home account service hands out (and the hub's stand-in owners, 2,000,000,000-2,099,999,999).
const (
	RemapFirst = 2_100_000_000
	RemapLast  = 2_147_483_647
)

// archiveEra is the date before which a course record can only have come from the archive (the archive was captured in
// 2021; local clears are stamped with the time they happen).
const archiveEra = "2022-01-01"

// Querier is what both *sql.DB and *sql.Tx offer.
type Querier interface {
	Exec(query string, args ...any) (sql.Result, error)
	QueryRow(query string, args ...any) *sql.Row
}

// MakerPID looks up a catalog maker's original archive PID. A local player has no archived levels.
func MakerPID(x Querier, pid int64) (int64, bool) {
	if pid <= 0 {
		return 0, false
	}

	var archived int64
	err := x.QueryRow(`SELECT archived_pid FROM datastore.pid_remap WHERE local_pid = $1`, pid).Scan(&archived)
	if err != sql.ErrNoRows {
		return archived, err == nil
	}

	var one int
	err = x.QueryRow(`SELECT 1 FROM datastore.accounts WHERE pid = $1`, pid).Scan(&one)

	return pid, err == sql.ErrNoRows
}

// ArchivedPID returns the PID to store for an archived person (a creator, a record holder, a first clear) that the archive
// calls pid, with NNID nnid ("" when the archive answer did not name them). It is pid itself unless a local player has that
// PID and is someone else; then it is the number the archived person was moved to, moving them now if needed.
func ArchivedPID(x Querier, pid int64, nnid string) (int64, error) {
	if pid == 0 {
		return 0, nil
	}

	mapped, err := remapped(x, pid)
	if err != nil {
		return 0, err
	}

	account, err := accountName(x, pid)
	if err != nil {
		return 0, err
	}

	switch {
	case account == "":
		if mapped != 0 {
			return mapped, nil // the player is gone, but earlier imports of this person live under the other number
		}

		return pid, nil
	case nnid != "" && strings.EqualFold(nnid, account):
		// * the player is that person (an adopted original account): undo a move made while their name was not yet known
		if mapped != 0 {
			if err := restore(x, pid, mapped); err != nil {
				return 0, err
			}
		}

		return pid, nil
	case mapped != 0:
		return mapped, nil
	case nnid == "":
		// * not named: someone else unless the profile already imported for this PID carries the player's name
		if name, err := importedProfileName(x, pid); err != nil {
			return 0, err
		} else if name != "" && strings.EqualFold(name, account) {
			return pid, nil
		}
	}

	return moveAway(x, pid)
}

// SeparateArchivedIdentity is called when a local account gets PID pid (created, learned from Pretendo, adopted, or at start
// for every account). If the catalog holds archived courses, an imported profile or archived records under pid that belong to
// someone other than nnid, they are moved to a number of their own. It reports the number they moved to, or 0.
func SeparateArchivedIdentity(x Querier, pid int64, nnid string) (int64, error) {
	if pid == 0 {
		return 0, nil
	}

	if mapped, err := remapped(x, pid); err != nil || mapped != 0 {
		return 0, err // moved before; imports since then went to the other number
	}

	var n int
	if err := x.QueryRow(`SELECT
			(SELECT COUNT(*) FROM datastore.objects WHERE owner = $1 AND data_id IN (SELECT data_id FROM datastore.level_sources))
			+ (SELECT COUNT(*) FROM datastore.objects WHERE `+importedProfile+` AND owner = $1)
			+ (SELECT COUNT(*) FROM datastore.course_records WHERE (first_pid = $1 AND creation_date < $2) OR (best_pid = $1 AND update_date < $2))`,
		pid, archiveEra).Scan(&n); err != nil {
		return 0, err
	}

	if n == 0 {
		return 0, nil
	}

	if name, err := importedProfileName(x, pid); err != nil {
		return 0, err
	} else if name != "" && strings.EqualFold(name, nnid) {
		return 0, nil // the player is that person
	}

	return moveAway(x, pid)
}

// SeparateAllAccounts runs SeparateArchivedIdentity for every local account (at start, for catalogs built before it existed)
// and returns a line for each archived person it moved.
func SeparateAllAccounts(db *sql.DB) ([]string, error) {
	type account struct {
		nnid string
		pid  int64
	}

	rows, err := db.Query(`SELECT nnid, pid FROM datastore.accounts`)
	if err != nil {
		return nil, err
	}

	var all []account

	for rows.Next() {
		var a account
		if err := rows.Scan(&a.nnid, &a.pid); err != nil {
			rows.Close()
			return nil, err
		}

		all = append(all, a)
	}

	rows.Close()

	if err := rows.Err(); err != nil {
		return nil, err
	}

	var moved []string

	for _, a := range all {
		to, err := SeparateArchivedIdentity(db, a.pid, a.nnid)
		if err != nil {
			return moved, err
		}

		if to != 0 {
			moved = append(moved, fmt.Sprintf("the archive has someone else with player ID %d (the ID of %q); their levels, profile and records now use %d", a.pid, a.nnid, to))
		}
	}

	return moved, nil
}

// importedProfile selects the profiles this server built from the archive: the game's own uploads have period 90.
const importedProfile = `data_type = 1 AND persistence_slot_id = 0 AND period = 0`

func remapped(x Querier, pid int64) (int64, error) {
	var mapped int64

	switch err := x.QueryRow(`SELECT local_pid FROM datastore.pid_remap WHERE archived_pid = $1`, pid).Scan(&mapped); err {
	case nil:
		return mapped, nil
	case sql.ErrNoRows:
		return 0, nil
	default:
		return 0, err
	}
}

func accountName(x Querier, pid int64) (string, error) {
	var nnid string

	switch err := x.QueryRow(`SELECT nnid FROM datastore.accounts WHERE pid = $1`, pid).Scan(&nnid); err {
	case nil, sql.ErrNoRows:
		return nnid, nil
	default:
		return "", err
	}
}

func importedProfileName(x Querier, pid int64) (string, error) {
	var name string

	switch err := x.QueryRow(`SELECT name FROM datastore.objects WHERE `+importedProfile+` AND owner = $1 LIMIT 1`, pid).Scan(&name); err {
	case nil, sql.ErrNoRows:
		return name, nil
	default:
		return "", err
	}
}

// moveAway gives the archived person called pid a number of their own and moves what the catalog already holds of them there:
// their archived courses, the profile imported for them, and the archived records they hold.
func moveAway(x Querier, pid int64) (int64, error) {
	var next int64
	if err := x.QueryRow(`SELECT COALESCE(MAX(local_pid) + 1, $1) FROM datastore.pid_remap`, RemapFirst).Scan(&next); err != nil {
		return 0, err
	}

	if next > RemapLast {
		return 0, fmt.Errorf("no numbers left to move archived player %d to", pid)
	}

	if _, err := x.Exec(`INSERT INTO datastore.pid_remap (archived_pid, local_pid, moved) VALUES ($1, $2, $3)`, pid, next, time.Now().UTC()); err != nil {
		return 0, err
	}

	if err := moveRows(x, pid, next); err != nil {
		return 0, err
	}

	return next, nil
}

// restore moves an archived person back from the number they were given to their own PID (the local player turned out to be
// them). If the player already has a profile, the imported one is dropped instead of moved.
func restore(x Querier, pid, mapped int64) error {
	if _, err := x.Exec(`DELETE FROM datastore.objects WHERE `+importedProfile+` AND owner = $1
		AND EXISTS (SELECT 1 FROM datastore.objects p WHERE p.data_type = 1 AND p.persistence_slot_id = 0 AND p.owner = $2)`, mapped, pid); err != nil {
		return err
	}

	if err := moveRows(x, mapped, pid); err != nil {
		return err
	}

	_, err := x.Exec(`DELETE FROM datastore.pid_remap WHERE archived_pid = $1`, pid)

	return err
}

func moveRows(x Querier, from, to int64) error {
	for _, q := range []string{
		`UPDATE datastore.objects SET owner = $2 WHERE owner = $1 AND data_id IN (SELECT data_id FROM datastore.level_sources)`,
		`UPDATE datastore.objects SET owner = $2 WHERE owner = $1 AND ` + importedProfile,
	} {
		if _, err := x.Exec(q, from, to); err != nil {
			return err
		}
	}

	for _, q := range []string{
		`UPDATE datastore.course_records SET first_pid = $2 WHERE first_pid = $1 AND creation_date < $3`,
		`UPDATE datastore.course_records SET best_pid = $2 WHERE best_pid = $1 AND update_date < $3`,
	} {
		if _, err := x.Exec(q, from, to, archiveEra); err != nil {
			return err
		}
	}

	return nil
}
