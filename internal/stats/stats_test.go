package stats_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/OpenDustpan/go-cacheprog/internal/local"
	"github.com/OpenDustpan/go-cacheprog/internal/stats"
)

var now = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

// openDir makes a local cache directory and opens its root.
func openDir(t *testing.T) (*os.Root, string) {
	t.Helper()
	dir := t.TempDir()
	if _, err := local.Open(dir); err != nil {
		t.Fatal(err)
	}
	root, err := local.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return root, dir
}

func record(at time.Time, gets, local, remote int64) stats.Record {
	r := stats.NewRecord(at)
	r.Gets, r.LocalHits, r.RemoteHits, r.Misses = gets, local, remote, gets-local-remote
	r.RemoteBytes = 100 * remote
	r.TrimBytes = 7
	return r
}

func line(t *testing.T, r stats.Record) string {
	t.Helper()
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestAppendThenSummarize(t *testing.T) {
	t.Parallel()
	root, _ := openDir(t)
	for _, r := range []stats.Record{
		record(now.Add(-48*time.Hour), 10, 2, 3),
		record(now.Add(-time.Hour), 10, 8, 1),
		record(now.Add(-time.Minute), 30, 20, 0),
	} {
		if err := stats.Append(root, r, stats.MaxFileSize); err != nil {
			t.Fatal(err)
		}
	}
	s, err := stats.Summarize(root, now)
	if err != nil {
		t.Fatal(err)
	}
	wantAll := stats.Totals{Processes: 3, Gets: 50, LocalHits: 30, RemoteHits: 4, Misses: 16, RemoteBytes: 400, TrimBytes: 21}
	want24 := stats.Totals{Processes: 2, Gets: 40, LocalHits: 28, RemoteHits: 1, Misses: 11, RemoteBytes: 100, TrimBytes: 14}
	if s.All != wantAll || s.Last24h != want24 || s.Skipped != 0 {
		t.Fatalf("summary = %+v", s)
	}
	if !s.First.Equal(now.Add(-48*time.Hour)) || !s.Last.Equal(now.Add(-time.Minute)) {
		t.Fatalf("first %s, last %s", s.First, s.Last)
	}
	if r, ok := s.Last24h.LocalHitRate(); !ok || r != 0.7 {
		t.Fatalf("local hit rate = %v, %v", r, ok)
	}
}

func TestSummarizeWithNoFile(t *testing.T) {
	t.Parallel()
	root, _ := openDir(t)
	s, err := stats.Summarize(root, now)
	if err != nil || s.All.Processes != 0 {
		t.Fatalf("summary = %+v, %v", s, err)
	}
	if _, ok := s.All.LocalHitRate(); ok {
		t.Fatal("a hit rate with no gets")
	}
}

// TestSummarizeSkipsHostileLines puts each hostile line between two good
// lines. Summarize must skip it, count it, and still read the good lines.
func TestSummarizeSkipsHostileLines(t *testing.T) {
	t.Parallel()
	good := record(now.Add(-time.Minute), 4, 1, 1)
	valid := line(t, good)
	for name, bad := range map[string]string{
		"bad JSON":       `{"v":1,"time":`,
		"not an object":  `[1,2,3]`,
		"binary":         "\x00\xff\x01",
		"unknown field":  strings.Replace(valid, `{"v":1`, `{"v":1,"url":"https://evil.example"`, 1),
		"other version":  strings.Replace(valid, `"v":1`, `"v":2`, 1),
		"no time":        `{"v":1,"gets":1}`,
		"negative count": strings.Replace(valid, `"gets":4`, `"gets":-4`, 1),
		"huge count":     strings.Replace(valid, `"trim_bytes":7`, `"trim_bytes":9223372036854775807`, 1),
		"more hits":      strings.Replace(valid, `"gets":4`, `"gets":1`, 1),
		"data after":     valid + ` {"v":1}`,
		"two records":    valid + valid,
		// A valid record made longer than the line limit with spaces: only
		// the length cap refuses it.
		"long line": valid[:len(valid)-1] + strings.Repeat(" ", stats.MaxLineSize) + "}",
		// A line of many MiB: Summarize must not hold it.
		"huge line": strings.Repeat("a", 8<<20),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, dir := openDir(t)
			data := valid + "\n" + bad + "\n" + valid + "\n"
			if err := os.WriteFile(filepath.Join(dir, stats.FileName), []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
			s, err := stats.Summarize(root, now)
			if err != nil {
				t.Fatal(err)
			}
			if s.Skipped != 1 || s.All.Processes != 2 || s.All.Gets != 8 {
				t.Fatalf("skipped %d, processes %d, gets %d; want 1, 2, 8", s.Skipped, s.All.Processes, s.All.Gets)
			}
		})
	}
}

