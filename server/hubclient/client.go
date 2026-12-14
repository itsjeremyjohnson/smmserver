package hubclient

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Config says how to reach the directory and what to tell it.
type Config struct {
	URL     string // the directory, e.g. https://smmhub-directory.example.workers.dev
	DataDir string // where hub_key.json, hub.json, hub_pins.json, hub_peers.json and hub_documents.json are kept
	Version string // smmserver version, sent with join and announce

	// * what is announced
	Mode            ShareMode
	ShareURL        string // base URL of this server's /p2p/v1 (forward and tunnel modes)
	FullArchive     bool
	ManifestVersion string
	AcceptsPush     bool

	// ServerID is this server's current ID; SetServerID is called when the directory assigns another one.
	ServerID    func() uint16
	SetServerID func(uint16) error

	// AdminKey is the admin's public key; nil means documents cannot be checked and are ignored.
	AdminKey ed25519.PublicKey

	Logf func(format string, args ...any)
	HTTP *http.Client
	Now  func() time.Time
}

// Status is what the web page and the log show about the hub connection.
type Status struct {
	URL          string    `json:"url"`
	ServerID     string    `json:"serverId,omitempty"`
	Joined       bool      `json:"joined"`
	Banned       bool      `json:"banned"`
	LastAnnounce time.Time `json:"lastAnnounce,omitempty"`
	Peers        int       `json:"peers"`
	Seeds        int       `json:"seeds"`
	LastError    string    `json:"lastError,omitempty"`
}

// Client talks to the directory. Start it with Run.
type Client struct {
	cfg Config
	key ed25519.PrivateKey

	mu          sync.Mutex
	status      Status
	peers       []Peer
	pins        map[string]string // server ID -> public key, pinned the first time it was seen
	moderation  *Moderation
	release     *Release
	kept        savedDocuments // the signed documents behind moderation and release, as saved
	warned      map[string]bool
	shareURL    string // what is announced; SetShare changes it
	shareMode   ShareMode
	fullArchive bool // announced as holding the whole archive; SetFullArchive changes it
	kick        chan struct{}
	health      map[string]*peerHealth // peers that did not answer (health.go)
}

// Intervals (the announce interval comes from the directory's answer).
var (
	peersInterval     = 6 * time.Hour
	documentsInterval = 24 * time.Hour
	firstRetry        = time.Minute
	maxRetry          = time.Hour
)

const (
	keyFile       = "hub_key.json"
	stateFile     = "hub.json"
	pinsFile      = "hub_pins.json"
	peersFile     = "hub_peers.json"
	documentsFile = "hub_documents.json"
)

// New loads (or makes) the server's key and what earlier runs saved. If an earlier run joined this directory, the server ID
// it was given is applied at once, so levels uploaded before the first contact already get it.
func New(cfg Config) (*Client, error) {
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}

	if cfg.HTTP == nil {
		// * no redirects: a signed request must never be forwarded to another host
		cfg.HTTP = &http.Client{Timeout: 30 * time.Second, CheckRedirect: noRedirects}
	}

	if cfg.Now == nil {
		cfg.Now = time.Now
	}

	u, err := url.Parse(cfg.URL)
	if err != nil || (u.Scheme != "https" && !(u.Scheme == "http" && isLocalHost(u.Hostname()))) || u.Host == "" {
		return nil, fmt.Errorf("SMM_HUB_URL %q must be an https URL (http only for a directory on this PC)", cfg.URL)
	}

	cfg.URL = strings.TrimRight(cfg.URL, "/")

	key, created, err := loadOrCreateKey(filepath.Join(cfg.DataDir, keyFile))
	if err != nil {
		return nil, err
	}

	if created {
		cfg.Logf("hub: made this server's key, %s (keep it with the data folder: it is how the network knows this server)", filepath.Join(cfg.DataDir, keyFile))
	}

	c := &Client{cfg: cfg, key: key, pins: map[string]string{}, warned: map[string]bool{}, shareURL: cfg.ShareURL, shareMode: cfg.Mode, kick: make(chan struct{}, 1)}
	c.status.URL = cfg.URL

	var st savedState
	if readJSON(c.path(stateFile), &st) == nil && st.URL == cfg.URL {
		if id, err := ParseServerID(st.ServerID); err == nil {
			c.applyServerID(id)
			c.status.ServerID, c.status.Joined = st.ServerID, true
		}
	}

	_ = readJSON(c.path(pinsFile), &c.pins)

	var peers []Peer
	if readJSON(c.path(peersFile), &peers) == nil {
		c.setPeers(peers)
	}

	var docs savedDocuments
	if readJSON(c.path(documentsFile), &docs) == nil {
		c.useDocuments(docs.Release, docs.Moderation, false)
	}

	return c, nil
}

