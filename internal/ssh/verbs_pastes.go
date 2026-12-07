package ssh

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	gossh "github.com/charmbracelet/ssh"

	"github.com/Zamua/hostthis/internal/domain"
	"github.com/Zamua/hostthis/internal/service"
)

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
	// Copied, never buffered: the paste is served decompressed (docs/spec/limits.md
	// "Reads are constant-memory too").
	_, _ = io.Copy(sess, rc)
	_ = sess.Exit(ExitOK)
}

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
// existing paste or site. No ownership check: knowing the slug already grants
// read access at the URL.
func (s *Server) resolveExistingURL(slug domain.Slug) (string, bool) {
	if s.Pastes != nil {
		if p, err := s.Pastes.Get(slug); err == nil {
			return s.BuildURL(p.Slug), true
		}
	}
	return "", false
}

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

// verbHave prints a site's head as a keep list (docs/spec/blobs.md "Redeploy reuse").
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
