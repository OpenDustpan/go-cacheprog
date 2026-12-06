// Package prog answers the GOCACHEPROG requests of the go command (or of
// golangci-lint). It reads from the local store first, then from the remote
// cache. A put goes to the local store at once and to the remote cache in
// the background.
//
// The remote cache is optional. Each remote failure is a miss, never an
// error, so a slow or down server cannot fail a build. After maxFailures
// failures in a row, the program stops using the remote cache and writes
// the outage into the local cache directory. The next go commands skip the
// remote cache until the outage ends: 1 minute after the first cut-off, then
// twice as long each time up to 15 minutes. The first answer from the
// server removes the outage.
package prog

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OpenDustpan/go-cacheprog/internal/entry"
	"github.com/OpenDustpan/go-cacheprog/internal/local"
	"github.com/OpenDustpan/go-cacheprog/internal/protocol"
	"github.com/OpenDustpan/go-cacheprog/internal/remote"
)

const (
	maxFailures = 5
	minBackoff  = time.Minute
	maxBackoff  = 15 * time.Minute
)

// Remote is the part of the remote client that prog uses.
type Remote interface {
	GetResult(ctx context.Context, id entry.ID, fill func(entry.Entry, io.Reader) error) error
	HasOutput(ctx context.Context, id entry.ID) (bool, error)
	PutOutput(ctx context.Context, id entry.ID, path string, size int64) error
	PutAction(ctx context.Context, id entry.ID, e entry.Entry) error
}

