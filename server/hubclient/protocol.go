// Package hubclient connects a home server to the SMM Hub directory (github.com/littlefreak3000/smmhub): it joins once to get
// a server ID, announces itself every few hours, keeps the list of peers (with their public keys pinned) and fetches the
// admin-signed release and moderation documents. The protocol is defined in smmhub/protocol/types.ts and sign.ts; the
// types and the request signing here must match them byte for byte (sign_test.go checks against vectors made by the
// TypeScript code).
package hubclient

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Headers of a signed request.
const (
	HeaderServer    = "X-SMM-Server"
	HeaderTimestamp = "X-SMM-Timestamp"
	HeaderSignature = "X-SMM-Signature"
)

// SignedText is what a request signature covers: METHOD, path with query, timestamp and the hex SHA-256 of the body, one per line.
func SignedText(method, pathWithQuery string, timestamp int64, body []byte) []byte {
	sum := sha256.Sum256(body)

	return []byte(strings.ToUpper(method) + "\n" + pathWithQuery + "\n" + strconv.FormatInt(timestamp, 10) + "\n" + hex.EncodeToString(sum[:]))
}

// SignHeaders returns the headers of a signed request. server is the server ID ("43FB"), or "" for a join.
func SignHeaders(key ed25519.PrivateKey, method, pathWithQuery string, body []byte, server string, timestamp int64) map[string]string {
	sig := ed25519.Sign(key, SignedText(method, pathWithQuery, timestamp, body))
	h := map[string]string{
		HeaderTimestamp: strconv.FormatInt(timestamp, 10),
		HeaderSignature: base64.StdEncoding.EncodeToString(sig),
	}

	if server != "" {
		h[HeaderServer] = server
	}

	return h
}

// VerifyDocument checks an admin-signed document: the signature (base64) covers the UTF-8 bytes of json.
func VerifyDocument(json, signature string, admin ed25519.PublicKey) bool {
	sig, err := base64.StdEncoding.DecodeString(signature)

	return err == nil && len(sig) == ed25519.SignatureSize && len(admin) == ed25519.PublicKeySize && ed25519.Verify(admin, []byte(json), sig)
}

// ParsePublicKey reads a base64 Ed25519 public key (32 bytes).
func ParsePublicKey(b64 string) (ed25519.PublicKey, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("not an Ed25519 public key (base64 of %d bytes)", ed25519.PublicKeySize)
	}

	return ed25519.PublicKey(raw), nil
}

// FormatServerID writes a server ID the way the protocol does: 4 upper-case hex digits.
func FormatServerID(id uint16) string { return fmt.Sprintf("%04X", id) }

// ParseServerID reads "43FB"; 0000 and anything else that is not 4 hex digits is refused.
func ParseServerID(s string) (uint16, error) {
	if len(s) != 4 {
		return 0, fmt.Errorf("server ID %q is not 4 hex digits", s)
	}

	v, err := strconv.ParseUint(s, 16, 16)
	if err != nil || v == 0 {
		return 0, fmt.Errorf("server ID %q is not 4 hex digits from 0001 to FFFF", s)
	}

	return uint16(v), nil
}

// ---- messages (smmhub/protocol/types.ts) ----

type ShareMode string

const (
	ModeForward  ShareMode = "forward"
	ModeTunnel   ShareMode = "tunnel"
	ModeOutbound ShareMode = "outbound"
)

type joinRequest struct {
	PublicKey      string  `json:"publicKey"`
	WantedServerID *string `json:"wantedServerId"`
	Version        string  `json:"version"`
}

type joinResponse struct {
	OK       bool   `json:"ok"`
	ServerID string `json:"serverId"`
	HubTime  int64  `json:"hubTime"`
	Error    string `json:"error"`
	Message  string `json:"message"`
}

type announceRequest struct {
	URL             *string   `json:"url"`
	Mode            ShareMode `json:"mode"`
	FullArchive     bool      `json:"fullArchive"`
	ManifestVersion *string   `json:"manifestVersion"`
	AcceptsPush     bool      `json:"acceptsPush"`
	Version         string    `json:"version"`
}

type announceResponse struct {
	OK                  bool   `json:"ok"`
	NextAnnounceSeconds int64  `json:"nextAnnounceSeconds"`
	Banned              bool   `json:"banned"`
	HubTime             int64  `json:"hubTime"`
	Error               string `json:"error"`
	Message             string `json:"message"`
}

// Peer is another home server in the network.
type Peer struct {
	ServerID        string  `json:"serverId"`
	PublicKey       string  `json:"publicKey"`
	URL             *string `json:"url"`
	FullArchive     bool    `json:"fullArchive"`
	ManifestVersion *string `json:"manifestVersion"`
	AcceptsPush     bool    `json:"acceptsPush"`
	LastSeen        int64   `json:"lastSeen"`
}

type peersResponse struct {
	GeneratedAt int64  `json:"generatedAt"`
	Peers       []Peer `json:"peers"`
}

// SignedDocument is an admin-signed JSON document, kept exactly as signed.
type SignedDocument struct {
	JSON      string `json:"json"`
	Signature string `json:"signature"`
}

