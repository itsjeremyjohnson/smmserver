// Package uploadsync turns the uploads other servers announced in their ledgers into levels of this server's catalog: it takes the
// level file from the uploader (or any peer that has it), checks it against the hash in the upload blob, and imports it with a
// stand-in owner; a level its uploader withdrew is hidden.
package uploadsync

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/PretendoNetwork/super-mario-maker/database"
	"github.com/PretendoNetwork/super-mario-maker/ledger"
	"github.com/PretendoNetwork/super-mario-maker/levelimport"
	"github.com/PretendoNetwork/super-mario-maker/upstream"
)

// PerRound is the most levels one Run imports, so a long list of new uploads is taken in turns.
const PerRound = 20

type Config struct {
	DB         *sql.DB
	Store      *ledger.Store // the blobs (upload details, Miis)
	Fold       *ledger.Fold  // the shared uploads
	Own        uint16        // this server's ID: its own uploads are not imported
	CoursesDir string
	// Fetch returns the file of level id, asking its uploader (a server ID) first. The caller need not check it.
	Fetch func(ctx context.Context, id int64, uploader uint16) ([]byte, error)
	Logf  func(format string, args ...any)
}

// Run imports the shared uploads this catalog lacks (at most PerRound) and hides the withdrawn ones. It returns how many levels
// it imported and hid.
func Run(ctx context.Context, c Config) (imported, hidden int, err error) {
	withdrawn, err := c.Fold.Withdrawn()
	if err != nil {
		return 0, 0, err
	}

	for _, id := range withdrawn {
		// * only levels that came from other servers (or the archive): a player's own deletion is the game's business
		res, err := c.DB.Exec(`UPDATE datastore.objects SET deleted = TRUE WHERE data_id = $1 AND deleted IS NOT TRUE
			AND data_id IN (SELECT data_id FROM datastore.level_sources)`, id)
		if err != nil {
			return imported, hidden, err
		}

		if n, _ := res.RowsAffected(); n > 0 {
			hidden++
		}
	}

	ups, err := c.Fold.Uploads(500, 0)
	if err != nil {
		return imported, hidden, err
	}

	for _, u := range ups {
		if imported >= PerRound || ctx.Err() != nil {
			break
		}

		if u.Server == c.Own {
			continue
		}

		var one int
		if err := c.DB.QueryRow(`SELECT 1 FROM datastore.objects WHERE data_id = $1`, u.DataID).Scan(&one); err == nil {
			continue
		} else if !errors.Is(err, sql.ErrNoRows) {
			return imported, hidden, err
		}

		if err := c.importOne(ctx, u); err != nil {
			if c.Logf != nil {
				c.Logf("uploads: level %d of %s (server %04X): %v", u.DataID, u.PNID, u.Server, err)
			}

			continue
		}

		imported++
	}

	return imported, hidden, nil
}

func (c Config) importOne(ctx context.Context, u ledger.Upload) error {
	raw, ok := c.Store.Blob(u.Blob)
	if !ok {
		return errors.New("the upload details have not arrived yet")
	}

	blob, err := ledger.DecodeUploadBlob(raw)
	if err != nil {
		return err
	}

	var mii []byte

	if p, ok, err := c.Fold.Player(u.PNID); err == nil && ok {
		mii, _ = c.Store.Blob(p.Mii)
	}

	bin, err := c.Fetch(ctx, u.DataID, u.Server)
	if err != nil {
		return err
	}

	// * nothing unchecked reaches a console: the file must be the one the uploader's signed entry named
	if uint32(len(bin)) != blob.FileSize || sha256.Sum256(bin) != blob.FileSHA256 {
		return errors.New("the file does not match the hash in the upload details")
	}

	owner, err := database.OwnerPID(c.DB, u.PNID)
	if err != nil {
		return err
	}

	err = levelimport.Import(c.DB, upstream.Level{
		LevelID:    u.DataID,
		Name:       blob.Name,
		Creator:    u.PNID,
		CreatorID:  owner,
		UploadTime: time.Unix(u.Time, 0).UTC(),
		CreatorMii: mii,
	}, bin, levelimport.Options{CoursesDir: c.CoursesDir})
	if err != nil {
		return fmt.Errorf("import: %w", err)
	}

	return nil
}
