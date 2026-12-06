// Package remote is the client of the HTTP API of a remote build cache.
//
// The API has one base URL for each namespace, for example
// https://cache.example/v1/lane-au. Under it:
//
//	GET  {base}/r/{action ID}   the entry of an action as JSON on one line, a
//	                            newline, then the output; or 404
//	PUT  {base}/a/{action ID}   write the entry of an action
//	HEAD {base}/o/{output ID}   200 if the server has the output, or 404
//	PUT  {base}/o/{output ID}   write an output; the server checks its SHA-256
//
// IDs are 64 lower-case hex characters.
package remote

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/OpenDustpan/go-cacheprog/internal/entry"
)

// ErrNotFound tells that the server has no object for the ID.
var ErrNotFound = errors.New("not in the remote cache")

// Client talks to one namespace of the remote cache.
type Client struct {
	base  string
	token string
	http  *http.Client
}

// ParseBase checks a base URL. It must be https, or http to a loopback
// address (for tests), with no user, query or fragment.
func ParseBase(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("remote cache URL: %w", err)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return nil, errors.New("remote cache URL must not have a user, a query or a fragment")
	}
	if u.Host == "" {
		return nil, errors.New("remote cache URL has no host")
	}
	switch u.Scheme {
	case "https":
	case "http":
		ip := net.ParseIP(u.Hostname())
		if u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return nil, errors.New("remote cache URL must use https; http is only for a loopback address")
		}
	default:
		return nil, fmt.Errorf("remote cache URL has scheme %q; use https", u.Scheme)
	}
	u.Path = strings.TrimRight(u.Path, "/")
	return u, nil
}

// New returns a client for the base URL. An empty token sends no
// Authorization header, for example when a proxy adds it.
func New(base *url.URL, token string, timeout time.Duration) *Client {
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: timeout,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	return &Client{base: base.String(), token: token, http: &http.Client{Transport: tr}}
}

func (c *Client) do(ctx context.Context, method, path string, body io.Reader, size int64) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.ContentLength = size
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	req.Header.Set("User-Agent", "go-cacheprog")
	return c.http.Do(req)
}

func statusError(res *http.Response) error {
	msg, _ := io.ReadAll(io.LimitReader(res.Body, 200))
	return fmt.Errorf("remote cache: %s: %s", res.Status, strings.TrimSpace(sanitize(string(msg))))
}

// sanitize keeps a server message on one line.
func sanitize(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
}

// GetResult gets the entry of an action and its output in one request. It
// gives the entry and the body of the output to fill. fill reads the output
// to the end, or returns without reading it when the output is already
// known. The caller checks the size and the SHA-256 of the output.
func (c *Client) GetResult(ctx context.Context, id entry.ID, fill func(entry.Entry, io.Reader) error) error {
	res, err := c.do(ctx, http.MethodGet, "/r/"+id.String(), nil, 0)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return ErrNotFound
	default:
		return statusError(res)
	}
	br := bufio.NewReaderSize(res.Body, 4096)
	line, err := br.ReadSlice('\n')
	if err != nil {
		// No newline in the first 4096 bytes, or the body ended first.
		return fmt.Errorf("%w: the answer has no entry line", entry.ErrInvalid)
	}
	if len(line) > entry.MaxJSONSize+1 {
		return fmt.Errorf("%w: the entry is larger than %d bytes", entry.ErrInvalid, entry.MaxJSONSize)
	}
	e, err := entry.Read(bytes.NewReader(line[:len(line)-1]))
	if err != nil {
		return err
	}
	return fill(e, br)
}

// HasOutput tells if the server has an output.
func (c *Client) HasOutput(ctx context.Context, id entry.ID) (bool, error) {
	res, err := c.do(ctx, http.MethodHead, "/o/"+id.String(), nil, 0)
	if err != nil {
		return false, err
	}
	_ = res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	default:
		return false, statusError(res)
	}
}

// PutOutput uploads the output in the file at path.
func (c *Client) PutOutput(ctx context.Context, id entry.ID, path string, size int64) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	res, err := c.do(ctx, http.MethodPut, "/o/"+id.String(), io.LimitReader(f, size), size)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode/100 != 2 {
		return statusError(res)
	}
	return nil
}

// PutAction uploads the entry of an action.
func (c *Client) PutAction(ctx context.Context, id entry.ID, e entry.Entry) error {
	data, err := e.Marshal()
	if err != nil {
		return err
	}
	res, err := c.do(ctx, http.MethodPut, "/a/"+id.String(), bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode/100 != 2 {
		return statusError(res)
	}
	return nil
}
