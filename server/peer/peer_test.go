package peer_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/PretendoNetwork/super-mario-maker/peer"
	"github.com/PretendoNetwork/super-mario-maker/upstream"
)

type inner struct{ random, level, bin atomic.Int64 }

func (i *inner) RandomLevel(context.Context, int) (*upstream.Level, error) {
	i.random.Add(1)
	return &upstream.Level{LevelID: 999}, nil
}

func (i *inner) Level(_ context.Context, id int64) (*upstream.Level, error) {
	i.level.Add(1)
	return &upstream.Level{LevelID: id, Name: "from upstream"}, nil
}

func (i *inner) FetchBin(context.Context, string) ([]byte, error) {
	i.bin.Add(1)
	return []byte("LEVEL-UPSTREAM"), nil
}

const rec = `{"url":"https://cdn.example/ds/1/data/00000000050-00001?Expires=1&Signature=x","levelid":50,"name":"Fifty"}`

func seedServer(t *testing.T) *httptest.Server {
	t.Helper()

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/levels/v1/level/50":
			fmt.Fprint(w, "LEVEL-50")
		case "/levels/v1/level/60":
			fmt.Fprint(w, "garbage")
		case "/levels/v1/record/50", "/levels/v1/random/3":
			fmt.Fprint(w, rec)
		case "/levels/v1/record/70":
			fmt.Fprint(w, rec) // answers for another level than asked
		default:
			http.NotFound(w, r)
		}
	}))
}

func check(b []byte) error {
	if !strings.HasPrefix(string(b), "LEVEL") {
		return errors.New("not a level")
	}

	return nil
}

func TestPeerFirstThenUpstream(t *testing.T) {
	srv := seedServer(t)
	defer srv.Close()

	in := &inner{}
	c := peer.New(in, []string{srv.URL}, check)
	ctx := context.Background()

	if b, err := c.FetchBin(ctx, "https://cdn.example/ds/1/data/00000000050-00001?Expires=1"); err != nil || string(b) != "LEVEL-50" || in.bin.Load() != 0 {
		t.Fatalf("held level: %q %v (upstream calls %d)", b, err, in.bin.Load())
	}

	// * not held, held but not a level, and a URL without an ID all go upstream
	for _, u := range []string{"https://cdn.example/ds/1/data/00000000051-00001", "https://cdn.example/ds/1/data/00000000060-00001", "https://cdn.example/other"} {
		if b, err := c.FetchBin(ctx, u); err != nil || string(b) != "LEVEL-UPSTREAM" {
			t.Errorf("%s: %q %v", u, b, err)
		}
	}

	if in.bin.Load() != 3 {
		t.Errorf("upstream file calls: %d, want 3", in.bin.Load())
	}

	if l, err := c.Level(ctx, 50); err != nil || l.Name != "Fifty" || in.level.Load() != 0 {
		t.Errorf("record from peer: %+v %v", l, err)
	}

	if l, err := c.Level(ctx, 51); err != nil || l.Name != "from upstream" {
		t.Errorf("record not held: %+v %v", l, err)
	}

	if l, err := c.Level(ctx, 70); err != nil || l.Name != "from upstream" {
		t.Errorf("a record for another level must be refused: %+v %v", l, err)
	}

	if l, err := c.RandomLevel(ctx, 3); err != nil || l.LevelID != 50 || in.random.Load() != 0 {
		t.Errorf("random from peer: %+v %v", l, err)
	}

	if l, err := c.RandomLevel(ctx, 4); err != nil || l.LevelID != 999 {
		t.Errorf("random not held: %+v %v", l, err)
	}
}

func TestRandomInRange(t *testing.T) {
	var asked atomic.Value

	var status atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Store(r.URL.RequestURI())

		if s := status.Load(); s != 0 {
			w.WriteHeader(int(s))
			return
		}

		fmt.Fprint(w, rec)
	}))
	defer srv.Close()

	c := peer.New(&inner{}, []string{srv.URL}, check)
	ctx := context.Background()

	for _, tc := range []struct {
		min, max float64
		attempts int
		want     string
	}{
		{0.04, 0.2, 20, "/levels/v1/random?max=20&min=4&min_attempts=20"},
		{0, 0.005, 0, "/levels/v1/random?max=0.5"},
		{0.5, 1.0000001, 1, "/levels/v1/random?min=50&min_attempts=1"},
		{0, 1.0000001, 0, "/levels/v1/random?min=0"},
	} {
		if l := c.RandomInRange(ctx, tc.min, tc.max, tc.attempts); l == nil || l.LevelID != 50 || asked.Load() != tc.want {
			t.Errorf("%v..%v: level %+v, asked %v, want %s", tc.min, tc.max, l, asked.Load(), tc.want)
		}
	}

	// * a seed that cannot answer this question still serves everything else
	status.Store(http.StatusServiceUnavailable)

	if l := c.RandomInRange(ctx, 0, 0.5, 0); l != nil {
		t.Errorf("unranked seed: %+v", l)
	}

	status.Store(0)

	if l, err := c.Level(ctx, 50); err != nil || l.Name != "Fifty" {
		t.Errorf("the peer must still be asked: %+v %v", l, err)
	}
}

