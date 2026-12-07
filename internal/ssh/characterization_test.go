package ssh_test

// Characterization tests pinning the byte-exact, exit-code-exact and PTY-aware
// behavior of every verb in the dispatcher.
//
// Conventions:
//   - One sub-test per spec behavior bullet, each asserting a concrete
//     stdout/stderr/exit shape rather than a vague match.
//   - The fixture is startStack (real metadata repo, blob store, ssh client and
//     ssh server), so assertions exercise the full handler path.
//   - Names are Test<Area>_Characterization_<Case>, so `go test -run
//     Characterization` selects them.

import (
	"context"
	"net"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	xssh "golang.org/x/crypto/ssh"

	"github.com/Zamua/hostthis/internal/domain"
	"github.com/Zamua/hostthis/internal/service"
	hostssh "github.com/Zamua/hostthis/internal/ssh"
)

// ---------------------------------------------------------------------------
// 1. Upload (put) - default verb, stdin
// ---------------------------------------------------------------------------

func TestUpload_Characterization(t *testing.T) {
	s := startStack(t)

	t.Run("FreshKey_HTML_URLAndQR", func(t *testing.T) {
		stdout, stderr, exit := s.run("", []byte("<!doctype html><h1>hello</h1>"))
		if exit != 0 {
			t.Fatalf("exit: %d (stderr: %q)", exit, stderr)
		}
		url := strings.TrimSpace(stdout)
		// stdout is exactly the URL plus one trailing newline.
		if !strings.HasSuffix(stdout, "\n") {
			t.Fatalf("stdout must end with newline so `... | pbcopy` is clean: %q", stdout)
		}
		if strings.Count(stdout, "\n") != 1 {
			t.Fatalf("stdout must be one line (URL), got %d newlines: %q",
				strings.Count(stdout, "\n"), stdout)
		}
		if !strings.HasPrefix(url, s.httpURL+"/p/") {
			t.Fatalf("expected /p/<slug> URL, got %q", url)
		}
		slug := extractSlug(stdout)
		if _, err := domain.ParseSlug(slug); err != nil {
			t.Fatalf("server returned malformed slug %q: %v", slug, err)
		}
		// stderr carries the URL's QR code, rendered on every create.
		if !strings.ContainsAny(stderr, "█▀▄") {
			t.Fatalf("stderr should contain a rendered QR code, got %q", stderr)
		}
	})

	t.Run("FreshKey_Markdown_URLAndQR", func(t *testing.T) {
		stdout, stderr, exit := s.run("", []byte("# hello\n\nworld"))
		if exit != 0 {
			t.Fatalf("exit: %d (stderr: %q)", exit, stderr)
		}
		if !strings.HasPrefix(strings.TrimSpace(stdout), s.httpURL+"/p/") {
			t.Fatalf("expected URL, got %q", stdout)
		}
		if !strings.ContainsAny(stderr, "█▀▄") {
			t.Fatalf("expected a QR code on stderr, got %q", stderr)
		}
	})

	t.Run("WithName_StderrIncludesQuotedName", func(t *testing.T) {
		stdout, stderr, exit := s.run(`--name "demo"`, []byte("<!doctype html><h1>x</h1>"))
		if exit != 0 {
			t.Fatalf("exit: %d (stderr: %q)", exit, stderr)
		}
		if !strings.HasPrefix(strings.TrimSpace(stdout), s.httpURL+"/p/") {
			t.Fatalf("expected URL, got %q", stdout)
		}
		// Pinned stderr format: `"demo".`
		if !strings.Contains(stderr, `"demo".`) {
			t.Fatalf(`expected '"demo".' on stderr, got %q`, stderr)
		}
	})

	t.Run("EmptyStdin_RejectedExit1", func(t *testing.T) {
		// The service returns a plain errors.New for "empty upload", which
		// exitForServiceErr maps through its default branch to 1.
		stdout, stderr, exit := s.run("", []byte(""))
		if exit != 1 {
			t.Fatalf("expected exit 1 for empty body, got %d (stdout=%q stderr=%q)",
				exit, stdout, stderr)
		}
		if !strings.Contains(stderr, hostssh.UserLine(service.ErrEmptyUpload)) {
			t.Fatalf("expected 'empty upload' on stderr, got %q", stderr)
		}
	})

	t.Run("UnsupportedKind_Rejected", func(t *testing.T) {
		// Binary-ish bytes that won't sniff as text/html or markdown.
		stdout, stderr, exit := s.run("", []byte{0x00, 0x01, 0x02, 0x03, 0x04, 0x05})
		if exit == 0 {
			t.Fatalf("expected nonzero exit for unsupported kind (stdout=%q stderr=%q)",
				stdout, stderr)
		}
		if !strings.Contains(stderr, "html, markdown") {
			t.Fatalf("expected unsupported-kind message naming html/markdown, got %q", stderr)
		}
	})
}

// ---------------------------------------------------------------------------
// 2. Update (slug as verb) - appends a version
// ---------------------------------------------------------------------------

