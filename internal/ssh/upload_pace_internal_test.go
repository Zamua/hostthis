package ssh

import (
	"errors"
	"io"
	"testing"
	"time"
)

// steps answers each Read with the next chunk after advancing a fake clock by
// its delay, then EOF.
type steps struct {
	clock  *time.Time
	chunks []step
}

type step struct {
	wait time.Duration
	n    int
}

func (s *steps) Read(b []byte) (int, error) {
	if len(s.chunks) == 0 {
		return 0, io.EOF
	}
	c := s.chunks[0]
	s.chunks = s.chunks[1:]
	*s.clock = s.clock.Add(c.wait)
	return c.n, nil
}

func pace(chunks ...step) (*pacedReader, *time.Time) {
	clock := time.Unix(0, 0)
	p := &pacedReader{r: &steps{clock: &clock, chunks: chunks}, now: func() time.Time { return clock }}
	return p, &clock
}

func readAll(p *pacedReader) error {
	_, err := io.Copy(io.Discard, p)
	return err
}

func TestPacedReader_TrickleFailsAfterAWindow(t *testing.T) {
	p, _ := pace(step{40 * time.Second, 1}, step{40 * time.Second, 1}, step{40 * time.Second, 1})
	p.arm(1024, time.Minute)
	var slow *SlowUploadError
	if err := readAll(p); !errors.As(err, &slow) || slow.Min != 1024 {
		t.Fatalf("trickle: %v, want SlowUploadError", err)
	}
}

func TestPacedReader_SteadyUploadPasses(t *testing.T) {
	var chunks []step
	for range 10 {
		chunks = append(chunks, step{30 * time.Second, 600})
	}
	p, _ := pace(chunks...)
	p.arm(1024, time.Minute)
	if err := readAll(p); err != nil {
		t.Fatalf("steady upload: %v", err)
	}
}

// Time the server spends away from Read (a busy store) never counts.
func TestPacedReader_ServerStallsDoNotCount(t *testing.T) {
	p, clock := pace(step{time.Second, 1}, step{time.Second, 1}, step{time.Second, 1})
	p.arm(1024, time.Minute)
	b := make([]byte, 8)
	for {
		_, err := p.Read(b)
		if err == io.EOF {
			return
		}
		if err != nil {
			t.Fatalf("with the server stalled between reads: %v", err)
		}
		*clock = clock.Add(10 * time.Minute)
	}
}

func TestPacedReader_UnarmedPassesThrough(t *testing.T) {
	p, _ := pace(step{10 * time.Minute, 1}, step{10 * time.Minute, 1})
	if err := readAll(p); err != nil {
		t.Fatalf("unarmed: %v", err)
	}
}