// PublicKey is this server's public key, base64 (what the network knows it by).
func (c *Client) PublicKey() string {
	return base64.StdEncoding.EncodeToString(c.key.Public().(ed25519.PublicKey))
}

// SetShare changes the address announced to the directory (for example when the router's public address becomes known) and
// announces again soon. The directory takes a change of address at most once every 15 minutes: a refusal is retried later.
func (c *Client) SetShare(url string, mode ShareMode) {
	c.mu.Lock()
	changed := url != c.shareURL || mode != c.shareMode
	c.shareURL, c.shareMode = url, mode
	c.mu.Unlock()

	if changed {
		select {
		case c.kick <- struct{}{}:
		default:
		}
	}
}

// SetFullArchive changes whether this server announces that it holds the whole archive (so others use it as a seed), and
// announces again soon when that changed.
func (c *Client) SetFullArchive(full bool) {
	c.mu.Lock()
	changed := full != c.fullArchive
	c.fullArchive = full
	c.mu.Unlock()

	if changed {
		select {
		case c.kick <- struct{}{}:
		default:
		}
	}
}

// Sharing says whether an address is announced, so other servers can fetch from this one.
func (c *Client) Sharing() bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.shareURL != "" && c.shareMode != ModeOutbound
}

// Sign returns the headers of a request signed by this server's key, for another server that checks them against the key
// the directory lists for this server's ID.
func (c *Client) Sign(method, pathWithQuery string, body []byte) map[string]string {
	return SignHeaders(c.key, method, pathWithQuery, body, c.Status().ServerID, c.cfg.Now().Unix())
}

// Key is this server's private key; its public half is the server's identity. Used to make the certificate the server
// serves to other servers.
func (c *Client) Key() ed25519.PrivateKey { return c.key }

// Status returns the current state of the connection.
func (c *Client) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.status
}

// Peers returns the peers last listed by the directory whose keys match the pinned ones, seeds first. A peer that did not
// answer lately (PeerFailed) is listed without an address, like a server that is not sharing, so nothing connects to it.
func (c *Client) Peers() []Peer {
	c.mu.Lock()
	defer c.mu.Unlock()

	out := append([]Peer(nil), c.peers...)

	for i := range out {
		if out[i].URL != nil && c.backedOff(*out[i].URL) {
			out[i].URL, out[i].AcceptsPush = nil, false
		}
	}

	return out
}

// listedPeers is every listed peer, answering or not (for looking up keys).
func (c *Client) listedPeers() []Peer {
	c.mu.Lock()
	defer c.mu.Unlock()

	return append([]Peer(nil), c.peers...)
}

// Moderation returns the last verified moderation list, or nil.
func (c *Client) Moderation() *Moderation {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.moderation
}

// Release returns the last verified release document, or nil.
func (c *Client) Release() *Release {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.release
}

