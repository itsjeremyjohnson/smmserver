package main

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"os"
	"path/filepath"
	"strconv"

	"github.com/PretendoNetwork/super-mario-maker/database"
	"github.com/PretendoNetwork/super-mario-maker/globals"
	"github.com/PretendoNetwork/super-mario-maker/levelshare"
)

// startLevelShare shares the levels this server holds with other servers (see the levelshare package), when the owner turned
// it on with SMM_SHARE_LEVELS=1. It is off by default: without it the server only downloads, and no address is announced.
// It needs the hub (SMM_HUB_URL). Only levels that came from the archive are shared, never a level a player uploaded here.
func startLevelShare() {
	if getenv("SMM_SHARE_LEVELS", "0") != "1" {
		return
	}

	c := prepareHub()
	if c == nil {
		globals.Logger.Warningf("SMM_SHARE_LEVELS=1 needs the hub (SMM_HUB_URL); this server does not share levels")

		return
	}

	// * 0: a random high port, picked once and kept (a well-known number such as 8443 is the first one scanners try)
	port, err := strconv.Atoi(getenv("SMM_SHARE_LEVELS_PORT", "0"))
	if err != nil || (port != 0 && (port < 1024 || port > 65535)) {
		globals.Logger.Warningf("SMM_SHARE_LEVELS_PORT must be 0 (a random port) or a port number from 1024 to 65535; this server does not share levels")

		return
	}

	seed := newArchiveSeed()

	// * the list of who holds which level, kept while this server is a seed
	var tracker *levelshare.Tracker

	if archiveStore != nil {
		if t, err := levelshare.OpenTracker(filepath.Join(dataDirPath, "holders.sqlite"), c, archiveStore.Has); err != nil {
			globals.Logger.Warningf("Cannot open the list of who holds which level: %v; this server will not keep one", err)
		} else {
			tracker = t
		}
	}

	_, err = levelshare.Start(context.Background(), levelshare.Config{
		Hub:       c,
		Seed:      seed,
		Tracker:   tracker,
		Ledgers:   activityStore, // nil unless SMM_SHARE_ACTIVITY=1
		LedgerKey: func(server uint16) (ed25519.PublicKey, bool) { return ledgerKeyOf(c, server) },
		Port:      port,
		PortFile:  filepath.Join(dataDirPath, "share_port.txt"),
		Open:      openSharedLevel,
		Logf:      func(f string, a ...any) { globals.Logger.Infof(f, a...) },
	})
	if err != nil {
		globals.Logger.Warningf("Cannot share levels: %v", err)

		return
	}

	startBackfill(context.Background(), c)

	go reportLevels(context.Background(), c)
	go watchSynced(context.Background(), c, seed)

	globals.Logger.Infof("Sharing levels is on (SMM_SHARE_LEVELS=1): this server asks the router (UPnP) to open a TCP port (%s) and tells the network's directory its address, so other servers can fetch the archived levels it holds (every level of the imported archive files, if there are any). Players' own uploads are shared only through the activity ledger (SMM_SHARE_ACTIVITY=1)", portLabel(port))
}

// openSharedLevel returns the file of a level that came from the archive: from the imported archive files, or else from the
// data folder (a level this server fetched).
func openSharedLevel(id int64) ([]byte, bool) {
	if archiveStore != nil {
		if b, ok := archiveStore.Bin(id); ok {
			return b, true
		}
	}

	// * a level a player uploaded here, announced in the ledger and not withdrawn: the other servers check it against the hash there
	if activityFold != nil && uint64(id)>>32 == uint64(database.ServerID()) {
		if u, ok, err := activityFold.Upload(id); err == nil && ok && !u.Withdrawn {
			if b, err := os.ReadFile(filepath.Join(dataDirPath, "uploads", strconv.FormatInt(id, 10)+".bin")); err == nil && len(b) > 0 && len(b) <= 4<<20 {
				return b, true
			}
		}

		return nil, false
	}

	var one int

	if err := database.DB.QueryRow(`SELECT 1 FROM datastore.level_sources WHERE data_id = $1`, id).Scan(&one); err != nil {
		if err != sql.ErrNoRows {
			globals.Logger.Warningf("sharing: %v", err)
		}

		return nil, false
	}

	b, err := os.ReadFile(filepath.Join(coursesDirPath, strconv.FormatInt(id, 10)+".bin"))
	if err != nil || len(b) == 0 || len(b) > 4<<20 {
		return nil, false
	}

	return b, true
}

func portLabel(port int) string {
	if port == 0 {
		return "a random high port, kept in share_port.txt"
	}

	return strconv.Itoa(port)
}
