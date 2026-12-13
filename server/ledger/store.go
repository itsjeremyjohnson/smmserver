package ledger

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
)

// Store holds the ledgers this server knows (its own and copies of others', one folder each, named by server ID) and the blob
// store they share: the larger pieces of data an entry names by SHA-256 (a Mii, an upload's details).
type Store struct {
	dir string

	mu      sync.Mutex
	ledgers map[uint16]*Ledger
}

// maxBlob is the largest blob kept: the Mii (140 bytes) and the upload (148 bytes) blobs are the ones there are.
const maxBlob = 256

// OpenStore opens the store in dir, creating it if needed.
func OpenStore(dir string) (*Store, error) {
	if err := os.MkdirAll(filepath.Join(dir, "ledgers"), 0o755); err != nil {
		return nil, err
	}

	if err := os.MkdirAll(filepath.Join(dir, "blobs"), 0o755); err != nil {
		return nil, err
	}

	return &Store{dir: dir, ledgers: map[uint16]*Ledger{}}, nil
}

func ledgerDir(root string, server uint16) string {
	return filepath.Join(root, "ledgers", fmt.Sprintf("%04X", server))
}

// Ledger returns the ledger of a server, creating an empty one the first time.
func (s *Store) Ledger(server uint16) (*Ledger, error) {
	if server == 0 {
		return nil, errors.New("ledger: no server 0000")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if l, ok := s.ledgers[server]; ok {
		return l, nil
	}

	l, err := OpenLedger(ledgerDir(s.dir, server), server)
	if err != nil {
		return nil, err
	}

	s.ledgers[server] = l

	return l, nil
}

// Servers lists the servers whose ledgers are held, in ID order.
func (s *Store) Servers() []uint16 {
	ents, _ := os.ReadDir(filepath.Join(s.dir, "ledgers"))

	var out []uint16

	for _, e := range ents {
		if id, err := strconv.ParseUint(e.Name(), 16, 16); err == nil && e.IsDir() && id != 0 && len(e.Name()) == 4 {
			out = append(out, uint16(id))
		}
	}

	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })

	return out
}

// Close closes every open ledger.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	var errs []error

	for _, l := range s.ledgers {
		errs = append(errs, l.Close())
	}

	return errors.Join(errs...)
}

// PutBlob keeps a blob under its SHA-256.
func (s *Store) PutBlob(b []byte) ([32]byte, error) {
	sum := Sum(b)

	if len(b) == 0 || len(b) > maxBlob {
		return sum, fmt.Errorf("ledger: a blob is 1 to %d bytes", maxBlob)
	}

	path := s.blobPath(sum)
	if _, err := os.Stat(path); err == nil {
		return sum, nil
	}

	tmp := path + ".tmp"

	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return sum, err
	}

	return sum, os.Rename(tmp, path)
}

// Blob returns the blob with the given hash, if it is held.
func (s *Store) Blob(sum [32]byte) ([]byte, bool) {
	b, err := os.ReadFile(s.blobPath(sum))
	if err != nil || Sum(b) != sum {
		return nil, false
	}

	return b, true
}

func (s *Store) blobPath(sum [32]byte) string {
	return filepath.Join(s.dir, "blobs", fmt.Sprintf("%x", sum))
}

// Existing returns the ledger of a server only if this store already holds one (it never creates an empty ledger).
func (s *Store) Existing(server uint16) (*Ledger, bool) {
	if server == 0 {
		return nil, false
	}

	if _, err := os.Stat(ledgerDir(s.dir, server)); err != nil {
		return nil, false
	}

	l, err := s.Ledger(server)

	return l, err == nil
}

// Dir is the folder the store keeps its files in.
func (s *Store) Dir() string { return s.dir }
