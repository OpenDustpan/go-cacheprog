// Command go-cacheprog is a cache program for the go command and for
// golangci-lint (GOCACHEPROG, GOLANGCI_LINT_CACHEPROG). It keeps a local
// cache on disk and can share it through a remote cache over HTTPS.
//
// Environment:
//
//	GO_CACHEPROG_DIR       local cache directory (default: <user cache dir>/go-cacheprog)
//	GO_CACHEPROG_URL       base URL of the remote namespace; empty: local cache only
//	GO_CACHEPROG_TOKEN     bearer token for the remote cache; empty: send none
//	GO_CACHEPROG_READONLY  1: never write to the remote cache
//	GO_CACHEPROG_TRIM_AGE  remove local files not used for this time (default 24h, 0: off)
//	GO_CACHEPROG_VERBOSE   1: write a summary to stderr at the end
//
// The go command and golangci-lint can share one local directory and one
// namespace: their action IDs do not overlap, and each file is written
// through a temporary file and a rename.
//
// At close, each process appends one line of counters to stats.jsonl in
// the local cache directory. "go-cacheprog stats" prints the size of the
// local cache and the sums of stats.jsonl. The stats never leave the
// machine.
//
// Usage:
//
//	go-cacheprog              run as the cache program of the go command
//	go-cacheprog stats [-json] print the local cache and its statistics
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/OpenDustpan/go-cacheprog/internal/local"
	"github.com/OpenDustpan/go-cacheprog/internal/prog"
	"github.com/OpenDustpan/go-cacheprog/internal/remote"
	"github.com/OpenDustpan/go-cacheprog/internal/stats"
)

func main() {
	var err error
	switch args := os.Args[1:]; {
	case len(args) == 0:
		err = run()
	case args[0] == "stats":
		err = runStats(args[1:], os.Getenv, os.Stdout, time.Now())
	default:
		err = fmt.Errorf("unknown command %q; use no argument, or \"stats [-json]\"", args[0])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "go-cacheprog:", err)
		os.Exit(1)
	}
}

type config struct {
	dir      string
	url      string
	token    string
	readOnly bool
	trimAge  time.Duration
	verbose  bool
}

func loadConfig(getenv func(string) string) (config, error) {
	c := config{
		dir:     getenv("GO_CACHEPROG_DIR"),
		url:     getenv("GO_CACHEPROG_URL"),
		token:   getenv("GO_CACHEPROG_TOKEN"),
		trimAge: 24 * time.Hour,
	}
	var err error
	if c.readOnly, err = parseBool(getenv, "GO_CACHEPROG_READONLY"); err != nil {
		return c, err
	}
	if c.verbose, err = parseBool(getenv, "GO_CACHEPROG_VERBOSE"); err != nil {
		return c, err
	}
	if v := getenv("GO_CACHEPROG_TRIM_AGE"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			return c, fmt.Errorf("GO_CACHEPROG_TRIM_AGE %q is not a duration of 0 or more, for example 24h", v)
		}
		c.trimAge = d
	}
	if c.dir == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			return c, fmt.Errorf("no GO_CACHEPROG_DIR and no user cache directory: %w", err)
		}
		c.dir = filepath.Join(base, "go-cacheprog")
	}
	if !filepath.IsAbs(c.dir) {
		return c, fmt.Errorf("GO_CACHEPROG_DIR %q is not an absolute path", c.dir)
	}
	return c, nil
}

func parseBool(getenv func(string) string, name string) (bool, error) {
	v := getenv(name)
	if v == "" {
		return false, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s %q is not 0 or 1", name, v)
	}
	return b, nil
}

func run() error {
	start := time.Now()
	c, err := loadConfig(os.Getenv)
	if err != nil {
		return err
	}
	store, err := local.Open(c.dir)
	if err != nil {
		return fmt.Errorf("open the local cache: %w", err)
	}
	opts := prog.Options{
		Local:        store,
		ReadOnly:     c.readOnly,
		TrimAge:      c.trimAge,
		FlushTimeout: 30 * time.Second,
		Log:          os.Stderr,
		Verbose:      c.verbose,
	}
	if c.url != "" {
		base, err := remote.ParseBase(c.url)
		if err != nil {
			return err
		}
		opts.Remote = remote.New(base, c.token, 10*time.Second)
	}
	st, err := prog.Run(context.Background(), os.Stdin, os.Stdout, opts)
	if st != nil {
		// The stats never fail the build: a failure is only logged.
		if serr := writeStats(store, st, start, time.Now()); serr != nil && c.verbose {
			fmt.Fprintln(os.Stderr, "go-cacheprog: write the stats:", serr)
		}
	}
	return err
}

// writeStats appends the counters of this process to the stats file in the
// local cache directory.
func writeStats(store *local.Store, st *prog.Stats, start, end time.Time) error {
	root, err := store.OpenRoot()
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	rec := stats.NewRecord(end)
	rec.DurationMS = end.Sub(start).Milliseconds()
	rec.Gets = st.Gets.Load()
	rec.LocalHits = st.LocalHits.Load()
	rec.RemoteHits = st.RemoteHits.Load()
	rec.Misses = st.Misses.Load()
	rec.RemoteErrors = st.RemoteErrors.Load()
	rec.RemoteBytes = st.DownloadBytes.Load()
	rec.Puts = st.Puts.Load()
	rec.LocalBytes = st.LocalBytes.Load()
	rec.Uploads = st.Uploads.Load()
	rec.UploadsFailed = st.FailedUploads.Load()
	rec.UploadsDropped = st.DroppedUploads.Load()
	rec.TrimRuns = st.TrimRuns.Load()
	rec.TrimFiles = st.TrimFiles.Load()
	rec.TrimBytes = st.TrimBytes.Load()
	return stats.Append(root, rec, stats.MaxFileSize)
}