func TestUpdate_Characterization(t *testing.T) {
	s := startStack(t)

	t.Run("OwnedSlug_AppendsVersion_StderrShowsVersionNum", func(t *testing.T) {
		stdout, stderr, _ := s.run("", []byte("<!doctype html><p>v1</p>"))
		// Every upload names what it was detected as.
		if !strings.Contains(stderr, "html, 24B, v1.\n") {
			t.Fatalf("create should report kind, size and version, stderr %q", stderr)
		}
		slug := extractSlug(stdout)
		stdout2, stderr2, exit := s.run(slug, []byte("<!doctype html><p>v2</p>"))
		if !strings.Contains(stderr2, "v2 saved: html, 24B.\n") {
			t.Fatalf("update should report kind and size, stderr %q", stderr2)
		}
		if exit != 0 {
			t.Fatalf("update exit: %d (%q)", exit, stderr2)
		}
		if !strings.HasPrefix(strings.TrimSpace(stdout2), s.httpURL+"/p/") {
			t.Fatalf("expected URL on stdout, got %q", stdout2)
		}
		// Pinned update stderr line: "v2 saved:"
		if !strings.Contains(stderr2, "v2 saved:") {
			t.Fatalf("expected 'v2 saved:' on stderr, got %q", stderr2)
		}
	})
}

// ---------------------------------------------------------------------------
// 3. List
// ---------------------------------------------------------------------------

func TestList_Characterization(t *testing.T) {
	t.Run("Empty_StderrNotice_Exit0", func(t *testing.T) {
		s := startStack(t)
		stdout, stderr, exit := s.run("list", nil)
		if exit != 0 {
			t.Fatalf("exit: %d", exit)
		}
		if stdout != "" {
			t.Fatalf("empty stdout expected, got %q", stdout)
		}
		if strings.TrimSpace(stderr) != "no active pastes" {
			t.Fatalf("expected exactly 'no active pastes' on stderr, got %q", stderr)
		}
	})

	t.Run("WithPastes_HeaderOnStdoutFirst", func(t *testing.T) {
		s := startStack(t)
		// Two uploads, for a header + N rows shape.
		_, _, _ = s.run(`--name "demo"`, []byte("<!doctype html><p>a</p>"))
		_, _, _ = s.run("", []byte("# md\nbody"))

		stdout, _, exit := s.run("list", nil)
		if exit != 0 {
			t.Fatalf("exit: %d", exit)
		}
		lines := strings.Split(strings.TrimRight(stdout, "\n"), "\n")
		if len(lines) != 3 {
			t.Fatalf("expected header + 2 rows = 3 lines, got %d: %q", len(lines), stdout)
		}
		// Pinned header columns. Output is space-padded, so match on the field
		// tokens rather than a literal tab-joined string.
		want := []string{"SLUG", "NAME", "SIZE", "KIND", "VERS", "UPDATED"}
		if got := strings.Fields(lines[0]); !reflect.DeepEqual(got, want) {
			t.Fatalf("list header drift:\n got: %v\nwant: %v", got, want)
		}
		// Each row has the header's 6 whitespace-separated columns. These
		// fixtures use single-word names and a bare v1 VERS, so field
		// splitting is unambiguous.
		for i, ln := range lines[1:] {
			cols := strings.Fields(ln)
			if len(cols) != len(want) {
				t.Fatalf("row %d has %d cols, want %d: %q", i+1, len(cols), len(want), ln)
			}
		}
	})

	t.Run("UnnamedPaste_NameColumnIsDash", func(t *testing.T) {
		s := startStack(t)
		_, _, _ = s.run("", []byte("<!doctype html><p>x</p>"))
		stdout, _, _ := s.run("list", nil)
		lines := strings.Split(strings.TrimRight(stdout, "\n"), "\n")
		if len(lines) < 2 {
			t.Fatalf("expected at least header + 1 row: %q", stdout)
		}
		cols := strings.Fields(lines[1])
		if cols[1] != "-" {
			t.Fatalf("unnamed paste should render name='-', got %q", cols[1])
		}
	})
}

// ---------------------------------------------------------------------------
// 4. Show (read content back)
// ---------------------------------------------------------------------------

func TestShow_Characterization(t *testing.T) {
	t.Run("OwnedSlug_BodyBack_Exit0", func(t *testing.T) {
		s := startStack(t)
		body := []byte("<!doctype html><p>hello</p>")
		stdout, _, _ := s.run("", body)
		slug := extractSlug(stdout)
		out, stderr, exit := s.run("get "+slug, nil)
		if exit != 0 {
			t.Fatalf("exit: %d (stderr=%q)", exit, stderr)
		}
		// Byte-exact: the server adds no trailing newline to the stored body.
		if out != string(body) {
			t.Fatalf("get stdout mismatch:\n got: %q\nwant: %q", out, body)
		}
	})

	t.Run("WellFormedButNonExistentSlug_NotFound_Exit4", func(t *testing.T) {
		s := startStack(t)
		// A syntactically valid slug that does not exist.
		ghost := domain.NewRandomSlug().String()
		_, stderr, exit := s.run("get "+ghost, nil)
		// exitForServiceErr maps ErrNotFound to 4.
		if exit != 4 {
			t.Fatalf("expected exit 4 for not-found, got %d (%q)", exit, stderr)
		}
		if !strings.Contains(stderr, hostssh.UserLine(service.ErrNotFound)) {
			t.Fatalf("expected 'not found' message, got %q", stderr)
		}
	})
}

// ---------------------------------------------------------------------------
// 5. Rename
// ---------------------------------------------------------------------------

