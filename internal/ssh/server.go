// Package ssh implements the SSH-pipe CLI surface. Every session must offer a
// publickey; the key's SHA256 fingerprint is the identity the application
// services use for quota accounting and ownership checks.
package ssh

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	gossh "github.com/charmbracelet/ssh"
	"github.com/charmbracelet/wish"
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

// SiteReader resolves a deployed static-site slug for `url` / `qr`. Optional:
// nil means those verbs resolve paste slugs only. Not owner-scoped: the URL is
// a public capability, so resolving a live slug leaks nothing the URL doesn't.
type SiteReader interface {
	Get(domain.Slug) (domain.Site, error)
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
	Sites       SiteReader        // optional; by-slug site read for `url`/`qr` (nil = paste-only)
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
	// (docs/SPEC.md "Abuse log on hostthisd"). Nil disables.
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

func (s *Server) sessionLifecycleMiddleware() wish.Middleware {
	return func(next gossh.Handler) gossh.Handler {
		return func(sess gossh.Session) {
			if !s.sessions.Admit() {
				_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: service restarting")
				_ = sess.Exit(ExitErr)
				return
			}
			defer s.sessions.Release()
			next(sess)
		}
	}
}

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
	srv, err := wish.NewServer(
		wish.WithAddress(s.Addr),
		withHostSigner(signer),
		// The callbacks only admit. A client may offer a key it cannot sign
		// for, so identity is read after authentication (sessionKeyFingerprint).
		wish.WithPublicKeyAuth(func(gossh.Context, gossh.PublicKey) bool { return true }),
		wish.WithPasswordAuth(func(ctx gossh.Context, _ string) bool {
			ctx.SetValue(authMethodKey, "password")
			return true
		}),
		wish.WithKeyboardInteractiveAuth(func(ctx gossh.Context, _ xssh.KeyboardInteractiveChallenge) bool {
			ctx.SetValue(authMethodKey, "keyboard-interactive")
			return true
		}),
		// The LAST middleware in the list wraps the rest and runs FIRST, so
		// they are listed inner-to-outer to get the call order: keyRequired
		// (refuses keyless sessions), then the denylist, then the Sybil gate,
		// then the dispatcher.
		wish.WithMiddleware(
			s.terminalMiddleware(),
			s.ratelimitMiddleware(),
			s.denylistMiddleware(),
			s.keyRequiredMiddleware(),
			s.commandLogMiddleware(),
			// Counts every admitted session, including ones the gates refuse.
			s.metricsMiddleware(),
			// Outermost: shutdown fences new handlers and waits for every active one.
			s.sessionLifecycleMiddleware(),
		),
		withConnectionBounds(s.IdleTimeout, s.MaxSession),
		// Refuse port-forwarding, agent-forwarding, X11 and subsystem
		// (sftp/scp) channels: sessions are single-command exchanges that need
		// none of them. Rationale in hardening.go.
		withHardening(),
	)
	if err != nil {
		return fmt.Errorf("ssh wish server: %w", err)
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

// hostSigner loads, or on first run creates, the PKCS8-PEM host key signer. A
// nil signer (empty HostKeyPath) makes wish.NewServer auto-generate an
// in-memory ed25519 key, which the test fixtures rely on.
func (s *Server) hostSigner() (xssh.Signer, error) {
	if s.HostKeyPath == "" {
		return nil, nil
	}
	signer, err := loadOrCreateHostKey(s.HostKeyPath)
	if err != nil {
		return nil, fmt.Errorf("ssh host key %q: %w", s.HostKeyPath, err)
	}
	return signer, nil
}

// withHostSigner registers a pre-loaded signer as a host key. A nil signer is
// skipped so wish's auto-generate path stays available.
func withHostSigner(signer xssh.Signer) gossh.Option {
	return func(srv *gossh.Server) error {
		if signer == nil {
			return nil
		}
		srv.AddHostKey(signer)
		return nil
	}
}

// withConnectionBounds sets the idle and total-lifetime limits of every
// connection; a zero limit is left unset.
func withConnectionBounds(idle, max time.Duration) gossh.Option {
	return func(srv *gossh.Server) error {
		srv.IdleTimeout, srv.MaxTimeout = idle, max
		return nil
	}
}

// keyRequiredMiddleware refuses sessions that did not authenticate with a
// public key. Every session needs a key to attribute content to an identity
// and enforce the per-identity quota; keyless sessions exit ExitAuth.
func (s *Server) keyRequiredMiddleware() wish.Middleware {
	return func(next gossh.Handler) gossh.Handler {
		return func(sess gossh.Session) {
			if sessionKeyFingerprint(sess) == "" {
				fmt.Fprintln(sess.Stderr(), "hostthis: ssh key required.")                                              //nolint:errcheck
				fmt.Fprintln(sess.Stderr(), "  generate one (ssh-keygen -t ed25519) and add it to ssh-agent,")          //nolint:errcheck
				fmt.Fprintf(sess.Stderr(), "  or pass it on the command line: ssh -i ~/.ssh/id_ed25519 %s\n", s.apex()) //nolint:errcheck
				_ = sess.Exit(ExitAuth)
				return
			}
			next(sess)
		}
	}
}

// sessionKeyFingerprint is the fingerprint of the key whose signature
// authenticated the session, or "" when no key did (password or
// keyboard-interactive). It is the only source of a session's identity.
func sessionKeyFingerprint(sess gossh.Session) string {
	key := sess.PublicKey()
	if key == nil {
		return ""
	}
	return fingerprintKey(key)
}

// sessionOwner parses the session's key fingerprint into its owner. On failure
// it answers on stderr, exits ExitAuth and reports false.
func sessionOwner(sess gossh.Session) (domain.Owner, bool) {
	owner, err := domain.OwnerFromKeyFingerprint(sessionKeyFingerprint(sess))
	if err != nil {
		fmt.Fprintln(sess.Stderr(), "hostthis: add an ssh key. this command needs an identity") //nolint:errcheck
		_ = sess.Exit(ExitAuth)
		return domain.Owner{}, false
	}
	return owner, true
}

// denylistMiddleware refuses a session off the allow-list, when there is one,
// or a banned key or network, ahead of the Sybil gate, so a refused session
// records nothing there.
func (s *Server) denylistMiddleware() wish.Middleware {
	return func(next gossh.Handler) gossh.Handler {
		return func(sess gossh.Session) {
			if s.Denylist == nil && s.Allow == nil {
				next(sess)
				return
			}
			owner, ok := sessionOwner(sess)
			if !ok {
				return
			}
			addr, _ := netip.AddrFromSlice(remoteIP(sess))
			if s.Allow != nil {
				if _, ok := s.Allow.Match(owner.Fingerprint(), addr); !ok {
					_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: this instance is private; your key or network is not on its allow-list")
					_ = sess.Exit(ExitBanned)
					return
				}
			}
			if _, banned := s.Denylist.Check(owner, addr); banned {
				// No reason and no matched entry: a refused client learns nothing.
				fmt.Fprintln(sess.Stderr(), "hostthis: connection refused") //nolint:errcheck
				_ = sess.Exit(ExitBanned)
				return
			}
			next(sess)
		}
	}
}

// ratelimitMiddleware enforces the Sybil cap on how many distinct fresh
// fingerprints one IP subnet may introduce per window. Any (key, subnet) pair
// already seen passes with no accounting. A nil KeyGate makes this a no-op.
func (s *Server) ratelimitMiddleware() wish.Middleware {
	return func(next gossh.Handler) gossh.Handler {
		return func(sess gossh.Session) {
			if s.KeyGate == nil {
				next(sess)
				return
			}
			owner, ok := sessionOwner(sess)
			if !ok {
				return
			}
			ip := remoteIP(sess)
			subnet := domain.SubnetOf(ip)
			fresh, err := s.KeyGate.AdmitFrom(owner, subnet, domain.AddrText(ip))
			if err != nil {
				if ref, ok := errors.AsType[*service.SybilRefusal](err); ok {
					fmt.Fprintf(sess.Stderr(), "hostthis: too many new keys from this network today\n")                                    //nolint:errcheck
					fmt.Fprintf(sess.Stderr(), "  subnet %s used %d of %d in the last 24h\n", ref.Subnet, ref.FreshCountInWindow, ref.Cap) //nolint:errcheck
					_, _ = fmt.Fprintf(sess.Stderr(), "  your key %s isn't yet registered here\n", owner.Fingerprint())
					fmt.Fprintln(sess.Stderr(), "to get in:") //nolint:errcheck
					_, _ = fmt.Fprintln(sess.Stderr(), "  (a) use a key already known on this subnet")
					if frees := ref.NextSlotFreesAt(); !frees.IsZero() {
						_, _ = fmt.Fprintf(sess.Stderr(), "  (b) wait until %s\n", frees.UTC().Format("2006-01-02 15:04 UTC"))
					}
					_ = sess.Exit(ExitSybilRefuse)
					return
				}
				if errors.Is(err, service.ErrSybilRateLimit) {
					// Fallback when the rich enrichment failed.
					_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: too many new keys from this network today.")
					_, _ = fmt.Fprintln(sess.Stderr(), "  try again tomorrow, or use an existing key already known to hostthis.")
					_ = sess.Exit(ExitSybilRefuse)
					return
				}
				s.Logger.Error("ssh: key gate", "err", err)
				_, _ = fmt.Fprintf(sess.Stderr(), "hostthis: key gate: %v\n", err)
				_ = sess.Exit(ExitErr)
				return
			}
			if fresh && s.Abuse != nil {
				s.Abuse.Log(domain.AbuseCreated, "ssh", ExitOK, remoteIP(sess))
			}
			next(sess)
		}
	}
}

// terminalMiddleware is the innermost middleware: the verb dispatcher. It
// ignores next (wish's noop stub) because nothing follows it in the chain.
func (s *Server) terminalMiddleware() wish.Middleware {
	return func(_ gossh.Handler) gossh.Handler {
		return s.handleSession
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

// -- upload (new + update) --------------------------------------------------

func (s *Server) verbUpload(sess gossh.Session, owner domain.Owner, argv []string) {
	// argv may be:
	//   nil / []              → new upload
	//   [<slug>]              → update an existing slug
	//   [--name "label"] etc. → new upload with flags
	//   [<slug> --name "…"]   → update with flags (rename in one shot)
	args, err := parseUploadFlags(argv)
	if err != nil {
		emitUsageErr(sess, err)
		return
	}
	// The live session reader goes straight to the service layer's streaming
	// pipeline; buffering the body here would peak memory at HardRawByteCap
	// per concurrent upload. The peek is non-destructive: the gzip magic
	// decides site-vs-paste, and only a paste takes the paste input cap (a
	// site archive is capped by the deploy service).
	//
	// The peek also waits for the body to start (or end) before admission, so
	// a session that sends nothing holds no upload slot.
	paced := &pacedReader{r: uploadBody(sess), now: time.Now}
	peeked := bufio.NewReaderSize(paced, 512)
	head, _ := peeked.Peek(2)
	isArchive := s.Deploy != nil && args.Type == "" && domain.HasGzipMagic(head)
	// Admission precedes every read past that small buffer, so a queued upload
	// holds no encoder and SSH flow control stalls its client.
	if s.Uploads != nil {
		release, err := s.Uploads.AcquireFrom(sess.Context(), owner, uploadNetwork(sess))
		if err != nil {
			if sess.Context().Err() == nil {
				s.emitServiceErr(sess, err)
			}
			return
		}
		defer release()
		paced.arm(s.Uploads.Pace())
	}
	limited := io.LimitReader(peeked, int64(domain.HardRawByteCap)+1)

	if args.Slug != "" {
		// Update path.
		slug, _ := domain.ParseSlug(args.Slug)

		// A gzip-tar archive piped at an owned site slug re-deploys in place;
		// the slug positional decides new-vs-update.
		if isArchive {
			res, err := s.Deploy.DeployToSlug(sess.Context(), slug, peeked, owner)
			s.emitSite(sess, owner, res, err)
			return
		}

		res, err := s.Manage.Update(sess.Context(), slug, owner, limited, args.Type)
		if err != nil {
			// Through emitServiceErr like every other verb, so a foreign slug
			// reports the same not-found text `get` and `delete` do.
			s.emitServiceErr(sess, err)
			return
		}
		if args.Name != "" {
			// A refused label is reported instead of the success banner: the
			// paste kept its old one, so announcing the save hides half of what
			// the command was asked to do.
			if err := s.Manage.Rename(slug, owner, args.Name); err != nil {
				s.emitServiceErr(sess, err)
				return
			}
		}
		// What the bytes were detected as, so a misdetection shows at once.
		_, _ = fmt.Fprintf(sess.Stderr(), "v%d saved: %s, %s.\n", res.NewVer, res.NewKind, humanBytes(res.NewSize))
		if note := kindChangeNote(slug, res); note != "" {
			_, _ = fmt.Fprintln(sess.Stderr(), note)
		}
		if res.WasPinned {
			_, _ = fmt.Fprintf(sess.Stderr(),
				"note: this paste is pinned to v%d, so the URL still serves v%d, not v%d.\n",
				res.PinnedAt, res.PinnedAt, res.NewVer)
			_, _ = fmt.Fprintf(sess.Stderr(), "  ssh %s unpin %s        # always serve latest\n", s.apex(), slug)
			_, _ = fmt.Fprintf(sess.Stderr(), "  ssh %s pin %s %d       # serve this new version\n", s.apex(), slug, res.NewVer)
		}
		s.emitURL(sess, owner, res.Paste.Slug)
		return
	}

	// Create path. A gzip magic prefix (with no explicit type hint) routes to
	// the site deploy; everything else is a single-file paste.
	if isArchive {
		res, err := s.Deploy.Deploy(sess.Context(), peeked, owner)
		s.emitSite(sess, owner, res, err)
		return
	}

	res, err := s.Upload.Create(sess.Context(), limited, owner, args.Name, args.Type)
	if err != nil {
		s.emitServiceErr(sess, err)
		return
	}
	_, _ = fmt.Fprintf(sess.Stderr(), "%s, %s, v1.\n", res.Paste.Kind, humanBytes(res.Paste.Manifest.Size()))
	if res.Paste.Name != "" {
		_, _ = fmt.Fprintf(sess.Stderr(), "labeled %q.\n", res.Paste.Name)
	}
	// The commit answered the owner's total, so the quota warning needs no
	// lookup of its own unless it fires.
	s.printURL(sess, res.Paste.Slug)
	if res.OwnerBytes > 0 {
		s.warnQuotaAt(sess, owner, int(res.OwnerBytes), domain.UserQuotaBytes)
	} else {
		s.warnQuota(sess, owner)
	}
	_ = sess.Exit(ExitOK)
}

// emitSite ends a site deploy with the same response shape a single-file
// upload gets. A foreign-owned or absent site exits with a not-found
// byte-identical to any other, so a non-owner cannot probe existence or
// ownership. Sites have no name field, so --name is ignored.
func (s *Server) emitSite(sess gossh.Session, owner domain.Owner, res service.SiteResult, err error) {
	if err != nil {
		s.emitServiceErr(sess, err)
		return
	}
	// The archive's shape is what the deploy landed as, so the line names it:
	// a base of notes deployed as a knowledge base must not report a site.
	kind := "site"
	if res.Site.Kind == domain.KindKnowledgeBase {
		kind = "knowledge base"
	}
	_, _ = fmt.Fprintf(sess.Stderr(), "%s: %d file(s), %s, v%d.\n",
		kind, len(res.Site.Manifest.Files), humanBytes(res.Site.Manifest.Size()), res.Version)
	if res.WasPinned {
		_, _ = fmt.Fprintf(sess.Stderr(), "note: this %s is pinned, so the URL still serves the pinned version, not v%d.\n", kind, res.Version)
		_, _ = fmt.Fprintf(sess.Stderr(), "  ssh %s unpin %s        # always serve latest\n", s.apex(), res.Site.Slug)
	}
	s.emitURL(sess, owner, res.Site.Slug)
}

// emitURL ends a successful create or update: the URL alone on stdout, so a
// `$(... | ssh -T apex)` capture stays clean, its QR code on stderr, then the
// quota warning when the owner is nearly full.
func (s *Server) emitURL(sess gossh.Session, owner domain.Owner, slug domain.Slug) {
	s.printURL(sess, slug)
	s.warnQuota(sess, owner)
	_ = sess.Exit(ExitOK)
}

// printURL writes the URL alone on stdout and its QR code on stderr.
func (s *Server) printURL(sess gossh.Session, slug domain.Slug) {
	url := s.BuildURL(slug)
	_, _ = fmt.Fprintln(sess, url)
	writeQR(sess.Stderr(), url)
}

// warnQuota is warnQuotaAt with the owner's usage looked up.
// Best-effort: any lookup error stays silent, the upload already succeeded.
func (s *Server) warnQuota(sess gossh.Session, owner domain.Owner) {
	if s.Manage == nil {
		return
	}
	info, err := s.Manage.Whoami(owner, "")
	if err != nil {
		return
	}
	s.warnQuotaAt(sess, owner, info.UsedBytes, info.QuotaBytes)
}

// warnQuotaAt tells an owner using used bytes of quota, once past
// domain.QuotaWarnPercent, how full it is and where the space went, before an
// upload is first refused. Best-effort: any lookup error stays silent, the
// upload already succeeded.
func (s *Server) warnQuotaAt(sess gossh.Session, owner domain.Owner, used, quota int) {
	if s.Manage == nil || !domain.QuotaNearlyFull(used, quota) {
		return
	}
	_, _ = fmt.Fprintf(sess.Stderr(), "note: quota %d%% full (%s of %s).\n",
		used*100/quota, humanBytes(used), humanBytes(quota))
	pastes, err := s.Manage.List(owner)
	if err != nil {
		return
	}
	var largest listItemView
	for _, it := range newListView(pastes) {
		if it.SizeBytes > largest.SizeBytes {
			largest = it
		}
	}
	if largest.Slug == "" {
		return
	}
	_, _ = fmt.Fprintf(sess.Stderr(), "  largest: %s (%s). free old versions: ssh %s prune %s --dry-run\n",
		largest.Slug, humanBytes(largest.SizeBytes), s.apex(), largest.Slug)
}

// -- list -------------------------------------------------------------------

func (s *Server) verbList(sess gossh.Session, owner domain.Owner, argv []string) {
	format, rest, err := parseOutputFormat(argv)
	if err != nil {
		emitUsageErr(sess, err)
		return
	}
	order, _, err := parseListSort(rest)
	if err != nil {
		emitUsageErr(sess, err)
		return
	}
	pastes, err := s.Manage.List(owner)
	if err != nil {
		s.emitServiceErr(sess, err)
		return
	}
	items := newListView(pastes)
	sortListView(items, order)
	if err := writeList(sess, sess.Stderr(), format, items); err != nil {
		s.emitServiceErr(sess, err)
		return
	}
	_ = sess.Exit(ExitOK)
}

// writeList renders the list verb's output. json mode writes only the array
// (empty [] when nothing is active), with no "no active pastes" line.
func writeList(stdout, stderr io.Writer, format outputFormat, items []listItemView) error {
	if format == formatJSON {
		return writeJSON(stdout, items)
	}
	if len(items) == 0 {
		_, _ = fmt.Fprintln(stderr, "no active pastes")
		return nil
	}
	// The header goes on stdout, not stderr: stdout/stderr interleaving is
	// non-deterministic over ssh, so a stderr header can arrive after the rows.
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	// SIZE is what the item COSTS the owner (every live version for a paste),
	// so the column sums to whoami.
	_, _ = fmt.Fprintln(tw, "SLUG\tNAME\tSIZE\tKIND\tVERS\tUPDATED")
	for _, it := range items {
		name := it.Name
		if name == "" {
			name = "-"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
			it.Slug, name, humanBytes(it.SizeBytes), it.Kind, versCol(it), updatedCol(it))
	}
	_ = tw.Flush()
	// VERS shows the SERVED version number, not how many are stored, so it
	// cannot explain the gap on its own: a paste at v3 with v1 deleted is
	// charged for two.
	if MultiVersionNote(items) {
		_, _ = fmt.Fprintln(stderr,
			"\nSIZE counts every live version. Run `versions <slug>` for the per-version breakdown.")
	}
	return nil
}

// updatedCol renders the table UPDATED column as a UTC date, or "-" when the
// backend gave no timestamp.
func updatedCol(it listItemView) string {
	if it.updatedAt.IsZero() {
		return "-"
	}
	return it.updatedAt.UTC().Format("2006-01-02")
}

// -- show -------------------------------------------------------------------

func (s *Server) verbGet(sess gossh.Session, owner domain.Owner, argv []string) {
	slug, err := requireSlug(argv)
	if err != nil {
		emitUsageErr(sess, err)
		return
	}
	_, rc, err := s.Manage.Show(slug, owner)
	if err != nil {
		s.emitServiceErr(sess, err)
		return
	}
	defer rc.Close() //nolint:errcheck
	// Copied, never buffered: the paste is served decompressed (docs/SPEC.md
	// "Reads are constant-memory too").
	_, _ = io.Copy(sess, rc)
	_ = sess.Exit(ExitOK)
}

// -- url / qr ----------------------------------------------------------------

// verbURL prints the shareable URL for an existing slug on stdout, and with
// qr set the QR code on stderr, mirroring create. No ownership check (the URL
// is a public capability), but the target must exist, otherwise the standard
// not-found.
func (s *Server) verbURL(sess gossh.Session, argv []string, qr bool) {
	slug, err := requireSlug(argv)
	if err != nil {
		emitUsageErr(sess, err)
		return
	}
	url, ok := s.resolveExistingURL(slug)
	if !ok {
		_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: not found")
		_ = sess.Exit(ExitNotFound)
		return
	}
	_, _ = fmt.Fprintln(sess, url)
	if qr {
		writeQR(sess.Stderr(), url)
	}
	_ = sess.Exit(ExitOK)
}

// resolveExistingURL resolves slug to its shareable URL when it names an
// existing paste or, failing that, a static site. No ownership check: knowing
// the slug already grants read access at the URL.
func (s *Server) resolveExistingURL(slug domain.Slug) (string, bool) {
	if s.Pastes != nil {
		if p, err := s.Pastes.Get(slug); err == nil {
			return s.BuildURL(p.Slug), true
		}
	}
	if s.Sites != nil {
		if site, err := s.Sites.Get(slug); err == nil {
			return s.BuildURL(site.Slug), true
		}
	}
	return "", false
}

// -- rename ------------------------------------------------------------------

func (s *Server) verbRename(sess gossh.Session, owner domain.Owner, argv []string) {
	if len(argv) < 1 {
		emitUsageErr(sess, errors.New("usage: rename <slug> [label]  (omit the label to clear it)"))
		return
	}
	slug, err := domain.ParseSlug(argv[0])
	if err != nil {
		emitUsageErr(sess, fmt.Errorf("invalid slug %q", argv[0]))
		return
	}
	// ssh flattens the command to one space-joined string, so a multi-word
	// label arrives as several tokens and must be rejoined; quoting cannot
	// survive. No tokens clears the label, which is the only invocable clear
	// path since an empty-string argument cannot survive that join either.
	name := strings.Join(argv[1:], " ")
	if err := s.Manage.Rename(slug, owner, name); err != nil {
		s.emitServiceErr(sess, err)
		return
	}
	if name == "" {
		_, _ = fmt.Fprintln(sess.Stderr(), "label cleared.")
	} else {
		_, _ = fmt.Fprintln(sess.Stderr(), "renamed.")
	}
	_ = sess.Exit(ExitOK)
}

// -- delete -----------------------------------------------------------------

func (s *Server) verbDelete(sess gossh.Session, owner domain.Owner, argv []string) {
	// Two-shape dispatch:
	//   delete <slug>           → wipe the whole paste
	//   delete <slug> <verN>    → tombstone just that version
	//   delete <slug> <a>-<b>   → tombstone every live version in a..b but the served one
	// Anything else → usage error.
	switch len(argv) {
	case 0:
		_, _ = fmt.Fprintln(sess.Stderr(), "usage: delete <slug> [<ver> | <from>-<to>]")
		_ = sess.Exit(ExitUsage)
		return
	case 1:
		slug, err := requireSlug(argv)
		if err != nil {
			emitUsageErr(sess, err)
			return
		}
		err = s.Manage.Delete(slug, owner)
		// A not-found paste may still name a site, so try the owner-checked
		// site delete before surfacing not-found. Only a clean site delete
		// short-circuits; any site-side error keeps the paste not-found so the
		// cases stay indistinguishable.
		if errors.Is(err, service.ErrNotFound) && s.Deploy != nil {
			if serr := s.Deploy.Delete(slug, owner); serr == nil {
				_, _ = fmt.Fprintln(sess.Stderr(), "deleted.")
				_ = sess.Exit(ExitOK)
				return
			}
		}
		if err != nil {
			s.emitServiceErr(sess, err)
			return
		}
		_, _ = fmt.Fprintln(sess.Stderr(), "deleted.")
		_ = sess.Exit(ExitOK)
		return
	case 2:
		slug, err := requireSlug(argv[:1])
		if err != nil {
			emitUsageErr(sess, err)
			return
		}
		if lo, hi, isRange, err := domain.ParseVersionRange(argv[1]); isRange {
			if err != nil {
				emitUsageErr(sess, err)
				return
			}
			s.deleteVersions(sess, owner, slug, func(vers []domain.Version, served int) []domain.Version {
				return domain.VersionsInRange(vers, served, lo, hi)
			}, false)
			return
		}
		verNum, err := parseVersionArg(argv[1])
		if err != nil {
			emitUsageErr(sess, err)
			return
		}
		res, err := s.Manage.DeleteVersion(slug, owner, verNum)
		switch {
		case err == nil:
			_, _ = fmt.Fprintf(sess.Stderr(), "deleted v%d. freed %s.\n", res.VerNum, humanBytes(res.FreedBytes))
			_ = sess.Exit(ExitOK)
		case errors.Is(err, service.ErrVersionAlreadyDeleted):
			_, _ = fmt.Fprintf(sess.Stderr(), "version v%d already deleted\n", verNum)
			_ = sess.Exit(ExitOK)
		case errors.Is(err, service.ErrVersionCurrentlyServed):
			_, _ = fmt.Fprintf(sess.Stderr(), "hostthis: v%d is currently served. pin a different version first (or `unpin` if pinning was active)\n", verNum)
			_ = sess.Exit(ExitUsage)
		default:
			s.emitServiceErr(sess, err)
		}
		return
	default:
		_, _ = fmt.Fprintln(sess.Stderr(), "usage: delete <slug> [<ver> | <from>-<to>]")
		_ = sess.Exit(ExitUsage)
		return
	}
}

// verbPrune deletes every version of a slug except the served one and the
// newest --keep (default domain.DefaultPruneKeep) live ones.
func (s *Server) verbPrune(sess gossh.Session, owner domain.Owner, argv []string) {
	keep, dryRun := domain.DefaultPruneKeep, false
	var rest []string
	for i := 0; i < len(argv); i++ {
		switch a := argv[i]; {
		case a == "--dry-run" || a == "-n":
			dryRun = true
		case a == "--keep" && i+1 < len(argv):
			i++
			n, err := strconv.Atoi(argv[i])
			if err != nil || n < 0 {
				emitUsageErr(sess, fmt.Errorf("invalid --keep %q (want 0 or more)", argv[i]))
				return
			}
			keep = n
		default:
			rest = append(rest, a)
		}
	}
	slug, err := requireSlug(rest)
	if err != nil {
		emitUsageErr(sess, err)
		return
	}
	s.deleteVersions(sess, owner, slug, func(vers []domain.Version, served int) []domain.Version {
		return domain.VersionsToPrune(vers, served, keep)
	}, dryRun)
}

// deleteVersions runs a multi-version delete and reports it: the picked
// versions on stdout (one per line, so a dry run pipes cleanly), the summary
// on stderr.
func (s *Server) deleteVersions(sess gossh.Session, owner domain.Owner, slug domain.Slug, pick service.VersionPicker, dryRun bool) {
	res, err := s.Manage.DeleteVersions(slug, owner, pick, dryRun)
	if dryRun {
		if err != nil {
			s.emitServiceErr(sess, err)
			return
		}
		size := 0
		for _, v := range res.Picked {
			_, _ = fmt.Fprintf(sess, "v%d\t%s\n", v.VerNum, humanBytes(v.Size))
			size += v.Size
		}
		_, _ = fmt.Fprintf(sess.Stderr(), "would delete %d version(s), up to %s (files shared with kept versions free nothing).\n",
			len(res.Picked), humanBytes(size))
		_ = sess.Exit(ExitOK)
		return
	}
	for _, d := range res.Deleted {
		_, _ = fmt.Fprintf(sess, "v%d\n", d.VerNum)
	}
	if len(res.Deleted) > 0 || err == nil {
		_, _ = fmt.Fprintf(sess.Stderr(), "deleted %d version(s). freed %s.\n", len(res.Deleted), humanBytes(res.FreedBytes))
	}
	if err != nil {
		s.emitServiceErr(sess, err)
		return
	}
	_ = sess.Exit(ExitOK)
}

// parseVersionArg parses "2" or "v2" → 2. Rejects negatives and zero.
func parseVersionArg(s string) (int, error) {
	s = strings.TrimPrefix(s, "v")
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("invalid version %q (want a positive integer like 2 or v2)", s)
	}
	return n, nil
}

// -- versions / pin ---------------------------------------------------------

// verbHave prints a site's head as a keep list (docs/SPEC.md "Redeploy reuse").
func (s *Server) verbHave(sess gossh.Session, owner domain.Owner, argv []string) {
	format, rest, err := parseOutputFormat(argv)
	if err != nil {
		emitUsageErr(sess, err)
		return
	}
	slug, err := requireSlug(rest)
	if err != nil {
		emitUsageErr(sess, err)
		return
	}
	if s.Deploy == nil {
		s.emitServiceErr(sess, service.ErrNotFound)
		return
	}
	held, err := s.Deploy.Have(slug, owner)
	if err != nil {
		s.emitServiceErr(sess, err)
		return
	}
	if format == formatJSON {
		if err := writeJSON(sess, haveView{Base: held.Base, Files: held.Files}); err != nil {
			s.emitServiceErr(sess, err)
			return
		}
		_ = sess.Exit(ExitOK)
		return
	}
	w := bufio.NewWriter(sess)
	_, _ = fmt.Fprintf(w, "base %d\n", held.Base)
	for _, f := range held.Files {
		_, _ = fmt.Fprintf(w, "%s  %s\n", f.Digest, f.Path)
	}
	_ = w.Flush()
	_ = sess.Exit(ExitOK)
}

func (s *Server) verbVersions(sess gossh.Session, owner domain.Owner, argv []string) {
	format, rest, err := parseOutputFormat(argv)
	if err != nil {
		emitUsageErr(sess, err)
		return
	}
	slug, err := requireSlug(rest)
	if err != nil {
		emitUsageErr(sess, err)
		return
	}
	vers, err := s.Manage.Versions(slug, owner)
	if err != nil {
		s.emitServiceErr(sess, err)
		return
	}
	// Guard a caller that left Pastes nil: the render still works, minus the
	// current-version marker.
	var p domain.Paste
	if s.Pastes != nil {
		p, _ = s.Pastes.Get(slug)
	}
	now := s.now().UTC()

	// With no pin, the served version is the highest non-deleted ver_num.
	// ListVersions is newest-first including tombstones, so the first
	// non-deleted entry is it.
	servedVer := p.PinnedVersion
	if servedVer == 0 {
		for _, v := range vers {
			if !v.Deleted {
				servedVer = v.VerNum
				break
			}
		}
	}

	if format == formatJSON {
		// json mode: stdout carries only the object; the pin footer (normally
		// on stderr) folds into the document.
		if err := writeJSON(sess, newVersionsView(string(slug), p, vers, servedVer, now)); err != nil {
			s.emitServiceErr(sess, err)
			return
		}
		_ = sess.Exit(ExitOK)
		return
	}

	// Space-padded columns (see verbList) so the marker column widens to fit
	// "current" / "deleted" and the date and size stay aligned.
	tw := tabwriter.NewWriter(sess, 0, 0, 2, ' ', 0)
	for _, v := range vers {
		marker := ""
		switch {
		case v.Deleted:
			marker = "deleted"
		case v.VerNum == servedVer:
			marker = "current"
		}
		size := humanBytes(v.Size)
		if v.Deleted {
			size = "-"
		}
		_, _ = fmt.Fprintf(tw, "v%d\t%s\t%s\t%s\n",
			v.VerNum, marker, v.CreatedAt.Format("2006-01-02 15:04 UTC"), size)
	}
	_ = tw.Flush()
	pinNote := "unpinned"
	if p.PinnedVersion != 0 {
		pinNote = fmt.Sprintf("pinned to v%d", p.PinnedVersion)
	}
	_, _ = fmt.Fprintln(sess.Stderr(), pinNote)
	_ = sess.Exit(ExitOK)
}

func (s *Server) verbUnpin(sess gossh.Session, owner domain.Owner, argv []string) {
	slug, err := requireSlug(argv)
	if err != nil {
		emitUsageErr(sess, err)
		return
	}
	if err := s.Manage.Unpin(slug, owner); err != nil {
		s.emitServiceErr(sess, err)
		return
	}
	_, _ = fmt.Fprintln(sess.Stderr(), "unpinned. URL now serves the latest version.")
	_ = sess.Exit(ExitOK)
}

func (s *Server) verbPin(sess gossh.Session, owner domain.Owner, argv []string) {
	if len(argv) < 2 {
		emitUsageErr(sess, errors.New("usage: pin <slug> <ver-num>"))
		return
	}
	slug, err := domain.ParseSlug(argv[0])
	if err != nil {
		emitUsageErr(sess, fmt.Errorf("invalid slug %q", argv[0]))
		return
	}
	verNum, err := parseVersionArg(argv[1])
	if err != nil {
		emitUsageErr(sess, fmt.Errorf("invalid version %q", argv[1]))
		return
	}
	ver, err := s.Manage.Pin(slug, owner, verNum)
	if err != nil {
		s.emitServiceErr(sess, err)
		return
	}
	_, _ = fmt.Fprintf(sess.Stderr(), "pinned v%d.\n", ver.VerNum)
	_ = sess.Exit(ExitOK)
}

// -- whoami -----------------------------------------------------------------

func (s *Server) verbWhoami(sess gossh.Session, owner domain.Owner, argv []string) {
	format, _, err := parseOutputFormat(argv)
	if err != nil {
		emitUsageErr(sess, err)
		return
	}
	subnet := domain.SubnetOf(remoteIP(sess))
	info, err := s.Manage.Whoami(owner, subnet)
	if err != nil {
		s.emitServiceErr(sess, err)
		return
	}

	if format == formatJSON {
		if err := writeJSON(sess, newWhoamiView(info)); err != nil {
			s.emitServiceErr(sess, err)
			return
		}
		_ = sess.Exit(ExitOK)
		return
	}

	// The "key:" prefix is an internal identity namespace, so only the
	// fingerprint is shown. The digest is hex, not `ssh-keygen -lf`'s base64
	// (see fingerprintKey).
	_, _ = fmt.Fprintf(sess, "key:     %s\n", info.Owner.Fingerprint())
	if !info.FirstSeen.IsZero() {
		_, _ = fmt.Fprintf(sess, "joined:  %s\n", info.FirstSeen.Format("2006-01-02"))
	}
	_, _ = fmt.Fprintf(sess, "active:  %d paste(s)\n", info.Active)
	if info.QuotaBytes > 0 {
		pct := float64(info.UsedBytes) * 100 / float64(info.QuotaBytes)
		_, _ = fmt.Fprintf(sess, "quota:   %s / %s (%.0f%%)\n",
			humanBytes(info.UsedBytes), humanBytes(info.QuotaBytes), pct)
		if info.RoomBytes > 0 {
			_, _ = fmt.Fprintf(sess, "rooms:   %s of that in your apps' rooms\n", humanBytes(info.RoomBytes))
		}
	}
	if info.Session.Subnet != "" {
		_, _ = fmt.Fprintln(sess)
		_, _ = fmt.Fprintln(sess, "session:")
		_, _ = fmt.Fprintf(sess, "  subnet:        %s\n", info.Session.Subnet)
		_, _ = fmt.Fprintf(sess, "  subnet budget: %d of %d fresh keys used here today\n",
			info.Session.SubnetFreshCount, info.Session.SubnetCap)
	}
	_ = sess.Exit(ExitOK)
}

// -- help -------------------------------------------------------------------

// verbHelp dispatches help requests. No args emits the global banner, which
// characterization tests pin byte-exact. One arg naming a known verb emits verb
// help; both go to stdout. Anything else prefixes an `unknown verb` line and
// falls back to the banner on stderr, still exiting 0 because help is what was
// asked for.
func (s *Server) verbHelp(sess gossh.Session, rest []string) {
	if len(rest) == 0 {
		emitHelp(sess, sess, s.apex())
		_ = sess.Exit(ExitOK)
		return
	}
	verb := rest[0]
	if d, ok := lookupVerbDescriptor(verb); ok {
		emitVerbHelp(sess, s.apex(), d)
		_ = sess.Exit(ExitOK)
		return
	}
	// PTY-aware CRLF for the prefix line, matching emitHelp's discipline.
	prefix := fmt.Sprintf("hostthis: unknown verb %q\n\n", verb)
	if _, _, hasPty := sess.Pty(); hasPty {
		prefix = strings.ReplaceAll(prefix, "\n", "\r\n")
	}
	fmt.Fprint(sess.Stderr(), prefix) //nolint:errcheck
	emitHelp(sess.Stderr(), sess, s.apex())
	_ = sess.Exit(ExitOK)
}

// apex returns the configured apex domain. cmd/hostthisd refuses to start with
// an empty apex, so it is always non-empty in production; a test constructing
// Server directly must set ApexDomain.
func (s *Server) apex() string { return s.ApexDomain }

// emitHelp writes the help text to stderr, translating LF to CRLF when the
// session has a PTY. A client PTY is in raw mode and expects \r\n; a bare \n
// staircases the output (the cursor advances without returning to column 0).
// Interactive `ssh <apex>` allocates a PTY, `ssh <apex> help` does not.
// emitHelp writes the banner to w: the session's stdout when help was asked
// for, so it can be piped and paged, and its stderr when it follows an error.
func emitHelp(w io.Writer, sess gossh.Session, apex string) {
	text := helpText(apex)
	if _, _, hasPty := sess.Pty(); hasPty {
		text = strings.ReplaceAll(text, "\n", "\r\n")
		fmt.Fprint(w, text, "\r\n") //nolint:errcheck
		return
	}
	fmt.Fprintln(w, text) //nolint:errcheck
}

// helpTextTemplate is the canonical user-facing help. {{apex}} and {{quota}}
// are substituted at render time, so the text is correct under any deployment.
const helpTextTemplate = `Pipe a rendered file in, get a URL out. Pastes persist indefinitely.

UPLOAD  (-T silences the ssh pseudo-terminal warning; put -- before an
         upload flag, or ssh parses it as its own)

    cat foo.html   | ssh -T {{apex}}
    cat doc.md     | ssh -T {{apex}} -- --name "design notes"
    git diff       | ssh -T {{apex}}                 rendered as a diff
    cat chart.mmd  | ssh -T {{apex}}                 mermaid diagram
    cat report.pdf | ssh -T {{apex}}                 paged pdf viewer
    cat sales.csv  | ssh -T {{apex}}                 sortable table + SQL
    cat events.json| ssh -T {{apex}}                 collapsible tree
    cat cpu.folded | ssh -T {{apex}}                 interactive flame graph
    cat app.ndjson | ssh -T {{apex}}                 log viewer (query + histogram)
    cat nginx.conf | ssh -T {{apex}}                 text with linkable lines
    cat x.txt      | ssh -T {{apex}} -- --type csv   force a renderer

UPDATE & MANAGE (owner only; ssh key authenticates)

    cat foo.html | ssh -T {{apex}} <slug>   replace bytes; URL stays the same
    ssh {{apex}} list [--sort size]         all your active pastes
    ssh {{apex}} get <slug>                 read content back
    ssh {{apex}} url <slug>                 re-show the URL (no QR)
    ssh {{apex}} qr <slug>                  re-show the URL + QR code
    ssh {{apex}} rename <slug> "label"      set / change owner label
    ssh {{apex}} delete <slug> [<ver>]      delete the paste, or one version
    ssh {{apex}} rooms <slug>               list an app's rooms (rooms <slug> rm deletes)
    ssh {{apex}} whoami                     identity + active count + quota
    ssh {{apex}} pod link <webid>           store new uploads in your Solid pod

VERSION HISTORY

    ssh {{apex}} versions <slug>            timeline of every version
    ssh {{apex}} pin <slug> <ver>           stick the URL to <ver> (survives updates)
    ssh {{apex}} unpin <slug>               URL follows latest again
    ssh {{apex}} delete <slug> 3-120        delete a range of old versions
    ssh {{apex}} prune <slug> [--keep N]    keep the served + newest N (default 3)

LINK TO A PLACE INSIDE A PASTE

    <url>#some-heading      markdown: jump to that heading
    <url>#page=3            pdf: jump to that page
    <url>#row=42            csv: jump to that row
    <url>#F1L42-L48         diff: highlight lines 42-48 of file 1
    <url>#focus=main;serve  flamegraph: zoom to that stack
    <url>#q=malloc          flamegraph: highlight matching frames
    <url>#L42-L48           text / log: highlight those lines
    <url>#q=level=error     log: a saved query, time window and selection
                            all live in the fragment, so a filtered view
                            is just a link

    Clicking a heading, row, page, diff line number, or flame frame updates
    the URL, so the address bar always holds a link you can copy.

OUTPUT

    list, versions, whoami accept -o json

STATIC SITES

    tar czf - site/ | ssh -T {{apex}}        deploy a multi-file site
    tar czf - site/ | ssh -T {{apex}} <slug> re-deploy in place
    ssh {{apex}} have <slug>                 keep list of the latest version; put
                                             unchanged files' lines in .hostthis-keep
                                             to skip sending them

    Each redeploy is a new version, and every live version counts
    toward your quota (prune frees old ones). A site serves .md files
    as plain text. /api/rooms and /api/push/key are reserved for the
    app API and shadow files at those paths. Forms may only post to
    the site itself (its CSP sets form-action 'self').

LIMITS

    {{quota}} per identity, counting post-compression bytes across all
    your active pastes. One paste: {{paste}} after compression. One site:
    {{site}} unpacked. HTML, Markdown, diff, Mermaid, PDF, CSV, JSON,
    folded stacks, NDJSON logs, plain text, or a gzip-tar site archive.

    Apps can persist + sync state: https://{{apex}}/  (rooms, realtime + push API)`

// helpText renders helpTextTemplate. apex must be non-empty.
func helpText(apex string) string {
	return strings.NewReplacer(
		"{{apex}}", apex,
		"{{quota}}", quotaSentence(),
		"{{paste}}", fmt.Sprintf("%d MiB", domain.MaxPasteBytes>>20),
		"{{site}}", fmt.Sprintf("%d GiB", domain.MaxSiteBytes>>30),
	).Replace(helpTextTemplate)
}

// quotaSentence renders the per-identity cap for the help text's LIMITS block,
// derived from the domain constant so raising the cap cannot leave the number
// users read behind.
func quotaSentence() string {
	return domain.QuotaLabel()
}

// -- helpers ----------------------------------------------------------------

func requireSlug(argv []string) (domain.Slug, error) {
	if len(argv) < 1 {
		return "", errors.New("missing slug")
	}
	return domain.ParseSlug(argv[0])
}

// kindChangeNote tells the owner that an update replaced one kind of content
// with another (a site with a document, say) and how to get the old one back,
// or "" when the kind is unchanged or a pin still serves the old version.
func kindChangeNote(slug domain.Slug, res service.UpdateResult) string {
	if res.WasPinned || res.PrevKind == res.Paste.Kind || res.NewVer < 2 {
		return ""
	}
	return fmt.Sprintf("note: %s was %s and is now %s; \"pin %s %d\" restores the %s.",
		slug, res.PrevKind, res.Paste.Kind, slug, res.NewVer-1, res.PrevKind)
}

// emitUsageErr reports a bad-argument or parser failure on stderr and exits
// ExitUsage, the same code the dispatcher uses for a malformed command.
func emitUsageErr(sess gossh.Session, err error) {
	_, _ = fmt.Fprintf(sess.Stderr(), "hostthis: %v\n", err)
	_ = sess.Exit(ExitUsage)
}

func (s *Server) emitServiceErr(sess gossh.Session, err error) {
	switch {
	case errors.Is(err, service.ErrNotFound):
		_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: not found")
	case errors.Is(err, service.ErrContentRefused):
		_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: "+err.Error())
	case errors.Is(err, service.ErrScreenUnavailable):
		_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: content screening is unavailable; try again in a few minutes")
	case errors.Is(err, service.ErrQuarantined):
		_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: this paste is quarantined by the operator")
	case errors.Is(err, service.ErrInvalidName):
		_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: name must be 1–60 printable chars, no newlines")
	case errors.Is(err, domain.ErrUnsupportedKind):
		msg := domain.ErrUnsupportedKind
		if cause, ok := errors.AsType[*domain.UnsupportedError](err); ok {
			msg = cause
		}
		_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: "+msg.Error())
	case errors.Is(err, domain.ErrUnsafeArchive):
		_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: "+domain.ErrUnsafeArchive.Error())
	case errors.Is(err, domain.ErrTooManyFiles):
		_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: "+domain.ErrTooManyFiles.Error())
	case errors.Is(err, domain.ErrBaseMoved):
		_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: "+domain.ErrBaseMoved.Error())
	case errors.Is(err, domain.ErrBusy):
		_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: another change to this paste is still settling; retry shortly")
	case errors.Is(err, domain.ErrStoreBusy):
		_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: busy storing other uploads; try again in a minute")
	case errors.Is(err, domain.ErrPodsUnavailable):
		_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: "+domain.ErrPodsUnavailable.Error())
	case errors.As(err, new(*domain.PodRefusedError)):
		var refused *domain.PodRefusedError
		errors.As(err, &refused)
		_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: "+refused.Error())
	case errors.As(err, new(*SlowUploadError)):
		var slow *SlowUploadError
		errors.As(err, &slow)
		_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: "+slow.Error())
	case isUserError(err):
		_, _ = fmt.Fprintln(sess.Stderr(), "hostthis: "+err.Error())
	default:
		// An internal failure's text can name internal endpoints, so it goes to
		// the log under a short reference the user can quote instead.
		ref := errorRef()
		s.Logger.Error("ssh: internal error", "ref", ref, "err", err)
		_, _ = fmt.Fprintf(sess.Stderr(), "hostthis: internal error (ref %s); try again shortly\n", ref)
	}
	_ = sess.Exit(exitForServiceErr(err))
}

// userErrors are the service and domain errors whose text is written for the
// person at the terminal. Any error outside them is internal.
var userErrors = []error{
	service.ErrSlugTaken, service.ErrOverQuota, service.ErrRawTooLarge,
	service.ErrCompressedTooLarge, service.ErrEmptyUpload, service.ErrEmptySite,
	service.ErrSiteArchiveTooLarge, service.ErrSybilRateLimit,
	service.ErrVersionAlreadyDeleted, service.ErrVersionCurrentlyServed,
	service.ErrVersionOutOfRange,
	domain.ErrSlugTaken, domain.ErrOverUserQuota, domain.ErrRoomDataFull,
	domain.ErrAppRoomsFull, domain.ErrVersionCurrentlyServed, domain.ErrArchiveTooLarge,
	domain.ErrTooManyNewKeys, domain.ErrSlugEmpty, domain.ErrSlugWrongLength,
	domain.ErrSlugBadAlphabet, domain.ErrRoomIDEmpty, domain.ErrRoomIDMalformed,
	domain.ErrRoomKeyEmpty, domain.ErrRoomKeyTooLong, domain.ErrRoomKeyNotUTF8,
	domain.ErrRoomKeyReserved, domain.ErrRoomValueNotText, domain.ErrRoomRemovalIncomplete,
	domain.ErrPushInvalid, domain.ErrPushFull, domain.ErrPushRateLimited,
	domain.ErrBadKeepList, domain.ErrBadImmutableList, domain.ErrNoOwner,
}

func isUserError(err error) bool {
	for _, u := range userErrors {
		if errors.Is(err, u) {
			return true
		}
	}
	return errors.As(err, new(*service.RefusedError)) ||
		errors.As(err, new(*domain.PodMovedError)) ||
		errors.As(err, new(*roomsUsageError)) ||
		errors.As(err, new(*OwnerUploadsError)) ||
		errors.As(err, new(*NetworkUploadsError))
}

// errorRef is a short random tag tying a user's generic error line to the
// logged detail.
func errorRef() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// exitForServiceErr maps a service-layer error to its exit code. There is no
// not-owner code: every owner-gated path in service.Manage collapses not-owner
// to ErrNotFound so existence cannot leak across identities, so a
// foreign-identity verb attempt and a missing slug both exit ExitNotFound.
func exitForServiceErr(err error) int {
	if errors.Is(err, service.ErrNotFound) || errors.Is(err, service.ErrQuarantined) {
		return ExitNotFound
	}
	if errors.Is(err, service.ErrContentRefused) {
		return ExitRefused
	}
	if errors.As(err, new(*OwnerUploadsError)) {
		return ExitKeyBusy
	}
	if errors.As(err, new(*NetworkUploadsError)) {
		return ExitNetworkBusy
	}
	return ExitErr
}

// uploadNetwork is the client network upload admission counts, "" when the
// address is unknown (so unknown clients never share one count).
func uploadNetwork(sess gossh.Session) string {
	ip := remoteIP(sess)
	if ip == nil {
		return ""
	}
	return domain.SubnetOf(ip)
}

// remoteIP extracts the client IP from a session's RemoteAddr, nil when
// unknown or unparseable.
func remoteIP(sess gossh.Session) net.IP {
	addr := sess.RemoteAddr()
	if addr == nil {
		return nil
	}
	if tcp, ok := addr.(*net.TCPAddr); ok {
		return tcp.IP
	}
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		return nil
	}
	return net.ParseIP(host)
}

// fingerprintKey returns an ssh public key's SHA256 fingerprint as
// "SHA256:<lowercase hex>", deliberately NOT `ssh-keygen -lf`'s base64.
//
// The value is the durable primary key of every identity; re-encoding it would
// re-key every identity and orphan all of their content. Hex is also
// slash-free, which key parsers splitting "keygate/<subnet>/<identity>" on the
// last '/' depend on.
func fingerprintKey(pk gossh.PublicKey) string {
	wire := pk.Marshal()
	sum := sha256.Sum256(wire)
	return "SHA256:" + hex.EncodeToString(sum[:])
}

func loadOrCreateHostKey(path string) (xssh.Signer, error) {
	if body, err := os.ReadFile(path); err == nil {
		signer, err := xssh.ParsePrivateKey(body)
		if err != nil {
			return nil, fmt.Errorf("parse existing host key: %w", err)
		}
		return signer, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read host key: %w", err)
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate host key: %w", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, fmt.Errorf("marshal host key: %w", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	if err := writeFileAtomic(path, pemBytes, 0o600); err != nil {
		return nil, fmt.Errorf("write host key: %w", err)
	}
	return xssh.ParsePrivateKey(pemBytes)
}

// writeFileAtomic leaves path either absent or whole: the bytes go to a temp
// file in the same directory, are synced, and are renamed over path, and the
// directory is synced so the rename survives a crash. A plain write cut off
// mid-way leaves a truncated file that every later start fails to parse.
func writeFileAtomic(path string, data []byte, perm os.FileMode) (err error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	if err = tmp.Chmod(perm); err != nil {
		return err
	}
	if _, err = tmp.Write(data); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	// The rename is durable only once the directory is synced.
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	if err = d.Sync(); err != nil {
		_ = d.Close()
		return err
	}
	return d.Close()
}
