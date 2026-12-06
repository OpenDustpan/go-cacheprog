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
)

func main() {
	if err := run(); err != nil {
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
	_, err = prog.Run(context.Background(), os.Stdin, os.Stdout, opts)
	return err
}
