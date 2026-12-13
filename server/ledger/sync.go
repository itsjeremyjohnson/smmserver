package ledger

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
)

// Head is what a server tells another about one ledger it holds: the latest signed head (the shape of the hub design's
// GET heads answer: server ID in hex, entry count as a string, the 160-byte record in base64).
type Head struct {
	ServerID   string `json:"serverId"`
	EntryCount string `json:"entryCount"`
	Record     string `json:"record"`
}

// Heads lists the signed heads of every ledger the store holds (only ledgers with a signed head).
func (s *Store) Heads() []Head {
	var out []Head

	for _, id := range s.Servers() {
		l, err := s.Ledger(id)
		if err != nil {
			continue
		}

		if h := l.Head(); len(h) == RecordSize {
			out = append(out, Head{ServerID: fmt.Sprintf("%04X", id), EntryCount: strconv.FormatInt(l.SignedCount(), 10), Record: base64.StdEncoding.EncodeToString(h)})
		}
	}

	return out
}

// Fetcher gets pieces of a ledger from one peer. The sync loop uses the peer's HTTP routes (see Client); tests use the store.
type Fetcher interface {
	Heads(ctx context.Context) ([]Head, error)
	Entries(ctx context.Context, server uint16, from, count int64) ([]byte, error)
	Blocks(ctx context.Context, server uint16, from, count int64) ([]byte, error)
	Blob(ctx context.Context, sum [32]byte) ([]byte, error)
}

// Pull brings this store's copies of the peer's ledgers up to the peer's signed heads. keyOf says the public key of a server
// (what every record is checked against; false skips that ledger); own is this server's own ID, whose ledger is never
// replaced by a copy. It returns how many entries were added. A ledger that fails to verify is skipped and the others go on;
// the first such error is returned with the count.
func (s *Store) Pull(ctx context.Context, peer Fetcher, keyOf func(server uint16) (ed25519.PublicKey, bool), own uint16) (int64, error) {
	heads, err := peer.Heads(ctx)
	if err != nil {
		return 0, err
	}

	var (
		added int64
		first error
	)

	for _, h := range heads {
		id64, err := strconv.ParseUint(h.ServerID, 16, 16)
		if err != nil || id64 == 0 || uint16(id64) == own {
			continue
		}

		n, err := s.pullOne(ctx, peer, uint16(id64), h, keyOf)

		added += n

		if err != nil && first == nil {
			first = fmt.Errorf("ledger %s: %w", h.ServerID, err)
		}

		if ctx.Err() != nil {
			return added, ctx.Err()
		}
	}

	return added, first
}

func (s *Store) pullOne(ctx context.Context, peer Fetcher, id uint16, h Head, keyOf func(uint16) (ed25519.PublicKey, bool)) (int64, error) {
	pub, ok := keyOf(id)
	if !ok {
		return 0, nil // not a server we know the key of: nothing can be checked
	}

	count, err := strconv.ParseInt(h.EntryCount, 10, 64)
	if err != nil || count < 0 {
		return 0, errors.New("bad entry count")
	}

	rec, err := base64.StdEncoding.DecodeString(h.Record)
	if err != nil {
		return 0, err
	}

	hr, err := DecodeRecord(rec)
	if err != nil || hr.Kind != KindHead || hr.Server != id || int64(hr.Count) != count || !VerifyRecord(rec, pub) {
		return 0, errors.New("the head is not this server's signed head")
	}

	l, err := s.Ledger(id)
	if err != nil {
		return 0, err
	}

	var added int64

	// * a peer gives at most 4096 entries a time: carry on until this copy has everything the head covers
	for l.Count() < count {
		from := l.Count()

		entries, err := peer.Entries(ctx, id, from, 4096)
		if err != nil {
			return added, err
		}

		if len(entries) == 0 || len(entries)%EntrySize != 0 {
			return added, errors.New("the peer sent no whole entries")
		}

		have := from + int64(len(entries)/EntrySize)
		if have > count {
			return added, errors.New("the peer sent more entries than its head covers")
		}

		// * this piece reaches the head: check it against that. Short of it, keep only whole blocks, which their signed records vouch for
		piece, check := entries, rec
		if have < count {
			have, check = have/EntriesPerBlock*EntriesPerBlock, nil
			if have <= from {
				return added, errors.New("the peer's piece is too small to check")
			}

			piece = entries[:(have-from)*EntrySize]
		}

		have0 := l.NumBlocks()

		blocks, err := peer.Blocks(ctx, id, have0, have/EntriesPerBlock-have0)
		if err != nil {
			return added, err
		}

		if err := l.Extend(pub, from, piece, blocks, check); err != nil {
			return added, err
		}

		added += have - from
	}

	return added, nil
}

// ---- over HTTP ----

// Client is a Fetcher that asks a peer's /levels/v1 routes.
type Client struct {
	Base string // https://host[:port], without /levels/v1
	HTTP *http.Client
}

