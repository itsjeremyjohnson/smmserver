package levelshare

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestSharingLogsWhoConnectsAndWhichLevelsAreSent(t *testing.T) {
	var (
		mu    sync.Mutex
		lines []string
	)

	h := &Handler{
		Open: func(id int64) ([]byte, bool) { return []byte("level-bytes"), id == 7 },
		Logf: func(f string, a ...any) {
			mu.Lock()
			lines = append(lines, fmt.Sprintf(f, a...))
			mu.Unlock()
		},
	}

	srv := httptest.NewServer(h)
	defer srv.Close()

	get := func(path string) {
		res, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}

		_, _ = io.Copy(io.Discard, res.Body)
		res.Body.Close()
	}

	get("/levels/v1/info")
	get("/levels/v1/level/7")
	get("/levels/v1/level/7") // within a second of the last line: counted, not printed
	get("/levels/v1/level/8")

	mu.Lock()
	defer mu.Unlock()

	all := strings.Join(lines, "\n")

	for _, want := range []string{"connected (GET /levels/v1/info)", "sent level 7 (11 bytes) to 127.0.0.1", "asked for level 8, which this server does not share"} {
		if !strings.Contains(all, want) {
			t.Errorf("log lacks %q:\n%s", want, all)
		}
	}

	if strings.Count(all, "connected") != 1 {
		t.Errorf("the same caller was reported as connecting more than once:\n%s", all)
	}

	if strings.Count(all, "sent level") != 1 {
		t.Errorf("sent-level lines are not limited to one a second:\n%s", all)
	}
}
