# tools

Developer tools for the server: converting SMMDB downloads into course files, packaging releases, and test clients that
talk to a running server the way the game does.

| File | What it does |
|---|---|
| `build-release.mjs` | Builds the release zips for every platform (or one: `node tools/build-release.mjs windows-amd64`) |
| `ash0.mjs` | ASH0 compressor and decompressor |
| `ash-ref/ref-decode.mjs` | A line-by-line port of SMMDB's reference decoder, used as a test oracle |
| `build-bin.mjs` | SMMDB zip or folder → `<id>.bin` (and optionally `<id>.jpg`), with CRC checks |
| `import-archive.mjs` | Builds a server data folder (catalog and course files) from SMMDB downloads |
| `export-catalog-jsonl.mjs`, `inspect-meta.mjs`, `meta.mjs` | Helpers for catalogs and `meta_binary` |
| `nex-smoke/` | Test clients (below) |

Run the tests with `node --test` in this folder.

## Course files (`<id>.bin`)

A course file is four ASH0-compressed sections with no header, in this order: `thumbnail0.tnl`, `course_data.cdt`,
`course_data_sub.cdt`, `thumbnail1.tnl`.

```
node build-bin.mjs "[942697] Some Level.zip" --out <folder>
node import-archive.mjs --archive my-archive --meta levels.json "[942697] Some Level.zip" ...
SMM_DATA_DIR=my-archive smm-server
```

Rebuilt files decode to the same content as the originals but aren't byte-identical, since a different compressor is
used. Levels the server fetches from the archive are the original files. `--jpg` is opt-in, because which thumbnail
becomes the `.jpg` isn't known.

## Test clients (`nex-smoke/`)

These act like the game against a server, using Kinnay's `nintendoclients` library.

```
node tools/nex-smoke/run-smoke.mjs --archive <archive> --level <id> --name "<level name>"
```

This starts a server on a copy of the archive, bound to 127.0.0.1. It then checks the account token, PRUDP and Kerberos
login, `get_meta`, `prepare_get_object`, a course download, `meta_binary`, `GetCustomRanking` and
`LatestCourseSearchObject`.

```
python tools/nex-smoke/nex_live.py --account http://127.0.0.1:8080 --ondemand <level id> --difficulty 300000000:1:49
python tools/nex-smoke/nex_live.py --account http://127.0.0.1:8080 --maker-of <id> --expect-ids <id>,<other-id> --download-id <other-id>
node tools/nex-smoke/run-seeds.mjs --index <index.sqlite>
```

- `nex_live.py` checks a running server:
  - `--ondemand` fetches a level the server doesn't have yet.
  - `--maker-of` looks up a numeric data ID and asks for its owner's first 100 courses with
    `FollowingsLatestCourseSearchObject`. It prints a JSON line with the count, IDs, owners, scores and list time.
    An empty list, duplicate IDs or a different owner fails the check. Optionally use `--expect-ids` to compare
    the exact set in any order and `--download-id` to fetch another listed course via `prepare_get_object`
    and check the HTTP status, size and ASH0 header.
  - `--difficulty` checks that a Mario Challenge request only returns levels in range.
- `run-seeds.mjs` checks challenge seeds with two players against an index-only server.

Both download real levels from the public archive services.

**Python setup** (3.12):

```
pip install setuptools wheel
pip install netifaces-plus
pip install --no-deps --no-build-isolation nintendoclients anynet
pip install pycryptodome "anyio~=4.0" pyopenssl multidict
```

**Client settings.** The library's defaults aren't Wii U settings. Use:
- `prudp.version = 1`;
- `nex.struct_header = 1`;
- `prudp.minor_version = 0`, because nex-go signs its SYN reply before applying a negotiated minor version;
- structure version 2 for search parameters, because with version 0 the server ignores the request's extra data.
