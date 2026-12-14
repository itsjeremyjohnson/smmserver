package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/PretendoNetwork/super-mario-maker/database"
	"github.com/PretendoNetwork/super-mario-maker/globals"
	"github.com/PretendoNetwork/super-mario-maker/hubclient"
	"github.com/PretendoNetwork/super-mario-maker/hubsync"
	"github.com/PretendoNetwork/super-mario-maker/index"
	"github.com/PretendoNetwork/super-mario-maker/redact"
)

// version is this build's version, set by tools/build-release.mjs (-ldflags "-X main.version=..."); "dev" otherwise.
var version = "dev"

// defaultHubURL is the directory every server joins unless SMM_HUB_URL names another (or says off). Whoever runs their own hub
// only changes that one setting.
const defaultHubURL = "https://smmhub.littlefreak3000.workers.dev"

// hubURL is the directory this server uses: SMM_HUB_URL, the built-in one when it is empty, "" when it is turned off (off, 0 or no).
func hubURL() string {
	v := strings.TrimSpace(os.Getenv("SMM_HUB_URL"))

	switch strings.ToLower(v) {
	case "":
		return defaultHubURL
	case "off", "0", "no":
		return ""
	}

	return v
}

// defaultHubAdminKey is the public key of the network's admin (who signs releases and moderation lists). It can only check
// signatures, never make them. SMM_HUB_ADMIN_KEY overrides it (for a hub run by someone else).
const defaultHubAdminKey = "rWTSc2fFiMaeRaCPX2mgRklixI82haf9rbrWM7Cr8IM="

var (
	hub         *hubclient.Client // the connection to the SMM Hub directory, or nil when it is off
	hubPrepared bool
	hubSync     *hubsync.Syncer // the copy of the network's level metadata, or nil
	hubIdx      *index.Index    // the index built from that copy, once the server uses it
	hubShareURL string          // this server's public share URL, or "" (outbound only)
	hubIdxWarn  sync.Once
	hubStarting bool // the first download at startup is running
)

// prepareHub makes the hub client named by SMM_HUB_URL without contacting anything yet; nil when the hub is off (SMM_HUB_URL=off). The hub
// needs Pretendo pass-through, so that every player has a real Pretendo account.
func prepareHub() *hubclient.Client {
	if hubPrepared {
		return hub
	}

	hubPrepared = true

	url := hubURL()
	if url == "" {
		return nil
	}

	if getenv("SMM_PROXY_PRETENDO", "1") == "0" {
		globals.Logger.Infof("The hub needs Pretendo pass-through (SMM_PROXY_PRETENDO=1), so every player has a real Pretendo account; the hub stays off")

		return nil
	}

	adminKeyText := getenv("SMM_HUB_ADMIN_KEY", defaultHubAdminKey)

	var adminKey []byte

	if adminKeyText != "" {
		k, err := hubclient.ParsePublicKey(adminKeyText)
		if err != nil {
			globals.Logger.Warningf("SMM_HUB_ADMIN_KEY: %v; the hub's documents will be ignored", err)
		} else {
			adminKey = k
		}
	}

	mode := hubclient.ModeOutbound

	if u := strings.TrimSpace(os.Getenv("SMM_SHARE_URL")); u != "" {
		switch {
		case !hubclient.IsPublicShareURL(u) || !strings.HasPrefix(u, "https://") || !strings.HasSuffix(u, "/p2p/v1"):
			globals.Logger.Warningf("SMM_SHARE_URL %q must be a public https URL ending in /p2p/v1; this server will not share", u)
		case getenv("SMM_HUB_SYNC", "1") == "0":
			globals.Logger.Warningf("SMM_SHARE_URL is set but SMM_HUB_SYNC=0, so there is nothing to share yet; this server will not share")
		default:
			hubShareURL = u
			mode = hubclient.ModeTunnel

			if getenv("SMM_SHARE_MODE", "tunnel") == "forward" {
				mode = hubclient.ModeForward
			}
		}
	}

	explicit := strings.TrimSpace(os.Getenv("SMM_SERVER_ID"))

	c, err := hubclient.New(hubclient.Config{
		URL:      url,
		DataDir:  dataDirPath,
		Version:  version,
		Mode:     mode,
		ShareURL: hubShareURL,
		ServerID: database.ServerID,
		SetServerID: func(id uint16) error {
			if err := database.SetServerID(id); err != nil {
				return err
			}

			if explicit != "" && !strings.EqualFold(explicit, fmt.Sprintf("%04X", id)) {
				globals.Logger.Warningf("SMM_SERVER_ID=%s is not used while the hub is on: the network gave this server %04X", explicit, id)
			}

			path := filepath.Join(dataDirPath, "server_id.txt")

			return os.WriteFile(path, []byte(fmt.Sprintf("%04X\n", id)), 0o644)
		},
		AdminKey: adminKey,
		Logf:     func(f string, a ...any) { globals.Logger.Infof(f, a...) },
	})
	if err != nil {
		globals.Logger.Warningf("Hub: %v; the hub stays off", err)

		return nil
	}

	hub = c
	redact.SetLookup(c.ServerAt) // the logs name a listed server by its ID, not its address

	return c
}

