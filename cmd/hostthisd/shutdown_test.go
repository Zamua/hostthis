package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Zamua/hostthis/internal/workertest"
)

type testDrain struct {
	entered chan struct{}
	release <-chan struct{}
}

func (d *testDrain) Shutdown(ctx context.Context) error {
	close(d.entered)
	select {
	case <-d.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type testSSH struct {
	shutdownEntered chan struct{}
	shutdownRelease <-chan struct{}
	closeEntered    chan struct{}
	closeRelease    <-chan struct{}
}

func (s *testSSH) Shutdown(ctx context.Context) error {
	close(s.shutdownEntered)
	select {
	case <-s.shutdownRelease:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *testSSH) Close() error {
	close(s.closeEntered)
	<-s.closeRelease
	return nil
}

func closedSignal() <-chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}

// immediate is a drain that returns as soon as it is entered.
func immediate() *testDrain {
	return &testDrain{entered: make(chan struct{}), release: closedSignal()}
}

// newTestSSH parks Shutdown until shutdownRelease and Close until closeRelease.
func newTestSSH(shutdownRelease, closeRelease <-chan struct{}) *testSSH {
	return &testSSH{
		shutdownEntered: make(chan struct{}), shutdownRelease: shutdownRelease,
		closeEntered: make(chan struct{}), closeRelease: closeRelease,
	}
}

func awaitSignal(t *testing.T, name string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for %s", name)
	}
}

func TestShutdownDrainsConcurrently(t *testing.T) {
	release := make(chan struct{})
	public := &testDrain{entered: make(chan struct{}), release: release}
	metrics := &testDrain{entered: make(chan struct{}), release: release}
	ssh := newTestSSH(release, closedSignal())
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- shutdownDaemon(ctx, 500*time.Millisecond, public, metrics, ssh, func() {})
	}()

	awaitSignal(t, "public HTTP drain", public.entered)
	awaitSignal(t, "metrics drain", metrics.entered)
	awaitSignal(t, "SSH drain", ssh.shutdownEntered)
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("shutdown: %v", err)
	}
}

func TestShutdownWaitsForSSHThenFinalizers(t *testing.T) {
	sshRelease := make(chan struct{})
	finalRelease := make(chan struct{})
	finalStarted := make(chan struct{})
	ssh := newTestSSH(sshRelease, closedSignal())
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- shutdownDaemon(ctx, 500*time.Millisecond, immediate(), immediate(), ssh, func() {
			close(finalStarted)
			<-finalRelease
		})
	}()

	awaitSignal(t, "SSH drain", ssh.shutdownEntered)
	select {
	case <-finalStarted:
		t.Fatal("finalizers started while SSH could still create one")
	default:
	}
	close(sshRelease)
	awaitSignal(t, "finalizers", finalStarted)
	close(finalRelease)
	if err := <-done; err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	select {
	case <-ssh.closeEntered:
		t.Fatal("graceful SSH shutdown called force close")
	default:
	}
}

func TestShutdownForceClosesSSHBeforeWaitingFinalizers(t *testing.T) {
	closeRelease := make(chan struct{})
	finalStarted := make(chan struct{})
	ssh := newTestSSH(make(chan struct{}), closeRelease)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- shutdownDaemon(ctx, 20*time.Millisecond, immediate(), immediate(),
			ssh,
			func() { close(finalStarted) })
	}()

	awaitSignal(t, "SSH force close", ssh.closeEntered)
	select {
	case <-finalStarted:
		t.Fatal("finalizers started before force close returned")
	default:
	}
	close(closeRelease)
	awaitSignal(t, "finalizers", finalStarted)
	if err := <-done; err != nil {
		t.Fatalf("shutdown: %v", err)
	}
}

func TestShutdownReturnsAtHardDeadline(t *testing.T) {
	finalRelease := make(chan struct{})
	ssh := newTestSSH(closedSignal(), closedSignal())
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	started := time.Now()
	err := shutdownDaemon(ctx, time.Second, immediate(), immediate(),
		ssh,
		func() { <-finalRelease })
	close(finalRelease)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdown error = %v, want deadline", err)
	}
	if elapsed := time.Since(started); elapsed > 250*time.Millisecond {
		t.Fatalf("hard deadline returned after %s", elapsed)
	}
}

