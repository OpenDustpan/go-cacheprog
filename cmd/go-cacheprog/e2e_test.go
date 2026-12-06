package main_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"

	"github.com/OpenDustpan/go-cacheprog/internal/fakeserver"
)

// TestGoBuildSharesTheCache runs the real go command twice with an empty
// local cache each time. The second build gets every entry from the remote
// cache that the first build filled.
func TestGoBuildSharesTheCache(t *testing.T) {
	if testing.Short() {
		t.Skip("builds with the real go command")
	}
	t.Parallel()
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go command on PATH")
	}
	tmp := t.TempDir()
	prog := filepath.Join(tmp, "go-cacheprog")
	if out, err := exec.Command(goBin, "build", "-o", prog, ".").CombinedOutput(); err != nil {
		t.Fatalf("build go-cacheprog: %v\n%s", err, out)
	}
	mod := filepath.Join(tmp, "mod")
	if err := os.MkdirAll(mod, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"go.mod":  "module example.test/hello\n\ngo 1.27\n",
		"main.go": "package main\n\nimport (\n\t\"encoding/json\"\n\t\"fmt\"\n)\n\nfunc main() { b, _ := json.Marshal(1); fmt.Println(string(b)) }\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(mod, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	srv := fakeserver.New(t)
	summary := regexp.MustCompile(`gets (\d+) \(local (\d+), remote (\d+), miss (\d+)\)`)
	build := func(n int) (gets, remote, miss int) {
		cmd := exec.Command(goBin, "build", "-o", filepath.Join(tmp, "hello"), ".")
		cmd.Dir = mod
		cmd.Env = append(os.Environ(),
			"GOCACHEPROG="+prog,
			"GOCACHE="+filepath.Join(tmp, "gocache", strconv.Itoa(n)),
			"GOFLAGS=-trimpath",
			"GO_CACHEPROG_URL="+srv.URL+"/v1/test",
			"GO_CACHEPROG_DIR="+filepath.Join(tmp, "local", strconv.Itoa(n)),
			"GO_CACHEPROG_VERBOSE=1",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go build %d: %v\n%s", n, err, out)
		}
		m := summary.FindSubmatch(out)
		if m == nil {
			t.Fatalf("go build %d: no summary in\n%s", n, out)
		}
		gets, _ = strconv.Atoi(string(m[1]))
		remote, _ = strconv.Atoi(string(m[3]))
		miss, _ = strconv.Atoi(string(m[4]))
		return gets, remote, miss
	}
	if gets, remote, _ := build(1); gets == 0 || remote != 0 {
		t.Fatalf("first build: gets %d, remote hits %d", gets, remote)
	}
	// The go command also looks up a few actions that it never stores, for
	// example the link of a binary for go build -o, so a few misses stay.
	gets, remote, miss := build(2)
	if remote == 0 || miss*20 > gets {
		t.Fatalf("second build: gets %d, remote hits %d, misses %d; want at least 95%% hits", gets, remote, miss)
	}
}
