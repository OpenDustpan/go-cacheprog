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
