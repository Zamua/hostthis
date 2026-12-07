package ssh

import (
	"io"
	"log/slog"
	"net"
	"sync/atomic"
	"testing"

	gossh "charm.land/ssh"
	xssh "golang.org/x/crypto/ssh"
)

// Driven through the real library, so a change to how it reports a recovered
// panic lights this red.
func TestCountPanicsSeesARecoveredSessionPanic(t *testing.T) {
	var panics atomic.Int32
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })
	slog.SetDefault(slog.New(CountPanics(slog.NewTextHandler(io.Discard, nil), func() { panics.Add(1) })))

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &gossh.Server{Handler: func(gossh.Session) { panic("boom") }}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })

	client, err := xssh.Dial("tcp", listener.Addr().String(), &xssh.ClientConfig{
		HostKeyCallback: xssh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close() //nolint:errcheck
	session, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	// The exit status arrives after the panic is logged.
	if err := session.Run("any"); err == nil {
		t.Fatal("a panicking handler exited 0")
	}
	if got := panics.Load(); got != 1 {
		t.Fatalf("counted %d panics, want 1", got)
	}
}
