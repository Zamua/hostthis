package zstdenc

import (
	"bytes"
	"errors"
	"testing"
)

var errDisk = errors.New("destination broke")

// failAfter accepts ok writes and fails every later one.
type failAfter struct{ ok int }

func (f *failAfter) Write(p []byte) (int, error) {
	if f.ok == 0 {
		return 0, errDisk
	}
	f.ok--
	return len(p), nil
}

func roundTrip(t *testing.T, body []byte) {
	t.Helper()
	var out bytes.Buffer
	w, err := NewWriter(&out)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	framed, ok := bytes.CutPrefix(out.Bytes(), Magic[:])
	if !ok {
		t.Fatalf("output starts % x, want the magic", out.Bytes()[:4])
	}
	if got := decode(t, framed); !bytes.Equal(got, body) {
		t.Fatalf("round trip: got %d bytes, want %d", len(got), len(body))
	}
}

func TestWriterWritesTheAtRestFormat(t *testing.T) {
	roundTrip(t, nil)
	roundTrip(t, bytes.Repeat([]byte("hostthis "), 100_000))
}

func TestNewWriterReportsAFailedMagicWrite(t *testing.T) {
	if w, err := NewWriter(&failAfter{}); !errors.Is(err, errDisk) || w != nil {
		t.Fatalf("NewWriter = (%v, %v), want the destination's error", w, err)
	}
}

// A stream whose Close fails must not hand its encoder to the next one.
func TestAFailedCloseDoesNotAffectLaterStreams(t *testing.T) {
	for range 8 {
		w, err := NewWriter(&failAfter{ok: 1})
		if err != nil {
			t.Fatal(err)
		}
		// Small enough that nothing reaches the destination before Close.
		if _, err := w.Write([]byte("lost")); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); !errors.Is(err, errDisk) {
			t.Fatalf("Close = %v, want the destination's error", err)
		}
		roundTrip(t, []byte("the next upload"))
	}
}
