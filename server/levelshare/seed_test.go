package levelshare

import (
	"bytes"
	"crypto/ed25519"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PretendoNetwork/super-mario-maker/hubclient"
)

type fakeSeed struct {
	on       bool
	rangeMin float64
	rangeLow float64
	attempts int64
	notReady bool
}

func (f *fakeSeed) Active() bool { return f.on }

func (f *fakeSeed) Span() (int64, int64, int64, error) { return 3, 10, 30, nil }

func (f *fakeSeed) Record(id int64) ([]byte, bool) {
	if id == 10 {
		return []byte(`{"levelid":10,"sha256":"abc"}`), true
	}

	return nil, false
}

func (f *fakeSeed) Nth(n int64) ([]byte, bool, error) {
	if f.notReady {
		return nil, false, ErrNotReady
	}

	return []byte(`{"levelid":10}`), n < 5, nil
}

func (f *fakeSeed) InRange(min, below float64, minAttempts int64) ([]byte, bool, error) {
	f.rangeMin, f.rangeLow, f.attempts = min, below, minAttempts

	return []byte(`{"levelid":20}`), true, nil
}

func (f *fakeSeed) Maker(pid int64) (int64, [][]byte, error) {
	return 2, [][]byte{[]byte(`{"levelid":10}`), []byte(`{"levelid":30}`)}, nil
}

func get(t *testing.T, h http.Handler, path string) (int, string) {
	t.Helper()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))

	b, _ := io.ReadAll(rec.Body)

	return rec.Code, strings.TrimSpace(string(b))
}

func TestAServerThatIsASeedAnswersWhatASeedAnswers(t *testing.T) {
	f := &fakeSeed{on: true}
	h := &Handler{Seed: f, Open: func(id int64) ([]byte, bool) { return []byte("LEVEL"), id == 10 }}

	for _, tc := range []struct {
		path string
		code int
		body string
	}{
		{"/levels/v1/info", 200, `{"first":10,"kind":"smm-level-seed","last":30,"levels":3,"version":1}`},
		{"/levels/v1/record/10", 200, `{"levelid":10,"sha256":"abc"}`},
		{"/levels/v1/record/11", 404, ""},
		{"/levels/v1/random/3", 200, `{"levelid":10}`},
		{"/levels/v1/random/9", 404, ""},
		{"/levels/v1/random?min=5&max=20&min_attempts=7", 200, `{"levelid":20}`},
		{"/levels/v1/random?max=0", 400, ""},
		{"/levels/v1/random?bogus=1", 400, ""},
		{"/levels/v1/maker/5", 200, `{"levels":[{"levelid":10},{"levelid":30}],"total":2}`},
		{"/levels/v1/ids?after=10&count=1", 200, `{"ids":[20]}`},
		{"/levels/v1/ids?after=30", 200, `{"ids":[]}`},
		{"/levels/v1/level/10", 200, "LEVEL"}, // files are still served
		{"/levels/v1/where/10", 404, ""},      // a seed's tracker answers are not given
	} {
		code, body := get(t, h, tc.path)
		if code != tc.code || (tc.body != "" && body != tc.body) {
			t.Errorf("%s: %d %q, want %d %q", tc.path, code, body, tc.code, tc.body)
		}
	}

	if f.rangeMin != 0.05 || f.rangeLow != 0.2 || f.attempts != 7 {
		t.Errorf("range read as min %v below %v attempts %d", f.rangeMin, f.rangeLow, f.attempts)
	}

	// * max=100 means no upper limit
	get(t, h, "/levels/v1/random?max=100")

	if f.rangeLow != 0 {
		t.Errorf("max=100 read as below %v", f.rangeLow)
	}

	f.notReady = true

	if code, _ := get(t, h, "/levels/v1/random/1"); code != 503 {
		t.Errorf("before the ranking is built: %d", code)
	}
}

func TestAServerThatIsNotASeedServesOnlyLevelFiles(t *testing.T) {
	h := &Handler{Seed: &fakeSeed{on: false}, Open: func(id int64) ([]byte, bool) { return []byte("LEVEL"), true }}

	if code, body := get(t, h, "/levels/v1/info"); code != 200 || !strings.Contains(body, "smm-level-peer") {
		t.Errorf("info: %d %s", code, body)
	}

	for _, p := range []string{"/levels/v1/record/10", "/levels/v1/random/1", "/levels/v1/maker/5"} {
		if code, _ := get(t, h, p); code != 404 {
			t.Errorf("%s: %d", p, code)
		}
	}

	if code, _ := get(t, h, "/levels/v1/level/10"); code != 200 {
		t.Errorf("level: %d", code)
	}
}

