# The whole archive

The archive holds about 10 million levels (about 470 GB of level files). By default the server only offers the few
thousand levels in its pool. There are two ways to go further:

| You want | Use | Disk |
|---|---|---|
| Lists that draw from **every** level, with nothing to download by hand | **the hub** (below) | about 7 GB when complete, plus the levels played |
| The same, built yourself | **the index** (below) | about 4.5 GB, plus the levels played |
| Every level file on disk, for offline play | **the archive files** (below) | 556 GB, read in place |

Don't try `cache build --levels 10000000`. At the polite request rate, that takes about 230 days of constant downloads.

## From the hub

With the hub on (the default), the server copies the metadata of every archived level from the other servers in the network, a
few thousand levels at a time (`SMM_HUB_SYNC`, on by default). It works the same as an index you build yourself:

- On the first start it waits up to a minute for the first 30,000 levels, then starts.
- The rest arrives in the background: all of it in about 8 hours. The index is rebuilt as it grows, while the server runs.
- The copy is kept in `data/hub`: about 3 GB of metadata chunks plus the index built from them.
- Every chunk is checked against a list signed by the network's admin, whoever sent it.
- With `SMM_SHARE_URL`, the server passes its chunks on to other servers (see the settings file).

An index of your own (`data/index.sqlite` or `SMM_INDEX`) takes precedence: then nothing is synced.

## From the archive files

If you have downloaded the Archive Team's level archives (the `.7z` files that hold `course-<id>.bin` and
`course-<id>-metadata.json` for each level; they must be *stored*, not compressed), the server can use them as they are:

```
smm-server import-archive "D:\SMM Archive"
```

- It reads each archive once and writes `data/archive.sqlite`: where every level starts, plus the maker and clear rate from its
  metadata. That is about 1 GB for all 10 million levels. **Nothing is unpacked or copied**; the archives stay where they are.
- Then it ranks the levels by clear rate (a minute or two). The whole run takes from minutes to a few hours, mostly reading the
  archives; stopping it and running it again carries on where it stopped, and `--again` scans archives again.
- It also builds the whole-archive index, `data/index.sqlite` (about 4 GB for 10 million levels, a few minutes more). From then on
  the server acts like its own level API: random levels, difficulty lists and the newest and most-starred lists draw from **every**
  level, and a level's file is read from the archive file when someone plays it. `SMM_POOL_TARGET` is not used in this mode.
  `--no-index` skips it; the server then fills a pool of `SMM_POOL_TARGET` levels per band (read from the archive, no download)
  and lists draw from that pool only. An index you built yourself with `smm-server index` is never replaced.
- The server reads levels, their records and a maker's course list straight out of the archive files, **before** it asks other
  servers or the public archive services.
- Keep the drive plugged in while the server runs. If the drive letter changes, set `SMM_ARCHIVE_DIR` to the folder; without
  it the server logs a warning and carries on with the network and the public services.
- `smm-server import-archive --info` shows what was imported. Close the server while importing on the command line.

