// Package stats keeps the local statistics of go-cacheprog. Each process
// appends one JSON line with its counters to stats.jsonl in the local cache
// directory. The stats command reads the file back and sums it.
//
// The statistics stay on the machine: this package only reads and writes
// files under the local cache directory, through an os.Root.
package stats

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"time"
)

const (
	// FileName is the name of the stats file in the local cache directory.
	FileName = "stats.jsonl"
	// MaxFileSize is the bound of the stats file. When an append makes the
	// file larger, Append keeps only the newest half.
	MaxFileSize = 1 << 20
	// MaxLineSize is the longest line that Summarize reads. A longer line is
	// skipped.
	MaxLineSize = 4096
	// maxCounter is the largest value that a counter in a record can have.
	// It keeps the sums of a full file far below the int64 limit.
	maxCounter = 1 << 40
	// version is the version of the record format.
	version = 1
)

// ErrNotRegular tells that the stats file is not a regular file, for
// example a symbolic link or a directory.
var ErrNotRegular = errors.New("stats file is not a regular file")

// Record is the line that one process writes at close.
type Record struct {
	Version        int       `json:"v"`
	Time           time.Time `json:"time"`
	DurationMS     int64     `json:"duration_ms"`
	Gets           int64     `json:"gets"`
	LocalHits      int64     `json:"local_hits"`
	RemoteHits     int64     `json:"remote_hits"`
	Misses         int64     `json:"misses"`
	RemoteErrors   int64     `json:"remote_errors"`
	RemoteBytes    int64     `json:"remote_bytes"`
	Puts           int64     `json:"puts"`
	LocalBytes     int64     `json:"local_bytes"`
	Uploads        int64     `json:"uploads"`
	UploadsFailed  int64     `json:"uploads_failed"`
	UploadsDropped int64     `json:"uploads_dropped"`
	TrimRuns       int64     `json:"trim_runs"`
	TrimFiles      int64     `json:"trim_files"`
	TrimBytes      int64     `json:"trim_bytes"`
}

// NewRecord returns a record of the current format.
func NewRecord(now time.Time) Record {
	return Record{Version: version, Time: now.UTC().Truncate(time.Millisecond)}
}

func (r Record) counters() []int64 {
	return []int64{
		r.DurationMS, r.Gets, r.LocalHits, r.RemoteHits, r.Misses, r.RemoteErrors,
		r.RemoteBytes, r.Puts, r.LocalBytes, r.Uploads, r.UploadsFailed,
		r.UploadsDropped, r.TrimRuns, r.TrimFiles, r.TrimBytes,
	}
}

// Validate refuses a record that this version did not write.
func (r Record) Validate() error {
	if r.Version != version {
		return fmt.Errorf("record version %d is not %d", r.Version, version)
	}
	if r.Time.IsZero() {
		return errors.New("record has no time")
	}
	for _, c := range r.counters() {
		if c < 0 || c > maxCounter {
			return fmt.Errorf("record counter %d is out of range", c)
		}
	}
	if r.LocalHits+r.RemoteHits+r.Misses > r.Gets {
		return errors.New("record has more hits and misses than gets")
	}
	return nil
}

