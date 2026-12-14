package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/PretendoNetwork/super-mario-maker/database"
	"github.com/PretendoNetwork/super-mario-maker/globals"
	"github.com/PretendoNetwork/super-mario-maker/homeaccount"
	"github.com/PretendoNetwork/super-mario-maker/hubclient"
	"github.com/PretendoNetwork/super-mario-maker/ledger"
	"github.com/PretendoNetwork/super-mario-maker/levelimport"
	nex_datastore_super_mario_maker "github.com/PretendoNetwork/super-mario-maker/nex/datastore/super-mario-maker"
	"github.com/PretendoNetwork/super-mario-maker/uploadsync"
)

// The network's activity ledger (see package ledger and the hub design, section 4): with SMM_SHARE_ACTIVITY=1 this server writes
// what happens on it (players seen, plays, stars) into its own signed ledger, copies the ledgers of other servers, and adds them
// all up into network totals. It is off by default. The ledger names players by their PNID (their public Pretendo username), never
// by player ID, and only players with a real Pretendo account are written. Needs SMM_HUB_URL.

// Slots of a level's ratings, as the importer writes them: 2 counts clears, 3 attempts, 5 stars.
const (
	slotClears   = 2
	slotAttempts = 3
	slotStars    = 5

	activitySyncFirst = 2 * time.Minute
	activitySyncEvery = 5 * time.Minute
	activityPeers     = 3
)

var (
	homeService   *homeaccount.Service // set when the account service starts: player ID -> PNID
	activityStore *ledger.Store        // the ledgers this server holds; nil unless SMM_SHARE_ACTIVITY=1
	activityFold  *ledger.Fold         // the network totals they add up to
	activityRec   atomic.Pointer[ledger.Recorder]
	miiCache      sync.Map // player ID -> hash of the Mii blob
	pnidCache     sync.Map // player ID -> PNID ("" when the player is not recorded)
)

// pnidOf says who a player ID is, if it is a real Pretendo account. Answers are remembered: the game asks on every rating, and
// an account rarely changes.
func pnidOf(pid uint32) (string, bool) {
	if v, ok := pnidCache.Load(pid); ok {
		name := v.(string)

		return name, name != ""
	}

	if homeService == nil {
		return "", false
	}

	name, ok := homeService.NNIDFor(pid)
	if !ok || !homeService.HasRealPID(name) || !ledger.IsValidPNID(name) {
		name = ""
	}

	pnidCache.Store(pid, name)

	return name, name != ""
}

// startActivity turns the ledger on when SMM_SHARE_ACTIVITY=1. The ledger is opened at once (so the share listener can serve it);
// writing starts when the directory has given this server its ID.
func startActivity() {
	if getenv("SMM_SHARE_ACTIVITY", "0") != "1" {
		return
	}

	c := prepareHub()
	if c == nil {
		globals.Logger.Warningf("SMM_SHARE_ACTIVITY=1 needs the hub (SMM_HUB_URL); this server does not record activity")

		return
	}

	st, err := ledger.OpenStore(filepath.Join(dataDirPath, "ledger"))
	if err != nil {
		globals.Logger.Warningf("Cannot open the activity ledger: %v", err)

		return
	}

	fold, err := ledger.OpenFold(filepath.Join(dataDirPath, "network.sqlite"))
	if err != nil {
		globals.Logger.Warningf("Cannot open the network totals: %v", err)
		_ = st.Close()

		return
	}

	activityStore, activityFold = st, fold

	// * what the game does is watched here; nothing it is told depends on it
	nex_datastore_super_mario_maker.OnRate = func(pid uint32, dataID uint64, slot uint8, value int32) {
		r := activityRec.Load()
		if r == nil || value <= 0 {
			return
		}

		name, ok := pnidOf(pid)
		if !ok {
			return
		}

		r.Player(name, miiOf(pid))

		switch slot {
		case slotClears:
			r.Attempts(name, dataID, 0, int64(value))
		case slotAttempts:
			r.Attempts(name, dataID, int64(value), 0)
		case slotStars:
			r.Star(name, dataID)
		}
	}

	nex_datastore_super_mario_maker.OnCourseRecord = func(pid uint32, dataID uint64, score int32) {
		r := activityRec.Load()
		if r == nil || score <= 0 {
			return
		}

		if name, ok := pnidOf(pid); ok {
			r.ClearTime(name, dataID, int64(score))
		}
	}

	nex_datastore_super_mario_maker.OnUpload = recordUpload
	nex_datastore_super_mario_maker.OnDelete = func(pid uint32, dataID uint64) {
		if r := activityRec.Load(); r != nil {
			if name, ok := pnidOf(pid); ok {
				r.Withdraw(name, dataID)
			}
		}
	}

	go runActivity(context.Background(), c)

	globals.Logger.Infof("Recording activity is on (SMM_SHARE_ACTIVITY=1): plays, clear times and stars of players with a real Pretendo account are written, by their public username, into this server's signed ledger in %s, and other servers' ledgers are copied and added up", activityStore.Dir())
}

