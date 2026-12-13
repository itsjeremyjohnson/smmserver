package levelshare

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/PretendoNetwork/super-mario-maker/ledger"
)

// serveLedger answers the ledger routes (when Handler.Ledgers is set): what other servers copy to keep their view of the
// network's activity. Everything served is signed by the server that wrote it, so a copy from here is checked like any other.
//
//	GET /levels/v1/ledger/heads                           {"heads":[{"serverId","entryCount","record"}]}: the latest signed head of every ledger held
//	GET /levels/v1/ledger/<server>/entries?from=N&count=M raw bytes: entries N.. (only what the head covers; at most 4096)
//	GET /levels/v1/ledger/<server>/blocks?from=K&count=M  raw bytes: block records K.. (at most 1024)
//	GET /levels/v1/blob/<sha256 hex>                      a blob (a Mii, an upload's details)
func (h *Handler) serveLedger(w http.ResponseWriter, r *http.Request, rest string) bool {
	if h.Ledgers == nil {
		return false
	}

	switch {
	case rest == "ledger/heads":
		heads := h.Ledgers.Heads()
		if heads == nil {
			heads = []ledger.Head{}
		}

		b, _ := json.Marshal(map[string]any{"heads": heads})
		write(w, b, "no-store")
	case strings.HasPrefix(rest, "ledger/") && strings.HasSuffix(rest, "/push"):
		h.servePush(w, r, strings.TrimSuffix(strings.TrimPrefix(rest, "ledger/"), "/push"))
	case strings.HasPrefix(rest, "ledger/"):
		parts := strings.Split(strings.TrimPrefix(rest, "ledger/"), "/")
		if len(parts) != 2 || len(parts[0]) != 4 {
			http.NotFound(w, r)
			return true
		}

		id, err := strconv.ParseUint(parts[0], 16, 16)
		if err != nil {
			http.NotFound(w, r)
			return true
		}

		l, ok := h.Ledgers.Existing(uint16(id))
		if !ok {
			http.NotFound(w, r)
			return true
		}

		from, _ := strconv.ParseInt(r.URL.Query().Get("from"), 10, 64)

		count, err := strconv.ParseInt(r.URL.Query().Get("count"), 10, 64)
		if err != nil {
			count = 4096
		}

		var b []byte

		switch parts[1] {
		case "entries":
			b, err = l.Entries(from, count)
		case "blocks":
			b, err = l.Blocks(from, count)
		default:
			http.NotFound(w, r)
			return true
		}

		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return true
		}

		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(b)
	case strings.HasPrefix(rest, "blob/"):
		raw, err := hex.DecodeString(strings.TrimPrefix(rest, "blob/"))
		if err != nil || len(raw) != 32 {
			http.NotFound(w, r)
			return true
		}

		blob, ok := h.Ledgers.Blob([32]byte(raw))
		if !ok {
			http.NotFound(w, r)
			return true
		}

		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		_, _ = w.Write(blob)
	default:
		return false
	}

	return true
}

// servePush takes a server's own ledger pushed to it (POST /levels/v1/ledger/<server>/push): a server nobody can connect to
// uses this to get its activity out. It is stored only if it checks out against that server's key.
func (h *Handler) servePush(w http.ResponseWriter, r *http.Request, arg string) {
	if h.LedgerKey == nil || r.Method != http.MethodPost || len(arg) != 4 {
		http.NotFound(w, r)
		return
	}

	id, err := strconv.ParseUint(arg, 16, 16)
	if err != nil || id == 0 {
		http.NotFound(w, r)
		return
	}

	pub, ok := h.LedgerKey(uint16(id))
	if !ok {
		http.Error(w, "unknown server", http.StatusForbidden)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	count, err := h.Ledgers.Accept(pub, uint16(id), body)
	if errors.Is(err, ledger.ErrGap) {
		http.Error(w, fmt.Sprintf("this copy holds %d entries", count), http.StatusConflict)
		return
	}

	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	b, _ := json.Marshal(map[string]int64{"count": count})
	write(w, b, "no-store")
}
