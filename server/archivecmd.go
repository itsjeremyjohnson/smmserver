package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"time"

	"github.com/PretendoNetwork/super-mario-maker/archive"
)

const archiveUsage = `Usage:
  smm-server import-archive <folder with the .7z files> [--again] [--no-index]
  smm-server import-archive --info

Uses the Archive Team's level archives (course-<id>.bin and course-<id>-metadata.json, in .7z files that are stored, not
compressed) from where they are: nothing is unpacked or copied. The command reads each archive once and writes data/archive.sqlite,
which says where every level starts (about 1 GB for all 10 million levels), ranks the levels by clear rate and builds
data/index.sqlite, the whole-archive index (about 4 GB). After that the server acts like its own level API: random levels,
difficulty lists, newest and most-starred lists draw from all of the levels, and a level's file is read from the archive when
someone plays it. --no-index leaves the index out (the server then fills a pool of SMM_POOL_TARGET levels per band instead). Keep the archive files where they are: the folder is remembered, and SMM_ARCHIVE_DIR names it if the drive letter changes.
It carries on where it stopped; --again scans archives again. Close the server first. SMM_DATA_DIR chooses the data folder.
`

// runArchiveCommand implements "smm-server import-archive". It returns the process exit code.
func runArchiveCommand(args []string) int {
	fs := flag.NewFlagSet("import-archive", flag.ContinueOnError)
	again := fs.Bool("again", false, "scan archives again even if they were scanned before")
	info := fs.Bool("info", false, "show what is imported")
	noIndex := fs.Bool("no-index", false, "do not build the whole-archive index")

	if err := fs.Parse(reorder(args)); err != nil || (!*info && fs.NArg() != 1) {
		fmt.Fprint(os.Stderr, archiveUsage)

		return 2
	}

	dir := os.Getenv("SMM_DATA_DIR")
	if dir == "" {
		dir = "./data"
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, err)

		return 1
	}

	st, err := archive.Open(filepath.Join(dir, archive.FileName), "")
	if err != nil {
		fmt.Fprintln(os.Stderr, "cannot open", archive.FileName+":", err)

		return 1
	}

	defer st.Close()

	if *info {
		fmt.Println(st.Describe())

		return 0
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	logf := func(f string, a ...any) { fmt.Printf(f+"\n", a...) }

	if _, err := importArchive(ctx, st, importOptions{Folder: fs.Arg(0), Again: *again, NoIndex: *noIndex, IndexPath: filepath.Join(dir, "index.sqlite")}, logf); err != nil {
		fmt.Fprintln(os.Stderr, err)

		return 1
	}

	fmt.Println("Start the server as usual; it uses them from now on.")

	return 0
}

// importOptions say what importArchive does.
type importOptions struct {
	Folder    string // the folder with the .7z files
	Again     bool   // scan archives again even if they were scanned before
	NoIndex   bool   // leave the whole-archive index out
	IndexPath string // where the index is written
}

// importArchive scans the archive files into st, ranks the levels and builds the index, reporting progress through logf. It is
// the whole of "smm-server import-archive" and of the web page's import button. The error says what failed, ready to show.
func importArchive(ctx context.Context, st *archive.Store, o importOptions, logf func(string, ...any)) (ranked int64, err error) {
	start := time.Now()

	res, err := st.Scan(ctx, o.Folder, archive.Options{Force: o.Again, Logf: logf})
	if err != nil {
		return 0, fmt.Errorf("stopped: %w (run it again to carry on)", err)
	}

	logf("%d archives scanned (%d scanned before), %d levels found, %d new, %d without metadata, %d other entries ignored",
		res.Archives, res.Skipped, res.Levels, res.Added, res.NoMeta, res.Ignored)

	logf("ranking the levels by clear rate...")

	n, err := st.BuildRank()
	if err != nil {
		return 0, fmt.Errorf("ranking failed: %w", err)
	}

	if !o.NoIndex {
		if _, err := os.Stat(o.IndexPath); err == nil && st.IndexBuiltAt().IsZero() {
			logf("%s exists and was not made by import-archive, so it is left as it is (--no-index hides this message)", o.IndexPath)
		} else {
			if missing, _ := st.MissingDetails(); missing > 0 {
				logf("%d levels were scanned by an older version and have no name or upload time kept: run again with --again to fill them in", missing)
			}

			logf("building the whole-archive index...")

			ist, err := st.BuildIndex(o.IndexPath, logf)
			if err != nil {
				return 0, fmt.Errorf("building the index failed: %w", err)
			}

			logf("index: %d levels (levels nobody played are left out)", ist.Added)
		}
	}

	logf("done in %s: %d levels ranked. %s", time.Since(start).Round(time.Second), n, st.Describe())

	return n, nil
}

// reorder moves the folder argument after the flags, so "import-archive D:\folder --again" works too.
func reorder(args []string) []string {
	var flags, rest []string

	for _, a := range args {
		if len(a) > 0 && a[0] == '-' {
			flags = append(flags, a)
		} else {
			rest = append(rest, a)
		}
	}

	return append(flags, rest...)
}