func TestRename_Characterization(t *testing.T) {
	t.Run("ValidName_StderrConfirm_Exit0", func(t *testing.T) {
		s := startStack(t)
		stdout, _, _ := s.run("", []byte("<!doctype html><p>x</p>"))
		slug := extractSlug(stdout)
		_, stderr, exit := s.run(`rename `+slug+` "label v2"`, nil)
		if exit != 0 {
			t.Fatalf("exit: %d (%q)", exit, stderr)
		}
		if strings.TrimSpace(stderr) != "renamed." {
			t.Fatalf("expected exactly 'renamed.' on stderr, got %q", stderr)
		}
		if listOut, _, _ := s.run("list", nil); !strings.Contains(listOut, "label v2") {
			t.Fatalf("expected new label in list: %q", listOut)
		}
	})

	t.Run("NoLabel_Clears", func(t *testing.T) {
		s := startStack(t)
		stdout, _, _ := s.run("", []byte("<!doctype html><p>x</p>"))
		slug := extractSlug(stdout)
		// Omitting the label clears it: the empty-string form cannot survive
		// ssh's argv-join, so no-label is the only invocable clear path.
		if _, _, ex := s.run("rename "+slug+" mylabel", nil); ex != 0 {
			t.Fatalf("set label: exit %d", ex)
		}
		_, stderr, exit := s.run("rename "+slug, nil)
		if exit != 0 {
			t.Fatalf("expected exit 0 clearing the label, got %d (%q)", exit, stderr)
		}
		if !strings.Contains(stderr, "cleared") {
			t.Fatalf("expected 'label cleared.', got %q", stderr)
		}
	})

	t.Run("InvalidName_Newline_Exit1", func(t *testing.T) {
		s := startStack(t)
		stdout, _, _ := s.run("", []byte("<!doctype html><p>x</p>"))
		slug := extractSlug(stdout)
		// validName forbids newlines.
		_, stderr, exit := s.run(`rename `+slug+` "bad`+"\n"+`name"`, nil)
		if exit == 0 {
			t.Fatalf("expected nonzero exit for newline in name, got 0 (%q)", stderr)
		}
		if !strings.Contains(stderr, hostssh.UserLine(service.ErrInvalidName)) {
			t.Fatalf("expected invalid-name message, got %q", stderr)
		}
	})
}

// ---------------------------------------------------------------------------
// 6. Delete (whole-paste and per-version)
// ---------------------------------------------------------------------------

func TestDelete_Characterization(t *testing.T) {
	t.Run("WholePaste_Exit0_StderrConfirm", func(t *testing.T) {
		s := startStack(t)
		stdout, _, _ := s.run("", []byte("<!doctype html><p>x</p>"))
		slug := extractSlug(stdout)
		_, stderr, exit := s.run("delete "+slug, nil)
		if exit != 0 {
			t.Fatalf("exit: %d (%q)", exit, stderr)
		}
		if strings.TrimSpace(stderr) != "deleted." {
			t.Fatalf("expected exactly 'deleted.' on stderr, got %q", stderr)
		}
	})

	t.Run("VersionDelete_FreesBytes_Exit0", func(t *testing.T) {
		s := startStack(t)
		// v1 + v2, so v1 is not the served version and can be freed.
		stdout, _, _ := s.run("", []byte("<!doctype html><p>v1</p>"))
		slug := extractSlug(stdout)
		_, _, _ = s.run(slug, []byte("<!doctype html><p>v2 longer body</p>"))
		_, stderr, exit := s.run("delete "+slug+" 1", nil)
		if exit != 0 {
			t.Fatalf("version-delete exit: %d (%q)", exit, stderr)
		}
		if !strings.Contains(stderr, "deleted v1. freed ") {
			t.Fatalf("expected 'deleted v1. freed ...', got %q", stderr)
		}
	})

	t.Run("VersionDelete_AlreadyDeleted_Exit0_Idempotent", func(t *testing.T) {
		s := startStack(t)
		stdout, _, _ := s.run("", []byte("<!doctype html><p>v1</p>"))
		slug := extractSlug(stdout)
		_, _, _ = s.run(slug, []byte("<!doctype html><p>v2</p>"))
		// The first delete succeeds; the second is a no-op success per spec.
		_, _, _ = s.run("delete "+slug+" 1", nil)
		_, stderr, exit := s.run("delete "+slug+" 1", nil)
		if exit != 0 {
			t.Fatalf("expected exit 0 for already-deleted re-delete, got %d (%q)", exit, stderr)
		}
		if !strings.Contains(stderr, "already deleted") {
			t.Fatalf("expected 'already deleted', got %q", stderr)
		}
	})

	t.Run("VersionDelete_CurrentlyServed_Exit2", func(t *testing.T) {
		s := startStack(t)
		stdout, _, _ := s.run("", []byte("<!doctype html><p>v1</p>"))
		slug := extractSlug(stdout)
		// Only v1 exists, so it is the served version.
		_, stderr, exit := s.run("delete "+slug+" 1", nil)
		if exit != 2 {
			t.Fatalf("expected exit 2 deleting currently-served version, got %d (%q)",
				exit, stderr)
		}
		if !strings.Contains(stderr, "currently served") {
			t.Fatalf("expected 'currently served' hint, got %q", stderr)
		}
	})
}

// ---------------------------------------------------------------------------
// 7. Versions + Pin + Unpin
// ---------------------------------------------------------------------------