// brokenSSH fails its drain with a real error, and its forced close with
// another.
type brokenSSH struct{ shutdown, close error }

func (s brokenSSH) Shutdown(context.Context) error { return s.shutdown }
func (s brokenSSH) Close() error                   { return s.close }

type failedDrain struct{ err error }

func (d failedDrain) Shutdown(context.Context) error { return d.err }

func TestShutdownReportsEveryFailure(t *testing.T) {
	sshErr, closeErr, httpErr := errors.New("ssh drain"), errors.New("ssh close"), errors.New("http drain")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	finalized := false
	err := shutdownDaemon(ctx, time.Second, failedDrain{httpErr}, immediate(),
		brokenSSH{sshErr, closeErr}, func() { finalized = true })
	for _, want := range []error{sshErr, closeErr, httpErr} {
		if !errors.Is(err, want) {
			t.Errorf("shutdown error = %v, missing %v", err, want)
		}
	}
	if !finalized {
		t.Error("finalizers were skipped after a failed SSH drain")
	}
}

// A drain that ignores its context must not hold the process past the deadline.
func TestShutdownAbandonsAHungSSH(t *testing.T) {
	hung := make(chan struct{})
	defer close(hung)
	for name, ssh := range map[string]sshShutdowner{
		"drain": hungSSH{drain: hung},
		"close": hungSSH{close: hung},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- shutdownDaemon(ctx, time.Second, immediate(), immediate(), ssh, func() {}) }()
			select {
			case err := <-done:
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("shutdown error = %v, want deadline", err)
				}
			case <-time.After(time.Second):
				t.Fatal("shutdown hung")
			}
		})
	}
}

// hungSSH blocks in whichever step has a channel; a nil drain channel fails the
// drain at once, so the close is reached.
type hungSSH struct{ drain, close <-chan struct{} }

func (s hungSSH) Shutdown(context.Context) error {
	if s.drain == nil {
		return errors.New("ssh drain")
	}
	<-s.drain
	return nil
}

func (s hungSSH) Close() error {
	<-s.close
	return nil
}

func TestDaemonExitsCleanlyOnSIGTERM(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=TestDaemonProcess$")
	cmd.Env = append(os.Environ(),
		"HOSTTHIS_DAEMON_PROCESS=1",
		"HOSTTHIS_TEST_DATA_DIR="+t.TempDir(),
		"HOSTTHIS_WORKER_ENDPOINT="+workertest.Endpoint(t),
	)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatalf("stderr pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start daemon: %v", err)
	}
	finished := make(chan error, 1)
	go func() { finished <- cmd.Wait() }()

	ready := make(chan struct{})
	go func() {
		scanner := bufio.NewScanner(stderr)
		for scanner.Scan() {
			if strings.Contains(scanner.Text(), "http: listening") {
				close(ready)
				return
			}
		}
	}()

	select {
	case <-ready:
	case err := <-finished:
		t.Fatalf("daemon exited before startup: %v", err)
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		<-finished //nolint:errcheck // its error is not under test
		t.Fatal("daemon did not start")
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signal daemon: %v", err)
	}
	select {
	case err := <-finished:
		if err != nil {
			t.Fatalf("daemon shutdown: %v", err)
		}
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		<-finished //nolint:errcheck // its error is not under test
		t.Fatal("daemon did not stop")
	}
}

func TestDaemonProcess(t *testing.T) {
	if os.Getenv("HOSTTHIS_DAEMON_PROCESS") != "1" {
		return
	}
	flag.CommandLine = flag.NewFlagSet("hostthisd-test", flag.ExitOnError)
	os.Args = []string{
		"hostthisd",
		"--data-dir", os.Getenv("HOSTTHIS_TEST_DATA_DIR"),
		"--ssh-addr", "127.0.0.1:0",
		"--http-addr", "127.0.0.1:0",
		"--metrics-addr", "127.0.0.1:0",
		"--apex-domain", "example.test",
		"--landing", filepath.Join(t.TempDir(), "missing.html"),
	}
	// A later flag wins, so a test can override any of the above.
	os.Args = append(os.Args, strings.Fields(os.Getenv("HOSTTHIS_TEST_ARGS"))...)
	main()
}