// openRegular opens name in root only if it is a regular file. os.Root
// refuses a path or a symbolic link that leaves the root. The checks here
// also refuse a symbolic link inside the root, a directory and a FIFO.
// Defense in depth: each of the two layers stops a link to a file outside
// the cache directory alone, without the other.
func openRegular(root *os.Root, name string, flag int) (*os.File, error) {
	before, err := root.Lstat(name)
	switch {
	case err == nil:
		if !before.Mode().IsRegular() {
			return nil, fmt.Errorf("%w: %s", ErrNotRegular, name)
		}
	case errors.Is(err, fs.ErrNotExist) && flag&os.O_CREATE != 0:
		before = nil
	default:
		return nil, err
	}
	f, err := root.OpenFile(name, flag, 0o600)
	if err != nil {
		return nil, err
	}
	// Check the opened file again: the path can change between the Lstat
	// and the open.
	after, err := f.Stat()
	if err == nil && (!after.Mode().IsRegular() || (before != nil && !os.SameFile(before, after))) {
		err = fmt.Errorf("%w: %s changed while it was opened", ErrNotRegular, name)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// Append writes rec as one line at the end of the stats file in root. When
// the file is then larger than maxSize, it keeps only the newest half.
func Append(root *os.Root, rec Record, maxSize int64) error {
	if err := rec.Validate(); err != nil {
		return err
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if len(data) > MaxLineSize {
		return fmt.Errorf("stats record of %d bytes is longer than %d bytes", len(data), MaxLineSize)
	}
	f, err := openRegular(root, FileName, os.O_WRONLY|os.O_APPEND|os.O_CREATE)
	if err != nil {
		return err
	}
	// One write of one line: the go command and golangci-lint can append
	// at the same time.
	_, err = f.Write(data)
	var size int64
	if err == nil {
		var info fs.FileInfo
		if info, err = f.Stat(); err == nil {
			size = info.Size()
		}
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if size > maxSize {
		return shrink(root, maxSize/2)
	}
	return nil
}

// shrink keeps the newest keep bytes of the stats file, from the start of a
// line. It writes them to a temporary file in tmp/ and renames it, so a
// reader never sees a partial file. A line that another process appends
// during the shrink can be lost.
func shrink(root *os.Root, keep int64) error {
	f, err := openRegular(root, FileName, os.O_RDONLY)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	start := max(info.Size()-keep, 0)
	tail := make([]byte, info.Size()-start)
	n, err := f.ReadAt(tail, start)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	tail = tail[:n]
	if start > 0 {
		// Drop the part of the line that starts before the tail.
		i := bytes.IndexByte(tail, '\n')
		tail = tail[i+1:]
	}
	var suffix [8]byte
	_, _ = rand.Read(suffix[:])
	tmp := "tmp/stats-" + hex.EncodeToString(suffix[:])
	w, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = w.Write(tail)
	if cerr := w.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = root.Rename(tmp, FileName)
	}
	if err != nil {
		_ = root.Remove(tmp)
		return err
	}
	return nil
}

// Totals are the sums of a set of records.
type Totals struct {
	Processes   int64 `json:"processes"`
	Gets        int64 `json:"gets"`
	LocalHits   int64 `json:"local_hits"`
	RemoteHits  int64 `json:"remote_hits"`
	Misses      int64 `json:"misses"`
	RemoteBytes int64 `json:"remote_bytes"`
	TrimBytes   int64 `json:"trim_bytes"`
}

// LocalHitRate is the part of the gets that the local cache answered, from
// 0 to 1. It is false when there are no gets.
func (t Totals) LocalHitRate() (float64, bool) { return rate(t.LocalHits, t.Gets) }

// RemoteHitRate is the part of the gets that the remote cache answered,
// from 0 to 1. It is false when there are no gets.
func (t Totals) RemoteHitRate() (float64, bool) { return rate(t.RemoteHits, t.Gets) }

func rate(n, of int64) (float64, bool) {
	if of <= 0 {
		return 0, false
	}
	return float64(n) / float64(of), true
}

func (t *Totals) add(r Record) {
	t.Processes = sat(t.Processes, 1)
	t.Gets = sat(t.Gets, r.Gets)
	t.LocalHits = sat(t.LocalHits, r.LocalHits)
	t.RemoteHits = sat(t.RemoteHits, r.RemoteHits)
	t.Misses = sat(t.Misses, r.Misses)
	t.RemoteBytes = sat(t.RemoteBytes, r.RemoteBytes)
	t.TrimBytes = sat(t.TrimBytes, r.TrimBytes)
}

// sat adds two values of 0 or more and stops at the int64 limit.
func sat(a, b int64) int64 {
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

// Summary is what Summarize found in the stats file.
type Summary struct {
	// Last24h holds the records of the 24 hours before now.
	Last24h Totals
	// All holds all valid records of the file.
	All Totals
	// First and Last are the times of the oldest and the newest record.
	First, Last time.Time
	// Skipped is the number of lines that are not a valid record: bad JSON,
	// an unknown field, a value out of range, or a line longer than
	// MaxLineSize.
	Skipped int64
}

// Summarize reads the stats file in root and sums its records. A missing
// file is an empty summary.
func Summarize(root *os.Root, now time.Time) (Summary, error) {
	var s Summary
	f, err := openRegular(root, FileName, os.O_RDONLY)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	defer func() { _ = f.Close() }()
	from := now.Add(-24 * time.Hour)
	br := bufio.NewReaderSize(f, MaxLineSize)
	for {
		line, tooLong, err := readLine(br)
		if len(line) > 0 || tooLong {
			rec, perr := parse(line)
			switch {
			case tooLong || perr != nil:
				s.Skipped++
			default:
				s.All.add(rec)
				if !rec.Time.Before(from) && !rec.Time.After(now) {
					s.Last24h.add(rec)
				}
				if s.First.IsZero() || rec.Time.Before(s.First) {
					s.First = rec.Time
				}
				if rec.Time.After(s.Last) {
					s.Last = rec.Time
				}
			}
		}
		if errors.Is(err, io.EOF) {
			return s, nil
		}
		if err != nil {
			return s, err
		}
	}
}

// readLine reads one line without its newline. It never holds more than
// MaxLineSize bytes: for a longer line it reads to the newline, drops the
// bytes and returns tooLong.
func readLine(br *bufio.Reader) (line []byte, tooLong bool, err error) {
	line, err = br.ReadSlice('\n')
	for errors.Is(err, bufio.ErrBufferFull) {
		tooLong = true
		_, err = br.ReadSlice('\n')
	}
	if tooLong {
		return nil, true, err
	}
	return bytes.TrimSuffix(line, []byte{'\n'}), false, err
}

// parse decodes one line strictly: one JSON object, no unknown field, no
// data after it, and a valid record.
func parse(line []byte) (Record, error) {
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	var rec Record
	if err := dec.Decode(&rec); err != nil {
		return Record{}, err
	}
	if err := dec.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return Record{}, errors.New("data after the record")
	}
	return rec, rec.Validate()
}

// Cache is the size of the local cache directory.
type Cache struct {
	Files          int64
	Bytes          int64
	Oldest, Newest time.Time
}

// Walk counts the regular files in root. It does not follow symbolic
// links.
func Walk(root *os.Root) (Cache, error) {
	var c Cache
	err := fs.WalkDir(root.FS(), ".", func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				// Trim or another build removed it during the walk.
				return nil
			}
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		c.Files++
		c.Bytes = sat(c.Bytes, info.Size())
		mt := info.ModTime()
		if c.Oldest.IsZero() || mt.Before(c.Oldest) {
			c.Oldest = mt
		}
		if mt.After(c.Newest) {
			c.Newest = mt
		}
		return nil
	})
	return c, err
}
