# smmserver

A home server for **Super Mario Maker (Wii U)**. It stands in for the game's shut-down online service on your own
network, so Course World and the 100 Mario Challenge work again, filled with levels that volunteers archived before the
official servers closed.

It is one self-contained program: no database or other service to install. Play through [Cemu](https://cemu.info) or a
modded Wii U (Aroma + Inkay).

- **[Set up Cemu](docs/setup-cemu.md)**
- **[Set up a Wii U](docs/setup-wiiu.md)**

## Quick start

1. Download the zip for your system from the [latest release](https://github.com/littlefreak3000/smmserver/releases/latest),
   unzip it anywhere, and start `smm-server` (on Windows, double-click it; on Linux and macOS, `chmod +x` it first).
   - **Windows:** SmartScreen warns because the program isn't code-signed. Choose "More info", then "Run anyway".
   - **Firewall:** allow the server on your home network, or the console can't connect.
2. Leave the window open. It prints this computer's address and creates a `data` folder next to the program.
   - The first start fills a pool of archived levels in the background. Lists work after a few minutes.
   - The full pool (4,000 levels, about 190 MB) takes 2 to 3 hours and resumes after a restart.
3. Connect [Cemu](docs/setup-cemu.md) or a [Wii U](docs/setup-wiiu.md).
4. Stop the server with Ctrl+C. Copy the `data` folder only while the server is stopped.

`smm-server --help` lists the commands.

## Settings

All settings live in `data/settings.env`, which explains each one. Remove the `#` in front of a line, save, and restart.
You can also change them on the [web page](#web-page). Environment variables override the file.

| Setting | What it does | Default |
|---|---|---|
| `SMM_PUBLIC_HOST` | The address consoles and Cemu use to reach this computer (IPv4, at most 15 characters for Cemu) | detected |
| `SMM_FETCH` | `0` runs fully offline, using only levels already downloaded | on |
| `SMM_POOL_TARGET` | Levels kept ready in each of the four difficulty bands | 1000 |
| `SMM_POOL_BANDS` | Clear-rate edges of the difficulty bands, in percent, up to two decimals (`0.5,2,5`); the game's four difficulty buttons use these bands ([details](docs/difficulty.md)) | `5,20,50` |
| `SMM_DIFFICULTY_CEILING` | Highest clear rate, in percent, a level may have in difficulty lists; for example `80` drops very easy levels | 100 |
| `SMM_DIFFICULTY_FLOOR` | Lowest clear rate, in percent (up to two decimals), a level may have in difficulty lists; for example `0.4` drops the hardest levels and Super Expert starts there | 0 |
| `SMM_DIFFICULTY_PRIOR` | How clear rates with few attempts are adjusted: `MEAN,STRENGTH`, or `off` for raw clear rates ([details](docs/difficulty.md)) | `0.2,3` |
| `SMM_POOL_GROW_EVERY` / `_BY` / `SMM_POOL_MAX` | Slow growth of the pool while the server runs | 10m / 1 / 1000 |
| `SMM_CASTLE_FINISHER` | The last level of a 100 Mario Challenge is a castle level of the same difficulty, as on Nintendo's server; `0` lets it be any level | 1 |
| `SMM_PEERS` | Level seeds (`https://host`, comma separated) asked for levels before the API and the Wayback Machine, so a level a seed holds costs the archive services nothing | none |
| `SMM_HISTORY_LEVELS` | How many recently played levels per player random lists avoid (`off` for none) | 1000 |
| `SMM_CACHE_MAX_MB` | Disk limit for downloaded levels; the oldest are removed beyond it (starred and own levels are kept) | 0 (no limit) |
| `SMM_SERVER_ID` | Four hex digits put in the course ID of levels uploaded here (see [Course IDs](#course-ids)) | random, saved in `data/server_id.txt` |
| `SMM_PROXY_PRETENDO` | Wii U only: the console's own programs keep using Pretendo, and the server learns each account's player ID from it. `0` answers the game only ([details](docs/setup-wiiu.md#how-it-works)) | on |
| `SMM_WEB_PORT` / `SMM_WEB_HOST` | Web page port (`0` turns it off) and who may open it (empty = this computer only) | 8081 / this computer |
| `SMM_INDEX` | Path of a [whole-archive index](docs/whole-archive.md) | `data/index.sqlite` if present |
| `SMM_HUB_URL` | The [SMM Hub](https://github.com/littlefreak3000/smmhub) network of home servers this server joins (needs `SMM_PROXY_PRETENDO` on). Put another hub's address here to use it, or `off` to stay out | the built-in hub |
| `SMM_HUB_SYNC` | With the hub: copy the metadata of every archived level from the network ([whole-archive.md](docs/whole-archive.md#from-the-hub)) | `1` |
| `SMM_SHARE_URL` | With the hub: the public https address (ending in `/p2p/v1`) where other servers can fetch what this one holds; set it up with `SMM_SHARE_PORT` and `SMM_SHARE_MODE` (settings file) | off |
| `SMM_TRACE` | `1` logs every request the game makes, for troubleshooting | off |
| `SMM_DATA_DIR` | Use a different data folder | `./data` |

**Ports.** Account service TCP 8080 (`SMM_ACCOUNT_PORT`), Wii U proxy TCP 8888 (`SMM_PROXY_PORT`), course downloads
TCP 9000 (`SMM_S3_PORT`), game server UDP 60000 and 60001. Setting the account or proxy port to `0` turns that service
off.

## Accounts

The game logs in with the player ID stored in its account, and the server must assign that same ID to the account name.
The `account` command takes care of it:

```
smm-server account <name>                  # print the player ID for a name
smm-server account <path/account.dat>      # set an account file's player ID to match this server (Cemu)
smm-server account new <name> <mlc01>      # create a matching Cemu account
smm-server account adopt <account.dat>     # keep the player ID already in an account file (Wii U)
```

The server's keys are in `data/secrets.json`. Keep that file with your data: without it everyone has to log in again.

## Web page

**http://localhost:8081** has two tabs:

- **Levels:** every level the server holds. Search by name, maker or course ID, sort, and filter by clear rate. Click a
  level to see the whole course drawn, with its subworld, hidden blocks and pipe connections.
- **Settings:** every setting with its help text. Saving changes only the lines you edited. Changed settings take effect
  after a restart.

The page has no password and can change settings, so it only listens on this computer. `SMM_WEB_HOST=0.0.0.0` opens it to
your network.

## Where levels come from

The server fetches archived levels from two volunteer-run services, at a deliberately low rate:

- the metadata API behind [HerobrineTV's SMM1 Level Downloader](https://github.com/HerobrineTV/SMM1-Level-Downloader)
  (`api.bobac-analytics.com`), for each level's name, maker, clears, attempts, stars, world record and first clear;
- the Internet Archive's Wayback Machine (`web.archive.org`), for the original course files.

How the server uses them:

- **On demand.** When the game asks for a level the server doesn't have (for example, by course ID), the server fetches
  it in about a second and a half.
- **The pool.** Course World and the 100 Mario Challenge pick from a local pool, kept evenly stocked across four difficulty
  bands. Levels a player has played go to the back of their random lists.
- **Difficulty.** A level's place in the difficulty lists comes from its clear rate, adjusted when it has few attempts
  ([docs/difficulty.md](docs/difficulty.md)).
- **Makers.** Creator names, Miis and records come from the archive. The archive doesn't record countries, so flags are
  a guess based on each Mii's region.

The first full pool is about 10,000 API requests and 4,000 downloads, spread over a few hours, once per install. Lower
`SMM_POOL_TARGET` if that's more than you want to ask of these services.

## Course IDs

A course ID such as `9007-0000-00BB-FD3B` is a checksum followed by the level's data ID in hex. Archived levels all have
`0000` as the second group. Levels uploaded to this server get the server ID there instead (`SMM_SERVER_ID`, for example
`XXXX-A3F2-XXXX-XXXX`), so levels from different servers never collide. `smm-server code` converts between the two forms:

```
smm-server code 9007-0000-00BB-FD3B     # -> data ID 12320059
smm-server code 12320059                # -> 9007-0000-00BB-FD3B
```

## Playing the same levels everywhere

- **Challenge seeds.** Open `http://<server address>:8080/seed` and set a seed. Everyone who uses it gets the same
  "random" levels in the same order. Players on different servers match when their **challenge codes** (shown on the
  page) are the same.
- **Caches.** `smm-server cache build --seed "spring contest" --levels 400` downloads a set of levels that is identical on
  every computer that builds the same seed. You can also share it as a zip ([docs/cache.md](docs/cache.md)).
- **The whole archive.** With an index file, lists draw from all ~10 million archived levels and download only the ones
  that are played ([docs/whole-archive.md](docs/whole-archive.md)).

## Event courses

The game's event course menu is built from a list file, which you can write yourself with `smm-server events build`. See
[docs/event-courses.md](docs/event-courses.md).

## Security

There are **no passwords.** Anyone who can reach port 8080 can log in as any account, and the seed page and web page
are open too. Run the server on your home network only, and never forward its ports on your router.

## Development

Building needs Go 1.26 or newer. Release builds are static (`CGO_ENABLED=0`, pure-Go SQLite).

```
node tools/build-release.mjs                  # every platform, into dist/
node tools/build-release.mjs windows-amd64    # one platform
cd server && go build -o ../smm-server.exe .  # quick local build
```

Tests:

```
cd server && go test ./...    # the server
cd tools && node --test       # ASH0 codec and meta_binary
```

`tools/nex-smoke` holds end-to-end clients that talk to a running server the way the game does; see
[tools/README.md](tools/README.md). Tests that need a real course file are skipped unless you add one
(`server/levelimport/testdata/README.md`).

### Repository layout

```
server/   the server (Go)
tools/    ASH0 codec, course file builder, archive importer, release packaging, test clients
docs/     guides and the Cemu Mii face fix
fake-s3/  an older standalone S3 stand-in, kept for reference
```

`server/` is a fork of [Protarium-Network/super-mario-maker](https://github.com/Protarium-Network/super-mario-maker),
itself from [PretendoNetwork/super-mario-maker](https://github.com/PretendoNetwork/super-mario-maker). It was ported to
SQLite with a built-in S3, an account service, a Wii U proxy and archive fetching. Upstream is imported with
`git subtree`, so `git log server/` shows what changed here. To pull upstream changes:

```
git fetch upstream
git subtree pull --prefix=server upstream main -m "Merge upstream"
```

### Data folder

`data/catalog.sqlite` holds the catalog, `data/courses/` the level files, and `data/uploads/` levels uploaded to this
server. SQLite keeps recent changes in `catalog.sqlite-wal` while the server runs. Never delete the `-wal` or `-shm`
files by hand.

`data/log/` and the console never show other people's IP addresses: a server listed by the hub appears as `server 39F2` and
any other address as `visitor 3fa1` (a code that changes each run). Addresses on your own network are shown as they are.

## Licence

AGPL-3.0, like the project it is forked from ([LICENSE](LICENSE)). If you run a changed version for other people, you
must offer them its source code. The web page's level sprites come from HerobrineTV's SMM1 Level Downloader (MIT;
`server/webui/static/sprites/LICENSE-sprites.txt`).
