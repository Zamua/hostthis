package ssh_test

import (
	"bytes"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"testing"
)

// workerLog records the Worker requests hostthisd makes, as "METHOD /path"
// with the test namespace and the query dropped.
type workerLog struct {
	mu   sync.Mutex
	reqs []string
	next http.RoundTripper
}

var nsPrefix = regexp.MustCompile(`^/ns/[^/]+`)

func (l *workerLog) RoundTrip(req *http.Request) (*http.Response, error) {
	l.mu.Lock()
	l.reqs = append(l.reqs, req.Method+" "+nsPrefix.ReplaceAllString(req.URL.Path, ""))
	l.mu.Unlock()
	return l.next.RoundTrip(req)
}

func (l *workerLog) take() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := l.reqs
	l.reqs = nil
	return out
}

// A plain upload from a known key makes four Worker requests: the Sybil gate's
// admission, the quota read, the blob write and one publish. Pinned so a new round trip
// on the path a client waits on cannot land unnoticed.
func TestPlainUploadMakesFourWorkerRequests(t *testing.T) {
	log := &workerLog{}
	s := startStack(t, withKeyGate(20), withDenylist(), withPods(),
		withTransport(func(rt http.RoundTripper) http.RoundTripper { log.next = rt; return log }))
	// The key's first session notes its subnet; the case pinned is a key the
	// gate already knows.
	if _, stderr, code := s.run("", []byte("# warm\n")); code != 0 {
		t.Fatalf("first upload: exit %d: %s", code, stderr)
	}
	log.take()

	sess, err := s.keyed.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close() //nolint:errcheck
	var stdout bytes.Buffer
	sess.Stdout = &stdout
	sess.Stdin = strings.NewReader("# t\n")
	if err := sess.Run(""); err != nil {
		t.Fatalf("upload: %v", err)
	}
	if extractSlug(stdout.String()) == "" {
		t.Fatalf("no URL: %q", stdout.String())
	}

	got := log.take()
	if len(got) != 4 || got[0] != "POST /subnet/admit" || got[1] != "GET /identity/bytes" ||
		!strings.HasPrefix(got[2], "PUT /blob/uploads/") || got[3] != "POST /publish/paste" {
		t.Fatalf("requests = %q, want the admission, the quota read, the blob write, then the publish", got)
	}
}
