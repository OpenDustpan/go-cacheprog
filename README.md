# go-cacheprog

A cache program for the go command and golangci-lint. It keeps a build cache
on the local disk and can share it with other machines through a remote cache
over HTTPS.

The go command starts it through `GOCACHEPROG`, golangci-lint through
`GOLANGCI_LINT_CACHEPROG`. It is a plain Go program with no dependencies
outside the standard library.

## Install

```sh
GOCACHEPROG= go install github.com/OpenDustpan/go-cacheprog/cmd/go-cacheprog@latest
```

Install it with `GOCACHEPROG` empty: if `GOCACHEPROG` names a program that
is not there yet, every go command fails. Set the variables only after the
install succeeds:

```sh
export GOCACHEPROG=go-cacheprog
export GOLANGCI_LINT_CACHEPROG=go-cacheprog
export GOFLAGS=-trimpath
```

Use `-trimpath` on every machine that shares a cache. Without it, the go
command puts the directory of each package into the cache key, and machines
with other checkout paths never share an entry.

Run `go-cacheprog` with no argument as the cache program. The only other
use is `go-cacheprog stats`; see [Local statistics](#local-statistics). Any
other argument is an error.

## Configuration

| Variable | Meaning | Default |
|---|---|---|
| `GO_CACHEPROG_DIR` | Local cache directory (absolute path) | `<user cache dir>/go-cacheprog` |
| `GO_CACHEPROG_URL` | Base URL of the remote namespace, for example `https://cache.example/v1/lane-au` | empty: local cache only |
| `GO_CACHEPROG_TOKEN` | Bearer token for the remote cache | empty: no `Authorization` header |
| `GO_CACHEPROG_READONLY` | `1`: read from the remote cache, never write to it | `0` |
| `GO_CACHEPROG_TRIM_AGE` | Remove local files that no build used for this time; `0` turns it off | `24h` |
| `GO_CACHEPROG_VERBOSE` | `1`: write a summary line to stderr at the end | `0` |

The URL must use https. Plain http is allowed only to a loopback address,
for tests.

## How it works

- **get:** the local cache first. On a local miss, one request to the
  remote cache gets the entry of the action and its output. If the local
  cache has the output already, the program closes the answer after the
  entry. The program checks the size and the SHA-256 of each output before it
  keeps it: the output ID is the SHA-256 of the output.
- **put:** the local cache at once, then the remote cache in the background.
  An upload asks first if the server has the output, and sends the entry
  last. At the end of the build, the program waits up to 30 seconds for the
  uploads.
- **Failures:** a remote failure is a miss, never an error, so a slow or down
  server cannot fail a build. Each request waits at most 10 seconds for the
  answer headers. After 5 failures in a row, the program stops using the
  remote cache, writes one line to stderr, and writes the outage to
  `remote-down.json` in the local cache directory. Each go command runs its
  own copy of the program, so the file is how later commands know: they skip
  the remote cache until the outage ends. The wait is 1 minute after the
  first cut-off and doubles each time up to 15 minutes. The first answer from
  the server (also a 404) removes the file.
- **Trim:** at most once an hour, at the end of a build, it removes the local
  files that no build used for `GO_CACHEPROG_TRIM_AGE`.

## Local statistics

At the end of each run, the program appends one JSON line with its counters
to `stats.jsonl` in the local cache directory. It writes no other file for
the statistics, and it sends them to no server: the statistics stay on the
machine. A failure to write the line never fails the build; with
`GO_CACHEPROG_VERBOSE=1` it writes the failure to stderr.

```json
{"v":1,"time":"2026-12-06T20:35:43.508Z","duration_ms":6507,"gets":178,"local_hits":0,"remote_hits":175,"misses":3,"remote_errors":0,"remote_bytes":31470301,"puts":5,"local_bytes":31524367,"uploads":5,"uploads_failed":0,"uploads_dropped":0,"trim_runs":1,"trim_files":0,"trim_bytes":0}
```

| Field | Meaning |
|---|---|
| `v` | Version of the line format, `1` |
| `time` | End of the run, UTC |
| `duration_ms` | Duration of the run, in milliseconds |
| `gets` | Get requests |
| `local_hits`, `remote_hits`, `misses` | Gets that the local cache answered, that the remote cache answered, and that neither answered |
| `remote_errors` | Remote requests that failed (a 404 is not an error) |
| `remote_bytes` | Output bytes read from the remote cache |
| `puts` | Put requests |
| `local_bytes` | Output bytes written to the local cache, by puts and by gets from the remote cache |
| `uploads` | Uploads to the remote cache that completed |
| `uploads_failed` | Uploads that failed |
| `uploads_dropped` | Uploads not done: the queue was full, the remote cache was off, or the 30-second wait at the end expired |
| `trim_runs` | `1` if the trim ran in this run, else `0` |
| `trim_files`, `trim_bytes` | Files and bytes that the trim removed |

When the file is larger than 1 MiB after an append, the program keeps only
the newest half of it. It writes the half to a temporary file and renames
it. When two runs end at the same time, a line can be lost in this step.

### The stats command

`go-cacheprog stats` prints the local cache and the sums of `stats.jsonl`.
It reads the same `GO_CACHEPROG_DIR`, reads only files in that directory,
changes nothing and connects to nothing. Each line gives one fact:

```text
local cache: /home/ci/.cache/go-cacheprog
local cache size: 31548463 B (30.1 MiB)
local cache files: 305
oldest file: 2026-12-06T20:35:36Z
newest file: 2026-12-06T20:35:43Z
stats file: /home/ci/.cache/go-cacheprog/stats.jsonl
last 24 hours, processes: 2
last 24 hours, gets: 357
last 24 hours, local hit rate: 49.9 % (178 of 357 gets)
last 24 hours, remote hit rate: 49.0 % (175 of 357 gets)
last 24 hours, misses: 4
last 24 hours, bytes from the remote cache: 31470301 B (30.0 MiB)
last 24 hours, bytes trimmed: 0 B
all records, processes: 2
all records, gets: 357
all records, local hit rate: 49.9 % (178 of 357 gets)
all records, remote hit rate: 49.0 % (175 of 357 gets)
all records, misses: 4
all records, bytes from the remote cache: 31470301 B (30.0 MiB)
all records, bytes trimmed: 0 B
all records, first: 2026-12-06T20:35:43Z
all records, last: 2026-12-06T20:35:43Z
skipped lines: 0
```

- The size and the file count include all regular files in the directory.
  Symbolic links are not followed.
- "Last 24 hours" counts the lines with a time in the 24 hours before now.
  "All records" counts all valid lines in the file.
- A hit rate is the part of the gets. With no gets, it is
  `none (0 gets)`.
- "Skipped lines" counts the lines that are not a valid record: bad JSON, an
  unknown field, a value out of range, or a line longer than 4096 bytes.

`go-cacheprog stats -json` prints the same facts as one JSON object, with
the bytes as numbers, the times in RFC 3339, and the hit rates from 0 to 1
(`null` with no gets).

The program reads and writes `stats.jsonl` only through the local cache
directory, and only if it is a regular file: a symbolic link or a directory
at that name is an error.

The program trusts the remote cache for the entries (which output belongs to
which action). Give write access only to machines that you trust for the
builds that read the cache.

## Remote cache API

One base URL for each namespace. Under it:

| Request | Answer |
|---|---|
| `GET {base}/r/{action ID}` | The entry as JSON on one line, `{"output":"<hex>","size":<n>,"time":"<RFC 3339>"}`, a newline, then the output; or 404 if the server has no entry or no output |
| `PUT {base}/a/{action ID}` | Write the entry |
| `HEAD {base}/o/{output ID}` | 200 if the server has the output, or 404 |
| `PUT {base}/o/{output ID}` | Write the output; the server must check that its SHA-256 is the output ID |

IDs are 64 lower-case hex characters. The server keeps no empty outputs: an
entry with size 0 is enough.

## License

Apache License 2.0. See [LICENSE](LICENSE).
