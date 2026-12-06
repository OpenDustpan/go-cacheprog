package entry_test

import (
	"crypto/sha256"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/OpenDustpan/go-cacheprog/internal/entry"
)

func TestParseIDRefusesHostileInput(t *testing.T) {
	t.Parallel()
	good := strings.Repeat("ab", 32)
	if _, err := entry.ParseID(good); err != nil {
		t.Fatalf("ParseID(good) = %v", err)
	}
	for name, s := range map[string]string{
		"empty":      "",
		"short":      good[:62],
		"long":       good + "ab",
		"upper case": strings.ToUpper(good),
		"traversal":  "../" + good[3:],
		"slash":      good[:30] + "/" + good[31:],
		"non hex":    good[:63] + "g",
		"nul":        good[:63] + "\x00",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := entry.ParseID(s); !errors.Is(err, entry.ErrInvalid) {
				t.Fatalf("ParseID(%q) = %v, want ErrInvalid", s, err)
			}
		})
	}
}

func TestReadRefusesHostileEntries(t *testing.T) {
	t.Parallel()
	out := strings.Repeat("cd", 32)
	empty := entry.ID(sha256.Sum256(nil)).String()
	if e, err := entry.Read(strings.NewReader(`{"output":"` + out + `","size":5,"time":"2026-12-06T00:00:00Z"}`)); err != nil || e.Size != 5 {
		t.Fatalf("Read(good) = %+v, %v", e, err)
	}
	for name, s := range map[string]string{
		"not json":        "nope",
		"unknown field":   `{"output":"` + out + `","size":5,"time":"2026-12-06T00:00:00Z","path":"/etc/passwd"}`,
		"trailing data":   `{"output":"` + out + `","size":5,"time":"2026-12-06T00:00:00Z"}{}`,
		"bad output":      `{"output":"../x","size":5,"time":"2026-12-06T00:00:00Z"}`,
		"negative size":   `{"output":"` + out + `","size":-1,"time":"2026-12-06T00:00:00Z"}`,
		"too large size":  `{"output":"` + out + `","size":9999999999999,"time":"2026-12-06T00:00:00Z"}`,
		"empty, other id": `{"output":"` + out + `","size":0,"time":"2026-12-06T00:00:00Z"}`,
		"too large entry": `{"output":"` + out + `","size":5,"time":"2026-12-06T00:00:00Z"}` + strings.Repeat(" ", entry.MaxJSONSize),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := entry.Read(strings.NewReader(s)); err == nil {
				t.Fatalf("Read(%q) = nil error", s)
			}
		})
	}
	if _, err := entry.Read(strings.NewReader(`{"output":"` + empty + `","size":0,"time":"2026-12-06T00:00:00Z"}`)); err != nil {
		t.Fatalf("Read(empty output) = %v", err)
	}
}

func TestMarshalRoundTrip(t *testing.T) {
	t.Parallel()
	e := entry.Entry{Output: entry.ID(sha256.Sum256([]byte("x"))), Size: 1, Time: time.Date(2026, 12, 6, 1, 2, 3, 4, time.UTC)}
	data, err := e.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	got, err := entry.Read(strings.NewReader(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	if got.Output != e.Output || got.Size != e.Size || !got.Time.Equal(e.Time) {
		t.Fatalf("round trip = %+v, want %+v", got, e)
	}
}
