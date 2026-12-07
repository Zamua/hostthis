package ssh

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"

	gossh "github.com/charmbracelet/ssh"
	"github.com/charmbracelet/wish"

	"github.com/Zamua/hostthis/internal/domain"
	"github.com/Zamua/hostthis/internal/service"
)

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
