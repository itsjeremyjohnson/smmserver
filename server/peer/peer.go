// Package peer lets a server get archived levels from level seeds (other servers that hold many levels and share them,
// read-only, under /levels/v1/) before it asks the metadata API and the Wayback Machine. A seed holds a level once, so many
// servers asking it means one request upstream instead of one each.
//
//	GET <peer>/levels/v1/level/<id>    the level file
//	GET <peer>/levels/v1/record/<id>   the metadata record, shaped like the API's answer
//	GET <peer>/levels/v1/random/<n>    the record of some level the seed holds
//	GET <peer>/levels/v1/random?min=4&max=20&min_attempts=20   a random level with a clear rate in that range (percent)
//	GET <peer>/levels/v1/maker/<pid>   {"total":N,"levels":[records]} of the levels a player uploaded
//
// A peer that does not have a level, or that is down, is never an error: the next peer, and last the upstream services, are
// asked instead. A peer that cannot be reached is left alone for a minute.
package peer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/PretendoNetwork/super-mario-maker/upstream"
)

const (
	maxRecord  = 1 << 20
	maxMaker   = 4 << 20 // up to 100 records
	maxBinSize = 4 << 20 // levels are 25-100 KB; anything bigger is not a level
	downFor    = time.Minute
	// * a seed allows each caller a few hundred requests a minute: stay under that rather than be turned away
	spacing = 120 * time.Millisecond
)

// Inner is the upstream source a Client falls back to (*upstream.Client implements it).
type Inner interface {
	RandomLevel(ctx context.Context, n int) (*upstream.Level, error)
	Level(ctx context.Context, id int64) (*upstream.Level, error)
	FetchBin(ctx context.Context, originalURL string) ([]byte, error)
}

// Client asks the peers first. It implements the same three calls as the upstream client.
type Client struct {
	Inner Inner
	Check func([]byte) error // judges a file a peer sent (nil accepts anything); a bad file is dropped and the next source asked
	HTTP  *http.Client
	Logf  func(format string, args ...any)

	// Dynamic lists more peers, found through the network's directory. They are strangers: they are only asked over
	// DynamicHTTP, which refuses addresses inside private networks (a nil DynamicHTTP means none of them is asked). The
	// peers given to New are the owner's own choice and use HTTP, which may reach the owner's LAN.
	Dynamic     func() []string
	DynamicHTTP *http.Client

	// Holder turns a server ID, as a level seed names the holders of a level, into that server's base address (from the
	// directory's list). With it, a level file is fetched from a holder instead of the seed when one answers and the file
	// matches the hash the seed gave.
	Holder func(serverID string) (base string, ok bool)

	// OnDown and OnUp say that a peer stopped answering / answered, so the owner of the list can leave a dead peer alone for longer.
	OnDown func(peer string)
	OnUp   func(peer string)

	peers []string
	mu    sync.Mutex
	down  map[string]time.Time
	next  map[string]time.Time // when each peer may be asked again
	known map[int64]origin     // levels whose record a peer gave: who gave it, and the file's hash
}

// origin is where a level's record came from.
type origin struct {
	peer string
	sha  string // hex SHA-256 of the level file; empty if the peer did not say
}

const maxKnown = 100000

