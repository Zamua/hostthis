// Package ssh implements the SSH-pipe CLI surface. Every session must offer a
// publickey; the key's SHA256 fingerprint is the identity the application
// services use for quota accounting and ownership checks.
package ssh

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	gossh "github.com/charmbracelet/ssh"
	proxyproto "github.com/pires/go-proxyproto"
	xssh "golang.org/x/crypto/ssh"

	"github.com/Zamua/hostthis/internal/domain"
	"github.com/Zamua/hostthis/internal/drain"
	"github.com/Zamua/hostthis/internal/service"
)

// URLBuilder renders a slug as its public URL.
type URLBuilder func(domain.Slug) string

// PasteReader is the by-slug read `versions` uses to mark the served version.
// Separate from the verb service so the SSH layer stays decoupled from how
// Manage is composed (the cache-invalidating decorator).
type PasteReader interface {
	Get(domain.Slug) (domain.Paste, error)
}

// Server is the SSH listener.
type Server struct {
	Addr        string
	HostKeyPath string
	ApexDomain  string // used in user-visible messages (help text, error hints).
	Upload      *service.Upload
	Deploy      service.SiteDeployer // optional; nil disables static-site archive uploads
	AppRooms    OwnerRooms           // optional; nil answers `rooms` as not found
	Manage      service.PasteManager
	Pastes      PasteReader       // by-slug read for the `versions` current-marker
	KeyGate     *service.KeyGate  // optional; nil disables the Sybil rate limit
	Denylist    *service.DenyGate // optional; nil bans nothing
	// Allow, when set, admits only sessions matching one of its entries: a
	// private deployment such as staging.
	Allow    *domain.Denylist
	Uploads  *UploadAdmission // optional; nil admits every upload at once
	Now      func() time.Time // clock; defaults to time.Now when nil
	BuildURL URLBuilder
	// Pods and PodLinkURL serve `pod`; nil answers that pods are unavailable.
	Pods       *service.Pods
	PodLinkURL func(id, secret string) string
	Logger     *slog.Logger
	// Abuse, when set, receives one line per refused session
	// (docs/spec/operations.md "Abuse log on hostthisd"). Nil disables.
	Abuse service.AbuseLog
	// Metrics is optional; nil records nothing. Kept as a port so this package
	// carries no Prometheus dependency and tests can assert on calls.
	Metrics CommandRecorder
	// ProxyProtocol requires a PROXY v1/v2 header on every connection and takes
	// the client address from it; set only behind a TCP forwarder that sends one.
	ProxyProtocol bool
	// IdleTimeout closes a connection that carries no bytes either way for
	// this long, and MaxSession closes one this long after it was accepted,
	// handshake included. Zero disables the bound.
	IdleTimeout time.Duration
	MaxSession  time.Duration

	// lifecycleMu orders Shutdown/Close against ListenAndServe installing the
	// server, so a server installed after stop is closed instead of served.
	lifecycleMu sync.Mutex
	server      *gossh.Server
	listener    net.Listener
	sessions    drain.Gate
}

// metrics returns the injected recorder, or a no-op when none was wired. The
// nil check lives here rather than at each call site so instrumentation can
// never be the reason a session fails.
func (s *Server) metrics() CommandRecorder {
	if s.Metrics == nil {
		return noopRecorder{}
	}
	return s.Metrics
}

type noopRecorder struct{}

func (noopRecorder) RecordCommand(string, string, time.Duration) {}

// now returns the injected clock, defaulting to time.Now.
func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Server) Shutdown(ctx context.Context) error {
	s.lifecycleMu.Lock()
	s.sessions.Stop()
	srv := s.server
	listener := s.listener
	s.lifecycleMu.Unlock()
	if listener != nil {
		_ = listener.Close()
	}
	var shutdownErr error
	if srv != nil {
		if err := srv.Shutdown(ctx); err != nil && !errors.Is(err, net.ErrClosed) {
			shutdownErr = err
		}
	}
	return errors.Join(shutdownErr, s.sessions.Wait(ctx))
}