// Run joins (until it succeeds), then announces, refreshes the peer list and fetches documents on their schedules, until ctx ends.
func (c *Client) Run(ctx context.Context) {
	retry := firstRetry

	for !c.Status().Joined {
		if err := c.Join(ctx); err != nil {
			c.fail(err)

			if !sleep(ctx, retry) {
				return
			}

			retry = min(retry*2, maxRetry)

			continue
		}
	}

	nextAnnounce, nextPeers, nextDocs := time.Time{}, time.Time{}, time.Time{}
	announceEvery := 6 * time.Hour
	retry = firstRetry

	for {
		now := c.cfg.Now()
		failed := false

		if !now.Before(nextAnnounce) {
			if every, err := c.Announce(ctx); err != nil {
				c.fail(err)
				failed = true
			} else {
				announceEvery = every
				nextAnnounce = now.Add(jitter(announceEvery))
			}
		}

		if !now.Before(nextPeers) {
			if err := c.RefreshPeers(ctx); err != nil {
				c.fail(err)
				failed = true
			} else {
				nextPeers = now.Add(jitter(peersInterval))
			}
		}

		if !now.Before(nextDocs) {
			if err := c.RefreshDocuments(ctx); err != nil {
				c.fail(err)
				failed = true
			} else {
				nextDocs = now.Add(jitter(documentsInterval))
			}
		}

		wait := time.Until(earliest(nextAnnounce, nextPeers, nextDocs))
		if failed {
			wait = min(max(wait, 0), retry)
			retry = min(retry*2, maxRetry)
		} else {
			retry = firstRetry
		}

		select {
		case <-ctx.Done():
			return
		case <-c.kick:
			nextAnnounce = time.Time{} // the address changed: announce now (a refusal is retried with longer waits)
		case <-time.After(max(wait, time.Second)):
		}
	}
}

// Join binds this server's key to a server ID, asking for the current one. A key that joined before gets its ID back. If
// the directory gives another ID (the current one belongs to another server), new uploads use it from now on; levels
// uploaded before keep their course codes and stay on this server.
func (c *Client) Join(ctx context.Context) error {
	wanted := FormatServerID(c.cfg.ServerID())
	body, _ := json.Marshal(joinRequest{PublicKey: c.PublicKey(), WantedServerID: &wanted, Version: c.cfg.Version})

	var res joinResponse
	if err := c.call(ctx, http.MethodPost, "/v1/join", body, "", &res); err != nil {
		return fmt.Errorf("joining %s: %w", c.cfg.URL, err)
	}

	id, err := ParseServerID(res.ServerID)
	if err != nil {
		return fmt.Errorf("joining %s: %w", c.cfg.URL, err)
	}

	if res.ServerID != wanted {
		c.cfg.Logf("hub: server ID %s is used by another server in the network, so the directory gave this one %s. Levels uploaded from now on get course IDs like XXXX-%s-XXXX-XXXX; levels uploaded before keep theirs and stay on this server", wanted, res.ServerID, res.ServerID)
	}

	c.applyServerID(id)

	c.mu.Lock()
	c.status.ServerID, c.status.Joined, c.status.LastError = res.ServerID, true, ""
	c.mu.Unlock()

	if err := writeJSON(c.path(stateFile), savedState{URL: c.cfg.URL, ServerID: res.ServerID, JoinedAt: c.cfg.Now().Unix()}); err != nil {
		c.cfg.Logf("hub: cannot save %s: %v", c.path(stateFile), err)
	}

	c.cfg.Logf("hub: joined %s as server %s", c.cfg.URL, res.ServerID)

	return nil
}

