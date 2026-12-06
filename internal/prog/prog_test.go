package prog_test

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/OpenDustpan/go-cacheprog/internal/entry"
	"github.com/OpenDustpan/go-cacheprog/internal/fakeserver"
	"github.com/OpenDustpan/go-cacheprog/internal/local"
	"github.com/OpenDustpan/go-cacheprog/internal/prog"
	"github.com/OpenDustpan/go-cacheprog/internal/protocol"
	"github.com/OpenDustpan/go-cacheprog/internal/remote"
)

// goCmd plays the go command: it sends requests and reads the responses.
type goCmd struct {
	t     *testing.T
	in    *io.PipeWriter
	out   *bufio.Scanner
	next  int64
	done  chan error
	stats *prog.Stats
}

func start(t *testing.T, opts prog.Options) *goCmd {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	g := &goCmd{t: t, in: inW, out: bufio.NewScanner(outR), done: make(chan error, 1)}
	g.out.Buffer(make([]byte, 1<<20), 1<<20)
	go func() {
		st, err := prog.Run(context.Background(), inR, outW, opts)
		g.stats = st
		_ = outW.Close()
		g.done <- err
	}()
	first := g.read()
	if len(first.KnownCommands) != 3 {
		t.Fatalf("first response = %+v", first)
	}
	return g
}

func (g *goCmd) read() protocol.Response {
	g.t.Helper()
	if !g.out.Scan() {
		g.t.Fatalf("no response: %v", g.out.Err())
	}
	var res protocol.Response
	if err := json.Unmarshal(g.out.Bytes(), &res); err != nil {
		g.t.Fatal(err)
	}
	return res
}

func (g *goCmd) send(req protocol.Request, body []byte) protocol.Response {
	g.t.Helper()
	g.next++
	req.ID = g.next
	req.BodySize = int64(len(body))
	data, _ := json.Marshal(req)
	if _, err := g.in.Write(append(data, '\n')); err != nil {
		g.t.Fatal(err)
	}
	if len(body) > 0 {
		b, _ := json.Marshal(body)
		if _, err := g.in.Write(append(b, '\n')); err != nil {
			g.t.Fatal(err)
		}
	}
	res := g.read()
	if res.ID != req.ID {
		g.t.Fatalf("response ID %d, want %d", res.ID, req.ID)
	}
	return res
}

func (g *goCmd) close() *prog.Stats {
	g.t.Helper()
	g.send(protocol.Request{Command: protocol.CmdClose}, nil)
	_ = g.in.Close()
	if err := <-g.done; err != nil {
		g.t.Fatal(err)
	}
	return g.stats
}

func id(s string) []byte { sum := sha256.Sum256([]byte(s)); return sum[:] }

