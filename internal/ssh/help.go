package ssh

import (
	"fmt"
	"io"
	"strings"

	gossh "github.com/charmbracelet/ssh"

	"github.com/Zamua/hostthis/internal/domain"
)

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
    A lost key cannot be recovered: its pastes stay up, and you have no way
    to change or delete them.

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