func TestVersions_Characterization(t *testing.T) {
	t.Run("ListVersions_TableShape_AndFooter", func(t *testing.T) {
		s := startStack(t)
		stdout, _, _ := s.run("", []byte("<!doctype html><p>v1</p>"))
		slug := extractSlug(stdout)
		_, _, _ = s.run(slug, []byte("<!doctype html><p>v2</p>"))
		// The table goes to stdout, the footer line to stderr.
		out, stderr, exit := s.run("versions "+slug, nil)
		if exit != 0 {
			t.Fatalf("exit: %d (%q)", exit, stderr)
		}
		lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
		if len(lines) != 2 {
			t.Fatalf("expected 2 version rows on stdout, got %d: %q", len(lines), out)
		}
		// Rows are space-padded: vN  marker  created_at  size. The first row
		// is the latest (v2), so unpinned its marker is 'current'
		// (MAX(non-deleted ver_num) is served). The date field contains
		// spaces, so match leading tokens rather than a fixed count.
		cols := strings.Fields(lines[0])
		if cols[0] != "v2" {
			t.Fatalf("expected v2 as the latest row, got %q", cols[0])
		}
		if cols[1] != "current" {
			t.Fatalf("expected 'current' marker on latest unpinned row, got %q", cols[1])
		}
		// The stderr footer carries the pin state.
		if !strings.Contains(stderr, "unpinned") {
			t.Fatalf("expected 'unpinned' on footer, got %q", stderr)
		}
	})

	t.Run("PinV1_Confirms_AndChangesFooter", func(t *testing.T) {
		s := startStack(t)
		stdout, _, _ := s.run("", []byte("<!doctype html><p>v1</p>"))
		slug := extractSlug(stdout)
		_, _, _ = s.run(slug, []byte("<!doctype html><p>v2</p>"))
		_, stderr, exit := s.run("pin "+slug+" 1", nil)
		if exit != 0 {
			t.Fatalf("pin exit: %d (%q)", exit, stderr)
		}
		if strings.TrimSpace(stderr) != "pinned v1." {
			t.Fatalf("expected exactly 'pinned v1.' on stderr, got %q", stderr)
		}
		_, vstderr, _ := s.run("versions "+slug, nil)
		if !strings.Contains(vstderr, "pinned to v1") {
			t.Fatalf("expected 'pinned to v1' in versions footer, got %q", vstderr)
		}
	})

	t.Run("Unpin_StderrConfirm", func(t *testing.T) {
		s := startStack(t)
		stdout, _, _ := s.run("", []byte("<!doctype html><p>v1</p>"))
		slug := extractSlug(stdout)
		_, _, _ = s.run(slug, []byte("<!doctype html><p>v2</p>"))
		_, _, _ = s.run("pin "+slug+" 1", nil)
		_, stderr, exit := s.run("unpin "+slug, nil)
		if exit != 0 {
			t.Fatalf("unpin exit: %d (%q)", exit, stderr)
		}
		if !strings.Contains(stderr, "unpinned. URL now serves the latest version.") {
			t.Fatalf("expected unpin confirmation, got %q", stderr)
		}
	})
}

// ---------------------------------------------------------------------------
// 8. Whoami
// ---------------------------------------------------------------------------

func TestWhoami_Characterization(t *testing.T) {
	t.Run("Basic_KeyAndActiveOnStdout", func(t *testing.T) {
		s := startStack(t)
		stdout, stderr, exit := s.run("whoami", nil)
		if exit != 0 {
			t.Fatalf("exit: %d (%q)", exit, stderr)
		}
		if !strings.Contains(stdout, "key:") {
			t.Fatalf("expected 'key:' line on stdout, got %q", stdout)
		}
		// s.keyedOwner (SHA256:hex) must appear verbatim on stdout.
		if !strings.Contains(stdout, s.keyedOwner) {
			t.Fatalf("expected owner fingerprint %q in stdout %q",
				s.keyedOwner, stdout)
		}
		if !strings.Contains(stdout, "active:") {
			t.Fatalf("expected 'active:' line, got %q", stdout)
		}
		if !strings.Contains(stdout, "quota:") {
			t.Fatalf("expected 'quota:' line, got %q", stdout)
		}
	})

	t.Run("AfterOneUpload_ActiveOne", func(t *testing.T) {
		s := startStack(t)
		_, _, _ = s.run("", []byte("<!doctype html><p>x</p>"))
		stdout, _, _ := s.run("whoami", nil)
		if !strings.Contains(stdout, "active:  1 paste(s)") {
			t.Fatalf("expected 'active:  1 paste(s)' on stdout, got %q", stdout)
		}
	})
}

// ---------------------------------------------------------------------------
// 9. Help (PTY-aware)
// ---------------------------------------------------------------------------

