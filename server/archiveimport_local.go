package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/PretendoNetwork/super-mario-maker/archive"
	"github.com/PretendoNetwork/super-mario-maker/globals"
)

// importJob is the archive import started from the web page. Only one runs at a time; the page polls its state.
var importJob struct {
	mu       sync.Mutex
	running  bool
	cancel   context.CancelFunc
	lines    []string // the last lines of progress
	err      string
	done     bool // finished successfully
	folder   string
	started  time.Time
	finished time.Time
}

const importLogLines = 200

// archiveCount caches how many levels the imported archive holds: counting 10 million rows takes a moment, so the web page's
// header gets the last answer while a fresh count runs in the background (at most once a minute).
var archiveCount struct {
	mu       sync.Mutex
	n        int64
	at       time.Time
	counting bool
}

// archiveLevelCount returns the number of levels in the imported archive (0 when there is none, or not counted yet).
func archiveLevelCount() int64 {
	st := archiveStore
	if st == nil {
		return 0
	}

	archiveCount.mu.Lock()
	defer archiveCount.mu.Unlock()

	if archiveCount.at.IsZero() { // the first time there is no earlier answer to show, so wait for it
		if n, _, err := st.Count(); err == nil {
			archiveCount.n = n
		}

		archiveCount.at = time.Now()

		return archiveCount.n
	}

	if !archiveCount.counting && time.Since(archiveCount.at) > time.Minute {
		archiveCount.counting = true

		go func() {
			n, _, err := st.Count()

			archiveCount.mu.Lock()
			defer archiveCount.mu.Unlock()

			archiveCount.counting = false
			archiveCount.at = time.Now()

			if err == nil {
				archiveCount.n = n
			}
		}()
	}

	return archiveCount.n
}

// importState is what the web page shows.
func importState() map[string]any {
	importJob.mu.Lock()
	defer importJob.mu.Unlock()

	out := map[string]any{
		"running": importJob.running, "done": importJob.done, "error": importJob.err,
		"folder": importJob.folder, "lines": append([]string(nil), importJob.lines...),
		// * the server loaded the archive files and the index when it started; a finished import only takes effect after a restart
		"imported": archiveStore != nil, "indexLoaded": archiveIdx != nil,
	}

	if !importJob.started.IsZero() {
		out["started"] = importJob.started.Format(time.RFC3339)
	}

	if !importJob.finished.IsZero() {
		out["finished"] = importJob.finished.Format(time.RFC3339)
	}

	if archiveStore != nil {
		out["describe"] = archiveStore.Describe()
	}

	return out
}

// startImport begins importing the archive files of folder in the background. It refuses at once when there is nothing to import.
func startImport(folder string, again bool) error {
	folder = strings.TrimSpace(strings.Trim(strings.TrimSpace(folder), `"`))
	if folder == "" {
		return errors.New("type the folder that holds the .7z files")
	}

	if fi, err := os.Stat(folder); err != nil || !fi.IsDir() {
		return fmt.Errorf("%s is not a folder this server can read", folder)
	}

	if files, _ := filepath.Glob(filepath.Join(folder, "*.7z")); len(files) == 0 {
		return fmt.Errorf("there are no .7z files in %s", folder)
	}

	importJob.mu.Lock()
	defer importJob.mu.Unlock()

	if importJob.running {
		return errors.New("an import is already running")
	}

	ctx, cancel := context.WithCancel(context.Background())

	importJob.running, importJob.done, importJob.err = true, false, ""
	importJob.cancel = cancel
	importJob.folder = folder
	importJob.lines = nil
	importJob.started, importJob.finished = time.Now(), time.Time{}

	go runImport(ctx, folder, again)

	return nil
}

// cancelImport stops a running import. It carries on where it stopped the next time.
func cancelImport() {
	importJob.mu.Lock()
	defer importJob.mu.Unlock()

	if importJob.cancel != nil {
		importJob.cancel()
	}
}

func runImport(ctx context.Context, folder string, again bool) {
	logf := func(f string, a ...any) {
		line := fmt.Sprintf(f, a...)

		importJob.mu.Lock()
		importJob.lines = append(importJob.lines, line)

		if n := len(importJob.lines); n > importLogLines {
			importJob.lines = append([]string(nil), importJob.lines[n-importLogLines:]...)
		}

		importJob.mu.Unlock()
	}

	err := func() error {
		// * the server may already have the store open (an earlier import): use that handle, there is one connection to the file
		st := archiveStore

		if st == nil {
			opened, err := archive.Open(filepath.Join(dataDirPath, archive.FileName), strings.TrimSpace(os.Getenv("SMM_ARCHIVE_DIR")))
			if err != nil {
				return fmt.Errorf("cannot open %s: %w", archive.FileName, err)
			}

			defer opened.Close()

			st = opened
		}

		// * the running server has the index open, and Windows will not replace an open file
		noIndex := archiveIdx != nil

		if noIndex {
			logf("the server is using the whole-archive index, so it is not rebuilt now: restart the server, then import again to refresh it")
		}

		_, err := importArchive(ctx, st, importOptions{Folder: folder, Again: again, NoIndex: noIndex, IndexPath: filepath.Join(dataDirPath, "index.sqlite")}, logf)

		return err
	}()

	importJob.mu.Lock()
	defer importJob.mu.Unlock()

	importJob.running, importJob.cancel = false, nil
	importJob.finished = time.Now()

	if err != nil {
		importJob.err = err.Error()
		globals.Logger.Warningf("Archive import from the web page: %s", err.Error())

		return
	}

	importJob.done = true

	globals.Logger.Successf("Archive import from the web page finished. Restart the server to use the levels")
}
