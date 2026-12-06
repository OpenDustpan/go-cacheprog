// Package fakeserver is an in-memory remote cache for tests. It speaks the
// HTTP API of package remote and counts the requests.
package fakeserver

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/OpenDustpan/go-cacheprog/internal/entry"
)

// Server is the fake remote cache.
type Server struct {
	*httptest.Server
	mu      sync.Mutex
	objects map[string][]byte
	// Requests counts the requests by method and kind, for example "GET a".
	Requests map[string]int
	// Fail, if set, answers each request with this status.
	Fail int
}

// New starts a server; t.Cleanup stops it.
func New(t testing.TB) *Server {
	s := &Server{objects: map[string][]byte{}, Requests: map[string]int{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

// Set stores an object as is, also a damaged one.
func (s *Server) Set(kind, id string, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects[kind+"/"+id] = data
}

// Count returns the number of requests of a method and kind.
func (s *Server) Count(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Requests[key]
}

// Objects returns the number of stored objects of a kind.
func (s *Server) Objects(kind string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for k := range s.objects {
		if strings.HasPrefix(k, kind+"/") {
			n++
		}
	}
	return n
}

// result answers GET r: the entry as stored, a newline, then the stored
// output, both as is (also damaged ones, for the tests).
func (s *Server) result(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.objects["a/"+id]
	if !ok {
		http.NotFound(w, r)
		return
	}
	var e struct {
		Output string `json:"output"`
		Size   int64  `json:"size"`
	}
	if err := json.Unmarshal(data, &e); err != nil {
		http.Error(w, "bad stored entry", http.StatusInternalServerError)
		return
	}
	var out []byte
	if e.Size != 0 {
		if out, ok = s.objects["o/"+e.Output]; !ok {
			http.NotFound(w, r)
			return
		}
	}
	_, _ = w.Write(append(append(bytes.TrimSpace(data), '\n'), out...))
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if len(parts) < 2 {
		http.Error(w, "bad path", http.StatusBadRequest)
		return
	}
	kind, id := parts[len(parts)-2], parts[len(parts)-1]
	s.mu.Lock()
	s.Requests[r.Method+" "+kind]++
	fail := s.Fail
	s.mu.Unlock()
	if fail != 0 {
		http.Error(w, "failure for the test", fail)
		return
	}
	if _, err := entry.ParseID(id); err != nil || (kind != "a" && kind != "o" && kind != "r") {
		http.Error(w, "bad path", http.StatusBadRequest)
		return
	}
	if kind == "r" {
		s.result(w, r, id)
		return
	}
	key := kind + "/" + id
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		s.mu.Lock()
		data, ok := s.objects[key]
		s.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodGet {
			_, _ = io.Copy(w, bytes.NewReader(data))
		}
	case http.MethodPut:
		data, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if kind == "o" {
			sum := sha256.Sum256(data)
			if entry.ID(sum).String() != id {
				http.Error(w, "hash mismatch", http.StatusBadRequest)
				return
			}
		}
		s.Set(kind, id, data)
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}