// Announce tells the directory this server is online and how to reach it, and returns when to announce again.
func (c *Client) Announce(ctx context.Context) (time.Duration, error) {
	c.mu.Lock()
	shareURL, shareMode, full := c.shareURL, c.shareMode, c.cfg.FullArchive || c.fullArchive
	c.mu.Unlock()

	req := announceRequest{Mode: shareMode, FullArchive: full, AcceptsPush: c.cfg.AcceptsPush, Version: c.cfg.Version}
	if shareMode != ModeOutbound {
		u := shareURL
		req.URL = &u
	} else {
		req.AcceptsPush = false
	}

	if c.cfg.ManifestVersion != "" {
		v := c.cfg.ManifestVersion
		req.ManifestVersion = &v
	}

	body, _ := json.Marshal(req)

	var res announceResponse
	if err := c.call(ctx, http.MethodPost, "/v1/announce", body, c.Status().ServerID, &res); err != nil {
		return 0, fmt.Errorf("announcing to %s: %w", c.cfg.URL, err)
	}

	c.mu.Lock()
	wasBanned := c.status.Banned
	c.status.Banned, c.status.LastAnnounce, c.status.LastError = res.Banned, c.cfg.Now(), ""
	c.mu.Unlock()

	switch {
	case res.Banned && !wasBanned:
		c.cfg.Logf("hub: the network's moderators have banned this server; it is left out of the peer list")
	case !res.Banned && wasBanned:
		c.cfg.Logf("hub: this server is no longer banned")
	}

	every := time.Duration(res.NextAnnounceSeconds) * time.Second
	if every < 10*time.Minute {
		every = 10 * time.Minute
	}

	return every, nil
}

// RefreshPeers fetches the peer list. A peer whose key differs from the one pinned for its server ID is left out.
func (c *Client) RefreshPeers(ctx context.Context) error {
	var res peersResponse
	if err := c.call(ctx, http.MethodGet, "/v1/peers", nil, "", &res); err != nil {
		return fmt.Errorf("fetching peers from %s: %w", c.cfg.URL, err)
	}

	c.setPeers(res.Peers)

	c.mu.Lock()
	peers := c.peers
	pins := maps(c.pins)
	c.mu.Unlock()

	if err := writeJSON(c.path(peersFile), peers); err != nil {
		c.cfg.Logf("hub: cannot save %s: %v", c.path(peersFile), err)
	}

	if err := writeJSON(c.path(pinsFile), pins); err != nil {
		c.cfg.Logf("hub: cannot save %s: %v", c.path(pinsFile), err)
	}

	return nil
}

// RefreshDocuments fetches the release and moderation documents and keeps them if the admin key signed them.
func (c *Client) RefreshDocuments(ctx context.Context) error {
	var res documentsResponse
	if err := c.call(ctx, http.MethodGet, "/v1/documents", nil, "", &res); err != nil {
		return fmt.Errorf("fetching documents from %s: %w", c.cfg.URL, err)
	}

	c.useDocuments(res.Release, res.Moderation, true)

	return nil
}

// ---- internals ----

type savedState struct {
	URL      string `json:"url"`
	ServerID string `json:"serverId"`
	JoinedAt int64  `json:"joinedAt"`
}

type savedDocuments struct {
	Release    *SignedDocument `json:"release"`
	Moderation *SignedDocument `json:"moderation"`
}

func (c *Client) path(name string) string { return filepath.Join(c.cfg.DataDir, name) }

func (c *Client) applyServerID(id uint16) {
	if c.cfg.ServerID() == id {
		return
	}

	if c.cfg.SetServerID == nil {
		return
	}

	if err := c.cfg.SetServerID(id); err != nil {
		c.cfg.Logf("hub: cannot switch to server ID %04X: %v", id, err)
	}
}

