package ssh

import (
	"bufio"
	"fmt"
	"io"
	"time"

	gossh "github.com/charmbracelet/ssh"

	"github.com/Zamua/hostthis/internal/domain"
	"github.com/Zamua/hostthis/internal/service"
)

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
	if res.Paste.Kind == domain.KindKnowledgeBase {
		kind = "knowledge base"
	}
	_, _ = fmt.Fprintf(sess.Stderr(), "%s: %d file(s), %s, v%d.\n",
		kind, len(res.Paste.Manifest.Files), humanBytes(res.Paste.Manifest.Size()), res.Version)
	if res.WasPinned {
		_, _ = fmt.Fprintf(sess.Stderr(), "note: this %s is pinned, so the URL still serves the pinned version, not v%d.\n", kind, res.Version)
		_, _ = fmt.Fprintf(sess.Stderr(), "  ssh %s unpin %s        # always serve latest\n", s.apex(), res.Paste.Slug)
	}
	s.emitURL(sess, owner, res.Paste.Slug)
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
