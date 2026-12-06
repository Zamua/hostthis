package ssh_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// records decodes a JSON log into one map per line.
func records(t *testing.T, log string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(log), "\n") {
		if line == "" {
			continue
		}
		var r map[string]any
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("not JSON: %q", line)
		}
		out = append(out, r)
	}
	return out
}

// commands waits for n session records: a session logs after the client has
// already seen its exit status.
func commands(t *testing.T, logged *syncBuffer, n int) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		var got []map[string]any
		for _, r := range records(t, logged.String()) {
			if r["msg"] == "ssh: command" {
				got = append(got, r)
			}
		}
		if len(got) >= n || time.Now().After(deadline) {
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func hasRecord(records []map[string]any, want map[string]any) bool {
	return slices.ContainsFunc(records, func(r map[string]any) bool {
		for k, v := range want {
			if r[k] != v {
				return false
			}
		}
		return true
	})
}

func TestEverySessionLogsItsCommandWithoutPayloadOrLabel(t *testing.T) {
	logged := &syncBuffer{}
	s := startStack(t, withLogOutput(logged))
	out, _, code := s.run("--name secretlabel", []byte("<!doctype html><p>private body</p>"))
	if code != 0 {
		t.Fatalf("upload exit %d", code)
	}
	slug := extractSlug(out)
	if _, _, code := s.run("versions "+slug, nil); code != 0 {
		t.Fatalf("versions exit %d", code)
	}

	got := commands(t, logged, 2)
	for _, want := range []map[string]any{
		{"verb": "upload", "slug": "-", "outcome": "ok"},
		{"verb": "versions", "slug": slug, "outcome": "ok"},
	} {
		if !hasRecord(got, want) {
			t.Fatalf("records %v, want one with %v", got, want)
		}
	}
	if all := logged.String(); strings.Contains(all, "secretlabel") || strings.Contains(all, "private body") {
		t.Fatalf("log = %q, carries a label or payload", all)
	}
}

// The session line says who ran the command and from where: the short hash of
// the key, how the session logged in, and the client's address and subnet. A
// session that offered a key without signing and logged in by password has no
// key hash and names its method.
func TestSessionLineNamesKeyMethodAndAddress(t *testing.T) {
	logged := &syncBuffer{}
	s := startStack(t, withLogOutput(logged))
	if _, _, code := s.run("whoami", nil); code != 0 {
		t.Fatalf("whoami exit %d", code)
	}
	if _, _, code := s.runAnon("whoami", nil); code != 3 {
		t.Fatalf("keyless whoami exit %d, want 3", code)
	}
	sum := sha256.Sum256([]byte("key:" + s.keyedOwner))
	got := commands(t, logged, 2)
	for _, want := range []map[string]any{
		{"key": hex.EncodeToString(sum[:8]), "auth": "publickey", "addr": "127.0.0.1", "subnet": "127.0.0.0/24"},
		{"outcome": "error_3", "key": "-", "auth": "password", "addr": "127.0.0.1", "subnet": "127.0.0.0/24"},
	} {
		if !hasRecord(got, want) {
			t.Fatalf("records %v, want one with %v", got, want)
		}
	}
	for _, r := range got {
		if _, ok := r["ms"].(float64); !ok {
			t.Fatalf("record %v has no numeric ms", r)
		}
	}
}

// A key's first session on a network leaves the address it came from on the
// identity's record, beside the subnet.
func TestNewKeyRecordsTheAddressItCameFrom(t *testing.T) {
	s := startStack(t, withKeyGate(5))
	if _, _, code := s.run("whoami", nil); code != 0 {
		t.Fatalf("whoami exit %d", code)
	}
	target := fmt.Sprintf("%s/identity/subnetlist?scope=%s&now=%d", s.endpoint,
		url.QueryEscape("key:"+s.keyedOwner), time.Now().UnixMilli())
	resp, err := s.client.Get(target)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close() //nolint:errcheck
	var got struct {
		Subnets []struct{ Subnet string } `json:"subnets"`
		Addrs   []struct{ Addr string }   `json:"addrs"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatalf("status %d: %v", resp.StatusCode, err)
	}
	if len(got.Addrs) != 1 || got.Addrs[0].Addr != "127.0.0.1" || len(got.Subnets) != 1 || got.Subnets[0].Subnet != "127.0.0.0/24" {
		t.Fatalf("record = %+v, want addr 127.0.0.1 on 127.0.0.0/24", got)
	}
}
