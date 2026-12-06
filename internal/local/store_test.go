package local_test

import (
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OpenDustpan/go-cacheprog/internal/entry"
	"github.com/OpenDustpan/go-cacheprog/internal/local"
)

func open(t *testing.T) (*local.Store, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := local.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return s, dir
}

func TestOpenRefusesRelativeDir(t *testing.T) {
	t.Parallel()
	if _, err := local.Open("relative/dir"); err == nil {
		t.Fatal("Open(relative) = nil error")
	}
}

func TestPutOutputChecksSizeAndHash(t *testing.T) {
	t.Parallel()
	s, _ := open(t)
	body := "hello"
	id := entry.ID(sha256.Sum256([]byte(body)))
	for name, tc := range map[string]struct {
		id   entry.ID
		size int64
		body string
	}{
		"other hash":     {entry.ID(sha256.Sum256([]byte("other"))), 5, body},
		"short body":     {id, 6, body},
		"long body":      {id, 4, body},
		"negative size":  {id, -1, body},
		"oversized size": {id, entry.MaxOutputSize + 1, body},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := s.PutOutput(tc.id, tc.size, strings.NewReader(tc.body)); err == nil {
				t.Fatal("PutOutput = nil error")
			}
			if _, ok := s.HasOutput(tc.id, tc.size); ok {
				t.Fatal("the store kept a bad output")
			}
		})
	}
	path, err := s.PutOutput(id, 5, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(path); string(data) != body {
		t.Fatalf("output file = %q", data)
	}
}

func TestGetActionMissesWithoutItsOutput(t *testing.T) {
	t.Parallel()
	s, _ := open(t)
	action := entry.ID(sha256.Sum256([]byte("action")))
	out := entry.ID(sha256.Sum256([]byte("abc")))
	if err := s.PutAction(action, entry.Entry{Output: out, Size: 3, Time: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.GetAction(action); !errors.Is(err, local.ErrNotFound) {
		t.Fatalf("GetAction without output = %v, want ErrNotFound", err)
	}
	if _, err := s.PutOutput(out, 3, strings.NewReader("abc")); err != nil {
		t.Fatal(err)
	}
	e, path, err := s.GetAction(action)
	if err != nil || e.Output != out || path != s.OutputPath(out) {
		t.Fatalf("GetAction = %+v, %q, %v", e, path, err)
	}
}

func TestGetActionRemovesDamagedEntry(t *testing.T) {
	t.Parallel()
	s, dir := open(t)
	action := entry.ID(sha256.Sum256([]byte("action")))
	h := action.String()
	path := filepath.Join(dir, "a", h[:2], h)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"output":"../../etc"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.GetAction(action); !errors.Is(err, local.ErrNotFound) {
		t.Fatalf("GetAction(damaged) = %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("damaged entry is still there: %v", err)
	}
}

func TestTrimRemovesOldFilesOncePerHour(t *testing.T) {
	t.Parallel()
	s, dir := open(t)
	oldID := entry.ID(sha256.Sum256([]byte("old")))
	newID := entry.ID(sha256.Sum256([]byte("new")))
	oldPath, _ := s.PutOutput(oldID, 3, strings.NewReader("old"))
	newPath, _ := s.PutOutput(newID, 3, strings.NewReader("new"))
	past := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(oldPath, past, past); err != nil {
		t.Fatal(err)
	}
	res, err := s.Trim(24 * time.Hour)
	if err != nil || !res.Ran || res.Files != 1 {
		t.Fatalf("Trim = %+v, %v", res, err)
	}
	if _, err := os.Stat(oldPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("old output is still there")
	}
	if _, err := os.Stat(newPath); err != nil {
		t.Fatal("new output is gone")
	}
	if res, _ := s.Trim(24 * time.Hour); res.Ran {
		t.Fatal("Trim ran twice within one hour")
	}
	if _, err := os.Stat(filepath.Join(dir, "trim.txt")); err != nil {
		t.Fatal("no trim.txt")
	}
	if res, _ := s.Trim(0); res.Ran {
		t.Fatal("Trim(0) ran")
	}
}