// hubIndex is the whole-archive index built from the network's metadata (SMM_HUB_SYNC, on by default with the hub), or nil.
// On the first start it downloads the chunk list and a few chunks first (up to about a minute), so lists have levels to
// draw from at once; the rest arrives in the background and the index grows while the server runs.
func hubIndex() *index.Index {
	c := prepareHub()
	if c == nil || getenv("SMM_HUB_SYNC", "1") == "0" {
		return nil
	}

	s, err := hubsync.New(hubsync.Config{
		Dir:       filepath.Join(dataDirPath, "hub"),
		Release:   c.Release,
		Peers:     c.Peers,
		OnIndex:   useHubIndex,
		UserAgent: "smm-home-server/" + version,
		Logf:      func(f string, a ...any) { globals.Logger.Infof(f, a...) },
	})
	if err != nil {
		globals.Logger.Warningf("Hub: cannot keep the level metadata in %s: %v", filepath.Join(dataDirPath, "hub"), err)

		return nil
	}

	hubSync = s

	if s.IndexPath() == "" {
		ctx, cancel := context.WithTimeout(context.Background(), 75*time.Second)
		defer cancel()

		if c.Release() == nil {
			if err := c.RefreshDocuments(ctx); err != nil {
				globals.Logger.Warningf("Hub: %v", err)
			}
		}

		if len(c.Peers()) == 0 {
			if err := c.RefreshPeers(ctx); err != nil {
				globals.Logger.Warningf("Hub: %v", err)
			}
		}

		if c.Release() == nil {
			globals.Logger.Infof("Hub: the network has no metadata release yet; the server uses its level pool for now")

			return nil
		}

		globals.Logger.Infof("Hub: downloading the first level metadata from the network (up to a minute)...")

		hubStarting = true
		_ = s.Bootstrap(ctx, 4) // an error is logged by the syncer
		hubStarting = false
	}

	path := s.IndexPath()
	if path == "" {
		globals.Logger.Infof("Hub: no level metadata yet; the server uses its level pool until a restart after the first chunks arrive")

		return nil
	}

	x, err := index.Open(path)
	if err != nil {
		globals.Logger.Warningf("Hub: cannot open %s: %v", path, err)

		return nil
	}

	hubIdx = x

	if st := s.Status(); st.Chunks > 0 && st.Held < st.Chunks {
		globals.Logger.Infof("Hub: level metadata %d of %d chunks (%d of %d levels); the rest arrives in the background and the lists grow with it",
			st.Held, st.Chunks, st.HeldLevel, st.Levels)
	}

	return x
}

// useHubIndex switches the running server to a newly built index.
func useHubIndex(path string) {
	if hubIdx == nil {
		if hubStarting {
			return // hubIndex opens it when the first download is done
		}

		hubIdxWarn.Do(func() {
			globals.Logger.Infof("Hub: the first level metadata has arrived; restart the server to draw lists from it")
		})

		return
	}

	if err := hubIdx.Swap(path); err != nil {
		globals.Logger.Warningf("Hub: cannot switch to the new index %s: %v", path, err)

		return
	}

	setIndexSeedInfo(hubIdx)
}

// startHub starts the directory connection, the metadata sync and, with SMM_SHARE_URL, the share listener.
func startHub() {
	c := prepareHub()
	if c == nil {
		return
	}

	globals.Logger.Infof("Hub: connecting to %s (this server's key: %s)", hubURL(), c.PublicKey())

	go c.Run(context.Background())

	if hubSync == nil {
		if getenv("SMM_HUB_SYNC", "1") != "0" && archiveIdx == nil {
			globals.Logger.Infof("Hub: level metadata is not synced while level fetching is off (SMM_FETCH=0 or a locked cache)")
		}

		return
	}

	go hubSync.Run(context.Background())

	if hubShareURL != "" {
		startShare(c)
	}
}

// startShare serves the sharing routes on SMM_SHARE_PORT, for the tunnel or reverse proxy behind SMM_SHARE_URL.
func startShare(c *hubclient.Client) {
	port, err := strconv.Atoi(getenv("SMM_SHARE_PORT", "8090"))
	if err != nil || port <= 0 || port > 65535 {
		globals.Logger.Warningf("SMM_SHARE_PORT must be a port number; this server will not share")

		return
	}

	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		globals.Logger.Warningf("Hub: cannot share on port %d: %v", port, err)

		return
	}

	share := &hubsync.Share{Sync: hubSync, Info: func() hubclient.PeerInfo {
		return hubclient.PeerInfo{ServerID: c.Status().ServerID, Version: version}
	}}

	srv := &http.Server{Handler: share, ReadHeaderTimeout: 10 * time.Second, WriteTimeout: 10 * time.Minute}

	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			globals.Logger.Warningf("Hub: sharing stopped: %v", err)
		}
	}()

	globals.Logger.Infof("Hub: sharing level metadata on port %d for %s", port, hubShareURL)
}

// hubStatus is the hub part of the web page's status, or nil when the hub is off.
func hubStatus() any {
	if hub == nil {
		return nil
	}

	st := struct {
		hubclient.Status
		Metadata *hubsync.Status `json:"metadata,omitempty"`
		ShareURL string          `json:"shareUrl,omitempty"`
	}{Status: hub.Status(), ShareURL: hubShareURL}

	if hubSync != nil {
		m := hubSync.Status()
		st.Metadata = &m
	}

	return st
}