func TestHelp_Characterization(t *testing.T) {
	s := startStack(t)

	t.Run("HelpVerb_NoPty_LF", func(t *testing.T) {
		// sess.Run() allocates no PTY, so help emits LF-terminated lines.
		out, _, exit := s.run("help", nil)
		if exit != 0 {
			t.Fatalf("exit: %d", exit)
		}
		if !strings.Contains(out, "Pipe a rendered file in") {
			t.Fatalf("expected help body, got %q", out)
		}
		if strings.Contains(out, "\r\n") {
			t.Fatalf("help over no-PTY session should be LF-only, found CRLF in %q", out)
		}
	})

	t.Run("HelpVerb_WithPty_CRLF", func(t *testing.T) {
		// With a PTY, emitHelp translates LF to CRLF so the client's raw
		// terminal renders without the staircase effect.
		out, _, exit := s.runPty("help")
		if exit != 0 {
			t.Fatalf("exit: %d", exit)
		}
		if !strings.Contains(out, "\r\n") {
			t.Fatalf("help over PTY session should be CRLF, got LF-only %q", out)
		}
	})

	t.Run("RequestedHelp_IsOnStdoutOnly", func(t *testing.T) {
		for _, cmd := range []string{"help", "help list", "list --help"} {
			out, stderr, exit := s.run(cmd, nil)
			if exit != 0 || out == "" || stderr != "" {
				t.Fatalf("%q: exit %d, %d bytes on stdout, stderr %q; want help on stdout alone", cmd, exit, len(out), stderr)
			}
		}
		out, stderr, _ := s.run("totallybogus", nil)
		if out != "" || stderr == "" {
			t.Fatalf("an unknown command: stdout %q, stderr %q; want its error on stderr alone", out, stderr)
		}
	})

	t.Run("DashHelpFlag_SameAsHelp", func(t *testing.T) {
		out, _, exit := s.run("--help", nil)
		if exit != 0 {
			t.Fatalf("exit: %d", exit)
		}
		if !strings.Contains(out, "Pipe a rendered file in") {
			t.Fatalf("expected help body for --help, got %q", out)
		}
	})

	t.Run("DashHFlag_SameAsHelp", func(t *testing.T) {
		out, _, exit := s.run("-h", nil)
		if exit != 0 {
			t.Fatalf("exit: %d", exit)
		}
		if !strings.Contains(out, "Pipe a rendered file in") {
			t.Fatalf("expected help body for -h, got %q", out)
		}
	})

	t.Run("UnknownVerb_ErrorAndHelpHint_NoBanner_Exit2", func(t *testing.T) {
		_, stderr, exit := s.run("totallybogus", nil)
		if exit != 2 {
			t.Fatalf("expected exit 2 for unknown verb, got %d", exit)
		}
		want := "hostthis: unknown command \"totallybogus\"\nrun `ssh paste.test help` for the list of commands\n"
		if stderr != want {
			t.Fatalf("unknown command stderr:\n got %q\nwant %q", stderr, want)
		}
	})

	t.Run("UnknownVerb_NearMiss_SuggestsTheVerb", func(t *testing.T) {
		_, stderr, exit := s.run("versons 1", nil)
		if exit != 2 {
			t.Fatalf("expected exit 2 for unknown verb, got %d", exit)
		}
		want := "hostthis: unknown command \"versons\", did you mean \"versions\"?\nrun `ssh paste.test help` for the list of commands\n"
		if stderr != want {
			t.Fatalf("near-miss stderr:\n got %q\nwant %q", stderr, want)
		}
	})

	t.Run("UnknownVerb_Pty_CRLF", func(t *testing.T) {
		out, stderr, exit := s.runPty("totallybogus")
		if exit != 2 {
			t.Fatalf("expected exit 2 for unknown verb, got %d", exit)
		}
		got := out + stderr
		if !strings.Contains(got, "help` for the list of commands\r\n") || strings.Contains(strings.ReplaceAll(got, "\r\n", ""), "\n") {
			t.Fatalf("unknown command over a PTY should be CRLF, got %q", got)
		}
	})

	t.Run("PtyOnly_NoArgs_ShowsHelp", func(t *testing.T) {
		// Empty argv WITH a PTY shows help; without a PTY it is an upload.
		out, _, exit := s.runPty("")
		if exit != 0 {
			t.Fatalf("exit: %d", exit)
		}
		if !strings.Contains(out, "Pipe a rendered file in") {
			t.Fatalf("PTY + empty cmd should show help, got %q", out)
		}
	})

	t.Run("HelpBody_MentionsApex", func(t *testing.T) {
		out, _, _ := s.run("help", nil)
		// The fixture's apex is "paste.test": helpTextTemplate must keep
		// substituting it.
		if !strings.Contains(out, "paste.test") {
			t.Fatalf("help should mention apex 'paste.test', got %q", out)
		}
	})

	t.Run("HelpVerb_NoPty_CleanLines", func(t *testing.T) {
		// The banner ends in exactly one LF and carries no trailing blanks,
		// which a raw terminal would render as stray padding.
		out, _, exit := s.run("help", nil)
		if exit != 0 {
			t.Fatalf("exit: %d", exit)
		}
		if !strings.HasSuffix(out, "\n") || strings.HasSuffix(out, "\n\n") {
			t.Fatalf("help should end in exactly one LF, got tail %q", out[max(0, len(out)-40):])
		}
		for i, line := range strings.Split(out, "\n") {
			if strings.TrimRight(line, " \t") != line {
				t.Fatalf("help line %d has trailing whitespace: %q", i+1, line)
			}
		}
	})
}

// ---------------------------------------------------------------------------
// 10. Auth refusal + Sybil refusal
// ---------------------------------------------------------------------------

func TestAuth_Characterization(t *testing.T) {
	t.Run("PasswordOnlyClient_Exit3_KeyRequired", func(t *testing.T) {
		s := startStack(t)
		// The gliderlabs handler accepts password auth but it yields no
		// public key, so handleSession refuses with exit 3.
		_, stderr, exit := s.runAnon("whoami", nil)
		if exit != 3 {
			t.Fatalf("expected exit 3 for keyless session, got %d (%q)", exit, stderr)
		}
		if !strings.Contains(stderr, "ssh key required") {
			t.Fatalf("expected 'ssh key required' nudge, got %q", stderr)
		}
		if !strings.Contains(stderr, "ssh-keygen") {
			t.Fatalf("expected ssh-keygen hint, got %q", stderr)
		}
	})
}

