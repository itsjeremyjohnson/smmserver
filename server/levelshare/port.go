package levelshare

import (
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
)

// RandomPort returns a random port from the range programs are given for outgoing connections (49152 to 65535), as torrent
// clients pick theirs: a well-known number such as 8443 is the first one scanners try, and can be blocked.
func RandomPort() int { return 49152 + rand.IntN(65536-49152) }

// SavedPort returns the port kept in path, or 0 if there is none.
func SavedPort(path string) int {
	if b, err := os.ReadFile(path); err == nil {
		if p, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && p >= 1024 && p <= 65535 {
			return p
		}
	}

	return 0
}

// SavePort keeps the port, so the server uses the same one next time.
func SavePort(path string, port int) {
	_ = os.WriteFile(path, []byte(strconv.Itoa(port)+"\n"), 0o644)
}