// recordUpload writes an `upload` entry for a level a player just uploaded to this server: the file's hash, its meta_binary and name
// go in an upload blob kept in the ledger's blob store, so other servers can list the level before they have the file.
func recordUpload(pid uint32, dataID uint64) {
	r := activityRec.Load()
	if r == nil || dataID>>32 != uint64(r.Ledger.Server) {
		return
	}

	name, ok := pnidOf(pid)
	if !ok {
		return
	}

	r.Player(name, miiOf(pid))

	blob := uploadBlobOf(dataID)
	if blob == nil {
		return
	}

	sum, err := activityStore.PutBlob(blob.Encode())
	if err != nil {
		globals.Logger.Warningf("activity: cannot keep the upload blob of level %d: %v", dataID, err)

		return
	}

	r.Upload(name, dataID, sum)
}

// uploadBlobOf describes an uploaded level from the catalog and its file, or nil when either is missing.
func uploadBlobOf(dataID uint64) *ledger.UploadBlob {
	var (
		title string
		meta  []byte
	)

	if err := database.DB.QueryRow(`SELECT name, meta_binary FROM datastore.objects WHERE data_id = $1`, dataID).Scan(&title, &meta); err != nil || len(meta) != len(ledger.UploadBlob{}.MetaBinary) {
		return nil
	}

	var file []byte

	for _, dir := range []string{filepath.Join(dataDirPath, "uploads"), coursesDirPath} {
		if b, err := os.ReadFile(filepath.Join(dir, strconv.FormatUint(dataID, 10)+".bin")); err == nil {
			file = b

			break
		}
	}

	if len(file) == 0 {
		return nil
	}

	u := &ledger.UploadBlob{FileSize: uint32(len(file)), FileSHA256: sha256.Sum256(file), Name: title}
	copy(u.MetaBinary[:], meta)

	return u
}

// miiOf keeps the Mii of a player (the profile object the game uploaded: the "BPFC" block) in the blob store and returns its hash;
// zeros while the player has no such profile.
func miiOf(pid uint32) [32]byte {
	if v, ok := miiCache.Load(pid); ok {
		return v.([32]byte)
	}

	var mii []byte

	if err := database.DB.QueryRow(`SELECT meta_binary FROM datastore.objects WHERE owner = $1 AND data_type = 1 AND persistence_slot_id = $2 LIMIT 1`,
		pid, levelimport.ProfileSlot).Scan(&mii); err != nil || len(mii) != ledger.MiiSize || string(mii[:4]) != "BPFC" {
		return [32]byte{}
	}

	sum, err := activityStore.PutBlob(mii)
	if err != nil {
		return [32]byte{}
	}

	miiCache.Store(pid, sum)

	return sum
}

// fetchUploadedLevel asks the uploader's server first, then up to two other level servers, for a level file (they hold it once
// they imported it themselves).
func fetchUploadedLevel(ctx context.Context, httpc *http.Client, c *hubclient.Client, id int64, uploader uint16) ([]byte, error) {
	var first, rest []hubclient.LevelSeed

	for _, p := range hubclient.LevelPeers(c.Peers()) {
		switch {
		case p.ServerID == hubclient.FormatServerID(uploader):
			first = append(first, p)
		case p.ServerID != c.Status().ServerID:
			rest = append(rest, p)
		}
	}

	rand.Shuffle(len(rest), func(i, j int) { rest[i], rest[j] = rest[j], rest[i] })

	var lastErr error = errors.New("no server to ask")

	for _, p := range append(first, rest[:min(len(rest), 2)]...) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.Base+"/levels/v1/level/"+strconv.FormatInt(id, 10), nil)
		if err != nil {
			return nil, err
		}

		res, err := httpc.Do(req)
		if err != nil {
			lastErr = err

			if hubclient.Unreachable(err) {
				c.PeerFailed(p.Base)
			}

			continue
		}

		c.PeerOK(p.Base)

		b, err := io.ReadAll(io.LimitReader(res.Body, 4<<20+1))
		res.Body.Close()

		switch {
		case err != nil:
			lastErr = err
		case res.StatusCode != http.StatusOK || len(b) == 0 || len(b) > 4<<20:
			lastErr = fmt.Errorf("%s: HTTP %d", p.Base, res.StatusCode)
		default:
			return b, nil
		}
	}

	return nil, lastErr
}