type documentsResponse struct {
	Release    *SignedDocument `json:"release"`
	Moderation *SignedDocument `json:"moderation"`
}

// Moderation is the admin's moderation list.
type Moderation struct {
	Version       int64 `json:"version"`
	IssuedAt      int64 `json:"issuedAt"`
	BannedServers []struct {
		ServerID  string `json:"serverId"`
		PublicKey string `json:"publicKey"`
		Reason    string `json:"reason"`
		At        int64  `json:"at"`
	} `json:"bannedServers"`
	BannedPlayers []struct {
		PNID   string `json:"pnid"`
		Reason string `json:"reason"`
		At     int64  `json:"at"`
	} `json:"bannedPlayers"`
	HiddenLevels []struct {
		DataID string `json:"dataId"`
		Reason string `json:"reason"`
		At     int64  `json:"at"`
	} `json:"hiddenLevels"`
}

// Release is the admin's current archive release. Files hold the hash of every file it names, so a file from any source
// can be checked against this signed document.
type Release struct {
	Version   string `json:"version"`
	CreatedAt int64  `json:"createdAt"`
	Levels    int64  `json:"levels"`
	Files     struct {
		Chunks   *ReleaseFile `json:"chunks"`   // chunks.json: the list of metadata chunks (ChunkList)
		Index    *ReleaseFile `json:"index"`    // index.sqlite.zst, the whole index in one file
		Manifest *ReleaseFile `json:"manifest"` // manifest.bin.zst, the hashes of every level file
		Snapshot *ReleaseFile `json:"snapshot"` // folded ledger tables
	} `json:"files"`
	SnapshotHeads map[string]string `json:"snapshotHeads"` // the signed heads a snapshot was computed from, or null
	// Anchors are peer protocol base URLs ("https://host/p2p/v1") of servers that keep every chunk and aim to stay online.
	Anchors []string `json:"anchors"`
}

// ReleaseFile is one file of a release: its path on any peer (under /p2p/v1/release/), an optional fallback URL (a static
// copy, for example on R2), its size and its SHA-256 (lower-case hex).
type ReleaseFile struct {
	Path   string  `json:"path"`
	URL    *string `json:"url"`
	Size   int64   `json:"size"`
	SHA256 string  `json:"sha256"`
}

// ChunkList is the content of a release's chunks.json: the metadata of every archived level, split into chunks of
// consecutive data IDs. Each chunk is JSON Lines (one level record per line, the shape the metadata API answers with),
// zstd-compressed.
type ChunkList struct {
	Version string `json:"version"`
	Levels  int64  `json:"levels"`
	// BaseURL is where a static copy of every chunk is (chunk URL = BaseURL + Path), or null.
	BaseURL *string `json:"baseUrl"`
	Chunks  []Chunk `json:"chunks"`
}

// Chunk is one metadata chunk.
type Chunk struct {
	Path   string `json:"path"`
	First  string `json:"first"` // lowest data ID in it (decimal string)
	Last   string `json:"last"`  // highest
	Levels int64  `json:"levels"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// ChunksHeld is the reply of GET /p2p/v1/chunks: which chunks of the current release a server holds.
type ChunksHeld struct {
	// List is the SHA-256 of the chunks.json the bitmap refers to.
	List string `json:"list"`
	// Have is a bitmap, base64: bit i (byte i/8, bit i%8 counted from the lowest) is set when chunk i is held.
	Have string `json:"have"`
}

// PeerInfo is the reply of GET /p2p/v1/info.
type PeerInfo struct {
	ServerID        string  `json:"serverId"`
	FullArchive     bool    `json:"fullArchive"`
	ManifestVersion *string `json:"manifestVersion"`
	AcceptsPush     bool    `json:"acceptsPush"`
	Version         string  `json:"version"`
}

// trimJSON is for log lines: a short, one-line excerpt of a reply, with control characters removed.
func trimJSON(b []byte) string {
	return clean(string(bytes.TrimSpace(b)), 200)
}

// isShortText is the directory's rule for versions: letters, digits and . _ + -, 1 to 40 of them.
func isShortText(s string) bool {
	if len(s) == 0 || len(s) > 40 {
		return false
	}

	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '+' || r == '-') {
			return false
		}
	}

	return true
}

// SignatureWindow is how far a signed request's timestamp may be from this machine's clock.
const SignatureWindow = 5 * time.Minute

// VerifyRequest checks the headers of a signed request (see SignHeaders) against the public key of the server that sent it.
func VerifyRequest(pub ed25519.PublicKey, method, pathWithQuery string, h http.Header, body []byte, now time.Time) error {
	ts, err := strconv.ParseInt(h.Get(HeaderTimestamp), 10, 64)
	if err != nil {
		return errors.New("no timestamp")
	}

	if d := now.Sub(time.Unix(ts, 0)); d > SignatureWindow || d < -SignatureWindow {
		return errors.New("the timestamp is too far from this machine's clock")
	}

	sig, err := base64.StdEncoding.DecodeString(h.Get(HeaderSignature))
	if err != nil || len(pub) != ed25519.PublicKeySize || !ed25519.Verify(pub, SignedText(method, pathWithQuery, ts, body), sig) {
		return errors.New("bad signature")
	}

	return nil
}