func (c *Client) get(ctx context.Context, path string, max int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Base+"/levels/v1/"+path, nil)
	if err != nil {
		return nil, err
	}

	res, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()

	b, err := io.ReadAll(io.LimitReader(res.Body, max+1))
	if err != nil {
		return nil, err
	}

	if int64(len(b)) > max {
		return nil, errors.New("the answer is too big")
	}

	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", res.StatusCode)
	}

	return b, nil
}

func (c *Client) Heads(ctx context.Context) ([]Head, error) {
	b, err := c.get(ctx, "ledger/heads", 4<<20)
	if err != nil {
		return nil, err
	}

	var r struct {
		Heads []Head `json:"heads"`
	}

	if err := json.Unmarshal(b, &r); err != nil {
		return nil, err
	}

	return r.Heads, nil
}

func (c *Client) Entries(ctx context.Context, server uint16, from, count int64) ([]byte, error) {
	return c.get(ctx, fmt.Sprintf("ledger/%04X/entries?from=%d&count=%d", server, from, count), 4096*EntrySize)
}

func (c *Client) Blocks(ctx context.Context, server uint16, from, count int64) ([]byte, error) {
	return c.get(ctx, fmt.Sprintf("ledger/%04X/blocks?from=%d&count=%d", server, from, count), 1024*RecordSize)
}

func (c *Client) Blob(ctx context.Context, sum [32]byte) ([]byte, error) {
	b, err := c.get(ctx, fmt.Sprintf("blob/%x", sum), maxBlob)
	if err != nil {
		return nil, err
	}

	if Sum(b) != sum {
		return nil, errors.New("the blob does not match its hash")
	}

	return b, nil
}

// ---- push: a server that nobody can connect to sends its own ledger to a peer that accepts it ----

type pushBody struct {
	From    int64  `json:"from"`
	Entries string `json:"entries"`
	Blocks  string `json:"blocks"`
	Head    string `json:"head"` // empty: the entries end at a block boundary and are checked by the block records alone
}

// Accept stores what a server pushed of its own ledger, after checking it against the writer's key (see Extend). It returns the
// number of entries the copy holds now. A gap (the sender assumed fewer entries than the copy holds) is ErrGap.
func (s *Store) Accept(pub ed25519.PublicKey, server uint16, body []byte) (int64, error) {
	var p pushBody
	if err := json.Unmarshal(body, &p); err != nil {
		return 0, err
	}

	dec := func(v string) ([]byte, error) { return base64.StdEncoding.DecodeString(v) }

	entries, err := dec(p.Entries)
	if err != nil {
		return 0, err
	}

	blocks, err := dec(p.Blocks)
	if err != nil {
		return 0, err
	}

	head, err := dec(p.Head)
	if err != nil {
		return 0, err
	}

	l, err := s.Ledger(server)
	if err != nil {
		return 0, err
	}

	if len(head) == 0 {
		head = nil // the entries end at a block boundary and the block records vouch for them
	}

	err = l.Extend(pub, p.From, entries, blocks, head)

	return l.Count(), err
}

// Push sends the part of ledger l that the peer lacks, in pieces, and returns how many entries it sent.
func (c *Client) Push(ctx context.Context, l *Ledger) (int64, error) {
	heads, err := c.Heads(ctx)
	if err != nil {
		return 0, err
	}

	var theirs int64

	for _, h := range heads {
		if id, err := strconv.ParseUint(h.ServerID, 16, 16); err == nil && uint16(id) == l.Server {
			theirs, _ = strconv.ParseInt(h.EntryCount, 10, 64)
		}
	}

	signed := l.SignedCount()
	if signed < theirs {
		return 0, errors.New("the peer holds more of this ledger than this server wrote")
	}

	var sent int64

	for theirs < signed {
		entries, err := l.Entries(theirs, 4096)
		if err != nil {
			return sent, err
		}

		n := int64(len(entries) / EntrySize)
		have := theirs + n

		p := pushBody{From: theirs}

		if have == signed {
			p.Head = base64.StdEncoding.EncodeToString(l.Head())
		} else {
			cut := have / EntriesPerBlock * EntriesPerBlock
			if cut <= theirs {
				return sent, errors.New("a piece too small to check")
			}

			entries, have = entries[:(cut-theirs)*EntrySize], cut
		}

		blocks, err := l.Blocks(theirs/EntriesPerBlock, have/EntriesPerBlock-theirs/EntriesPerBlock)
		if err != nil {
			return sent, err
		}

		p.Entries, p.Blocks = base64.StdEncoding.EncodeToString(entries), base64.StdEncoding.EncodeToString(blocks)

		b, _ := json.Marshal(p)

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/levels/v1/ledger/%04X/push", c.Base, l.Server), bytes.NewReader(b))
		if err != nil {
			return sent, err
		}

		req.Header.Set("Content-Type", "application/json")

		res, err := c.HTTP.Do(req)
		if err != nil {
			return sent, err
		}

		answer, _ := io.ReadAll(io.LimitReader(res.Body, 1024))
		res.Body.Close()

		if res.StatusCode != http.StatusOK {
			return sent, fmt.Errorf("the peer refused the entries: HTTP %d %s", res.StatusCode, bytes.TrimSpace(answer))
		}

		sent += have - theirs
		theirs = have
	}

	return sent, nil
}