func runActivity(ctx context.Context, c *hubclient.Client) {
	// * the ledger is this server's ID; wait until the directory has given it one
	var id uint16

	for ctx.Err() == nil {
		if n, err := strconv.ParseUint(c.Status().ServerID, 16, 16); err == nil && n != 0 {
			id = uint16(n)

			break
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(10 * time.Second):
		}
	}

	own, err := activityStore.Ledger(id)
	if err != nil {
		globals.Logger.Warningf("Cannot open this server's ledger: %v", err)

		return
	}

	rec := &ledger.Recorder{Ledger: own, Key: c.Key(), Logf: func(f string, a ...any) { globals.Logger.Warningf(f, a...) }}
	rec.Load()
	activityRec.Store(rec)

	go rec.Run(ctx, 30*time.Second)

	pinned := c.PinnedHTTPClient(60 * time.Second)

	keyOf := func(server uint16) (ed25519.PublicKey, bool) { return ledgerKeyOf(c, server) }

	var moderated int64

	wait := activitySyncFirst

	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}

		wait = activitySyncEvery

		// * copy the ledgers of a few other servers that share theirs
		var peers []hubclient.LevelSeed

		for _, p := range hubclient.LevelPeers(c.Peers()) {
			if p.ServerID != c.Status().ServerID {
				peers = append(peers, p)
			}
		}

		rand.Shuffle(len(peers), func(i, j int) { peers[i], peers[j] = peers[j], peers[i] })

		for _, p := range peers[:min(len(peers), activityPeers)] {
			n, err := activityStore.Pull(ctx, &ledger.Client{Base: p.Base, HTTP: pinned}, keyOf, id)
			switch {
			case err == nil:
				c.PeerOK(p.Base)
			case hubclient.Unreachable(err):
				if first, retry := c.PeerFailed(p.Base); first {
					globals.Logger.Warningf("activity: copying ledgers from %s failed: %v; it is not tried again for %s", p.Base, err, retry)
				}
			default:
				globals.Logger.Warningf("activity: copying ledgers from %s: %v", p.Base, err)
			}

			if n > 0 {
				globals.Logger.Infof("activity: copied %d entries from %s", n, p.Base)
			}
		}

		// * hand this server's own ledger to the same peers (needed when nobody can connect to this server; a peer takes it only
		// * if it knows this server's key, i.e. this server is in the directory's list)
		for _, p := range peers[:min(len(peers), activityPeers)] {
			if n, err := (&ledger.Client{Base: p.Base, HTTP: pinned}).Push(ctx, own); err != nil {
				globals.Logger.Infof("activity: pushing the ledger to %s: %v", p.Base, err)
			} else if n > 0 {
				globals.Logger.Infof("activity: sent %d entries to %s", n, p.Base)
			}
		}

		// * add everything up; a changed ban list is a recount
		opt, version := foldOptions(c)

		if version != moderated {
			moderated = version

			if err := activityFold.Rebuild(activityStore, opt); err != nil {
				globals.Logger.Warningf("activity: recounting: %v", err)
			}

			continue
		}

		if _, err := activityFold.Apply(activityStore, opt); err != nil {
			globals.Logger.Warningf("activity: adding up the ledgers: %v", err)
		}

		// * the details of the shared uploads (name, file hash) come from the peers' blob stores
		if want, err := activityFold.WantedBlobs(); err == nil && len(want) > 0 {
			for _, p := range peers[:min(len(peers), activityPeers)] {
				activityStore.FetchBlobs(ctx, &ledger.Client{Base: p.Base, HTTP: pinned}, want)
			}
		}

		// * levels other servers' players uploaded become levels here; withdrawn ones are hidden
		n, hidden, err := uploadsync.Run(ctx, uploadsync.Config{
			DB: database.DB, Store: activityStore, Fold: activityFold, Own: id, CoursesDir: coursesDirPath,
			Fetch: func(ctx context.Context, level int64, uploader uint16) ([]byte, error) {
				return fetchUploadedLevel(ctx, pinned, c, level, uploader)
			},
			Logf: func(f string, a ...any) { globals.Logger.Warningf(f, a...) },
		})
		if err != nil {
			globals.Logger.Warningf("activity: uploads from other servers: %v", err)
		}

		if n > 0 || hidden > 0 {
			globals.Logger.Infof("activity: %d level(s) uploaded on other servers added, %d withdrawn level(s) hidden", n, hidden)
		}
	}
}

// foldOptions leaves out what the admin's signed moderation list bans, and says which version of the list that is.
func foldOptions(c *hubclient.Client) (ledger.FoldOptions, int64) {
	m := c.Moderation()
	if m == nil {
		return ledger.FoldOptions{}, 0
	}

	servers := map[uint16]bool{}

	for _, s := range m.BannedServers {
		if n, err := strconv.ParseUint(s.ServerID, 16, 16); err == nil {
			servers[uint16(n)] = true
		}
	}

	players := map[string]bool{}

	for _, p := range m.BannedPlayers {
		players[strings.ToLower(p.PNID)] = true
	}

	return ledger.FoldOptions{
		BannedServer: func(s uint16) bool { return servers[s] },
		BannedPlayer: func(k string) bool { return players[k] },
	}, m.Version
}

// ledgerKeyOf is the public key a server's ledger is checked against: the key the directory listed for it.
func ledgerKeyOf(c *hubclient.Client, server uint16) (ed25519.PublicKey, bool) {
	sid := fmt.Sprintf("%04X", server)
	if k, ok := c.KeyOf(sid); ok {
		return k, true
	}

	return c.PinnedKey(sid)
}
