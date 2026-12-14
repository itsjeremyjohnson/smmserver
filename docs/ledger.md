# The activity ledger (SMM_SHARE_ACTIVITY=1)

New plays, clear times and stars happen after the 2021 archive was frozen. The ledger is how they travel between servers
without a central server holding them. It is **off by default** and needs the hub (on by default, see `SMM_HUB_URL`).

## What is written

Each server keeps one append-only, signed ledger of what happened on it (format: the hub design, section 4; the Go code is in
`server/ledger`, cross-checked byte for byte against the TypeScript reference in `smmhub/protocol`):

- `player`: a player was seen (and the hash of their Mii)
- `play`: one entry per player and level per session: attempts, clears, best clear time in milliseconds
- `star`
- `upload`: a player uploaded a level on this server (level ID in this server's range, hash of an upload blob holding the file's SHA-256, size, meta_binary and name)
- `withdraw`: the creator deleted that level in the game

Players are named by their **PNID** (public Pretendo username). Player IDs never leave the server, and only players with a real
Pretendo account are written. Anyone who copies a ledger sees those usernames and what the players played, which is why this is a
separate opt-in from sharing levels.

Entries are grouped in blocks of 256; every block and the head are signed with the server's key, and each block record includes
the hash of the previous one. A server that rewrites its history is caught by anyone who kept an earlier signed head.

## Files in `data/`

| path | content |
| --- | --- |
| `ledger/ledgers/<id>/` | this server's ledger and the copies of other servers' ledgers (`entries.bin`, `blocks.bin`, `head.bin`) |
| `ledger/blobs/` | blobs by SHA-256 (Miis, upload details) |
| `network.sqlite` | the network totals: the ledgers folded together; can be rebuilt from the ledgers at any time |

## How it travels

- Routes on the share listener (`/levels/v1/`): `ledger/heads`, `ledger/<id>/entries|blocks|head`, `blob/<sha256>`, and
  `POST ledger/<id>/push`. Everything served is signed by the server that wrote it, so any server's copy can be used.
- Every 5 minutes the server picks up to 3 sharing peers, copies the ledgers they hold (only up to each signed head, checked
  against the key the directory listed) and then adds everything up. It also pushes its own ledger to the same peers, which keeps it
  reachable for others even when nobody can connect to this server.
- Totals follow the design's rules: attempts and clears are sums; stars count each PNID once; the world record is the lowest
  clear time (ties: earliest entry, then lower server ID); uploads count only for the server whose ID is in the level ID. The
  result does not depend on the order ledgers arrive in. Banned servers and players from the signed moderation list are left out
  (a changed list triggers a recount).

## Not done yet

- A server that is not sharing can still push its ledger: the directory lists it without an address, and a server checks the push against the key it pinned for that server ID from the list. A server that joined since the receiver last fetched the list is refused until the receiver refreshes it (every 6 hours).
- The network totals are not shown in the game yet; local counters and ledger totals would double count, so display needs care.
- Uploads travel like this: the uploader writes the `upload` entry and keeps an upload blob; other servers copy both, fetch the level file from the uploader (or, failing that, two other servers that already imported it, through `level/<id>`), check it against the hash in the blob and import it, so it shows up in their course lists. The creator is a stand-in owner (a number from 2,000,000,000 up, `standin_owners` table) or their real PID if they have an account on that server; the profile and Mii come from the creator's `player` entry. A withdrawn level is hidden. Up to 20 levels are imported per 5-minute round.
- The uploader must be reachable for its levels to spread: a server that cannot be connected to only gets its levels out once another server has the file (not built: there is no file push yet).
- If the game's own profile object is not the 140-byte "BPFC" block, no Mii is recorded and other servers show the level without the creator's profile (untested against a real console).
- Untested on real consoles and across real machines.
