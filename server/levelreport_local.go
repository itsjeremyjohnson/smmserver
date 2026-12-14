package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/PretendoNetwork/super-mario-maker/database"
	"github.com/PretendoNetwork/super-mario-maker/globals"
	"github.com/PretendoNetwork/super-mario-maker/hubclient"
	"github.com/PretendoNetwork/super-mario-maker/levelimport"
)

const (
	reportEvery   = 10 * time.Minute
	reportFirst   = 3 * time.Minute // after start: the router mapping and the announce come first
	reportBatch   = 2000
	reportSeeds   = 3
	reportRefresh = 24 * time.Hour // everything is reported again this often, so holders stay listed
	reportFile    = "level_share.json"
)

type reportState struct {
	Fetched string `json:"fetched"` // reported up to this level_sources.fetched ...
	ID      int64  `json:"id"`      // ... and data_id
	Full    int64  `json:"full"`    // unix time of the last full report

	ArchiveAfter int64 `json:"archive_after"` // the imported archive files' levels are reported up to this ID ...
	ArchiveDone  int64 `json:"archive_done"`  // ... and unix time when the last complete pass over them finished
}

const (
	archivePause   = time.Second        // between batches of the archive files' levels, so a seed is not flooded
	archiveRefresh = 7 * 24 * time.Hour // a seed forgets a holder after 14 days, so every level is reported again within one week
	archiveBatch   = 5000               // what a seed accepts in one report
)

// reportLevels tells a few seeds which archive levels this server holds, so their "who has level X" answers can name it. It
// only reports while this server is sharing (its address is announced). New levels are reported as they arrive; everything is
// reported again once a day. Seeds hold server IDs only, so there is nothing about this server in a report but its ID.
func reportLevels(ctx context.Context, c *hubclient.Client) {
	httpc := hubclient.PeerHTTPClient(30 * time.Second)
	path := filepath.Join(dataDirPath, reportFile)

	var st reportState

	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &st)
	}

	wait := reportFirst

	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}

		wait = reportEvery

		if !c.Sharing() {
			continue
		}

		if time.Since(time.Unix(st.Full, 0)) > reportRefresh {
			st.Fetched, st.ID = "", 0
		}

		var seeds []hubclient.LevelSeed

		for _, sd := range hubclient.LevelSeeds(c.Peers()) {
			if sd.ServerID != c.Status().ServerID { // not this server itself
				seeds = append(seeds, sd)
			}
		}

		if len(seeds) == 0 {
			continue
		}

		if len(seeds) > reportSeeds {
			seeds = seeds[:reportSeeds]
		}

		for {
			ids, last, lastID, err := levelimport.UnreportedLevels(database.DB, st.Fetched, st.ID, reportBatch)
			if err != nil {
				globals.Logger.Warningf("sharing: %v", err)
				break
			}

			if len(ids) == 0 {
				break
			}

			ok := false

			for _, s := range seeds {
				if tellHave(ctx, httpc, c, s.Base, ids) {
					ok = true
				}
			}

			if !ok {
				break
			}

			st.Fetched, st.ID = last, lastID

			if len(ids) < reportBatch {
				break
			}
		}

		if st.Full == 0 || time.Since(time.Unix(st.Full, 0)) > reportRefresh {
			st.Full = time.Now().Unix()
		}

		reportArchive(ctx, httpc, c, seeds, &st, path)

		if b, err := json.Marshal(st); err == nil {
			_ = os.WriteFile(path, b, 0o644)
		}
	}
}

// tellHave reports to one seed and says whether it took it. A seed that does not answer is warned about once and then left
// alone for a while (hubclient.PeerFailed), instead of a warning every ten minutes.
func tellHave(ctx context.Context, httpc *http.Client, c *hubclient.Client, base string, ids []int64) bool {
	err := sendHave(ctx, httpc, c, base, ids)
	if err == nil {
		c.PeerOK(base)

		return true
	}

	if ctx.Err() != nil {
		return false
	}

	if first, retry := c.PeerFailed(base); first {
		globals.Logger.Warningf("sharing: telling %s which levels this server holds failed: %v; it is not tried again for %s (longer each time it stays down)", base, err, retry)
	}

	return false
}

func sendHave(ctx context.Context, httpc *http.Client, c *hubclient.Client, base string, ids []int64) error {
	body, _ := json.Marshal(map[string]any{"levels": ids})
	path := "/levels/v1/have"

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+path, bytes.NewReader(body))
	if err != nil {
		return err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "smm-home-server/"+version)

	for k, v := range c.Sign(http.MethodPost, path, body) {
		req.Header.Set(k, v)
	}

	res, err := httpc.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()

	b, _ := io.ReadAll(io.LimitReader(res.Body, 1024))

	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d %s", res.StatusCode, bytes.TrimSpace(b))
	}

	return nil
}

// reportArchive tells the seeds about every level in the imported archive files (about 2100 reports of 5000 for 10 million
// levels, a second apart), then starts again after a week. It stops when sharing stops or the program ends, and carries on from
// where it was at the next start.
func reportArchive(ctx context.Context, httpc *http.Client, c *hubclient.Client, seeds []hubclient.LevelSeed, st *reportState, statePath string) {
	if archiveStore == nil {
		return
	}

	if st.ArchiveAfter == 0 && st.ArchiveDone != 0 && time.Since(time.Unix(st.ArchiveDone, 0)) < archiveRefresh {
		return
	}

	save := func() {
		if b, err := json.Marshal(st); err == nil {
			_ = os.WriteFile(statePath, b, 0o644)
		}
	}

	for ctx.Err() == nil && c.Sharing() {
		ids, err := archiveStore.IDsAfter(st.ArchiveAfter, archiveBatch)
		if err != nil {
			globals.Logger.Warningf("sharing: %v", err)

			return
		}

		if len(ids) == 0 {
			st.ArchiveAfter, st.ArchiveDone = 0, time.Now().Unix()
			save()

			globals.Logger.Infof("sharing: every level of the archive files has been reported to the seeds")

			return
		}

		ok := false

		for _, s := range seeds {
			if tellHave(ctx, httpc, c, s.Base, ids) {
				ok = true
			}
		}

		if !ok {
			return
		}

		st.ArchiveAfter = ids[len(ids)-1]
		save()

		select {
		case <-ctx.Done():
			return
		case <-time.After(archivePause):
		}
	}
}
