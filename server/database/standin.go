package database

import (
	"database/sql"
	"errors"
)

// The numbers made up for players of other servers: 2,000,000,000 to 2,099,999,999. Pretendo's PIDs and the home account service's
// made-up ones are below, the numbers archived people are moved to (RemapFirst) are above.
const (
	StandInFirst = 2_000_000_000
	StandInLast  = RemapFirst - 1
)

// OwnerPID returns the number to store as the owner of a level that the player pnid uploaded on another server: the player's
// real PID if they have an account here, or else a stand-in number made up for the name (the same one every time).
func OwnerPID(x Querier, pnid string) (int64, error) {
	var pid int64

	switch err := x.QueryRow(`SELECT pid FROM datastore.accounts WHERE nnid = $1`, pnid).Scan(&pid); {
	case err == nil && pid != 0:
		return pid, nil
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return 0, err
	}

	switch err := x.QueryRow(`SELECT pid FROM datastore.standin_owners WHERE pnid = $1`, pnid).Scan(&pid); {
	case err == nil:
		return pid, nil
	case !errors.Is(err, sql.ErrNoRows):
		return 0, err
	}

	if err := x.QueryRow(`INSERT INTO datastore.standin_owners (pnid, pid)
		SELECT $1, COALESCE(MAX(pid) + 1, $2) FROM datastore.standin_owners RETURNING pid`, pnid, StandInFirst).Scan(&pid); err != nil {
		return 0, err
	}

	if pid > StandInLast {
		return 0, errors.New("no stand-in owner numbers left")
	}

	return pid, nil
}