func TestDownPeerIsSkippedForAWhile(t *testing.T) {
	var hits atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "broken", http.StatusBadGateway)
	}))
	defer srv.Close()

	in := &inner{}
	c := peer.New(in, []string{srv.URL}, check)

	for i := 0; i < 5; i++ {
		if _, err := c.FetchBin(context.Background(), "https://cdn.example/data/00000000050-00001"); err != nil {
			t.Fatal(err)
		}
	}

	if hits.Load() != 1 || in.bin.Load() != 5 {
		t.Errorf("peer asked %d times, upstream %d times; want 1 and 5", hits.Load(), in.bin.Load())
	}
}

func TestNoRedirects(t *testing.T) {
	var elsewhere atomic.Int64

	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		elsewhere.Add(1)
		fmt.Fprint(w, "LEVEL-EVIL")
	}))
	defer other.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/x", http.StatusFound)
	}))
	defer srv.Close()

	in := &inner{}
	c := peer.New(in, []string{srv.URL}, check)

	if b, _ := c.FetchBin(context.Background(), "https://cdn.example/data/00000000050-00001"); string(b) != "LEVEL-UPSTREAM" || elsewhere.Load() != 0 {
		t.Errorf("a redirect was followed: %q, %d", b, elsewhere.Load())
	}
}

func TestParseList(t *testing.T) {
	got, err := peer.ParseList("https://a.example.com/, http://127.0.0.1:8091  https://b.example")
	if err != nil || len(got) != 3 || got[0] != "https://a.example.com" || got[1] != "http://127.0.0.1:8091" {
		t.Fatalf("%v %v", got, err)
	}

	for _, bad := range []string{"ftp://x", "a.example.com", "https://u:p@x.example", "https://x.example/?a=1", "https://"} {
		if _, err := peer.ParseList(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}

	if got, err := peer.ParseList(""); err != nil || len(got) != 0 {
		t.Errorf("empty: %v %v", got, err)
	}
}

func TestIDFromURL(t *testing.T) {
	if id, ok := peer.IDFromURL("https://d2.cloudfront.net/10.WUP_AMAJ_datastore/ds/1/data/00001829603-00001?Expires=1"); !ok || id != 1829603 {
		t.Errorf("got %d %v", id, ok)
	}

	if _, ok := peer.IDFromURL("https://x/y"); ok {
		t.Error("accepted a URL without an ID")
	}
}

func TestByMakerReachesSecondSeedBeforeGameStopsWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := peer.New(nil, []string{"https://slow.example", "https://live.example"}, nil)
		c.HTTP.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "slow.example" {
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			body := `{"levels":[{"url":"u","levelid":11,"creatorid":7}]}`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		})

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if got := c.ByMaker(ctx, 7); ctx.Err() != nil || len(got) != 1 || got[0].LevelID != 11 {
			t.Fatalf("maker 7: %v, deadline: %v", got, ctx.Err())
		}
	})
}

func TestByMaker(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/levels/v1/maker/7" {
			http.NotFound(w, r)
			return
		}

		// * the second record is somebody else's level: it is not taken
		fmt.Fprint(w, `{"total":2,"levels":[{"url":"u","levelid":11,"creatorid":7},{"url":"u","levelid":12,"creatorid":8}]}`)
	}))
	defer srv.Close()

	c := peer.New(nil, []string{srv.URL}, nil)

	if got := c.ByMaker(context.Background(), 7); len(got) != 1 || got[0].LevelID != 11 {
		t.Fatalf("maker 7: %+v", got)
	}

	if got := c.ByMaker(context.Background(), 9); got != nil {
		t.Fatalf("a maker the seed does not know: %+v", got)
	}
}

func TestDirectoryPeersAreAskedOverTheirOwnClient(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, rec) }))
	defer srv.Close()

	c := peer.New(&inner{}, nil, check)
	ctx := context.Background()

	// * without a client for strangers, directory peers are not asked at all
	c.Dynamic = func() []string { return []string{srv.URL} }

	if l := c.RandomInRange(ctx, 0, 0.5, 0); l != nil {
		t.Fatalf("a directory peer was asked without a client for strangers: %+v", l)
	}

	var used atomic.Int64

	c.DynamicHTTP = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		used.Add(1)
		return http.DefaultTransport.RoundTrip(r)
	})}

	if l := c.RandomInRange(ctx, 0, 0.5, 0); l == nil || l.LevelID != 50 || used.Load() != 1 {
		t.Fatalf("directory peer: level %+v, requests over its client %d", l, used.Load())
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A seed that describes level 50 with the file's hash and names a holder; the holder serves the file itself.
func swarm(t *testing.T, holderFile string, holders string) (c *peer.Client, seedHits, holderHits *atomic.Int64) {
	t.Helper()

	sum := sha256.Sum256([]byte("LEVEL-50"))
	record := strings.Replace(rec, `"name":"Fifty"`, `"name":"Fifty","sha256":"`+hex.EncodeToString(sum[:])+`"`, 1)

	seedHits, holderHits = &atomic.Int64{}, &atomic.Int64{}

	holder := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/levels/v1/level/50" {
			holderHits.Add(1)
			fmt.Fprint(w, holderFile)

			return
		}

		http.NotFound(w, r)
	}))
	t.Cleanup(holder.Close)

	seed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/levels/v1/record/50":
			fmt.Fprint(w, record)
		case "/levels/v1/where/50":
			fmt.Fprint(w, holders)
		case "/levels/v1/level/50":
			seedHits.Add(1)
			fmt.Fprint(w, "LEVEL-50")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(seed.Close)

	c = peer.New(&inner{}, []string{seed.URL}, check)
	c.DynamicHTTP = http.DefaultClient // the test servers are on loopback; the real client refuses that
	c.Holder = func(id string) (string, bool) {
		if id == "AAAA" {
			return holder.URL, true
		}

		return "", false
	}

	return c, seedHits, holderHits
}

