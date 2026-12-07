package main

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

// startDaemon runs main() in a subprocess with only the given HOSTTHIS_
// settings, and returns its exit code and stderr. A daemon that stays up is
// killed and fails the test.
func startDaemon(t *testing.T, args string, env ...string) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=TestDaemonProcess$")
	inherited := slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "HOSTTHIS_") })
	cmd.Env = append(append(inherited,
		"HOSTTHIS_DAEMON_PROCESS=1",
		"HOSTTHIS_TEST_DATA_DIR="+t.TempDir(),
		"HOSTTHIS_TEST_ARGS="+args,
	), env...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("daemon did not exit:\n%s", stderr.String())
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return cmd.ProcessState.ExitCode(), stderr.String()
}

// Nothing here is contacted before the listeners are up.
const unusedWorker = "HOSTTHIS_WORKER_ENDPOINT=http://127.0.0.1:1"

func TestDaemonRefusesABadSetting(t *testing.T) {
	for _, tc := range []struct {
		name, args string
		env        []string
		code       int
		says       string
	}{
		{"log format", "", []string{"HOSTTHIS_LOG_FORMAT=xml"}, 2, "HOSTTHIS_LOG_FORMAT"},
		{"integer", "", []string{"HOSTTHIS_FRESH_KEYS_PER_SUBNET=many"}, 2, "HOSTTHIS_FRESH_KEYS_PER_SUBNET"},
		{"duration", "", []string{"HOSTTHIS_FRESH_KEYS_WINDOW=1day"}, 2, "HOSTTHIS_FRESH_KEYS_WINDOW"},
		{"no apex", "--apex-domain=", []string{unusedWorker}, 1, "HOSTTHIS_APEX_DOMAIN"},
		{"no worker", "", nil, 1, "HOSTTHIS_WORKER_ENDPOINT"},
		{"worker token", "", []string{unusedWorker, "HOSTTHIS_WORKER_TOKEN=two words"}, 1, "HOSTTHIS_WORKER_TOKEN"},
		{"admission width", "", []string{unusedWorker, "HOSTTHIS_CREATE_ADMISSION_WIDTH=0"}, 1, "HOSTTHIS_CREATE_ADMISSION_WIDTH"},
		{"screen exemption", "", []string{unusedWorker, "HOSTTHIS_SCREEN_URL=http://127.0.0.1:1", "HOSTTHIS_SCREEN_EXEMPT=me"}, 1, "HOSTTHIS_SCREEN_EXEMPT"},
		{"ssh allow-list", "", []string{unusedWorker, "HOSTTHIS_SSH_ALLOW=me"}, 1, "HOSTTHIS_SSH_ALLOW"},
		{"url mode", "--mode=wildcard", []string{unusedWorker}, 1, "--mode"},
		{"cache backend", "", []string{unusedWorker, "HOSTTHIS_CACHE_BACKEND=redis"}, 1, "HOSTTHIS_CACHE_BACKEND"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			code, stderr := startDaemon(t, tc.args, tc.env...)
			if code != tc.code || !strings.Contains(stderr, tc.says) {
				t.Fatalf("exit %d, want %d and a log naming %s:\n%s", code, tc.code, tc.says, stderr)
			}
			if strings.Contains(stderr, "two words") {
				t.Fatalf("the token reached the log:\n%s", stderr)
			}
		})
	}
}

// A listener that cannot bind ends the process with a failure, so it is
// restarted rather than left serving part of its surface.
func TestDaemonExitsWhenAListenerCannotBind(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = taken.Close() })
	for _, flagName := range []string{"--ssh-addr", "--http-addr", "--metrics-addr"} {
		t.Run(flagName, func(t *testing.T) {
			t.Parallel()
			code, stderr := startDaemon(t, flagName+"="+taken.Addr().String(), unusedWorker)
			if code != 1 || !strings.Contains(stderr, "server error") {
				t.Fatalf("exit %d, want 1 after a server error:\n%s", code, stderr)
			}
		})
	}
}
