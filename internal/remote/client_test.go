package remote_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/OpenDustpan/go-cacheprog/internal/entry"
	"github.com/OpenDustpan/go-cacheprog/internal/remote"
)

func TestParseBaseRefusesHostileURLs(t *testing.T) {
	t.Parallel()
	for _, ok := range []string{"https://cache.example/v1/lane-au", "http://127.0.0.1:8080/v1/x", "http://localhost/v1/x", "http://[::1]/v1/x"} {
		if _, err := remote.ParseBase(ok); err != nil {
			t.Errorf("ParseBase(%q) = %v", ok, err)
		}
	}
	for name, raw := range map[string]string{
		"plain http":      "http://cache.example/v1/x",
		"user":            "https://user@cache.example/v1/x",
		"query":           "https://cache.example/v1/x?token=1",
		"fragment":        "https://cache.example/v1/x#f",
		"file":            "file:///etc/passwd",
		"no host":         "https:///v1/x",
		"opaque":          "https:cache.example",
		"http to private": "http://10.0.0.1/v1/x",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := remote.ParseBase(raw); err == nil {
				t.Fatalf("ParseBase(%q) = nil error", raw)
			}
		})
	}
}

func client(t *testing.T, h http.HandlerFunc) *remote.Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	base, err := remote.ParseBase(srv.URL + "/v1/ns/")
	if err != nil {
		t.Fatal(err)
	}
	return remote.New(base, "secret-token", 5*time.Second)
}

func TestClientSendsTokenAndPaths(t *testing.T) {
	t.Parallel()
	id := entry.ID(sha256.Sum256([]byte("a")))
	var gotPath, gotAuth string
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth = r.URL.Path, r.Header.Get("Authorization")
		http.NotFound(w, r)
	})
	if _, err := c.GetAction(context.Background(), id); !errors.Is(err, remote.ErrNotFound) {
		t.Fatalf("GetAction = %v, want ErrNotFound", err)
	}
	if gotPath != "/v1/ns/a/"+id.String() || gotAuth != "Bearer secret-token" {
		t.Fatalf("path %q, auth %q", gotPath, gotAuth)
	}
}

func TestClientRefusesHostileResponses(t *testing.T) {
	t.Parallel()
	id := entry.ID(sha256.Sum256([]byte("a")))
	for name, body := range map[string]string{
		"not json":      "<html>",
		"huge":          strings.Repeat("x", 1<<20),
		"unknown field": `{"output":"` + id.String() + `","size":1,"time":"2026-12-06T00:00:00Z","x":1}`,
		"bad output id": `{"output":"../../x","size":1,"time":"2026-12-06T00:00:00Z"}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := client(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, body) })
			if _, err := c.GetAction(context.Background(), id); err == nil {
				t.Fatal("GetAction = nil error")
			}
		})
	}
}

func TestClientServerErrorIsAnErrorOnOneLine(t *testing.T) {
	t.Parallel()
	id := entry.ID(sha256.Sum256([]byte("a")))
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad\r\nInjected: header", http.StatusInternalServerError)
	})
	_, err := c.GetAction(context.Background(), id)
	if err == nil || errors.Is(err, remote.ErrNotFound) || strings.ContainsAny(err.Error(), "\r\n") {
		t.Fatalf("GetAction = %q", err)
	}
}