func TestSynced(t *testing.T) {
	for _, tc := range []struct {
		own   int64
		seeds []int64
		want  bool
	}{
		{10531840, []int64{10531840}, true},
		{10531000, []int64{10531840}, true}, // within 0.1 %
		{10000000, []int64{10531840}, false},
		{10531840, []int64{9000000, 10531840}, true},
		{10000000, []int64{9000000, 10531840}, false}, // the largest counts
		{10531840, nil, false},
		{0, []int64{5}, false},
	} {
		if got := Synced(tc.own, tc.seeds); got != tc.want {
			t.Errorf("Synced(%d, %v) = %v, want %v", tc.own, tc.seeds, got, tc.want)
		}
	}
}

func TestDecide(t *testing.T) {
	for _, tc := range []struct {
		bins, meta, release int64
		seeds               []int64
		synced, decided     bool
	}{
		{100, 100, 100, nil, true, true},              // the signed release is enough
		{100, 100, 100, []int64{500}, true, true},     // ... even when a seed reports more (new levels of its own)
		{50, 50, 100, []int64{50}, false, true},       // the release says there is more
		{100, 40, 100, nil, false, true},              // the files are all there but the records are not
		{100, 100, 0, []int64{100}, true, true},       // no release: compare with a seed
		{100, 100, 0, []int64{100, 400}, false, true}, // no release: the biggest seed counts
		{100, 100, 0, nil, false, false},              // nothing to compare with: keep the state
	} {
		if s, d := Decide(tc.bins, tc.meta, tc.release, tc.seeds); s != tc.synced || d != tc.decided {
			t.Errorf("Decide(%d, %d, %d, %v) = %v, %v; want %v, %v", tc.bins, tc.meta, tc.release, tc.seeds, s, d, tc.synced, tc.decided)
		}
	}
}

type keys map[string]ed25519.PublicKey

func (k keys) KeyOf(s string) (ed25519.PublicKey, bool) { p, ok := k[s]; return p, ok }

func TestTrackerKeepsWhoHoldsWhat(t *testing.T) {
	pubA, privA, _ := ed25519.GenerateKey(nil)
	pubB, _, _ := ed25519.GenerateKey(nil)
	dir := keys{"AAAA": pubA, "BBBB": pubB}

	tr, err := OpenTracker(filepath.Join(t.TempDir(), "holders.sqlite"), dir, func(id int64) bool { return id != 99 })
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()

	h := &Handler{Seed: &fakeSeed{on: true}, Tracker: tr, Open: func(int64) ([]byte, bool) { return nil, false }}

	report := func(server string, key ed25519.PrivateKey, ids string, mutate func(*http.Request)) int {
		body := []byte(`{"levels":` + ids + `}`)
		req := httptest.NewRequest(http.MethodPost, "/levels/v1/have", bytes.NewReader(body))

		for k, v := range hubclient.SignHeaders(key, http.MethodPost, "/levels/v1/have", body, server, time.Now().Unix()) {
			req.Header.Set(k, v)
		}

		if mutate != nil {
			mutate(req)
		}

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		return rec.Code
	}

	if code := report("AAAA", privA, `[10,20,99]`, nil); code != 200 {
		t.Fatalf("a signed report: %d", code)
	}

	if code, body := get(t, h, "/levels/v1/where/10"); code != 200 || body != `{"holders":["AAAA"]}` {
		t.Fatalf("where 10: %d %s", code, body)
	}

	// * a level this server does not hold has no list
	if _, body := get(t, h, "/levels/v1/where/99"); body != `{"holders":[]}` {
		t.Fatalf("where 99: %s", body)
	}

	// * another server's name on a report signed with the wrong key is refused, as is a server the directory does not list
	if code := report("BBBB", privA, `[10]`, nil); code != 401 {
		t.Fatalf("wrong key: %d", code)
	}

	if code := report("CCCC", privA, `[10]`, nil); code != 403 {
		t.Fatalf("unlisted server: %d", code)
	}

	// * a report changed after signing is refused
	if code := report("AAAA", privA, `[10]`, func(r *http.Request) { r.Header.Set(hubclient.HeaderTimestamp, "1") }); code != 401 {
		t.Fatalf("old timestamp: %d", code)
	}

	// * a holder that is no longer listed is not named
	delete(dir, "AAAA")

	if _, body := get(t, h, "/levels/v1/where/10"); body != `{"holders":[]}` {
		t.Fatalf("where 10 after AAAA left: %s", body)
	}
}

func (f *fakeSeed) IDs(after int64, limit int) ([]int64, error) {
	var out []int64

	for _, id := range []int64{10, 20, 30} {
		if id > after && len(out) < limit {
			out = append(out, id)
		}
	}

	return out, nil
}