func (s *Server) Close() error {
	s.lifecycleMu.Lock()
	s.sessions.Stop()
	srv := s.server
	listener := s.listener
	s.lifecycleMu.Unlock()
	if listener != nil {
		_ = listener.Close()
	}
	var closeErr error
	if srv != nil {
		if err := srv.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			closeErr = err
		}
	}
	return errors.Join(closeErr, s.sessions.Wait(context.Background()))
}

// ListenAndServe blocks, returning whatever the listener returns (nil after a
// clean shutdown or net.ErrClosed).
//
// ProxyProtocol wraps the listener so PROXY protocol v1/v2 headers from a
// TCP-level forwarder are parsed and RemoteAddr() carries the real client IP.
// Required behind a TCP router: without it every session appears to originate
// from the forwarder and the Sybil per-subnet limit collapses to a global cap.
// With it set the header is mandatory.
func (s *Server) ListenAndServe() error {
	signer, err := s.hostSigner()
	if err != nil {
		return err
	}
	srv := &gossh.Server{
		Addr: s.Addr,
		// The auth callbacks only admit. A client may offer a key it cannot sign
		// for, so identity is read after authentication (sessionKeyFingerprint).
		PublicKeyHandler: func(gossh.Context, gossh.PublicKey) bool { return true },
		PasswordHandler: func(ctx gossh.Context, _ string) bool {
			ctx.SetValue(authMethodKey, "password")
			return true
		},
		KeyboardInteractiveHandler: func(ctx gossh.Context, _ xssh.KeyboardInteractiveChallenge) bool {
			ctx.SetValue(authMethodKey, "keyboard-interactive")
			return true
		},
		Handler: chain(s.handleSession,
			// Outermost first from here: shutdown fences new handlers and waits
			// for every active one; metrics count every admitted session,
			// refused ones included; then the command log; keyRequired refuses
			// keyless sessions; then the denylist, the Sybil gate and the
			// dispatcher.
			s.sessionLifecycleMiddleware(),
			s.metricsMiddleware(),
			s.commandLogMiddleware(),
			s.keyRequiredMiddleware(),
			s.denylistMiddleware(),
			s.ratelimitMiddleware(),
		),
	}
	for _, option := range []gossh.Option{
		withHostSigner(signer),
		withConnectionBounds(s.IdleTimeout, s.MaxSession),
		// Refuse port-forwarding, agent-forwarding, X11 and subsystem
		// (sftp/scp) channels: sessions are single-command exchanges that need
		// none of them. Rationale in hardening.go.
		withHardening(),
	} {
		if err := srv.SetOption(option); err != nil {
			return fmt.Errorf("ssh server: %w", err)
		}
	}
	ln, err := net.Listen("tcp", s.Addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", s.Addr, err)
	}
	if s.ProxyProtocol {
		// REQUIRE, explicitly: only the reverse proxy should reach this
		// listener, and it always sends a header. A headerless connection means
		// the front door was bypassed, and serving it would attribute the client
		// to the proxy's own address in keygate subnet accounting.
		ln = &proxyproto.Listener{
			Listener: ln,
			ConnPolicy: func(proxyproto.ConnPolicyOptions) (proxyproto.Policy, error) {
				return proxyproto.REQUIRE, nil
			},
		}
		s.Logger.Info("ssh: PROXY protocol required (real client IPs from PROXY headers; headerless connections refused)")
	}
	s.lifecycleMu.Lock()
	if s.sessions.Stopped() {
		s.lifecycleMu.Unlock()
		_ = ln.Close()
		_ = srv.Close()
		return nil
	}
	s.server = srv
	s.listener = ln
	s.lifecycleMu.Unlock()
	defer func() {
		s.lifecycleMu.Lock()
		if s.server == srv {
			s.listener = nil
		}
		s.lifecycleMu.Unlock()
	}()
	s.Logger.Info("ssh: listening", "addr", s.Addr)
	err = srv.Serve(ln)
	// Shutdown/Close close the listener and then the server's done channel;
	// Serve reports ErrServerClosed instead of net.ErrClosed when it observes
	// the second before returning from the failed Accept.
	if errors.Is(err, net.ErrClosed) || errors.Is(err, gossh.ErrServerClosed) {
		return nil
	}
	return err
}

