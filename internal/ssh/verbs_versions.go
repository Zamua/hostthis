package ssh

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"text/tabwriter"

	gossh "github.com/charmbracelet/ssh"

	"github.com/Zamua/hostthis/internal/domain"
	"github.com/Zamua/hostthis/internal/service"
)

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
