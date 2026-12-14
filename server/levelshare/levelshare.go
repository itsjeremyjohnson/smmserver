// Package levelshare lets this server hand the levels it holds to other servers, the way a torrent client uploads pieces:
// it asks the router (UPnP) to open one TCP port, serves level files over TLS on it with a certificate made from the server's
// hub key (other servers check that key, so no domain name or certificate authority is needed), and tells the directory its
// address. It is opt-in: a server that does not turn it on only downloads, and its address is not announced.
//
// Only levels that came from the archive are shared (never a level a player uploaded here), by number:
//
//	GET /levels/v1/level/<id>   the level file (404 if not shared)
//	GET /levels/v1/info         {"kind":"smm-level-peer","version":1}
//
// A server that holds the whole archive and is synced with a seed (see Config.Seed) also answers what a seed answers: info with
// the counts, record/<id>, random/<n>, random?max=..., maker/<pid>, so other servers use it as a seed.
package levelshare

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/PretendoNetwork/super-mario-maker/hubclient"
	"github.com/PretendoNetwork/super-mario-maker/ledger"
	"github.com/PretendoNetwork/super-mario-maker/redact"
	"github.com/PretendoNetwork/super-mario-maker/upnp"
)

const (
	prefix      = "/levels/v1/"
	perMinute   = 300 // requests per caller
	maxConc     = 8
	mapLease    = time.Hour
	mapRenew    = 30 * time.Minute
	routerRetry = 2 * time.Minute
	portTries   = 10
)

// Hub is the directory connection: the key to make the certificate from, and where to tell the address.
type Hub interface {
	Key() ed25519.PrivateKey
	SetShare(url string, mode hubclient.ShareMode)
}

// Config says what to share and where.
type Config struct {
	Hub       Hub
	Port      int                                           // the TCP port to use; 0 means a random high port, picked once and kept in PortFile
	PortFile  string                                        // where that port is kept
	Open      func(id int64) ([]byte, bool)                 // a level file this server shares, or false
	Seed      SeedSource                                    // when set and active, this server also answers what a seed answers
	Tracker   *Tracker                                      // when set (and Seed active), where/<id> and have are served too
	Ledgers   *ledger.Store                                 // when set, the ledger routes are served too
	LedgerKey func(server uint16) (ed25519.PublicKey, bool) // when set (with Ledgers), pushed ledgers are accepted
	Logf      func(format string, args ...any)
}

// Handler serves shared levels.
type Handler struct {
	Open func(id int64) ([]byte, bool)
	Seed SeedSource // nil: only level files
	// Tracker keeps who holds which level, while this server is a seed; nil: the tracker routes are not served.
	Tracker *Tracker
	// Ledgers are the activity ledgers this server holds; nil: the ledger routes are not served.
	Ledgers *ledger.Store
	// LedgerKey says the public key of a server whose ledger is pushed here; nil: pushes are not accepted.
	LedgerKey func(server uint16) (ed25519.PublicKey, bool)
	// Logf, when set, is told who connects and which levels are sent (see log.go).
	Logf func(format string, args ...any)

	log   requestLog
	once  sync.Once
	slots chan struct{}
	mu    sync.Mutex
	calls map[string]*bucket
}

type bucket struct {
	start time.Time
	n     int
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.Logf == nil {
		h.serve(w, r)

		return
	}

	rec := &recorder{ResponseWriter: w, status: http.StatusOK}
	h.serve(rec, r)
	h.log.note(h.Logf, r, rec.status, rec.bytes)
}