func (c *Client) setPeers(list []Peer) {
	c.mu.Lock()
	defer c.mu.Unlock()

	var kept []Peer

	for _, p := range list {
		if _, err := ParseServerID(p.ServerID); err != nil {
			continue
		}

		if _, err := ParsePublicKey(p.PublicKey); err != nil {
			continue
		}

		if p.ServerID == c.status.ServerID {
			continue // this server itself
		}

		// * a peer is only ever fetched from at a public https name; anything else is kept as outbound-only (its key still
		// * matters, for checking its ledger)
		if p.URL != nil && !IsPublicShareURL(*p.URL) {
			p.URL, p.AcceptsPush = nil, false
		}

		if p.ManifestVersion != nil && !isShortText(*p.ManifestVersion) {
			p.ManifestVersion = nil
		}

		switch pinned, ok := c.pins[p.ServerID]; {
		case !ok:
			c.pins[p.ServerID] = p.PublicKey
		case pinned != p.PublicKey:
			if !c.warned["pin "+p.ServerID] {
				c.warned["pin "+p.ServerID] = true
				c.cfg.Logf("hub: server %s now has another key than when it was first seen; it is left out. If that server really made a new key, delete its line from %s", p.ServerID, c.path(pinsFile))
			}

			continue
		}

		kept = append(kept, p)
	}

	sort.SliceStable(kept, func(i, j int) bool { return kept[i].FullArchive && !kept[j].FullArchive })

	c.peers = kept
	c.status.Peers, c.status.Seeds = len(kept), 0

	for _, p := range kept {
		if p.FullArchive && p.URL != nil {
			c.status.Seeds++
		}
	}
}

// useDocuments keeps documents the admin key signed. A moderation list never goes back to an older version.
func (c *Client) useDocuments(release, moderation *SignedDocument, save bool) {
	if c.cfg.AdminKey == nil {
		if (release != nil || moderation != nil) && save {
			c.warnOnce("nokey", "hub: no admin key is set (SMM_HUB_ADMIN_KEY), so the network's release and moderation documents cannot be checked and are ignored")
		}

		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	changed := false

	if release != nil {
		var r Release
		if !VerifyDocument(release.JSON, release.Signature, c.cfg.AdminKey) || json.Unmarshal([]byte(release.JSON), &r) != nil {
			c.warnLocked("badrelease", "hub: the release document is not signed by the admin key; ignored")
		} else if c.release == nil || r.CreatedAt >= c.release.CreatedAt {
			changed = changed || c.kept.Release == nil || c.kept.Release.JSON != release.JSON
			c.release, c.kept.Release = &r, release
		}
	}

	if moderation != nil {
		var m Moderation
		if !VerifyDocument(moderation.JSON, moderation.Signature, c.cfg.AdminKey) || json.Unmarshal([]byte(moderation.JSON), &m) != nil {
			c.warnLocked("badmoderation", "hub: the moderation list is not signed by the admin key; ignored")
		} else if c.moderation == nil || m.Version > c.moderation.Version {
			changed = true
			c.moderation, c.kept.Moderation = &m, moderation
		}
	}

	if save && changed {
		if err := writeJSON(c.path(documentsFile), c.kept); err != nil {
			c.cfg.Logf("hub: cannot save %s: %v", c.path(documentsFile), err)
		}
	}
}

func (c *Client) warnOnce(key, msg string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.warnLocked(key, msg)
}

func (c *Client) warnLocked(key, msg string) {
	if !c.warned[key] {
		c.warned[key] = true
		c.cfg.Logf("%s", msg)
	}
}

func (c *Client) fail(err error) {
	c.mu.Lock()
	repeated := c.status.LastError == err.Error()
	c.status.LastError = err.Error()
	c.mu.Unlock()

	if !repeated {
		c.cfg.Logf("hub: %v (trying again later)", err)
	}
}

// errStale is returned when the directory says the request's timestamp is too far off: the PC's clock is wrong.
var errStale = errors.New("the directory says this PC's clock is more than 5 minutes off; set the clock (Windows: Settings > Time > Sync now)")

// call sends a request (signed when it has a body or a server ID) and decodes the JSON reply into out.
func (c *Client) call(ctx context.Context, method, path string, body []byte, server string, out any) error {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.cfg.URL+path, rd)
	if err != nil {
		return err
	}

	req.Header.Set("User-Agent", "smm-home-server/"+c.cfg.Version)

	if method != http.MethodGet {
		req.Header.Set("Content-Type", "application/json")

		for k, v := range SignHeaders(c.key, method, path, body, server, c.cfg.Now().Unix()) {
			req.Header.Set(k, v)
		}
	}

	res, err := c.cfg.HTTP.Do(req)
	if err != nil {
		return err
	}

	defer res.Body.Close()

	b, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return err
	}

	if res.StatusCode/100 != 2 {
		var e struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}

		if json.Unmarshal(b, &e) == nil && e.Error != "" {
			if e.Error == "stale" {
				return errStale
			}

			return fmt.Errorf("%s (%s, HTTP %d)", clean(e.Message, 200), clean(e.Error, 40), res.StatusCode)
		}

		return fmt.Errorf("HTTP %d: %s", res.StatusCode, trimJSON(b))
	}

	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("unexpected reply: %s", trimJSON(b))
	}

	return nil
}