func TestSummarizeCountsALongLastLineWithNoNewline(t *testing.T) {
	t.Parallel()
	root, dir := openDir(t)
	data := line(t, record(now, 1, 1, 0)) + "\n" + strings.Repeat("x", 3*stats.MaxLineSize)
	if err := os.WriteFile(filepath.Join(dir, stats.FileName), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := stats.Summarize(root, now)
	if err != nil || s.Skipped != 1 || s.All.Processes != 1 {
		t.Fatalf("summary = %+v, %v", s, err)
	}
}

func TestSumsStopAtTheLimit(t *testing.T) {
	t.Parallel()
	root, dir := openDir(t)
	r := stats.NewRecord(now)
	r.TrimBytes = 1 << 40
	var b strings.Builder
	for range 1 << 14 {
		b.WriteString(line(t, r) + "\n")
	}
	if err := os.WriteFile(filepath.Join(dir, stats.FileName), []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := stats.Summarize(root, now)
	if err != nil || s.All.TrimBytes < 0 || s.All.TrimBytes != 1<<54 {
		t.Fatalf("trim bytes = %d, %v", s.All.TrimBytes, err)
	}
}

// TestAppendKeepsTheFileBounded fails if Append does not shrink the file.
func TestAppendKeepsTheFileBounded(t *testing.T) {
	t.Parallel()
	root, dir := openDir(t)
	const maxSize = 4096
	n := 0
	for i := range 200 {
		if err := stats.Append(root, record(now.Add(time.Duration(i)*time.Second), int64(i), 0, 0), maxSize); err != nil {
			t.Fatal(err)
		}
		n = i
	}
	data, err := os.ReadFile(filepath.Join(dir, stats.FileName))
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > maxSize {
		t.Fatalf("stats file has %d bytes, want at most %d", len(data), maxSize)
	}
	s, err := stats.Summarize(root, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if s.Skipped != 0 || s.All.Processes == 0 || s.All.Processes >= 200 {
		t.Fatalf("skipped %d, processes %d", s.Skipped, s.All.Processes)
	}
	// The newest record stays.
	if !s.Last.Equal(now.Add(time.Duration(n) * time.Second)) {
		t.Fatalf("newest record at %s", s.Last)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "tmp", "*")); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
}

func TestAppendRefusesABadRecord(t *testing.T) {
	t.Parallel()
	root, dir := openDir(t)
	r := stats.NewRecord(now)
	r.Gets = -1
	if err := stats.Append(root, r, stats.MaxFileSize); err == nil {
		t.Fatal("Append of a negative counter = nil error")
	}
	if _, err := os.Stat(filepath.Join(dir, stats.FileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stats file made for a bad record: %v", err)
	}
}

// TestStatsFileGuards puts something other than a regular file at
// stats.jsonl. Append and Summarize must fail without a write or a read
// outside the cache directory, and without a block.
func TestStatsFileGuards(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		setup func(t *testing.T, dir, outside string)
	}{
		// os.Root refuses these two; the regular-file check refuses them too.
		"absolute symlink outside": {func(t *testing.T, dir, outside string) {
			symlink(t, outside, filepath.Join(dir, stats.FileName))
		}},
		"relative symlink outside": {func(t *testing.T, dir, outside string) {
			rel, err := filepath.Rel(dir, outside)
			if err != nil {
				t.Fatal(err)
			}
			symlink(t, rel, filepath.Join(dir, stats.FileName))
		}},
		// os.Root allows a link inside the root: only the regular-file check
		// refuses it.
		"symlink inside": {func(t *testing.T, dir, _ string) {
			if err := os.WriteFile(filepath.Join(dir, "a", "target"), []byte("x\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			symlink(t, filepath.Join("a", "target"), filepath.Join(dir, stats.FileName))
		}},
		"directory": {func(t *testing.T, dir, _ string) {
			if err := os.Mkdir(filepath.Join(dir, stats.FileName), 0o700); err != nil {
				t.Fatal(err)
			}
		}},
		// An open of a FIFO for writing blocks until a reader comes.
		"fifo": {func(t *testing.T, dir, _ string) {
			if err := syscall.Mkfifo(filepath.Join(dir, stats.FileName), 0o600); err != nil {
				t.Skipf("mkfifo: %v", err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, dir := openDir(t)
			outside := filepath.Join(t.TempDir(), "outside.jsonl")
			secret := line(t, record(now, 9, 9, 0)) + "\n"
			if err := os.WriteFile(outside, []byte(secret), 0o600); err != nil {
				t.Fatal(err)
			}
			tc.setup(t, dir, outside)
			if err := stats.Append(root, record(now, 1, 1, 0), stats.MaxFileSize); err == nil {
				t.Fatal("Append = nil error")
			}
			s, err := stats.Summarize(root, now)
			if err == nil {
				t.Fatalf("Summarize = %+v, nil error", s)
			}
			if s.All.Processes != 0 {
				t.Fatalf("Summarize read %d records through the link", s.All.Processes)
			}
			if data, _ := os.ReadFile(outside); string(data) != secret {
				t.Fatalf("file outside the cache changed: %q", data)
			}
		})
	}
}

func TestAppendToAReadOnlyDirectoryFails(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root can write to a read-only directory")
	}
	root, dir := openDir(t)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if err := stats.Append(root, record(now, 1, 1, 0), stats.MaxFileSize); err == nil {
		t.Fatal("Append to a read-only directory = nil error")
	}
}

func TestShrinkDoesNotFollowALinkInTmp(t *testing.T) {
	t.Parallel()
	root, dir := openDir(t)
	outside := t.TempDir()
	// tmp is a link out of the cache directory: the shrink must not write
	// its temporary file there.
	if err := os.Remove(filepath.Join(dir, "tmp")); err != nil {
		t.Fatal(err)
	}
	symlink(t, outside, filepath.Join(dir, "tmp"))
	big := bytes.Repeat([]byte(line(t, record(now, 1, 1, 0))+"\n"), 100)
	if err := os.WriteFile(filepath.Join(dir, stats.FileName), big, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := stats.Append(root, record(now, 1, 1, 0), 1024); err == nil {
		t.Fatal("Append with tmp outside = nil error")
	}
	if left, _ := os.ReadDir(outside); len(left) != 0 {
		t.Fatalf("files written outside the cache: %v", left)
	}
}

func TestWalkCountsRegularFilesOnly(t *testing.T) {
	t.Parallel()
	root, dir := openDir(t)
	old := now.Add(-72 * time.Hour)
	for name, size := range map[string]int{"a/1": 10, "o/2": 20, "tmp/3": 5} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	newest := filepath.Join(dir, "o", "2")
	if err := os.Chtimes(newest, now, now); err != nil {
		t.Fatal(err)
	}
	big := filepath.Join(t.TempDir(), "big")
	if err := os.WriteFile(big, make([]byte, 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	symlink(t, big, filepath.Join(dir, "o", "link"))
	symlink(t, filepath.Dir(big), filepath.Join(dir, "dirlink"))
	c, err := stats.Walk(root)
	if err != nil {
		t.Fatal(err)
	}
	if c.Files != 3 || c.Bytes != 35 || !c.Oldest.Equal(old) || !c.Newest.Equal(now) {
		t.Fatalf("cache = %+v", c)
	}
}

func symlink(t *testing.T, target, name string) {
	t.Helper()
	if err := os.Symlink(target, name); err != nil {
		t.Fatal(err)
	}
}