func TestSybilGate_Characterization(t *testing.T) {
	// Cap at 2: the first two fresh keys from a subnet are admitted, the third
	// refused. Loopback ssh traffic all shares 127.0.0.0/24, so this drives
	// the production path end to end.
	t.Run("ThirdFreshKey_Exit6_AndRichMessage", func(t *testing.T) {
		g := startStack(t, withKeyGate(2))
		for i := range 2 {
			c, _ := newKeyClient(t, g.sshAddr)
			if _, _, e := g.runOn(c, "whoami", nil); e != 0 {
				t.Fatalf("fresh key %d should be admitted, got exit %d", i+1, e)
			}
		}
		c3, _ := newKeyClient(t, g.sshAddr)
		_, stderr, e3 := g.runOn(c3, "whoami", nil)
		if e3 != 6 {
			t.Fatalf("third key should be refused with exit 6, got %d (%q)", e3, stderr)
		}
		// The SybilRefusal path prints subnet + cap usage, then guidance.
		for _, want := range []string{"too many new keys from this network today", "subnet ", "to get in:"} {
			if !strings.Contains(stderr, want) {
				t.Fatalf("expected %q in refusal, got %q", want, stderr)
			}
		}
		// "(b) wait until <YYYY-MM-DD HH:MM UTC>": the prefix (2-space indent included) byte-exact, the
		// timestamp by shape since it is now+window.
		_, after, ok := strings.Cut(stderr, "  (b) wait until ")
		if !ok {
			t.Fatalf("missing '(b) wait until ' line in refusal:\n%q", stderr)
		}
		line, _, _ := strings.Cut(after, "\n")
		wantTail := regexp.MustCompile(`^\d{4}-\d{2}-\d{2} \d{2}:\d{2} UTC$`)
		if !wantTail.MatchString(line) {
			t.Fatalf("'(b) wait until ' tail drift:\n got: %q\nwant pattern: %q", line, wantTail.String())
		}
		// The keyless refusal fires before the gate is consulted, so the
		// gate never sees an empty fingerprint.
		if _, stderr, e := g.runAnon("whoami", nil); e != 3 || !strings.Contains(stderr, "ssh key required") {
			t.Fatalf("anon on a gated stack: exit %d stderr %q, want the key-required refusal", e, stderr)
		}
	})

	t.Run("ReturningKey_AdmittedEvenWhenSubnetFull", func(t *testing.T) {
		// Cap at 1: two sessions using the SAME key from the same subnet are
		// both admitted, because the second reuses an existing
		// (identity, subnet) row and never consults the cap.
		g := startStack(t, withKeyGate(1))
		_, cfg := freshKeyConfig(t)
		dial := func() *xssh.Client {
			cli, err := xssh.Dial("tcp", g.sshAddr, cfg)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			t.Cleanup(func() { _ = cli.Close() })
			return cli
		}
		c1 := dial()
		_, _, e1 := g.runOn(c1, "whoami", nil)
		if e1 != 0 {
			t.Fatalf("first session: exit %d", e1)
		}
		c2 := dial()
		_, _, e2 := g.runOn(c2, "whoami", nil)
		if e2 != 0 {
			t.Fatalf("returning-key session should be admitted past the cap, got exit %d", e2)
		}
	})
}

// ---------------------------------------------------------------------------
// 11. PROXY protocol (Server.ProxyProtocol)
// ---------------------------------------------------------------------------

func TestProxyProtocol_Characterization(t *testing.T) {
	// Cap at 2 fresh keys per subnet. Without PROXY parsing every key would
	// come from 127.0.0.0/24 and the third would be refused regardless;
	// refusing the third from ONE proxied subnet while admitting a fresh key
	// from ANOTHER proves the gate sees the proxied IP, bucketed /24 for
	// IPv4 and /48 for IPv6.
	for _, tc := range []struct {
		family     string
		same       [3]string // one subnet, differing only below the mask
		other      string    // a different subnet
		wantSubnet []string  // substrings of the refusal's subnet line
	}{
		{"TCP4", [3]string{"203.0.113.10", "203.0.113.11", "203.0.113.20"}, "198.51.100.10", []string{"203.0.113.0/24"}},
		{"TCP6", [3]string{"2001:db8:1::aa", "2001:db8:1:1234::bb", "2001:db8:1:ffff::cc"}, "2001:db8:2::dd", []string{"/48", "2001:db8:1"}},
	} {
		t.Run(tc.family, func(t *testing.T) {
			p := startStack(t, withProxyProto(), withKeyGate(2))
			for i, ip := range tc.same[:2] {
				c := dialWithProxy(t, p.sshAddr, tc.family, ip, 50000+i)
				if _, _, e := p.runOn(c, "whoami", nil); e != 0 {
					t.Fatalf("proxied client %s should be admitted, got exit %d", ip, e)
				}
			}
			c3 := dialWithProxy(t, p.sshAddr, tc.family, tc.same[2], 50002)
			_, stderr, e3 := p.runOn(c3, "whoami", nil)
			if e3 != 6 {
				t.Fatalf("third client from the full subnet should hit Sybil refusal, got exit %d (%q)", e3, stderr)
			}
			for _, want := range append([]string{"too many new keys from this network today"}, tc.wantSubnet...) {
				if !strings.Contains(stderr, want) {
					t.Fatalf("expected %q in the refusal, got %q", want, stderr)
				}
			}
			c4 := dialWithProxy(t, p.sshAddr, tc.family, tc.other, 50003)
			if _, _, e := p.runOn(c4, "whoami", nil); e != 0 {
				t.Fatalf("fresh key from a different subnet should be admitted, got exit %d", e)
			}
		})
	}
}

