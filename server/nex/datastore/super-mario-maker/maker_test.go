package nex_datastore_super_mario_maker

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/PretendoNetwork/nex-go/v2"
	"github.com/PretendoNetwork/nex-go/v2/types"
	smm "github.com/PretendoNetwork/nex-protocols-go/v2/datastore/super-mario-maker/types"
	datastore "github.com/PretendoNetwork/nex-protocols-go/v2/datastore/types"
	"github.com/PretendoNetwork/plogger-go"
	"github.com/PretendoNetwork/super-mario-maker/database"
	"github.com/PretendoNetwork/super-mario-maker/globals"
	"github.com/PretendoNetwork/super-mario-maker/index"
	"github.com/PretendoNetwork/super-mario-maker/pool"
	"github.com/PretendoNetwork/super-mario-maker/selection"
)

func TestMakerListFromIndex(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "index.sqlite")
	b, err := index.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Abort()

	// * The first two courses are live, the third is dead and the fourth belongs to someone else.
	for i, pid := range []int64{700, 700, 700, 800} {
		id := int64(1000 + i)
		if err := b.Add(index.Record{
			ID: id, Creator: pid, Name: fmt.Sprintf("Course %d", id), Stars: int64(i), Attempts: 10,
			Upload: time.Unix(1440000000+id, 0),
			URL:    fmt.Sprintf("https://cdn.example/data/%011d-00001?Expires=1&Signature=AAAA&Key-Pair-Id=K1", id),
		}); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := b.Finish(); err != nil {
		t.Fatal(err)
	}

	x, err := index.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer x.Close()

	db, err := database.Open(filepath.Join(dir, "catalog.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// * The maker shares a PID with a local player, so the game knows them by their new PID.
	if _, err := db.Exec(`INSERT INTO datastore.accounts (nnid, pid, created) VALUES ('me', 700, $1)`, time.Now()); err != nil {
		t.Fatal(err)
	}
	maker, err := database.ArchivedPID(db, 700, "other")
	if err != nil {
		t.Fatal(err)
	}

	p := &pool.Pool{DB: db} // no source or download worker
	if err := p.MarkDead(1002); err != nil {
		t.Fatal(err)
	}

	oldDB, oldSelector, oldMaker := database.DB, Selector, EnsureMaker
	oldServer, oldEndpoint, oldLogger := globals.SecureServer, globals.SecureEndpoint, globals.Logger
	defer func() {
		database.DB, Selector, EnsureMaker = oldDB, oldSelector, oldMaker
		globals.SecureServer, globals.SecureEndpoint, globals.Logger = oldServer, oldEndpoint, oldLogger
	}()

	database.DB = db
	Selector = &selection.Selector{DB: db, Index: x, Stub: p.Stub, Dead: p.IsDead, Prefetch: p.Prefetch}
	EnsureMaker = func(pid uint64) { p.FetchMaker(context.Background(), int64(pid)) }
	globals.Logger = plogger.NewLogger()
	server := nex.NewPRUDPServer()
	globals.SecureServer, globals.SecureEndpoint = server, nex.NewPRUDPEndPoint(1)
	server.BindPRUDPEndPoint(globals.SecureEndpoint)
	server.ByteStreamSettings.UseStructureHeader = true
	server.LibraryVersions.SetDefault(nex.NewLibraryVersion(3, 8, 3))

	param := datastore.NewDataStoreSearchParam()
	param.OwnerIDs = types.List[types.PID]{types.PID(maker)}
	param.ResultOption = 0x27
	reply, e := FollowingsLatestCourseSearchObject(nil, nil, 1, param, nil)
	if e != nil {
		t.Fatal(e)
	}

	results := types.NewList[smm.DataStoreCustomRankingResult]()
	if err := results.ExtractFrom(nex.NewByteStreamIn(reply.Parameters, server.LibraryVersions, server.ByteStreamSettings)); err != nil {
		t.Fatal(err)
	}

	if len(results) != 2 {
		t.Fatalf("maker list returned %d courses, want both live courses including the one with no stars", len(results))
	}

	for i, r := range results {
		if r.MetaInfo.DataID != types.UInt64(1001-i) || r.MetaInfo.OwnerID != types.PID(maker) || r.Score != types.UInt32(1-i) {
			t.Fatalf("unexpected course %d: %+v", i, r)
		}
	}

	if stubs, complete, err := p.Stubs(); err != nil || stubs != 2 || complete != 0 {
		t.Fatalf("catalog has %d stubs and %d downloads (%v), want 2 and 0", stubs, complete, err)
	}
}