func TestALevelComesFromAHolderWhenOneHasIt(t *testing.T) {
	c, seedHits, holderHits := swarm(t, "LEVEL-50", `{"holders":["AAAA"]}`)
	ctx := context.Background()

	if l, err := c.Level(ctx, 50); err != nil || l.SHA256 == "" {
		t.Fatalf("record: %+v %v", l, err)
	}

	b, err := c.FetchBin(ctx, "https://cdn.example/ds/1/data/00000000050-00001?x=1")
	if err != nil || string(b) != "LEVEL-50" || holderHits.Load() != 1 || seedHits.Load() != 0 {
		t.Fatalf("bin %q %v; holder asked %d times, seed %d times (want 1 and 0)", b, err, holderHits.Load(), seedHits.Load())
	}
}

func TestAHolderThatSendsAnotherFileIsNotBelieved(t *testing.T) {
	// * the file passes the level check, but its hash is not the seed's
	c, seedHits, holderHits := swarm(t, "LEVEL-EVIL", `{"holders":["AAAA"]}`)
	ctx := context.Background()

	if _, err := c.Level(ctx, 50); err != nil {
		t.Fatal(err)
	}

	b, err := c.FetchBin(ctx, "https://cdn.example/ds/1/data/00000000050-00001")
	if err != nil || string(b) != "LEVEL-50" || holderHits.Load() != 1 || seedHits.Load() != 1 {
		t.Fatalf("bin %q %v; holder asked %d times, seed %d times (want 1 and 1)", b, err, holderHits.Load(), seedHits.Load())
	}
}

func TestWithNoHolderTheSeedServesTheFile(t *testing.T) {
	for _, holders := range []string{`{"holders":[]}`, `{"holders":["ZZZZ"]}`, `not json`} {
		c, seedHits, holderHits := swarm(t, "LEVEL-50", holders)
		ctx := context.Background()

		if _, err := c.Level(ctx, 50); err != nil {
			t.Fatal(err)
		}

		b, err := c.FetchBin(ctx, "https://cdn.example/ds/1/data/00000000050-00001")
		if err != nil || string(b) != "LEVEL-50" || holderHits.Load() != 0 || seedHits.Load() != 1 {
			t.Fatalf("%s: bin %q %v; holder %d, seed %d", holders, b, err, holderHits.Load(), seedHits.Load())
		}
	}
}

func TestByMakerGivesLastUsableSeedTimeToAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := peer.New(&inner{}, []string{"https://slow.example", "https://down.example"}, nil)
		c.HTTP.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "down.example" {
				return nil, errors.New("offline")
			}
			if r.URL.Path == "/levels/v1/record/50" {
				return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
			}
			select {
			case <-r.Context().Done():
				return nil, r.Context().Err()
			case <-time.After(4 * time.Second):
			}
			body := `{"levels":[{"url":"u","levelid":11,"creatorid":7}]}`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		// The preceding record lookup discovers that the second seed is down.
		if _, err := c.Level(ctx, 50); err != nil {
			t.Fatal(err)
		}
		if got := c.ByMaker(ctx, 7); len(got) != 1 || got[0].LevelID != 11 {
			t.Fatalf("maker 7: %v, want level 11", got)
		}
	})
}

func TestByMakerBacksOffOnlyForMakerRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := peer.New(&inner{}, []string{"https://slow.example", "https://live.example"}, nil)
		c.HTTP.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "slow.example" {
				if r.URL.Path == "/levels/v1/record/50" {
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(rec))}, nil
				}
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			body := `{"levels":[{"url":"u","levelid":11,"creatorid":7}]}`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		if got := c.ByMaker(context.Background(), 8); len(got) != 0 {
			t.Fatalf("unexpected levels %v", got)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if got := c.ByMaker(ctx, 7); ctx.Err() != nil || len(got) != 1 || got[0].LevelID != 11 {
			t.Errorf("maker 7: %v, deadline: %v", got, ctx.Err())
		}
		if l, err := c.Level(context.Background(), 50); err != nil || l.Name != "Fifty" {
			t.Fatalf("record from slow seed: %v, %v", l, err)
		}
	})
}