**Without the command line:** open the web page (http://localhost:8081), choose the **Archive** tab, type the folder with the `.7z`
files (or press Browse) and press Import. It does the same work as the command, including the index, in the background and shows its progress; Stop ends it and the next Import carries
on where it stopped. When it says it is finished, restart the server to use the levels. If the server is already using an index
(`data/index.sqlite`), the page leaves the index as it is, because an open file cannot be replaced; to rebuild it, close the
server and use the command.

## Sharing levels with other servers

With the hub on (the default), a server finds level seeds through the network's directory and downloads from them. That is anonymous:
the server only receives, and its address is not announced.

A server can also give back, the way a torrent client does. Set `SMM_SHARE_LEVELS=1` (it is **off by default**) and the server:

- asks your router (UPnP) to open one TCP port and tells the directory its address. The port is a random high one, picked once
  and kept in `share_port.txt` (a well-known number such as 8443 is the first one scanners try); `SMM_SHARE_LEVELS_PORT` sets one by hand;
- serves the archived levels it holds to other servers, over TLS with a certificate made from its hub key. Other servers check
  that key, so no domain name or certificate authority is needed. Players' own uploads are never shared;
- tells a few seeds which levels it holds, so that a seed's answer to "who has level X?" can name it. A seed keeps only server
  IDs, never addresses. With the archive files imported (`import-archive`), that is **every level in them**: other servers can
  download any of those levels from you, read straight out of your 7z files. The first report takes about half an hour in the
  background and is repeated once a week. Keep the drive plugged in while sharing.

**Becoming a seed.** A sharing server that has imported the archive files (with their ranking) checks every 30 minutes whether it has
the whole archive. It compares its level count with the one in the admin-signed release, so no seed has to be online; with no
release it compares with what the seeds in the directory report. Once it has at least 99.9 % of that count it is a seed: it
answers what a seed answers (records, random levels by clear rate, a maker's levels, all read from its own 7z files), keeps the
list of who holds which level (`data/holders.sqlite`: servers report what they hold, signed with their key, and ask who has a
level) and is announced as holding the whole archive. If it falls behind it goes back to serving level files only.
`SMM_ACT_AS_SEED=1` says the server holds everything without comparing (for the first seed of a network).

Nothing in this needs one particular server: any synced server can be asked, so the network keeps working while at least one is
online. A server that cannot reach any seed still falls back to the other sources, the public archive services, as before.

When a server needs a level, the seed gives the level's record and a hash of its file, and names servers that hold it. The server
downloads the file from one of them and checks the hash, so a holder cannot hand out a changed level; if none answers, the seed
serves it. The more servers share, the less the seeds do.

This is how torrents work, and it has the same limit: a server that downloads from a holder learns that holder's address, and a
holder learns the addresses of the servers that fetch from it. Use a VPN if that matters to you, or leave sharing off. If the
router will not open a port (no UPnP, or a provider that shares one address between homes) the server logs why and carries on
downloading only.

## The source

The Archive Team saved the game's levels in 2021, as the archive.org item
[`super_mario_maker_courses_202105`](https://archive.org/details/super_mario_maker_courses_202105). It holds:

- `courses.jsonl.zst` (about 5.5 GB): one metadata record per level. This is what the index is built from.
- 1,000 `chunk*.warc.gz` files (about 540 MB each): the crawled level files.

The item is access-restricted: downloading needs an archive.org login. Enter your login only into archive.org's own
tools, never into this server.

## Building the index

1. Create an archive.org account and sign in.
2. Download **only** `courses.jsonl.zst`, not the whole item. You can use the `ia` tool (Python):
   ```
   pip install internetarchive
   ia configure
   ia download super_mario_maker_courses_202105 courses.jsonl.zst
   ```
   or save the file from the item's page in a signed-in browser.
3. Try a small piece first:
   ```
   smm-server index build --from super_mario_maker_courses_202105/courses.jsonl.zst --out try.sqlite --limit 1000
   ```
   If the records aren't recognised, the command lists the field names it found. Please report them in an issue.
4. Build the full index (minutes to tens of minutes):
   ```
   smm-server index build --from super_mario_maker_courses_202105/courses.jsonl.zst --out data/index.sqlite
   ```
   It prints how many levels it indexed, how many it skipped (levels with no attempts can't be placed by difficulty), and
   the index's **fingerprint**.
5. Restart the server. It uses `data/index.sqlite` automatically (or set `SMM_INDEX` to another path).

`smm-server index info data/index.sqlite` shows an index's level count, clear-rate spread and fingerprint. The builder
also reads `.jsonl` and `.jsonl.gz` files.

## Using the index

- Lists pick from every indexed level. The server downloads the picked levels in the background, and immediately when
  the game opens one.
- A level the Wayback Machine never captured is marked as unavailable and isn't offered again.
- `SMM_LIST_WAIT=<seconds>` makes a list wait that long for its levels to finish downloading.
- `SMM_CACHE_MAX_MB` keeps the downloaded levels within a disk limit.
- For [challenge seeds](../README.md#playing-the-same-levels-everywhere), everyone needs the same index. Compare
  fingerprints, or have one person build the index and share `index.sqlite`.
- An index isn't used in a data folder that holds a locked [cache](cache.md).

How the index works inside the server is described in [whole-archive-index.md](whole-archive-index.md).

## Becoming a seed without the archive files (SMM_BACKFILL=1)

If you do not have the Archive Team files, a server can collect the whole archive from the network instead. With
`SMM_SHARE_LEVELS=1` and `SMM_BACKFILL=1`:

1. It asks a seed for the IDs of its levels (`GET /levels/v1/ids?after=<id>`), 1000 at a time.
2. For each ID it does not hold it asks for the level's record and file, one level every `SMM_BACKFILL_PAUSE` (default
   500 ms: about two months for all 10.5 million). The file must match the hash in the record, and the record must be for
   that level, or it is refused and another seed is tried.
3. Levels are kept in `data/collected/collected-000001.pack`, `collected-000002.pack`, ... (level and record one after the other; a new file of
   about 1 GB is started when one is full, so there is no giant file) and indexed in `data/archive.sqlite`,
   so they are served to other servers (and reported as held) while the backfill runs.
4. When a seed lists no more IDs, it ranks the levels and writes a `backfill_done` note. At its next check (every 30 minutes) the
   server compares its level count with the signed release and the seeds, and once it matches it answers as a seed.

It resumes by itself after a restart (it goes through the IDs again and skips what it holds). Not covered: the whole-archive index
used for the course lists (`smm-server import-archive` builds it from the files), so a backfilled server does not use the
seed-based course lists yet.
