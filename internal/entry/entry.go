// Package entry holds the cache entry of one action: the output that the
// action made, its size and its time. The local store and the HTTP API use
// the same JSON form.
package entry

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

// IDSize is the size of an action ID and of an output ID.
const IDSize = sha256.Size

// MaxJSONSize is the largest JSON form of an entry that a reader accepts.
const MaxJSONSize = 1024

// MaxOutputSize is the largest output that the cache keeps.
const MaxOutputSize = 2 << 30

// ID is an action ID or an output ID. An output ID is the SHA-256 of the
// output.
type ID [IDSize]byte

// ErrInvalid tells that an ID or an entry is not valid.
var ErrInvalid = errors.New("invalid cache entry")

// ParseID returns the ID with the lower-case hex form s.
func ParseID(s string) (ID, error) {
	var id ID
	if len(s) != 2*IDSize {
		return id, fmt.Errorf("%w: the ID has %d characters, want %d", ErrInvalid, len(s), 2*IDSize)
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return id, fmt.Errorf("%w: the ID is not lower-case hex", ErrInvalid)
		}
	}
	if _, err := hex.Decode(id[:], []byte(s)); err != nil {
		return id, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return id, nil
}

// IDFromBytes returns the ID in b, which must have IDSize bytes.
func IDFromBytes(b []byte) (ID, error) {
	var id ID
	if len(b) != IDSize {
		return id, fmt.Errorf("%w: the ID has %d bytes, want %d", ErrInvalid, len(b), IDSize)
	}
	copy(id[:], b)
	return id, nil
}

// String returns the lower-case hex form of the ID.
func (id ID) String() string { return hex.EncodeToString(id[:]) }

// Entry is the cache entry of one action.
type Entry struct {
	Output ID
	Size   int64
	Time   time.Time
}

type wire struct {
	Output string    `json:"output"`
	Size   int64     `json:"size"`
	Time   time.Time `json:"time"`
}

// Validate checks the size of the entry.
func (e Entry) Validate() error {
	if e.Size < 0 || e.Size > MaxOutputSize {
		return fmt.Errorf("%w: output size %d is out of range", ErrInvalid, e.Size)
	}
	if e.Size == 0 && e.Output != ID(sha256.Sum256(nil)) {
		return fmt.Errorf("%w: an empty output has another ID", ErrInvalid)
	}
	return nil
}

// Marshal returns the JSON form of the entry.
func (e Entry) Marshal() ([]byte, error) {
	if err := e.Validate(); err != nil {
		return nil, err
	}
	return json.Marshal(wire{Output: e.Output.String(), Size: e.Size, Time: e.Time.UTC()})
}

// Read decodes one entry from r. It reads at most MaxJSONSize bytes, refuses
// unknown fields and trailing data, and checks the entry.
func Read(r io.Reader) (Entry, error) {
	data, err := io.ReadAll(io.LimitReader(r, MaxJSONSize+1))
	if err != nil {
		return Entry{}, err
	}
	if len(data) > MaxJSONSize {
		return Entry{}, fmt.Errorf("%w: the entry is larger than %d bytes", ErrInvalid, MaxJSONSize)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var w wire
	if err := dec.Decode(&w); err != nil {
		return Entry{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if dec.More() {
		return Entry{}, fmt.Errorf("%w: data after the entry", ErrInvalid)
	}
	out, err := ParseID(w.Output)
	if err != nil {
		return Entry{}, err
	}
	e := Entry{Output: out, Size: w.Size, Time: w.Time}
	if err := e.Validate(); err != nil {
		return Entry{}, err
	}
	return e, nil
}
