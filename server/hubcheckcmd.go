package main

import (
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/PretendoNetwork/super-mario-maker/hubclient"
)

const hubCheckUsage = `Usage:
  smm-server hub-check [directory URL]

Asks the network's directory (SMM_HUB_URL, or the URL given) for its peer list and tries every level seed in it the way this
server would: over the seed's own key, which must match the one the directory lists. Prints what each seed answered. It
joins nothing and announces nothing. A browser cannot open these addresses (it does not accept the seeds' certificates).
`

// runHubCheckCommand implements "smm-server hub-check". It returns the process exit code.
func runHubCheckCommand(args []string) int {
	dir := hubURL()
	if len(args) > 0 {
		if args[0] == "-h" || args[0] == "--help" {
			fmt.Print(hubCheckUsage)
			return 0
		}

		dir = args[0]
	}

	if dir == "" {
		fmt.Fprint(os.Stderr, hubCheckUsage)
		return 2
	}

	dir = strings.TrimRight(dir, "/")

	res, err := (&http.Client{Timeout: 20 * time.Second}).Get(dir + "/v1/peers")
	if err != nil {
		fmt.Fprintln(os.Stderr, "cannot reach the directory:", err)
		return 1
	}

	defer res.Body.Close()

	var list struct {
		Peers []hubclient.Peer `json:"peers"`
	}

	if b, err := io.ReadAll(io.LimitReader(res.Body, 8<<20)); err != nil || res.StatusCode != 200 || json.Unmarshal(b, &list) != nil {
		fmt.Fprintf(os.Stderr, "the directory's answer was not a peer list (HTTP %d)\n", res.StatusCode)
		return 1
	}

	fmt.Printf("%s lists %d server(s)\n", dir, len(list.Peers))

	seeds := hubclient.LevelSeeds(list.Peers)
	if len(seeds) == 0 {
		fmt.Println("no level seeds among them")
		return 0
	}

	client := hubclient.PinnedPeerHTTPClient(20*time.Second, func(hostPort string) ed25519.PublicKey {
		for _, s := range seeds {
			if s.HostPort == hostPort {
				return s.Key
			}
		}

		return nil
	})

	failed := 0

	for _, s := range seeds {
		r, err := client.Get(s.Base + "/levels/v1/info")
		if err != nil {
			fmt.Printf("  %s: FAILED: %v\n", s.Base, err)

			failed++

			continue
		}

		b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
		r.Body.Close()

		fmt.Printf("  %s: HTTP %d, key matches, %s\n", s.Base, r.StatusCode, strings.TrimSpace(string(b)))

		if r.StatusCode != 200 {
			failed++
		}

		// * the seed's record of one level carries the file's hash, and "where" names the servers that hold it
		var info struct {
			First int64 `json:"first"`
		}

		if json.Unmarshal(b, &info) == nil && info.First > 0 {
			for _, what := range []string{"record", "where"} {
				rr, err := client.Get(fmt.Sprintf("%s/levels/v1/%s/%d", s.Base, what, info.First))
				if err != nil {
					fmt.Printf("    %s/%d: FAILED: %v\n", what, info.First, err)

					continue
				}

				body, _ := io.ReadAll(io.LimitReader(rr.Body, 1<<20))
				rr.Body.Close()

				text := strings.TrimSpace(string(body))
				if what == "record" {
					var rec struct {
						SHA string `json:"sha256"`
					}

					_ = json.Unmarshal(body, &rec)
					text = fmt.Sprintf("level file hash %q", rec.SHA)
				}

				fmt.Printf("    %s/%d: HTTP %d, %s\n", what, info.First, rr.StatusCode, text)
			}
		}
	}

	if failed > 0 {
		return 1
	}

	return 0
}
