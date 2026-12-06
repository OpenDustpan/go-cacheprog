// Package local is the cache on the local disk. It holds outputs by their
// output ID and entries by their action ID. Each file that a get uses gets a
// new modification time, and Trim removes the files that no get used for a
// set time.
package local

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/OpenDustpan/go-cacheprog/internal/entry"
)

// touchAfter is the age after which a get sets the modification time of a
// file again. A smaller value writes to the disk more often.
const touchAfter = time.Hour

// trimEvery is the minimum time between two runs of Trim.
const trimEvery = time.Hour

// ErrNotFound tells that the store has no file for the ID.
var ErrNotFound = errors.New("not in the local cache")

// Store is the local cache in one directory.
type Store struct {
	dir string
	now func() time.Time
}

// Open opens the store in dir and makes its directories. The directories
// are private to the user.
func Open(dir string) (*Store, error) {
	if !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("local cache directory %q is not absolute", dir)
	}
	for _, sub := range []string{"a", "o", "tmp"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			return nil, err
		}
	}
	return &Store{dir: dir, now: time.Now}, nil
}

// OpenRoot opens an existing local cache directory as an os.Root, for the
// files beside the cache, such as the stats file. It does not make the
// directory. A path through the root cannot leave the directory.
func OpenRoot(dir string) (*os.Root, error) {
	if !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("local cache directory %q is not absolute", dir)
	}
	return os.OpenRoot(dir)
}

// OpenRoot opens the directory of the store as an os.Root.
func (s *Store) OpenRoot() (*os.Root, error) { return OpenRoot(s.dir) }

// path returns the file of an ID in the kind directory ("a" or "o"). The
// name comes only from the hex form of the ID, so it cannot leave the
// directory.
func (s *Store) path(kind string, id entry.ID) string {
	h := id.String()
	return filepath.Join(s.dir, kind, h[:2], h)
}

// OutputPath returns the file of an output.
func (s *Store) OutputPath(id entry.ID) string { return s.path("o", id) }

func (s *Store) touch(path string, info fs.FileInfo) {
	now := s.now()
	if now.Sub(info.ModTime()) > touchAfter {
		_ = os.Chtimes(path, now, now)
	}
}

// GetAction returns the entry of an action and the file of its output. It
// returns ErrNotFound if the entry or its output is not there, or if the
// output has another size.
func (s *Store) GetAction(id entry.ID) (entry.Entry, string, error) {
	apath := s.path("a", id)
	f, err := os.Open(apath)
	if err != nil {
		return entry.Entry{}, "", ErrNotFound
	}
	e, err := entry.Read(f)
	_ = f.Close()
	if err != nil {
		// A damaged entry is a miss; the next put writes it again.
		_ = os.Remove(apath)
		return entry.Entry{}, "", ErrNotFound
	}
	opath := s.OutputPath(e.Output)
	oinfo, err := os.Stat(opath)
	if err != nil || !oinfo.Mode().IsRegular() || oinfo.Size() != e.Size {
		return entry.Entry{}, "", ErrNotFound
	}
	if ainfo, err := os.Stat(apath); err == nil {
		s.touch(apath, ainfo)
	}
	s.touch(opath, oinfo)
	return e, opath, nil
}

// HasOutput returns the file of an output if the store has it with the size.
func (s *Store) HasOutput(id entry.ID, size int64) (string, bool) {
	opath := s.OutputPath(id)
	info, err := os.Stat(opath)
	if err != nil || !info.Mode().IsRegular() || info.Size() != size {
		return "", false
	}
	s.touch(opath, info)
	return opath, true
}

// PutAction writes the entry of an action.
func (s *Store) PutAction(id entry.ID, e entry.Entry) error {
	data, err := e.Marshal()
	if err != nil {
		return err
	}
	return s.writeFile(s.path("a", id), func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	})
}

// PutOutput writes an output from r and returns its file. It refuses the
// output if r does not give exactly size bytes or if their SHA-256 is not the
// output ID, so a file in the store always matches its name.
func (s *Store) PutOutput(id entry.ID, size int64, r io.Reader) (string, error) {
	if size < 0 || size > entry.MaxOutputSize {
		return "", fmt.Errorf("%w: output size %d is out of range", entry.ErrInvalid, size)
	}
	opath := s.OutputPath(id)
	err := s.writeFile(opath, func(w io.Writer) error {
		h := sha256.New()
		n, err := io.Copy(io.MultiWriter(w, h), io.LimitReader(r, size+1))
		if err != nil {
			return err
		}
		if n != size {
			return fmt.Errorf("%w: output has %d bytes, want %d", entry.ErrInvalid, n, size)
		}
		if entry.ID(h.Sum(nil)) != id {
			return fmt.Errorf("%w: the SHA-256 of the output is not its ID", entry.ErrInvalid)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return opath, nil
}

// writeFile writes a file through a temporary file in the same store, so a
// reader never sees a partial file.
func (s *Store) writeFile(path string, fill func(io.Writer) error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Join(s.dir, "tmp"), "w-*")
	if err != nil {
		return err
	}
	err = fill(f)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return err
	}
	return nil
}

// Down is the remembered outage of the remote cache, shared by all go
// commands that use this local cache.
type Down struct {
	Until   time.Time `json:"until"`
	Backoff string    `json:"backoff"`
}

const downFile = "remote-down.json"

// ReadDown returns the remembered outage. A missing or damaged file is no
// outage.
func (s *Store) ReadDown() (Down, bool) {
	data, err := os.ReadFile(filepath.Join(s.dir, downFile))
	if err != nil || len(data) > 1024 {
		return Down{}, false
	}
	var d Down
	if err := json.Unmarshal(data, &d); err != nil {
		return Down{}, false
	}
	if _, err := time.ParseDuration(d.Backoff); err != nil {
		return Down{}, false
	}
	return d, true
}

// WriteDown remembers an outage.
func (s *Store) WriteDown(d Down) error {
	data, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return s.writeFile(filepath.Join(s.dir, downFile), func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	})
}

// ClearDown forgets the outage.
func (s *Store) ClearDown() { _ = os.Remove(filepath.Join(s.dir, downFile)) }

// TrimResult tells what Trim removed.
type TrimResult struct {
	Ran     bool
	Files   int
	Bytes   int64
	Skipped string
}

// Trim removes each entry and output that no get or put used for maxAge, and
// each temporary file older than one hour. It runs at most once an hour; the
// time of the last run is in the file trim.txt.
func (s *Store) Trim(maxAge time.Duration) (TrimResult, error) {
	if maxAge <= 0 {
		return TrimResult{Skipped: "trim is off"}, nil
	}
	now := s.now()
	marker := filepath.Join(s.dir, "trim.txt")
	if info, err := os.Stat(marker); err == nil && now.Sub(info.ModTime()) < trimEvery {
		return TrimResult{Skipped: "trim ran less than one hour ago"}, nil
	}
	res := TrimResult{Ran: true}
	limits := map[string]time.Duration{"a": maxAge, "o": maxAge, "tmp": time.Hour}
	for sub, age := range limits {
		root := filepath.Join(s.dir, sub)
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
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
			if now.Sub(info.ModTime()) <= age {
				return nil
			}
			if err := os.Remove(path); err == nil {
				res.Files++
				res.Bytes += info.Size()
			}
			return nil
		})
		if err != nil {
			return res, err
		}
	}
	if err := os.WriteFile(marker, []byte(now.UTC().Format(time.RFC3339)+"\n"), 0o600); err != nil {
		return res, err
	}
	_ = os.Chtimes(marker, now, now)
	return res, nil
}
