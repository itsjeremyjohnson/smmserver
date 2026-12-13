package levelshare

import (
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	knownFor    = 10 * time.Minute // a caller is "connected" again after this long without a request
	lineEvery   = time.Second      // at most one line about sent levels per interval; the rest are counted
	maxKnown    = 5000
	statusLimit = 399
)

// recorder remembers what a response was, for the log.
type recorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (r *recorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(b []byte) (int, error) {
	n, err := r.ResponseWriter.Write(b)
	r.bytes += n

	return n, err
}

// requestLog tells the console log who is using this server's sharing port: a line when a new address connects, and a line for
// the levels sent (when a server collects the whole archive from this one that is many a second, so the lines are limited
// to one a second and say how many more there were).
type requestLog struct {
	mu      sync.Mutex
	seen    map[string]time.Time
	last    time.Time
	skipped int
	sent    int
}

func (l *requestLog) note(logf func(string, ...any), r *http.Request, status, bytes int) {
	who := r.RemoteAddr
	if host, _, err := net.SplitHostPort(who); err == nil {
		who = host
	}

	now := time.Now()

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.seen == nil || len(l.seen) > maxKnown {
		l.seen = map[string]time.Time{}
	}

	if t, ok := l.seen[who]; !ok || now.Sub(t) > knownFor {
		logf("sharing: %s connected (%s %s)", who, r.Method, r.URL.Path)
	}

	l.seen[who] = now

	arg, isLevel := strings.CutPrefix(r.URL.Path, prefix+"level/")
	if !isLevel || r.Method != http.MethodGet {
		return
	}

	if status > statusLimit {
		if id, err := strconv.ParseInt(arg, 10, 64); err == nil && status == http.StatusNotFound {
			logf("sharing: %s asked for level %d, which this server does not share", who, id)
		}

		return
	}

	l.sent++

	if now.Sub(l.last) < lineEvery {
		l.skipped++

		return
	}

	more := ""
	if l.skipped > 0 {
		more = " (and " + strconv.Itoa(l.skipped) + " more since the last line)"
	}

	logf("sharing: sent level %s (%d bytes) to %s%s [%d levels sent since this server started]", arg, bytes, who, more, l.sent)

	l.last, l.skipped = now, 0
}