func (h *Handler) serve(w http.ResponseWriter, r *http.Request) {
	h.once.Do(func() {
		h.slots = make(chan struct{}, maxConc)
		h.calls = map[string]*bucket{}
	})

	if r.Method != http.MethodGet && r.Method != http.MethodHead && !(r.Method == http.MethodPost && (r.URL.Path == prefix+"have" || (strings.HasPrefix(r.URL.Path, prefix+"ledger/") && strings.HasSuffix(r.URL.Path, "/push")))) {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if !h.allow(r.RemoteAddr) {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "rate limited", http.StatusTooManyRequests)

		return
	}

	switch rest, ok := strings.CutPrefix(r.URL.Path, prefix); {
	case ok && h.serveLedger(w, r, rest):
	case ok && h.serveSeed(w, r, rest):
	case ok && rest == "info":
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"smm-level-peer","version":1}`))
	case ok && strings.HasPrefix(rest, "level/"):
		arg := strings.TrimPrefix(rest, "level/")

		id, err := strconv.ParseInt(arg, 10, 64)
		if err != nil || id <= 0 || strconv.FormatInt(id, 10) != arg {
			http.NotFound(w, r)
			return
		}

		select {
		case h.slots <- struct{}{}:
			defer func() { <-h.slots }()
		default:
			w.Header().Set("Retry-After", "5")
			http.Error(w, "busy", http.StatusServiceUnavailable)

			return
		}

		b, found := h.Open(id)
		if !found {
			http.NotFound(w, r)
			return
		}

		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))

		if r.Method != http.MethodHead {
			_, _ = w.Write(b)
		}
	default:
		http.NotFound(w, r)
	}
}

func (h *Handler) allow(remote string) bool {
	who := remote
	if ap, err := netip.ParseAddrPort(remote); err == nil {
		who = ap.Addr().String()
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	now := time.Now()

	if len(h.calls) > 10000 {
		h.calls = map[string]*bucket{}
	}

	b := h.calls[who]
	if b == nil || now.Sub(b.start) >= time.Minute {
		b = &bucket{start: now}
		h.calls[who] = b
	}

	b.n++

	return b.n <= perMinute
}

// Start serves h on a TCP port, opens it on the router and announces the public address, until ctx ends. The returned
// channel closes when the router mapping has been removed.
func Start(ctx context.Context, cfg Config) (<-chan struct{}, error) {
	cert, err := hubclient.Certificate(cfg.Hub.Key())
	if err != nil {
		return nil, err
	}

	logf := cfg.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}

	h := &Handler{Open: cfg.Open, Seed: cfg.Seed, Tracker: cfg.Tracker, Ledgers: cfg.Ledgers, LedgerKey: cfg.LedgerKey, Logf: logf}
	done := make(chan struct{})

	go func() {
		defer close(done)

		first := cfg.Port
		if first == 0 {
			if first = SavedPort(cfg.PortFile); first == 0 {
				first = RandomPort()
			}
		}

		for try := 0; try < portTries && ctx.Err() == nil; try++ {
			p := first

			switch {
			case try == 0:
			case cfg.Port != 0:
				p = cfg.Port + try // a port chosen by hand: the next ones
			default:
				p = RandomPort()
			}

			ln, err := net.Listen("tcp", fmt.Sprintf(":%d", p))
			if err != nil {
				logf("sharing: port %d is not free (%v)", p, err)
				continue
			}

			srv := &http.Server{
				Handler:           h,
				TLSConfig:         &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13},
				ReadHeaderTimeout: 10 * time.Second,
				WriteTimeout:      time.Minute,
			}

			if cfg.Port == 0 {
				SavePort(cfg.PortFile, p)
			}

			go func() { _ = srv.ServeTLS(ln, "", "") }()

			again := serve(ctx, cfg.Hub, p, logf)

			sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = srv.Shutdown(sctx)

			cancel()

			if !again {
				return
			}
		}
	}()

	return done, nil
}

// serve keeps one port mapped and announced until ctx ends (false), or reports that the port is taken on the router (true:
// try the next one). The mapping is removed when it returns.
func serve(ctx context.Context, hub Hub, port int, logf func(string, ...any)) (nextPort bool) {
	var (
		gw   *upnp.Gateway
		last netip.Addr
		warn string
	)

	note := func(msg string) {
		if msg != warn {
			warn = msg
			logf("sharing: %s", msg)
		}
	}

	defer func() {
		if gw == nil {
			return
		}

		uctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		if err := gw.Unmap(uctx, port); err == nil {
			logf("sharing: port mapping removed")
		}

		hub.SetShare("", hubclient.ModeOutbound)
	}()

	wait := routerRetry

	for ctx.Err() == nil {
		func() {
			cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()

			if gw == nil {
				dctx, dcancel := context.WithTimeout(cctx, 4*time.Second)
				g, err := upnp.Discover(dctx, 4*time.Second, "")

				dcancel()

				if err != nil {
					note(err.Error() + "; this server only downloads levels until the router allows it (UPnP) or the port is forwarded by hand")

					wait = routerRetry

					return
				}

				gw = g
			}

			if err := gw.Map(cctx, port, "smm level sharing", mapLease); err != nil {
				var ue *upnp.Error
				if errors.As(err, &ue) && ue.Code == 718 && last == (netip.Addr{}) {
					nextPort = true

					note(fmt.Sprintf("port %d is already mapped on the router to another PC; trying the next one", port))

					return
				}

				note(err.Error())

				gw, wait = nil, routerRetry

				return
			}

			ip, err := gw.ExternalIP(cctx)
			if err != nil {
				note(err.Error())

				gw, wait = nil, routerRetry

				return
			}

			if !upnp.IsPublic(ip) {
				_ = gw.Unmap(cctx, port)

				note(fmt.Sprintf("the router's address on the internet is %s, which is not a public address (the provider shares one address between homes), so no port can be opened; this server only downloads levels", ip))

				wait = routerRetry

				return
			}

			hub.SetShare(fmt.Sprintf("https://%s:%d/levels/v1", ip, port), hubclient.ModeForward)
			redact.SetSelf(ip.String())

			if ip != last {
				logf("sharing: port %d is open to the internet at %s; other servers can fetch the levels this server holds", port, ip)

				last = ip
			}

			warn, wait = "", mapRenew
		}()

		if nextPort {
			return true
		}

		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}

	return false
}