// middleware wraps a session handler.
type middleware func(next gossh.Handler) gossh.Handler

// chain wraps last in each middleware, the first listed running first.
func chain(last gossh.Handler, outer ...middleware) gossh.Handler {
	for _, m := range slices.Backward(outer) {
		last = m(last)
	}
	return last
}

// withConnectionBounds sets the idle and total-lifetime limits of every
// connection; a zero limit is left unset.
func withConnectionBounds(idle, max time.Duration) gossh.Option {
	return func(srv *gossh.Server) error {
		srv.IdleTimeout, srv.MaxTimeout = idle, max
		return nil
	}
}

// handleSession dispatches one ssh command. sess.Command() is the
// already-shell-split arg vector; its first token is the verb, and an empty
// command means an implicit upload of whatever is on stdin. Upstream
// middlewares guarantee the session carries a public key the gate admitted.
func (s *Server) handleSession(sess gossh.Session) {
	owner, ok := sessionOwner(sess)
	if !ok {
		return
	}

	argv := sess.Command()

	if len(argv) == 0 {
		// A PTY means an interactive `ssh <apex>` with nothing piped in (a
		// pipe gets no PTY): show help rather than blocking on stdin.
		if _, _, hasPty := sess.Pty(); hasPty {
			s.verbHelp(sess, nil)
			return
		}
		s.verbUpload(sess, owner, nil)
		return
	}

	// A leading flag (e.g. `--name "foo"`) is an upload with no slug; without
	// this the dispatcher would treat the flag as a verb.
	if strings.HasPrefix(argv[0], "--") && argv[0] != "--help" {
		s.verbUpload(sess, owner, argv)
		return
	}

	// `<verb> --help` emits verb help instead of running the verb, so asking
	// for documentation never triggers a side effect (delete, pin, ...).
	if argvWantsHelp(argv) {
		if d, ok := lookupVerbDescriptor(argv[0]); ok {
			emitVerbHelp(sess, s.apex(), d)
			_ = sess.Exit(ExitOK)
			return
		}
	}

	switch first := argv[0]; first {
	case "help", "--help", "-h":
		s.verbHelp(sess, argv[1:])
	case "list":
		s.verbList(sess, owner, argv[1:])
	case "get":
		s.verbGet(sess, owner, argv[1:])
	case "url":
		s.verbURL(sess, argv[1:], false)
	case "qr":
		s.verbURL(sess, argv[1:], true)
	case "rename":
		s.verbRename(sess, owner, argv[1:])
	case "delete":
		s.verbDelete(sess, owner, argv[1:])
	case "have":
		s.verbHave(sess, owner, argv[1:])
	case "versions":
		s.verbVersions(sess, owner, argv[1:])
	case "prune":
		s.verbPrune(sess, owner, argv[1:])
	case "rooms":
		s.verbRooms(sess, owner, argv[1:])
	case "pin":
		s.verbPin(sess, owner, argv[1:])
	case "unpin":
		s.verbUnpin(sess, owner, argv[1:])
	case "whoami":
		s.verbWhoami(sess, owner, argv[1:])
	case "pod":
		s.verbPod(sess, owner, argv[1:])
	default:
		// A bare slug is the update shortcut: `cat foo | ssh <apex> <slug>`.
		if _, err := domain.ParseSlug(first); err == nil {
			s.verbUpload(sess, owner, argv) // pass slug as first arg
			return
		}
		msg := unknownCommandMessage(first, s.apex())
		if _, _, hasPty := sess.Pty(); hasPty {
			msg = strings.ReplaceAll(msg, "\n", "\r\n")
		}
		fmt.Fprint(sess.Stderr(), msg) //nolint:errcheck
		_ = sess.Exit(ExitUsage)
	}
}