func newStore(t *testing.T) *local.Store {
	t.Helper()
	s, err := local.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func newRemote(t *testing.T, srv *fakeserver.Server) *remote.Client {
	t.Helper()
	base, err := remote.ParseBase(srv.URL + "/v1/ns")
	if err != nil {
		t.Fatal(err)
	}
	return remote.New(base, "", 5*time.Second)
}

func TestPutThenGetFromAnotherMachine(t *testing.T) {
	t.Parallel()
	srv := fakeserver.New(t)
	body := []byte("compiled package")

	a := start(t, prog.Options{Local: newStore(t), Remote: newRemote(t, srv)})
	res := a.send(protocol.Request{Command: protocol.CmdPut, ActionID: id("action"), OutputID: id(string(body))}, body)
	if res.Err != "" || res.DiskPath == "" {
		t.Fatalf("put = %+v", res)
	}
	if data, _ := os.ReadFile(res.DiskPath); string(data) != string(body) {
		t.Fatalf("put file = %q", data)
	}
	if st := a.close(); st.Uploads.Load() != 1 {
		t.Fatalf("uploads = %d, want 1", st.Uploads.Load())
	}

	b := start(t, prog.Options{Local: newStore(t), Remote: newRemote(t, srv)})
	res = b.send(protocol.Request{Command: protocol.CmdGet, ActionID: id("action")}, nil)
	if res.Miss || res.Size != int64(len(body)) {
		t.Fatalf("get = %+v", res)
	}
	if data, _ := os.ReadFile(res.DiskPath); string(data) != string(body) {
		t.Fatalf("get file = %q", data)
	}
	// The second get is a local hit and sends no request.
	before := srv.Count("GET r")
	res = b.send(protocol.Request{Command: protocol.CmdGet, ActionID: id("action")}, nil)
	if res.Miss || srv.Count("GET r") != before {
		t.Fatalf("second get = %+v, remote gets %d -> %d", res, before, srv.Count("GET r"))
	}
	st := b.close()
	if st.RemoteHits.Load() != 1 || st.LocalHits.Load() != 1 {
		t.Fatalf("remote hits %d, local hits %d", st.RemoteHits.Load(), st.LocalHits.Load())
	}
}

func TestUploadSkipsOutputTheServerHas(t *testing.T) {
	t.Parallel()
	srv := fakeserver.New(t)
	body := []byte("same output")
	a := start(t, prog.Options{Local: newStore(t), Remote: newRemote(t, srv)})
	a.send(protocol.Request{Command: protocol.CmdPut, ActionID: id("one"), OutputID: id(string(body))}, body)
	a.close()
	b := start(t, prog.Options{Local: newStore(t), Remote: newRemote(t, srv)})
	b.send(protocol.Request{Command: protocol.CmdPut, ActionID: id("two"), OutputID: id(string(body))}, body)
	st := b.close()
	if srv.Count("PUT o") != 1 || st.UploadSkips.Load() != 1 || srv.Objects("a") != 2 {
		t.Fatalf("output puts %d, skips %d, entries %d", srv.Count("PUT o"), st.UploadSkips.Load(), srv.Objects("a"))
	}
}

func TestDamagedRemoteOutputIsAMiss(t *testing.T) {
	t.Parallel()
	srv := fakeserver.New(t)
	out := entry.ID(sha256.Sum256([]byte("real output")))
	e, _ := entry.Entry{Output: out, Size: 11, Time: time.Now()}.Marshal()
	srv.Set("a", entry.ID(sha256.Sum256([]byte("action"))).String(), e)
	srv.Set("o", out.String(), []byte("evil output")) // same size, other content
	g := start(t, prog.Options{Local: newStore(t), Remote: newRemote(t, srv)})
	if res := g.send(protocol.Request{Command: protocol.CmdGet, ActionID: id("action")}, nil); !res.Miss {
		t.Fatalf("get of a damaged output = %+v, want a miss", res)
	}
	g.close()
}

func TestExtraBytesAfterRemoteOutputIsAMiss(t *testing.T) {
	t.Parallel()
	srv := fakeserver.New(t)
	out := entry.ID(sha256.Sum256([]byte("real output")))
	e, _ := entry.Entry{Output: out, Size: 11, Time: time.Now()}.Marshal()
	srv.Set("a", entry.ID(sha256.Sum256([]byte("action"))).String(), e)
	srv.Set("o", out.String(), []byte("real output and more"))
	g := start(t, prog.Options{Local: newStore(t), Remote: newRemote(t, srv)})
	if res := g.send(protocol.Request{Command: protocol.CmdGet, ActionID: id("action")}, nil); !res.Miss {
		t.Fatalf("get of an output with extra bytes = %+v, want a miss", res)
	}
	g.close()
}

func TestRemoteHitWithLocalOutputDownloadsNothing(t *testing.T) {
	t.Parallel()
	srv := fakeserver.New(t)
	body := []byte("shared output")
	a := start(t, prog.Options{Local: newStore(t), Remote: newRemote(t, srv)})
	a.send(protocol.Request{Command: protocol.CmdPut, ActionID: id("one"), OutputID: id(string(body))}, body)
	a.close()
	// b has the output locally from another action, then gets "one".
	b := start(t, prog.Options{Local: newStore(t), Remote: newRemote(t, srv)})
	b.send(protocol.Request{Command: protocol.CmdPut, ActionID: id("two"), OutputID: id(string(body))}, body)
	res := b.send(protocol.Request{Command: protocol.CmdGet, ActionID: id("one")}, nil)
	if res.Miss || res.Size != int64(len(body)) {
		t.Fatalf("get = %+v", res)
	}
	if st := b.close(); st.RemoteHits.Load() != 1 || st.DownloadBytes.Load() != 0 {
		t.Fatalf("remote hits %d, downloaded %d bytes, want 1 and 0", st.RemoteHits.Load(), st.DownloadBytes.Load())
	}
}

func TestRemoteFailuresAreMissesThenRemoteOff(t *testing.T) {
	t.Parallel()
	srv := fakeserver.New(t)
	srv.Fail = http.StatusInternalServerError
	var log strings.Builder
	g := start(t, prog.Options{Local: newStore(t), Remote: newRemote(t, srv), Log: &log})
	for i := 0; i < 10; i++ {
		res := g.send(protocol.Request{Command: protocol.CmdGet, ActionID: id(string(rune('a' + i)))}, nil)
		if !res.Miss || res.Err != "" {
			t.Fatalf("get %d = %+v, want a miss", i, res)
		}
	}
	g.close()
	if n := srv.Count("GET r"); n != 5 {
		t.Fatalf("remote gets = %d, want 5 before the remote cache is off", n)
	}
	if strings.Count(log.String(), "remote cache off") != 1 {
		t.Fatalf("log = %q", log.String())
	}
}

func TestReadOnlyNeverWrites(t *testing.T) {
	t.Parallel()
	srv := fakeserver.New(t)
	body := []byte("x")
	g := start(t, prog.Options{Local: newStore(t), Remote: newRemote(t, srv), ReadOnly: true})
	g.send(protocol.Request{Command: protocol.CmdPut, ActionID: id("a"), OutputID: id("x")}, body)
	g.close()
	if srv.Count("PUT a")+srv.Count("PUT o")+srv.Count("HEAD o") != 0 {
		t.Fatalf("read-only client wrote: %v", srv.Requests)
	}
}

func TestPutWithWrongOutputIDIsAnError(t *testing.T) {
	t.Parallel()
	srv := fakeserver.New(t)
	g := start(t, prog.Options{Local: newStore(t), Remote: newRemote(t, srv)})
	res := g.send(protocol.Request{Command: protocol.CmdPut, ActionID: id("a"), OutputID: id("not the body")}, []byte("body"))
	if res.Err == "" {
		t.Fatalf("put with a wrong output ID = %+v", res)
	}
	g.close()
	if srv.Objects("a")+srv.Objects("o") != 0 {
		t.Fatal("a bad put reached the server")
	}
}

func TestBadIDsAreErrors(t *testing.T) {
	t.Parallel()
	g := start(t, prog.Options{Local: newStore(t)})
	for _, req := range []protocol.Request{
		{Command: protocol.CmdGet, ActionID: []byte("short")},
		{Command: protocol.CmdPut, ActionID: []byte("short"), OutputID: id("")},
		{Command: protocol.CmdPut, ActionID: id("a"), OutputID: []byte("short")},
	} {
		if res := g.send(req, nil); res.Err == "" {
			t.Fatalf("%+v = %+v, want an error", req, res)
		}
	}
	if res := g.send(protocol.Request{Command: "bogus"}, nil); res.Err == "" {
		t.Fatal("unknown command gave no error")
	}
	g.close()
}

func TestEmptyOutput(t *testing.T) {
	t.Parallel()
	srv := fakeserver.New(t)
	a := start(t, prog.Options{Local: newStore(t), Remote: newRemote(t, srv)})
	a.send(protocol.Request{Command: protocol.CmdPut, ActionID: id("a"), OutputID: id("")}, nil)
	a.close()
	if srv.Count("PUT o") != 0 || srv.Objects("a") != 1 {
		t.Fatalf("requests %v", srv.Requests)
	}
	b := start(t, prog.Options{Local: newStore(t), Remote: newRemote(t, srv)})
	res := b.send(protocol.Request{Command: protocol.CmdGet, ActionID: id("a")}, nil)
	if res.Miss || res.Size != 0 || res.DiskPath == "" {
		t.Fatalf("get of an empty output = %+v", res)
	}
	b.close()
}

func TestOutageIsRememberedAcrossRuns(t *testing.T) {
	t.Parallel()
	srv := fakeserver.New(t)
	srv.Fail = http.StatusBadGateway
	store := newStore(t)
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	runGets := func(n int) *prog.Stats {
		g := start(t, prog.Options{Local: store, Remote: newRemote(t, srv), Now: clock})
		for i := 0; i < n; i++ {
			if res := g.send(protocol.Request{Command: protocol.CmdGet, ActionID: id(now.String() + string(rune('a'+i)))}, nil); !res.Miss {
				t.Fatalf("get = %+v, want a miss", res)
			}
		}
		return g.close()
	}

	// First run: 5 failures, then the outage is written for 1 minute.
	runGets(8)
	d, ok := store.ReadDown()
	if !ok || d.Backoff != "1m0s" || !d.Until.Equal(now.Add(time.Minute)) {
		t.Fatalf("outage = %+v, %v", d, ok)
	}
	// A run within the minute sends no request.
	before := srv.Count("GET r")
	if st := runGets(3); st.SkippedForOutage.Load() != 1 || srv.Count("GET r") != before {
		t.Fatalf("skipped %d, remote gets %d -> %d", st.SkippedForOutage.Load(), before, srv.Count("GET r"))
	}
	// After the minute, a run tries again, fails again, and doubles the wait.
	now = now.Add(2 * time.Minute)
	runGets(8)
	if d, _ := store.ReadDown(); d.Backoff != "2m0s" {
		t.Fatalf("backoff = %s, want 2m0s", d.Backoff)
	}
	// The wait stops growing at 15 minutes.
	for i := 0; i < 6; i++ {
		now = now.Add(time.Hour)
		runGets(8)
	}
	if d, _ := store.ReadDown(); d.Backoff != "15m0s" {
		t.Fatalf("backoff = %s, want 15m0s", d.Backoff)
	}
	// The server is back: the first answer, also a 404, removes the outage.
	srv.Fail = 0
	now = now.Add(time.Hour)
	runGets(1)
	if _, ok := store.ReadDown(); ok {
		t.Fatal("the outage stayed after the server answered")
	}
}

func TestDamagedOutageFileIsIgnored(t *testing.T) {
	t.Parallel()
	srv := fakeserver.New(t)
	store := newStore(t)
	if err := store.WriteDown(local.Down{Until: time.Now().Add(time.Hour), Backoff: "nonsense"}); err != nil {
		t.Fatal(err)
	}
	g := start(t, prog.Options{Local: store, Remote: newRemote(t, srv)})
	g.send(protocol.Request{Command: protocol.CmdGet, ActionID: id("a")}, nil)
	if st := g.close(); st.SkippedForOutage.Load() != 0 || srv.Count("GET r") != 1 {
		t.Fatalf("a damaged outage file kept the remote cache off")
	}
}

func TestStatsCountLocalBytesFailedUploadsAndTrim(t *testing.T) {
	t.Parallel()
	srv := fakeserver.New(t)
	srv.Fail = http.StatusInternalServerError
	body := []byte("output for the stats")
	g := start(t, prog.Options{Local: newStore(t), Remote: newRemote(t, srv), TrimAge: time.Hour})
	g.send(protocol.Request{Command: protocol.CmdPut, ActionID: id("action"), OutputID: id(string(body))}, body)
	st := g.close()
	if got := st.LocalBytes.Load(); got != int64(len(body)) {
		t.Fatalf("local bytes = %d, want %d", got, len(body))
	}
	if st.FailedUploads.Load() != 1 || st.Uploads.Load() != 0 {
		t.Fatalf("failed uploads %d, uploads %d, want 1 and 0", st.FailedUploads.Load(), st.Uploads.Load())
	}
	if st.TrimRuns.Load() != 1 {
		t.Fatalf("trim runs = %d, want 1", st.TrimRuns.Load())
	}
}

// stuckRemote never answers an upload until the test ends.
type stuckRemote struct{ release chan struct{} }

func (r stuckRemote) GetResult(context.Context, entry.ID, func(entry.Entry, io.Reader) error) error {
	return remote.ErrNotFound
}

func (r stuckRemote) HasOutput(context.Context, entry.ID) (bool, error) {
	<-r.release
	return true, nil
}

func (r stuckRemote) PutOutput(context.Context, entry.ID, string, int64) error { return nil }

func (r stuckRemote) PutAction(context.Context, entry.ID, entry.Entry) error { return nil }

func TestStatsCountUploadsDroppedAtClose(t *testing.T) {
	t.Parallel()
	rem := stuckRemote{release: make(chan struct{})}
	t.Cleanup(func() { close(rem.release) })
	g := start(t, prog.Options{Local: newStore(t), Remote: rem, Uploads: 1, FlushTimeout: 50 * time.Millisecond})
	for _, s := range []string{"one", "two", "three"} {
		g.send(protocol.Request{Command: protocol.CmdPut, ActionID: id(s), OutputID: id(s)}, []byte(s))
	}
	if st := g.close(); st.DroppedUploads.Load() != 3 {
		t.Fatalf("dropped uploads = %d, want 3", st.DroppedUploads.Load())
	}
}