// Options configure Run.
type Options struct {
	Local *local.Store
	// Remote is nil for a local cache only.
	Remote Remote
	// ReadOnly reads from the remote cache but never writes to it.
	ReadOnly bool
	// Uploads is the number of uploads that run at the same time.
	Uploads int
	// FlushTimeout limits the wait for the uploads at close.
	FlushTimeout time.Duration
	// RequestTimeout limits each remote get.
	RequestTimeout time.Duration
	// TrimAge is the age after which Trim removes a local file; 0 is off.
	TrimAge time.Duration
	// Log gets warnings, and with Verbose a summary at close. The go
	// command shows it on its stderr, so prog writes little.
	Log     io.Writer
	Verbose bool
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

// Stats counts what Run did.
type Stats struct {
	Gets, LocalHits, RemoteHits, Misses atomic.Int64
	// SkippedForOutage is 1 if a remembered outage kept the remote cache
	// off for the whole run.
	SkippedForOutage             atomic.Int64
	Puts, Uploads, UploadSkips   atomic.Int64
	RemoteErrors, DroppedUploads atomic.Int64
	DownloadBytes, UploadBytes   atomic.Int64
	// FailedUploads counts the uploads that ended with an error.
	FailedUploads atomic.Int64
	// LocalBytes counts the output bytes written to the local cache, by
	// puts and by gets from the remote cache.
	LocalBytes atomic.Int64
	// TrimRuns is 1 if Trim ran at close; TrimFiles and TrimBytes tell
	// what it removed.
	TrimRuns, TrimFiles, TrimBytes atomic.Int64
}

type upload struct {
	action entry.ID
	e      entry.Entry
	path   string
}

type runner struct {
	opts     Options
	ctx      context.Context
	out      *bufio.Writer
	outMu    sync.Mutex
	handlers sync.WaitGroup
	uploads  chan upload
	workers  sync.WaitGroup
	// pending counts the uploads in the queue or in progress.
	pending  atomic.Int64
	failures atomic.Int64
	off      atomic.Bool
	warned   atomic.Bool
	// downKnown is set while the local cache holds an outage that this run
	// has not cleared yet.
	downKnown atomic.Bool
	stats     Stats
}

// Run answers requests from in on out until close or the end of in.
func Run(ctx context.Context, in io.Reader, out io.Writer, opts Options) (*Stats, error) {
	if opts.Local == nil {
		return nil, errors.New("prog: no local store")
	}
	if opts.Uploads <= 0 {
		opts.Uploads = 8
	}
	if opts.Log == nil {
		opts.Log = io.Discard
	}
	if opts.RequestTimeout <= 0 {
		opts.RequestTimeout = 30 * time.Second
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	r := &runner{opts: opts, ctx: ctx, out: bufio.NewWriter(out)}
	if opts.Remote != nil {
		if d, ok := opts.Local.ReadDown(); ok {
			r.downKnown.Store(true)
			if opts.Now().Before(d.Until) {
				r.off.Store(true)
				r.stats.SkippedForOutage.Store(1)
				if opts.Verbose {
					_, _ = fmt.Fprintf(opts.Log, "go-cacheprog: remote cache skipped until %s after an outage\n", d.Until.UTC().Format(time.RFC3339))
				}
			}
		}
	}
	if opts.Remote != nil && !opts.ReadOnly {
		r.uploads = make(chan upload, 4096)
		for i := 0; i < opts.Uploads; i++ {
			r.workers.Add(1)
			go r.uploadWorker()
		}
	}
	if err := r.send(protocol.Response{KnownCommands: []string{protocol.CmdGet, protocol.CmdPut, protocol.CmdClose}}); err != nil {
		return &r.stats, err
	}
	dec := json.NewDecoder(bufio.NewReaderSize(in, 1<<20))
	for {
		var req protocol.Request
		if err := dec.Decode(&req); err != nil {
			r.finish()
			if errors.Is(err, io.EOF) {
				return &r.stats, nil
			}
			return &r.stats, fmt.Errorf("read a request: %w", err)
		}
		switch req.Command {
		case protocol.CmdGet:
			r.handlers.Add(1)
			go func() { defer r.handlers.Done(); r.get(req) }()
		case protocol.CmdPut:
			var body []byte
			if req.BodySize > 0 {
				if req.BodySize > entry.MaxOutputSize {
					r.finish()
					return &r.stats, fmt.Errorf("put %d: body of %d bytes is too large", req.ID, req.BodySize)
				}
				// encoding/json decodes the base64 string into the bytes.
				if err := dec.Decode(&body); err != nil {
					r.finish()
					return &r.stats, fmt.Errorf("read the body of put %d: %w", req.ID, err)
				}
			}
			r.handlers.Add(1)
			go func() { defer r.handlers.Done(); r.put(req, body) }()
		case protocol.CmdClose:
			r.finish()
			return &r.stats, r.send(protocol.Response{ID: req.ID})
		default:
			if err := r.send(protocol.Response{ID: req.ID, Err: "unknown command"}); err != nil {
				return &r.stats, err
			}
		}
	}
}

func (r *runner) send(res protocol.Response) error {
	data, err := json.Marshal(res)
	if err != nil {
		return err
	}
	r.outMu.Lock()
	defer r.outMu.Unlock()
	if _, err := r.out.Write(append(data, '\n')); err != nil {
		return err
	}
	return r.out.Flush()
}

// finish waits for the requests, then for the uploads up to FlushTimeout,
// then trims the local store.
func (r *runner) finish() {
	r.handlers.Wait()
	if r.uploads != nil {
		close(r.uploads)
		done := make(chan struct{})
		go func() { r.workers.Wait(); close(done) }()
		timeout := r.opts.FlushTimeout
		if timeout <= 0 {
			timeout = 30 * time.Second
		}
		select {
		case <-done:
		case <-time.After(timeout):
			// The uploads that did not end are dropped with the process.
			r.stats.DroppedUploads.Add(r.pending.Load())
			_, _ = fmt.Fprintf(r.opts.Log, "go-cacheprog: stopped waiting for uploads after %s\n", timeout)
		}
	}
	res, err := r.opts.Local.Trim(r.opts.TrimAge)
	if res.Ran {
		r.stats.TrimRuns.Store(1)
		r.stats.TrimFiles.Add(int64(res.Files))
		r.stats.TrimBytes.Add(res.Bytes)
	}
	if err != nil {
		_, _ = fmt.Fprintf(r.opts.Log, "go-cacheprog: trim of the local cache failed: %v\n", err)
	} else if r.opts.Verbose && res.Ran {
		_, _ = fmt.Fprintf(r.opts.Log, "go-cacheprog: trim removed %d files, %d bytes\n", res.Files, res.Bytes)
	}
	if r.opts.Verbose {
		s := &r.stats
		_, _ = fmt.Fprintf(r.opts.Log, "go-cacheprog: gets %d (local %d, remote %d, miss %d), puts %d, uploads %d (skipped %d, dropped %d), remote errors %d, down %d B, up %d B\n",
			s.Gets.Load(), s.LocalHits.Load(), s.RemoteHits.Load(), s.Misses.Load(), s.Puts.Load(),
			s.Uploads.Load(), s.UploadSkips.Load(), s.DroppedUploads.Load(), s.RemoteErrors.Load(),
			s.DownloadBytes.Load(), s.UploadBytes.Load())
	}
}

// remoteOn tells if the remote cache is in use.
func (r *runner) remoteOn() bool { return r.opts.Remote != nil && !r.off.Load() }

func (r *runner) fail(err error) {
	r.stats.RemoteErrors.Add(1)
	if r.failures.Add(1) >= maxFailures && !r.off.Swap(true) {
		backoff := minBackoff
		if d, ok := r.opts.Local.ReadDown(); ok {
			if prev, err := time.ParseDuration(d.Backoff); err == nil {
				backoff = min(max(2*prev, minBackoff), maxBackoff)
			}
		}
		until := r.opts.Now().Add(backoff)
		if werr := r.opts.Local.WriteDown(local.Down{Until: until, Backoff: backoff.String()}); werr == nil {
			r.downKnown.Store(true)
		}
		if !r.warned.Swap(true) {
			_, _ = fmt.Fprintf(r.opts.Log, "go-cacheprog: remote cache off until %s after %d failures in a row: %v\n",
				until.UTC().Format(time.RFC3339), maxFailures, err)
		}
	}
}

// ok records an answer from the server, also a 404.
func (r *runner) ok() {
	r.failures.Store(0)
	if r.downKnown.Swap(false) {
		r.opts.Local.ClearDown()
	}
}

func (r *runner) get(req protocol.Request) {
	r.stats.Gets.Add(1)
	miss := protocol.Response{ID: req.ID, Miss: true}
	action, err := entry.IDFromBytes(req.ActionID)
	if err != nil {
		_ = r.send(protocol.Response{ID: req.ID, Err: err.Error()})
		return
	}
	if e, path, err := r.opts.Local.GetAction(action); err == nil {
		r.stats.LocalHits.Add(1)
		_ = r.send(hit(req.ID, e, path))
		return
	}
	if !r.remoteOn() {
		r.stats.Misses.Add(1)
		_ = r.send(miss)
		return
	}
	e, path, err := r.fetch(action)
	if err != nil {
		if errors.Is(err, remote.ErrNotFound) {
			r.ok()
		} else {
			r.fail(err)
		}
		r.stats.Misses.Add(1)
		_ = r.send(miss)
		return
	}
	r.ok()
	r.stats.RemoteHits.Add(1)
	_ = r.send(hit(req.ID, e, path))
}

// fetch gets the entry of an action and its output from the remote cache
// in one request. If the local store has the output already, it does not
// read the output. The local store checks the size and the SHA-256 of the
// output before it keeps it.
func (r *runner) fetch(action entry.ID) (entry.Entry, string, error) {
	ctx, cancel := context.WithTimeout(r.ctx, r.opts.RequestTimeout)
	defer cancel()
	var e entry.Entry
	var path string
	err := r.opts.Remote.GetResult(ctx, action, func(got entry.Entry, body io.Reader) error {
		e = got
		if p, ok := r.opts.Local.HasOutput(e.Output, e.Size); ok {
			path = p
			return nil
		}
		// For an empty output the body is empty: the server keeps no empty
		// outputs, and PutOutput refuses any byte after the size.
		p, err := r.opts.Local.PutOutput(e.Output, e.Size, body)
		if err != nil {
			return err
		}
		path = p
		r.stats.DownloadBytes.Add(e.Size)
		r.stats.LocalBytes.Add(e.Size)
		return nil
	})
	if err != nil {
		return entry.Entry{}, "", err
	}
	if err := r.opts.Local.PutAction(action, e); err != nil {
		return entry.Entry{}, "", err
	}
	return e, path, nil
}

func hit(id int64, e entry.Entry, path string) protocol.Response {
	t := e.Time
	return protocol.Response{ID: id, OutputID: e.Output[:], Size: e.Size, Time: &t, DiskPath: path}
}

func (r *runner) put(req protocol.Request, body []byte) {
	r.stats.Puts.Add(1)
	action, err := entry.IDFromBytes(req.ActionID)
	if err != nil {
		_ = r.send(protocol.Response{ID: req.ID, Err: err.Error()})
		return
	}
	output, err := entry.IDFromBytes(req.OutputID)
	if err != nil {
		_ = r.send(protocol.Response{ID: req.ID, Err: err.Error()})
		return
	}
	size := int64(len(body))
	path, err := r.opts.Local.PutOutput(output, size, bytes.NewReader(body))
	if err != nil {
		_ = r.send(protocol.Response{ID: req.ID, Err: err.Error()})
		return
	}
	r.stats.LocalBytes.Add(size)
	e := entry.Entry{Output: output, Size: size, Time: time.Now().UTC()}
	if err := r.opts.Local.PutAction(action, e); err != nil {
		_ = r.send(protocol.Response{ID: req.ID, Err: err.Error()})
		return
	}
	_ = r.send(protocol.Response{ID: req.ID, DiskPath: path})
	if r.uploads != nil && r.remoteOn() {
		r.pending.Add(1)
		select {
		case r.uploads <- upload{action: action, e: e, path: path}:
		default:
			r.pending.Add(-1)
			r.stats.DroppedUploads.Add(1)
		}
	}
}

func (r *runner) uploadWorker() {
	defer r.workers.Done()
	for u := range r.uploads {
		r.work(u)
		r.pending.Add(-1)
	}
}

func (r *runner) work(u upload) {
	if !r.remoteOn() {
		r.stats.DroppedUploads.Add(1)
		return
	}
	if err := r.upload(u); err != nil {
		r.stats.FailedUploads.Add(1)
		r.fail(err)
		return
	}
	r.ok()
}

// upload sends the output if the server does not have it, then the entry.
// The entry goes last, so the server never points to a missing output.
func (r *runner) upload(u upload) error {
	ctx, cancel := context.WithTimeout(r.ctx, 5*time.Minute)
	defer cancel()
	if u.e.Size > 0 {
		has, err := r.opts.Remote.HasOutput(ctx, u.e.Output)
		if err != nil {
			return err
		}
		if has {
			r.stats.UploadSkips.Add(1)
		} else {
			if err := r.opts.Remote.PutOutput(ctx, u.e.Output, u.path, u.e.Size); err != nil {
				return err
			}
			r.stats.UploadBytes.Add(u.e.Size)
		}
	}
	if err := r.opts.Remote.PutAction(ctx, u.action, u.e); err != nil {
		return err
	}
	r.stats.Uploads.Add(1)
	return nil
}