// ---- files ----

type keyFileJSON struct {
	Kind       string `json:"kind"`
	PrivateKey string `json:"privateKey"` // the 32-byte Ed25519 seed, base64
	PublicKey  string `json:"publicKey"`
	Created    string `json:"created"`
}

func loadOrCreateKey(path string) (ed25519.PrivateKey, bool, error) {
	var f keyFileJSON

	switch err := readJSON(path, &f); {
	case err == nil:
		seed, err := base64.StdEncoding.DecodeString(f.PrivateKey)
		if err != nil || len(seed) != ed25519.SeedSize || f.Kind != "smm-server-hub-key" {
			return nil, false, fmt.Errorf("%s is not a valid hub key file", path)
		}

		return ed25519.NewKeyFromSeed(seed), false, nil
	case !errors.Is(err, os.ErrNotExist):
		return nil, false, fmt.Errorf("reading %s: %w", path, err)
	}

	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, false, err
	}

	f = keyFileJSON{
		Kind:       "smm-server-hub-key",
		PrivateKey: base64.StdEncoding.EncodeToString(key.Seed()),
		PublicKey:  base64.StdEncoding.EncodeToString(key.Public().(ed25519.PublicKey)),
		Created:    time.Now().UTC().Format(time.RFC3339),
	}

	b, _ := json.MarshalIndent(f, "", "  ")
	if err := os.WriteFile(path, append(b, '\n'), 0o600); err != nil {
		return nil, false, fmt.Errorf("writing %s: %w", path, err)
	}

	return key, true, nil
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}

	return json.Unmarshal(b, v)
}

// writeJSON writes atomically (a temporary file renamed over the old one).
func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}

	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}

	return os.Rename(tmp, path)
}

// ---- small helpers ----

func isLocalHost(h string) bool { return h == "localhost" || h == "127.0.0.1" || h == "::1" }

func maps(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}

	return out
}

// jitter spreads servers out: d plus up to a tenth more, so they do not all call at the same moment.
func jitter(d time.Duration) time.Duration {
	n, err := rand.Int(rand.Reader, big.NewInt(int64(d/10)+1))
	if err != nil {
		return d
	}

	return d + time.Duration(n.Int64())
}

func earliest(ts ...time.Time) time.Time {
	e := ts[0]
	for _, t := range ts[1:] {
		if t.Before(e) {
			e = t
		}
	}

	return e
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// KeyOf returns the public key the directory lists for a server that is online and reachable (it has an address), so a
// signed request from that server can be checked.
func (c *Client) KeyOf(server string) (ed25519.PublicKey, bool) {
	for _, p := range c.listedPeers() {
		if strings.EqualFold(p.ServerID, server) && p.URL != nil {
			if k, err := ParsePublicKey(p.PublicKey); err == nil {
				return k, true
			}
		}
	}

	return nil, false
}

// PinnedKey returns the key pinned for a server ID: the one the directory listed for it the first time this server saw it, even
// if the server is not listed now. Used to check what a server wrote (its ledger) while it is offline.
func (c *Client) PinnedKey(server string) (ed25519.PublicKey, bool) {
	c.mu.Lock()
	b64, ok := c.pins[strings.ToUpper(server)]
	c.mu.Unlock()

	if !ok {
		return nil, false
	}

	k, err := ParsePublicKey(b64)

	return k, err == nil
}