// A headerless connection is refused when PROXY parsing is enabled: only the
// reverse proxy should reach this listener and it always sends a header, so
// serving a bare connection would attribute the client to the proxy itself.
func TestProxyProtocol_HeaderlessConnectionRefused(t *testing.T) {
	p := startStack(t, withProxyProto(), withKeyGate(10))
	c, err := net.DialTimeout("tcp", p.sshAddr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close() //nolint:errcheck
	// An SSH client hello, not a PROXY header. The listener must refuse the
	// connection rather than run a handshake attributed to 127.0.0.1.
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = c.Write([]byte("SSH-2.0-probe\r\n"))
	buf := make([]byte, 64)
	n, rerr := c.Read(buf)
	if rerr == nil && strings.HasPrefix(string(buf[:n]), "SSH-") {
		t.Fatalf("headerless connection was served an SSH banner %q; REQUIRE policy is not in effect", string(buf[:n]))
	}
}

// ---------------------------------------------------------------------------
// 12. PTY/no-PTY behavior on a second verb (list)
// ---------------------------------------------------------------------------

func TestPty_Characterization_List(t *testing.T) {
	s := startStack(t)
	// Two pastes so list has rows on stdout.
	_, _, _ = s.run("", []byte("<!doctype html><p>a</p>"))
	_, _, _ = s.run("", []byte("<!doctype html><p>b</p>"))

	t.Run("NoPty_StdoutLF", func(t *testing.T) {
		stdout, _, _ := s.run("list", nil)
		if strings.Contains(stdout, "\r\n") {
			t.Fatalf("list stdout over no-PTY session should be LF-only, found CRLF: %q", stdout)
		}
	})

	t.Run("WithPty_StdoutSeesCR", func(t *testing.T) {
		// With a PTY allocated, the server's PTY layer cooks outbound newlines
		// to CR+LF on the way to the client.
		stdout, _, _ := s.runPty("list")
		if !strings.Contains(stdout, "\r") {
			t.Fatalf("list stdout over PTY session should contain CR, got %q", stdout)
		}
	})
}

// ---------------------------------------------------------------------------
// 13. Exit-code matrix: every distinct code the SSH layer emits
// ---------------------------------------------------------------------------

func TestExitCodes_Characterization(t *testing.T) {
	s := startStack(t)
	// State so every case below is reachable.
	stdoutA, _, _ := s.run("", []byte("<!doctype html><p>a</p>"))
	slugA := extractSlug(stdoutA)
	ghost := domain.NewRandomSlug().String()
	// A ready paste of the same owner whose row carries no manifest, so its
	// root has no object key.
	owned, err := s.repo.Get(domain.Slug(slugA))
	if err != nil {
		t.Fatalf("get %s: %v", slugA, err)
	}
	keyless := domain.Paste{
		Slug: "unkeyed3", Generation: "generation-unkeyed", Identity: owned.Identity,
		Status: domain.PasteStatusReady, Kind: domain.KindHTML,
		Size: 8, CreatedAt: owned.CreatedAt, UpdatedAt: owned.CreatedAt,
	}
	if err := s.repo.InsertWithQuotaCheck(context.Background(), keyless, 0, owned.CreatedAt); err != nil {
		t.Fatalf("insert keyless paste: %v", err)
	}

	const kindList = "html, markdown, diff, mermaid, csv, json, flamegraph, log, text, pdf"

	cases := []struct {
		name   string
		anon   bool
		cmd    string
		stdin  []byte
		want   int
		stderr string // substring, or the whole stream when exact
		exact  bool
	}{
		{name: "ExitCode0_HelpSuccess", cmd: "help", want: 0},
		{name: "ExitCode0_WhoamiSuccess", cmd: "whoami", want: 0},
		{name: "ExitCode2_UnknownVerb", cmd: "wibble", want: 2, stderr: `unknown command "wibble"`},
		{name: "ExitCode2_GetMissingSlug", cmd: "get", want: 2, stderr: "hostthis:"},
		{name: "ExitCode2_GetInvalidSlug", cmd: "get BAD", want: 2},
		{name: "ExitCode2_URLInvalidSlug", cmd: "url not-a-valid-slug", want: 2},
		{name: "ExitCode2_RenameInvalidSlug", cmd: `rename BAD "label"`, want: 2, stderr: "invalid slug"},
		{name: "ExitCode2_DeleteNoArgs", cmd: "delete", want: 2, stderr: "usage: delete <slug>"},
		{name: "ExitCode2_DeleteTooManyArgs", cmd: "delete a b c", want: 2, stderr: "usage: delete <slug>"},
		{name: "ExitCode2_DeleteInvalidVer", cmd: "delete " + slugA + " notanumber", want: 2, stderr: "invalid version"},
		{name: "ExitCode2_PinMissingArgs", cmd: "pin", want: 2, stderr: "usage: pin <slug> <ver-num>"},
		{name: "ExitCode2_PinInvalidSlug", cmd: "pin BAD 1", want: 2, stderr: "invalid slug"},
		{name: "ExitCode2_PinInvalidVer", cmd: "pin " + slugA + " 0", want: 2, stderr: "invalid version"},
		{name: "ExitCode2_UnpinMissingSlug", cmd: "unpin", want: 2},
		{name: "ExitCode2_UnknownOutputFormat", cmd: "list -o yaml", want: 2, stderr: "unknown output format"},
		// A leading flag routes straight into parseUploadFlags, whose message
		// the SSH layer prefixes with "hostthis: ". `--name foo bar` is NOT an
		// error: --name greedily joins the remaining tokens into one label.
		{name: "ExitCode2_NameNoValue", cmd: "--name", want: 2, stderr: "hostthis: --name needs a value\n", exact: true},
		{name: "ExitCode2_TypeNoValue", cmd: "--type", want: 2, stderr: "hostthis: --type needs a value\n", exact: true},
		{name: "ExitCode2_UnexpectedArgument", cmd: "--type html bad", want: 2, stderr: "hostthis: unexpected argument \"bad\"\n", exact: true},
		{name: "ExitCode2_UnknownType", cmd: "--type docx", stdin: []byte("# hi\n"), want: 2, stderr: "hostthis: unknown --type \"docx\" (use " + kindList + ")\n", exact: true},
		{name: "ExitCode1_BinaryUpload", cmd: "", stdin: []byte("\x00\x01\xff"), want: 1, stderr: "hostthis: unsupported content: the input is binary (accepted: " + kindList + ", or a .tar.gz site)\n", exact: true},
		{name: "ExitCode1_TypePDFOnText", cmd: "--type pdf", stdin: []byte("hi"), want: 1, stderr: "--type pdf, but the input is not a PDF"},
		{name: "ExitCode3_KeylessSession", anon: true, cmd: "whoami", want: 3, stderr: "ssh key required"},
		{name: "ExitCode4_GetGhostSlug", cmd: "get " + ghost, want: 4, stderr: hostssh.UserLine(service.ErrNotFound)},
		{name: "ExitCode4_GetKeylessRoot", cmd: "get " + keyless.Slug.String(), want: 4, stderr: "hostthis: not found\n", exact: true},
		{name: "ExitCode4_UpdateGhostSlug", cmd: ghost, stdin: []byte("<!doctype html><p>x</p>"), want: 4, stderr: hostssh.UserLine(service.ErrNotFound)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run := s.run
			if tc.anon {
				run = s.runAnon
			}
			stdout, stderr, exit := run(tc.cmd, tc.stdin)
			if exit != tc.want {
				t.Fatalf("cmd %q: got exit %d, want %d\n  stdout: %q\n  stderr: %q",
					tc.cmd, exit, tc.want, stdout, stderr)
			}
			if tc.want != 0 && stdout != "" {
				t.Fatalf("cmd %q: a failure must leave stdout empty, got %q", tc.cmd, stdout)
			}
			if tc.exact && stderr != tc.stderr {
				t.Fatalf("cmd %q: stderr drift:\n got: %q\nwant: %q", tc.cmd, stderr, tc.stderr)
			}
			if !tc.exact && !strings.Contains(stderr, tc.stderr) {
				t.Fatalf("cmd %q: stderr %q lacks %q", tc.cmd, stderr, tc.stderr)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 14. Owner-collapse: NotOwner is indistinguishable from NotFound at the SSH
//     boundary, across every owner-gated verb
// ---------------------------------------------------------------------------

func TestOwnerCollapse_Characterization(t *testing.T) {
	// requireOwner returns ErrNotFound whenever the slug belongs to a
	// different identity, so a foreign-slug verb always exits 4, never 5.
	// Surfacing not-owner distinctly would require a new sentinel, an
	// exitForServiceErr branch and a new exit-code 5 test, which makes
	// changing this an explicit policy decision rather than a silent one.
	s := startStack(t)

	// Identity A creates a paste.
	stdoutA, _, _ := s.run("", []byte("<!doctype html><p>owned by A</p>"))
	slugA := extractSlug(stdoutA)
	// v2, so there is something to delete by version and something to pin.
	_, _, _ = s.run(slugA, []byte("<!doctype html><p>v2</p>"))

	// Identity B: a different keyed client on the same server.
	otherClient, _ := newKeyClient(t, s.sshAddr)

	cases := []struct {
		name string
		cmd  string
		body []byte
	}{
		{name: "Show_ForeignSlug", cmd: "get " + slugA},
		{name: "Rename_ForeignSlug", cmd: `rename ` + slugA + ` "hijack"`},
		{name: "Delete_ForeignSlug", cmd: "delete " + slugA},
		{name: "DeleteVersion_ForeignSlug", cmd: "delete " + slugA + " 1"},
		{name: "Pin_ForeignSlug", cmd: "pin " + slugA + " 1"},
		{name: "Unpin_ForeignSlug", cmd: "unpin " + slugA},
		{name: "Versions_ForeignSlug", cmd: "versions " + slugA},
		{name: "Update_ForeignSlug", cmd: slugA, body: []byte("<!doctype html><p>x</p>")},
	}

	// Every verb reports the SAME bytes a plain not-found does, with no
	// internal layer name in them, so no verb is a side channel.
	_, wantStderr, _ := s.run("get "+domain.NewRandomSlug().String(), nil)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, exit := s.runOn(otherClient, tc.cmd, tc.body)
			if exit != 4 {
				t.Fatalf("foreign %s expected exit 4 (NotFound, NOT 5/NotOwner), got %d (%q)",
					tc.name, exit, stderr)
			}
			if stdout != "" {
				t.Fatalf("foreign %s leaked onto stdout: %q", tc.name, stdout)
			}
			if stderr != wantStderr {
				t.Fatalf("foreign %s stderr %q must match the ghost-slug not-found %q",
					tc.name, stderr, wantStderr)
			}
			if strings.Contains(stderr, "service:") {
				t.Fatalf("foreign %s leaks the service layer name: %q", tc.name, stderr)
			}
		})
	}
}
