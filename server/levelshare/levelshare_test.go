package levelshare

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestHandler(t *testing.T) {
	h := &Handler{Open: func(id int64) ([]byte, bool) {
		if id == 55 {
			return []byte("level bytes"), true
		}

		return nil, false
	}}

	srv := httptest.NewServer(h)
	defer srv.Close()

	get := func(method, path string) (int, string) {
		req, _ := http.NewRequest(method, srv.URL+path, nil)

		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()

		b, _ := io.ReadAll(r.Body)

		return r.StatusCode, string(b)
	}

	if c, b := get("GET", "/levels/v1/level/55"); c != 200 || b != "level bytes" {
		t.Errorf("level 55: %d %q", c, b)
	}

	for _, p := range []string{"/levels/v1/level/56", "/levels/v1/level/055", "/levels/v1/level/abc", "/levels/v1/level/../x", "/levels/v1/level/", "/levels/v1/maker/5", "/other"} {
		if c, _ := get("GET", p); c != 404 {
			t.Errorf("%s: %d, want 404", p, c)
		}
	}

	if c, b := get("GET", "/levels/v1/info"); c != 200 || b != `{"kind":"smm-level-peer","version":1}` {
		t.Errorf("info: %d %q", c, b)
	}

	if c, _ := get("POST", "/levels/v1/level/55"); c != 405 {
		t.Errorf("POST: %d", c)
	}
}

func TestRateLimit(t *testing.T) {
	h := &Handler{Open: func(int64) ([]byte, bool) { return []byte("x"), true }}
	srv := httptest.NewServer(h)
	defer srv.Close()

	limited := false

	for i := 0; i < perMinute+20; i++ {
		r, err := http.Get(srv.URL + "/levels/v1/level/1")
		if err != nil {
			t.Fatal(err)
		}

		r.Body.Close()

		if r.StatusCode == http.StatusTooManyRequests {
			limited = true
			break
		}
	}

	if !limited {
		t.Fatal("a caller was never limited")
	}
}

func TestPortIsRandomHighAndRemembered(t *testing.T) {
	for range 50 {
		if p := RandomPort(); p < 49152 || p > 65535 {
			t.Fatalf("port %d is not in the high range", p)
		}
	}

	path := filepath.Join(t.TempDir(), "share_port.txt")
	if SavedPort(path) != 0 {
		t.Fatal("a port before any was saved")
	}

	SavePort(path, 51234)

	if SavedPort(path) != 51234 {
		t.Fatal("the saved port was not read back")
	}

	if err := os.WriteFile(path, []byte("80"), 0o644); err != nil || SavedPort(path) != 0 {
		t.Fatal("a port below 1024 was accepted")
	}
}