// New returns a client for the given peer base URLs (for example https://seed.example.com).
func New(inner Inner, peers []string, check func([]byte) error) *Client {
	return &Client{
		Inner: inner, Check: check, peers: peers, down: map[string]time.Time{}, next: map[string]time.Time{},
		HTTP: &http.Client{
			Timeout: 20 * time.Second,
			// * a peer answers itself: a redirect would let it send this server to somewhere else
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// ParseList reads SMM_PEERS: base URLs separated by commas or spaces. Each must be an http or https address without a
// query or login.
func ParseList(s string) ([]string, error) {
	var out []string

	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' || r == '\t' }) {
		u, err := url.Parse(f)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return nil, fmt.Errorf("%q is not a peer address such as https://seed.example.com", f)
		}

		out = append(out, strings.TrimRight(f, "/"))
	}

	return out, nil
}

// list is the static peers, then the directory's seeds in random order, so that no one seed gets everyone's requests.
func (c *Client) list() []string {
	if c.Dynamic == nil || c.DynamicHTTP == nil {
		return c.peers
	}

	var dyn []string

	for _, p := range c.Dynamic() {
		if !slices.Contains(c.peers, p) && !slices.Contains(dyn, p) {
			dyn = append(dyn, p)
		}
	}

	rand.Shuffle(len(dyn), func(i, j int) { dyn[i], dyn[j] = dyn[j], dyn[i] })

	return append(slices.Clone(c.peers), dyn...)
}

// remember keeps who gave a level's record and its hash, for the download that follows.
func (c *Client) remember(l *upstream.Level, from string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.known == nil || len(c.known) >= maxKnown {
		c.known = map[int64]origin{}
	}

	c.known[l.LevelID] = origin{peer: from, sha: l.SHA256}
}

func (c *Client) originOf(id int64) (origin, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	o, ok := c.known[id]

	return o, ok
}

func (c *Client) logf(f string, a ...any) {
	if c.Logf != nil {
		c.Logf(f, a...)
	}
}

func (c *Client) usable(p string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	return time.Now().After(c.down[p])
}

func (c *Client) markDown(p string, err error) {
	c.mu.Lock()
	c.down[p] = time.Now().Add(downFor)
	c.mu.Unlock()

	if c.OnDown != nil {
		c.OnDown(p)
	}

	c.logf("peer %s is not answering (%v); using the archive services for a minute", p, err)
}

// pace waits for this client's turn to ask the peer. It reports false if ctx ends first.
func (c *Client) pace(ctx context.Context, peer string) bool {
	c.mu.Lock()
	now := time.Now()
	at := c.next[peer]

	if at.Before(now) {
		at = now
	}

	c.next[peer] = at.Add(spacing)
	c.mu.Unlock()

	select {
	case <-ctx.Done():
		return false
	case <-time.After(at.Sub(now)):
		return true
	}
}

// get returns a peer's answer. found is false for "not held" and for any failure. A status listed in unsupported also
// means only "no answer to this question": the peer is not treated as down.
func (c *Client) get(ctx context.Context, peer, path string, limit int64, unsupported ...int) ([]byte, bool) {
	if !c.usable(peer) || !c.pace(ctx, peer) {
		return nil, false
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, peer+"/levels/v1/"+path, nil)
	if err != nil {
		return nil, false
	}

	req.Header.Set("User-Agent", "smm-home-server (level peer client)")

	hc := c.HTTP
	if !slices.Contains(c.peers, peer) {
		hc = c.DynamicHTTP
	}

	resp, err := hc.Do(req)
	if err != nil {
		if ctx.Err() == nil {
			c.markDown(peer, err)
		}

		return nil, false
	}

	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusNotFound || slices.Contains(unsupported, resp.StatusCode):
		return nil, false
	case resp.StatusCode != http.StatusOK:
		c.markDown(peer, fmt.Errorf("HTTP %d", resp.StatusCode))
		return nil, false
	}

	if c.OnUp != nil {
		c.OnUp(peer)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || int64(len(body)) > limit {
		return nil, false
	}

	return body, true
}

// RandomLevel asks the peers for a level they hold (n only picks which one), then the upstream API.
func (c *Client) RandomLevel(ctx context.Context, n int) (*upstream.Level, error) {
	for _, p := range c.list() {
		if body, ok := c.get(ctx, p, "random/"+strconv.Itoa(n), maxRecord); ok {
			if l, err := upstream.ParseRecord(body); err == nil {
				c.remember(l, p)

				return l, nil
			}
		}
	}

	return c.Inner.RandomLevel(ctx, n)
}

// RandomInRange asks the peers for a random level whose clear rate (a fraction) is at least min and below max, among
// levels attempted at least minAttempts times. A max of 1 or more means no upper limit. It returns nil when no peer can
// answer; the upstream API cannot be asked by clear rate.
func (c *Client) RandomInRange(ctx context.Context, min, max float64, minAttempts int) *upstream.Level {
	q := url.Values{}

	percent := func(v float64) string { return strconv.FormatFloat(math.Round(v*1e6)/1e4, 'f', -1, 64) }

	if min > 0 {
		q.Set("min", percent(min))
	}

	if max < 1 {
		q.Set("max", percent(max))
	}

	if minAttempts > 0 {
		q.Set("min_attempts", strconv.Itoa(minAttempts))
	}

	path := "random"
	if len(q) > 0 {
		path += "?" + q.Encode()
	} else {
		path += "?min=0"
	}

	for _, p := range c.list() {
		// * 503: the seed has not ranked its levels yet
		if body, ok := c.get(ctx, p, path, maxRecord, http.StatusServiceUnavailable, http.StatusBadRequest); ok {
			if l, err := upstream.ParseRecord(body); err == nil {
				c.remember(l, p)

				return l
			}
		}
	}

	return nil
}

// Level asks the peers for a level's record, then the upstream API.
func (c *Client) Level(ctx context.Context, id int64) (*upstream.Level, error) {
	for _, p := range c.list() {
		if body, ok := c.get(ctx, p, "record/"+strconv.FormatInt(id, 10), maxRecord); ok {
			if l, err := upstream.ParseRecord(body); err == nil && l.LevelID == id {
				c.remember(l, p)

				return l, nil
			}
		}
	}

	return c.Inner.Level(ctx, id)
}

// ByMaker asks the peers for the records of the levels a player uploaded, from the first one that knows any. The upstream
// API cannot be asked by player.
func (c *Client) ByMaker(ctx context.Context, pid int64) []upstream.Level {
	peers := c.list()
	for i, p := range peers {
		// The game waits 10s, as long as one failed dial. Leave time for another seed and the catalog writes.
		attempt := ctx
		cancel := func() {}
		if i+1 < len(peers) {
			attempt, cancel = context.WithTimeout(ctx, 3*time.Second)
		}

		// * 503: the seed has not indexed its levels by maker yet
		body, ok := c.get(attempt, p, "maker/"+strconv.FormatInt(pid, 10), maxMaker, http.StatusServiceUnavailable)
		if attempt.Err() == context.DeadlineExceeded && ctx.Err() == nil {
			c.logf("peer %s timed out looking up maker %d; trying the next seed", p, pid)
		}
		cancel()
		if !ok {
			continue
		}

		var answer struct {
			Levels []json.RawMessage `json:"levels"`
		}

		if json.Unmarshal(body, &answer) != nil {
			continue
		}

		var out []upstream.Level

		for _, raw := range answer.Levels {
			if l, err := upstream.ParseRecord(raw); err == nil && int64(l.CreatorID) == pid {
				c.remember(l, p)

				out = append(out, *l)
			}
		}

		if len(out) > 0 {
			return out
		}
	}

	return nil
}

var dataID = regexp.MustCompile(`/data/0*(\d+)-\d+`)

// IDFromURL returns the data ID in an original download URL (".../data/00001829603-00001?..." is 1829603).
func IDFromURL(u string) (int64, bool) {
	m := dataID.FindStringSubmatch(u)
	if m == nil {
		return 0, false
	}

	id, err := strconv.ParseInt(m[1], 10, 64)

	return id, err == nil && id > 0
}

// accept judges a level file that came from a peer: it must be a level, and match the hash the seed gave, if it gave one.
func (c *Client) accept(id int64, body []byte, sha, from string) bool {
	if sha != "" {
		sum := sha256.Sum256(body)
		if hex.EncodeToString(sum[:]) != sha {
			c.logf("%s sent level %d, but its hash is not the one the seed gave; ignored", from, id)

			return false
		}
	}

	if c.Check != nil {
		if err := c.Check(body); err != nil {
			c.logf("%s sent level %d, but it is not a level (%v); ignored", from, id, err)

			return false
		}
	}

	return true
}

// fromHolders asks the seed that gave the level's record which servers hold it, and downloads the file from one of them. The
// file must match the seed's hash. It returns false when no holder has it, which is the common case early on.
func (c *Client) fromHolders(ctx context.Context, id int64, o origin) ([]byte, bool) {
	body, ok := c.get(ctx, o.peer, "where/"+strconv.FormatInt(id, 10), 8<<10)
	if !ok {
		return nil, false
	}

	var answer struct {
		Holders []string `json:"holders"`
	}

	if json.Unmarshal(body, &answer) != nil {
		return nil, false
	}

	tried := 0

	for _, h := range answer.Holders {
		base, ok := c.Holder(h)
		if !ok || base == o.peer {
			continue
		}

		if tried++; tried > 3 {
			break
		}

		hctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		file, found := c.get(hctx, base, "level/"+strconv.FormatInt(id, 10), maxBinSize)

		cancel()

		if found && c.accept(id, file, o.sha, "holder "+h) {
			return file, true
		}
	}

	return nil, false
}

// FetchBin asks for the level file: from a server that holds it, if the seed that described the level names one, else from the
// seed and the other peers, and last from the Wayback Machine.
func (c *Client) FetchBin(ctx context.Context, originalURL string) ([]byte, error) {
	if id, ok := IDFromURL(originalURL); ok {
		peers := c.list()
		o, known := c.originOf(id)

		if known && o.sha != "" && c.Holder != nil && c.DynamicHTTP != nil {
			if file, ok := c.fromHolders(ctx, id, o); ok {
				return file, nil
			}
		}

		if known && slices.Contains(peers, o.peer) { // the seed that knows the level first
			peers = append([]string{o.peer}, slices.DeleteFunc(slices.Clone(peers), func(p string) bool { return p == o.peer })...)
		}

		sha := ""
		if known {
			sha = o.sha
		}

		for _, p := range peers {
			body, found := c.get(ctx, p, "level/"+strconv.FormatInt(id, 10), maxBinSize)
			if !found || !c.accept(id, body, sha, "peer "+p) {
				continue
			}

			return body, nil
		}
	}

	return c.Inner.FetchBin(ctx, originalURL)
}
