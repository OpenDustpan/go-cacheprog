package main_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	buildOnce sync.Once
	progPath  string
	buildErr  error
	buildOut  []byte
)

// buildProg builds go-cacheprog once for the tests of this file.
func buildProg(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("builds go-cacheprog")
	}
	buildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "go-cacheprog-test-")
		if err != nil {
			buildErr = err
			return
		}
		progPath = filepath.Join(dir, "go-cacheprog")
		buildOut, buildErr = exec.Command("go", "build", "-o", progPath, ".").CombinedOutput()
	})
	if buildErr != nil {
		t.Fatalf("build go-cacheprog: %v\n%s", buildErr, buildOut)
	}
	return progPath
}

func TestMain(m *testing.M) {
	code := m.Run()
	if progPath != "" {
		_ = os.RemoveAll(filepath.Dir(progPath))
	}
	os.Exit(code)
}

// runProg runs the binary with only the environment that the test gives.
func runProg(t *testing.T, stdin string, env []string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	cmd := exec.Command(buildProg(t), args...)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir()}, env...)
	cmd.Stdin = strings.NewReader(stdin)
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err = cmd.Run()
	return o.String(), e.String(), err
}

const closeRequest = `{"ID":1,"Command":"close"}` + "\n"

func TestCloseAppendsOneStatsLine(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := []string{"GO_CACHEPROG_DIR=" + dir}
	for range 2 {
		if _, stderr, err := runProg(t, closeRequest, env); err != nil {
			t.Fatalf("run: %v\n%s", err, stderr)
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, "stats.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("stats.jsonl has %d lines, want 2:\n%s", len(lines), data)
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &rec); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"v", "time", "duration_ms", "gets", "local_hits", "remote_hits", "misses",
		"remote_errors", "remote_bytes", "puts", "local_bytes", "uploads", "uploads_failed",
		"uploads_dropped", "trim_runs", "trim_files", "trim_bytes"} {
		if _, ok := rec[k]; !ok {
			t.Errorf("record has no %q: %s", k, lines[1])
		}
	}
}

// TestStatsFailureNeverFailsTheBuild makes the stats file a directory, so
// the write fails. The program must still exit with success.
func TestStatsFailureNeverFailsTheBuild(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "stats.jsonl"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, stderr, err := runProg(t, closeRequest, []string{"GO_CACHEPROG_DIR=" + dir, "GO_CACHEPROG_VERBOSE=1"})
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	if !strings.Contains(stderr, "write the stats") {
		t.Fatalf("stderr has no stats error:\n%s", stderr)
	}
	_, stderr, err = runProg(t, closeRequest, []string{"GO_CACHEPROG_DIR=" + dir})
	if err != nil || stderr != "" {
		t.Fatalf("run without verbose: %v, stderr %q", err, stderr)
	}
}

func TestStatsCommand(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := []string{"GO_CACHEPROG_DIR=" + dir}
	if _, stderr, err := runProg(t, closeRequest, env); err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	recent := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	old := time.Now().UTC().Add(-72 * time.Hour).Format(time.RFC3339)
	extra := `{"v":1,"time":"` + recent + `","gets":10,"local_hits":6,"remote_hits":3,"misses":1,"remote_bytes":2048}` + "\n" +
		`{"v":1,"time":"` + old + `","gets":10,"local_hits":0,"remote_hits":0,"misses":10,"trim_bytes":5}` + "\n" +
		"not json\n"
	f, err := os.OpenFile(filepath.Join(dir, "stats.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(extra); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	out, stderr, err := runProg(t, "", env, "stats")
	if err != nil {
		t.Fatalf("stats: %v\n%s", err, stderr)
	}
	for _, want := range []string{
		"local cache: " + dir + "\n",
		"last 24 hours, processes: 2\n",
		"last 24 hours, gets: 10\n",
		"last 24 hours, local hit rate: 60.0 % (6 of 10 gets)\n",
		"last 24 hours, remote hit rate: 30.0 % (3 of 10 gets)\n",
		"last 24 hours, bytes from the remote cache: 2048 B (2.0 KiB)\n",
		"all records, processes: 3\n",
		"all records, misses: 11\n",
		"all records, bytes trimmed: 5 B\n",
		"skipped lines: 1\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("stats output has no %q:\n%s", want, out)
		}
	}

	out, stderr, err = runProg(t, "", env, "stats", "-json")
	if err != nil {
		t.Fatalf("stats -json: %v\n%s", err, stderr)
	}
	var rep struct {
		Cache struct {
			Dir   string
			Files int64
			Bytes int64
		}
		Last24h struct {
			Processes    int64
			LocalHitRate *float64 `json:"local_hit_rate"`
		} `json:"last_24h"`
		SkippedLines int64 `json:"skipped_lines"`
	}
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("stats -json: %v\n%s", err, out)
	}
	if rep.Cache.Dir != dir || rep.Cache.Files == 0 || rep.Cache.Bytes == 0 || rep.Last24h.Processes != 2 ||
		rep.Last24h.LocalHitRate == nil || *rep.Last24h.LocalHitRate != 0.6 || rep.SkippedLines != 1 {
		t.Fatalf("stats -json = %+v\n%s", rep, out)
	}
}

func TestStatsCommandErrors(t *testing.T) {
	t.Parallel()
	missing := filepath.Join(t.TempDir(), "missing")
	for name, tc := range map[string]struct {
		args []string
		env  []string
		want string
	}{
		"unknown command":  {[]string{"serve"}, nil, `unknown command "serve"`},
		"unknown argument": {[]string{"stats", "extra"}, nil, `unknown argument "extra"`},
		"unknown flag":     {[]string{"stats", "-yaml"}, nil, "flag provided but not defined"},
		"missing dir":      {[]string{"stats"}, []string{"GO_CACHEPROG_DIR=" + missing}, "does not exist"},
		"relative dir":     {[]string{"stats"}, []string{"GO_CACHEPROG_DIR=relative"}, "not an absolute path"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			out, stderr, err := runProg(t, "", tc.env, tc.args...)
			if err == nil {
				t.Fatalf("exit 0, want an error; stdout:\n%s", out)
			}
			if !strings.Contains(stderr+out, tc.want) {
				t.Fatalf("output has no %q:\n%s%s", tc.want, out, stderr)
			}
		})
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("stats made the missing directory: %v", err)
	}
}
