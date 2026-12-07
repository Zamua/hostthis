package ssh

import (
	"fmt"
	"io"
	"time"
)

// SlowUploadError fails an admitted upload whose client sent fewer than Min
// bytes over Per of the server waiting on it (docs/spec/blobs.md "Upload
// admission").
type SlowUploadError struct {
	Min int64
	Per time.Duration
}

func (e *SlowUploadError) Error() string {
	return fmt.Sprintf("upload too slow: under %d bytes arrived in %s; check the connection and try again", e.Min, e.Per)
}

// pacedReader holds an admitted upload to a minimum pace, so a client feeding
// a byte at a time cannot keep a slot for the whole session. Only the time
// spent inside Read counts: that is the server waiting on the client, never
// the client waiting on a busy store. It passes everything through until
// armed, since an upload waiting for its slot holds nothing.
type pacedReader struct {
	r      io.Reader
	now    func() time.Time
	min    int64
	per    time.Duration
	waited time.Duration
	got    int64
}

// arm starts the pace: at least min bytes per per of waiting; min <= 0 never.
func (p *pacedReader) arm(min int64, per time.Duration) {
	p.min, p.per = min, per
}

func (p *pacedReader) Read(b []byte) (int, error) {
	if p.min <= 0 || p.per <= 0 {
		return p.r.Read(b)
	}
	start := p.now()
	n, err := p.r.Read(b)
	p.waited += p.now().Sub(start)
	p.got += int64(n)
	if p.waited < p.per {
		return n, err
	}
	slow := p.got < p.min && err == nil
	p.waited, p.got = 0, 0
	if slow {
		return n, &SlowUploadError{Min: p.min, Per: p.per}
	}
	return n, err
}
