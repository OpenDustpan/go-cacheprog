package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/OpenDustpan/go-cacheprog/internal/local"
	"github.com/OpenDustpan/go-cacheprog/internal/stats"
)

// runStats prints the local cache and the sums of its stats file. It only
// reads files under the local cache directory and makes no connection.
func runStats(args []string, getenv func(string) string, w io.Writer, now time.Time) error {
	fset := flag.NewFlagSet("stats", flag.ContinueOnError)
	fset.SetOutput(w)
	asJSON := fset.Bool("json", false, "print JSON")
	if err := fset.Parse(args); errors.Is(err, flag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	if fset.NArg() > 0 {
		return fmt.Errorf("stats: unknown argument %q; use \"stats\" or \"stats -json\"", fset.Arg(0))
	}
	c, err := loadConfig(getenv)
	if err != nil {
		return err
	}
	root, err := local.OpenRoot(c.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("local cache directory %s does not exist; set GO_CACHEPROG_DIR", quote(c.dir))
	}
	if err != nil {
		return fmt.Errorf("open the local cache: %w", err)
	}
	defer func() { _ = root.Close() }()
	cache, err := stats.Walk(root)
	if err != nil {
		return fmt.Errorf("read the local cache: %w", err)
	}
	sum, err := stats.Summarize(root, now)
	if err != nil {
		return fmt.Errorf("read %s: %w", stats.FileName, err)
	}
	if *asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(newReport(c.dir, cache, sum))
	}
	printText(w, c.dir, cache, sum)
	return nil
}

type report struct {
	Cache        cacheReport  `json:"cache"`
	StatsFile    string       `json:"stats_file"`
	Last24h      totalsReport `json:"last_24h"`
	All          totalsReport `json:"all"`
	First        *time.Time   `json:"first_record"`
	Last         *time.Time   `json:"last_record"`
	SkippedLines int64        `json:"skipped_lines"`
}

type cacheReport struct {
	Dir    string     `json:"dir"`
	Bytes  int64      `json:"bytes"`
	Files  int64      `json:"files"`
	Oldest *time.Time `json:"oldest_file"`
	Newest *time.Time `json:"newest_file"`
}

type totalsReport struct {
	stats.Totals
	LocalHitRate  *float64 `json:"local_hit_rate"`
	RemoteHitRate *float64 `json:"remote_hit_rate"`
}

func newReport(dir string, c stats.Cache, s stats.Summary) report {
	return report{
		Cache:        cacheReport{Dir: dir, Bytes: c.Bytes, Files: c.Files, Oldest: timePtr(c.Oldest), Newest: timePtr(c.Newest)},
		StatsFile:    filepath.Join(dir, stats.FileName),
		Last24h:      newTotals(s.Last24h),
		All:          newTotals(s.All),
		First:        timePtr(s.First),
		Last:         timePtr(s.Last),
		SkippedLines: s.Skipped,
	}
}

func newTotals(t stats.Totals) totalsReport {
	r := totalsReport{Totals: t}
	if v, ok := t.LocalHitRate(); ok {
		r.LocalHitRate = &v
	}
	if v, ok := t.RemoteHitRate(); ok {
		r.RemoteHitRate = &v
	}
	return r
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

func printText(w io.Writer, dir string, c stats.Cache, s stats.Summary) {
	p := func(format string, a ...any) { _, _ = fmt.Fprintf(w, format+"\n", a...) }
	p("local cache: %s", quote(dir))
	p("local cache size: %s", byteCount(c.Bytes))
	p("local cache files: %d", c.Files)
	p("oldest file: %s", timeText(c.Oldest))
	p("newest file: %s", timeText(c.Newest))
	p("stats file: %s", quote(filepath.Join(dir, stats.FileName)))
	printTotals(p, "last 24 hours", s.Last24h)
	printTotals(p, "all records", s.All)
	p("all records, first: %s", timeText(s.First))
	p("all records, last: %s", timeText(s.Last))
	p("skipped lines: %d", s.Skipped)
}

func printTotals(p func(string, ...any), label string, t stats.Totals) {
	p("%s, processes: %d", label, t.Processes)
	p("%s, gets: %d", label, t.Gets)
	p("%s, local hit rate: %s", label, rateText(t.LocalHits, t.Gets))
	p("%s, remote hit rate: %s", label, rateText(t.RemoteHits, t.Gets))
	p("%s, misses: %d", label, t.Misses)
	p("%s, bytes from the remote cache: %s", label, byteCount(t.RemoteBytes))
	p("%s, bytes trimmed: %s", label, byteCount(t.TrimBytes))
}

func rateText(n, of int64) string {
	if of <= 0 {
		return "none (0 gets)"
	}
	return fmt.Sprintf("%.1f %% (%d of %d gets)", 100*float64(n)/float64(of), n, of)
}

func timeText(t time.Time) string {
	if t.IsZero() {
		return "none"
	}
	return t.UTC().Format(time.RFC3339)
}

// byteCount gives the exact number of bytes, and a binary unit for a
// number of 1 KiB or more.
func byteCount(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	v := float64(n)
	unit := "B"
	for _, u := range []string{"KiB", "MiB", "GiB", "TiB", "PiB", "EiB"} {
		if v < 1024 {
			break
		}
		v /= 1024
		unit = u
	}
	return fmt.Sprintf("%d B (%.1f %s)", n, v, unit)
}

// quote gives a path as it is, or quoted if it has a character that is not
// printable, so that a path cannot write control characters to a terminal.
func quote(s string) string {
	if strings.IndexFunc(s, func(r rune) bool { return !strconv.IsPrint(r) }) >= 0 {
		return strconv.Quote(s)
	}
	return s
}
