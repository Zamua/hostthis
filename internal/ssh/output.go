package ssh

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/Zamua/hostthis/internal/domain"
	"github.com/Zamua/hostthis/internal/service"
)

// The SSH adapter's PRESENTATION contract for the read verbs (`list`,
// `versions`, `whoami`): domain types in, human table or JSON out. The JSON
// wire shape is dedicated view structs, NOT the domain types, so the published
// contract (docs/SPEC.md) is decoupled from refactors. Machine consumers get
// real types: integer bytes, RFC 3339 timestamps or null, never the human
// "2.4k" / "13m" strings.

// outputFormat is the value of the `-o` / `--output` selector.
type outputFormat string

const (
	formatTable outputFormat = "table" // default; the human-aligned tabwriter output
	formatJSON  outputFormat = "json"  // stable JSON document on stdout
)

// parseOutputFormat extracts a kubectl-style output selector (`-o <fmt>`,
// `--output <fmt>`, `-o=<fmt>`, `--output=<fmt>`, `-o<fmt>`) from anywhere in
// argv and returns the format plus the remaining positional args. Absent means
// formatTable; an unrecognized value or a bare `-o` is a usage error.
func parseOutputFormat(argv []string) (outputFormat, []string, error) {
	format := formatTable
	rest := make([]string, 0, len(argv))

	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		var val string
		switch {
		case arg == "-o" || arg == "--output":
			if i+1 >= len(argv) {
				return "", nil, fmt.Errorf("missing value for %s (want: table, json)", arg)
			}
			val = argv[i+1]
			i++ // consume the value
		case strings.HasPrefix(arg, "-o="):
			val = arg[len("-o="):] // may be empty -> validated below
		case strings.HasPrefix(arg, "--output="):
			val = arg[len("--output="):]
		case strings.HasPrefix(arg, "-o"):
			// Glued short form ("-ojson"). Must stay after the "-o=" case so
			// "-o=json" is not caught here.
			val = arg[len("-o"):]
		default:
			rest = append(rest, arg)
			continue
		}

		f, err := parseFormatValue(val)
		if err != nil {
			return "", nil, err
		}
		format = f
	}

	return format, rest, nil
}

func parseFormatValue(val string) (outputFormat, error) {
	switch outputFormat(val) {
	case formatTable:
		return formatTable, nil
	case formatJSON:
		return formatJSON, nil
	default:
		return "", fmt.Errorf("unknown output format %q (want: table, json)", val)
	}
}

// haveView is `have -o json`.
type haveView struct {
	Base  int                `json:"base"`
	Files []service.HeldFile `json:"files"`
}

// writeJSON marshals v as indented JSON followed by a newline. Used only in
// json mode, where stdout carries the JSON value alone.
func writeJSON(w io.Writer, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if _, err := w.Write(b); err != nil {
		return err
	}
	_, err = io.WriteString(w, "\n")
	return err
}

// ---------------------------------------------------------------------------
// View structs (the published JSON contract) + mappers from domain types.
// ---------------------------------------------------------------------------

// listItemView is one row of `list -o json`: a text paste OR a directory,
// discriminated by Kind. The version fields are *int so an unversioned row
// serializes them as null.
type listItemView struct {
	Slug          string `json:"slug"`
	Name          string `json:"name"` // "" when unset (not the "-" table sentinel)
	SizeBytes     int    `json:"size_bytes"`
	Kind          string `json:"kind"`           // a document's render kind, or a directory's: site / knowledgebase
	ServedVersion *int   `json:"served_version"` // null for an unversioned row
	// ServedSizeBytes is the bytes of the version being SERVED, where SizeBytes
	// is every live version (what the quota charges). Null for an unversioned
	// row. Both are given because served_version alone cannot tell them apart: a
	// deleted version leaves a paste charged for fewer versions than its number
	// implies.
	ServedSizeBytes *int `json:"served_size_bytes"`
	// multiVersion marks a row whose STORED size exceeds the served version's,
	// so the table can explain the difference. Unexported: display state.
	multiVersion  bool
	LatestVersion *int   `json:"latest_version"` // null for an unversioned row
	PinnedVersion *int   `json:"pinned_version"` // null for an unversioned row; 0 when unpinned
	UpdatedAt     string `json:"updated_at"`     // RFC 3339, UTC: when the newest version was saved
	// updatedAt orders the list. Unexported: the typed form of UpdatedAt.
	updatedAt time.Time
}

func newPasteListItem(p domain.Paste) listItemView {
	servedSize := p.Size
	served := servedVersion(p.PinnedVersion, p.LatestVersion)
	latest := p.LatestVersion
	pinned := p.PinnedVersion
	return listItemView{
		updatedAt:       p.UpdatedAt,
		UpdatedAt:       p.UpdatedAt.UTC().Format(time.RFC3339),
		Slug:            string(p.Slug),
		Name:            p.Name,
		SizeBytes:       pasteStoredBytes(p),
		ServedSizeBytes: &servedSize,
		multiVersion:    pasteStoredBytes(p) > p.Size,
		Kind:            string(p.Kind),
		ServedVersion:   &served,
		LatestVersion:   &latest,
		PinnedVersion:   &pinned,
	}
}

// listSort orders the list verb's rows.
type listSort string

const (
	sortUpdated listSort = "updated" // default; most recently updated first
	sortSize    listSort = "size"    // largest stored size first
)

// parseListSort extracts `--sort <key>` or `--sort=<key>` from argv and returns
// the key plus the remaining args. Absent means sortUpdated; an unknown key or
// a bare `--sort` is a usage error.
func parseListSort(argv []string) (listSort, []string, error) {
	order := sortUpdated
	rest := make([]string, 0, len(argv))
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		var val string
		switch {
		case arg == "--sort":
			if i+1 >= len(argv) {
				return "", nil, fmt.Errorf("missing value for --sort (want: updated, size)")
			}
			val = argv[i+1]
			i++
		case strings.HasPrefix(arg, "--sort="):
			val = arg[len("--sort="):]
		default:
			rest = append(rest, arg)
			continue
		}
		switch listSort(val) {
		case sortUpdated, sortSize:
			order = listSort(val)
		default:
			return "", nil, fmt.Errorf("unknown sort key %q (want: updated, size)", val)
		}
	}
	return order, rest, nil
}

// newListView lists the owner's pastes (sites included: a site is a paste of
// a directory kind), most recently updated first. Guaranteed non-nil so json
// renders `[]` rather than `null` when the owner has nothing.
func newListView(pastes []domain.Paste) []listItemView {
	views := make([]listItemView, 0, len(pastes))
	for _, p := range pastes {
		views = append(views, newPasteListItem(p))
	}
	sortListView(views, sortUpdated)
	return views
}

// sortListView orders rows by key. Ties fall back to most recently updated, so
// a size sort is still deterministic.
func sortListView(views []listItemView, key listSort) {
	sort.SliceStable(views, func(i, j int) bool {
		if key == sortSize && views[i].SizeBytes != views[j].SizeBytes {
			return views[i].SizeBytes > views[j].SizeBytes
		}
		return views[i].updatedAt.After(views[j].updatedAt)
	})
}

// pasteStoredBytes is what the quota charges for a paste: every live version,
// not just the served one.
//
// Falls back to the served version's size on a backend whose list read does not
// carry the total. That understates a multi-version paste rather than reporting
// zero, which is the safe direction for a display.
func pasteStoredBytes(p domain.Paste) int {
	if p.StoredBytes > 0 {
		return p.StoredBytes
	}
	return p.Size
}

// MultiVersionNote reports whether any row is charged for more versions than it
// serves, so the caller can explain a size that exceeds the served version.
func MultiVersionNote(items []listItemView) bool {
	for _, it := range items {
		if it.multiVersion {
			return true
		}
	}
	return false
}

// versCol renders the table VERS column, for pastes and sites alike.
//
//	unversioned site               -> "-"
//	unpinned                       -> "v<latest>"
//	pinned, pin >= latest          -> "v<pin> (pinned)"
//	pinned, pin <  latest          -> "v<pin> (pinned, latest v<latest>)"
//
// PinnedVersion 0 is the unpinned sentinel, never a version number to display.
func versCol(v listItemView) string {
	if v.ServedVersion == nil {
		return "-"
	}
	pinned, latest := *v.PinnedVersion, *v.LatestVersion
	if pinned == 0 {
		return fmt.Sprintf("v%d", latest)
	}
	// A pin names an existing version, so pin > latest is unreachable; >=
	// keeps that case from advertising a "latest" behind the served version.
	if pinned >= latest {
		return fmt.Sprintf("v%d (pinned)", pinned)
	}
	return fmt.Sprintf("v%d (pinned, latest v%d)", pinned, latest)
}

// versionsView is the `versions <slug> -o json` document. It folds the stderr
// footer (pin state) into the object around the version array.
type versionsView struct {
	Slug          string        `json:"slug"`
	PinnedVersion int           `json:"pinned_version"` // 0 when unpinned
	Versions      []versionView `json:"versions"`
}

// versionView is one row of the version timeline.
type versionView struct {
	Version   int    `json:"version"`
	CreatedAt string `json:"created_at"` // RFC3339
	SizeBytes *int   `json:"size_bytes"` // null for a deleted (tombstoned) version
	Deleted   bool   `json:"deleted"`
	Current   bool   `json:"current"` // the version the URL currently serves
}

// newVersionsView maps the version timeline + owning paste to the json
// document. servedVer is the currently-served ver_num (the pin, or MAX
// non-deleted ver_num when unpinned), passed in because the caller already
// walks the list for the table render.
func newVersionsView(slug string, p domain.Paste, vers []domain.Version, servedVer int, now time.Time) versionsView {
	views := make([]versionView, 0, len(vers))
	for _, v := range vers {
		vv := versionView{
			Version:   v.VerNum,
			CreatedAt: v.CreatedAt.UTC().Format(time.RFC3339),
			Deleted:   v.Deleted,
			Current:   v.VerNum == servedVer,
		}
		if !v.Deleted {
			size := v.Size
			vv.SizeBytes = &size
		}
		views = append(views, vv)
	}
	return versionsView{
		Slug:          slug,
		PinnedVersion: p.PinnedVersion,
		Versions:      views,
	}
}

// whoamiView is the `whoami -o json` document.
type whoamiView struct {
	Key          string       `json:"key"`
	FirstSeen    *string      `json:"first_seen"` // RFC3339, null when unknown/zero
	ActivePastes int          `json:"active_pastes"`
	UsedBytes    int          `json:"used_bytes"`
	RoomBytes    int          `json:"room_bytes"`  // the part of used_bytes the owner's apps hold in rooms
	QuotaBytes   *int         `json:"quota_bytes"` // null when the owner has no quota cap
	Session      *sessionView `json:"session"`     // null when the keygate isn't wired / no subnet
}

type sessionView struct {
	Subnet           string `json:"subnet"`
	IdentitySubnets  int    `json:"identity_subnets"`
	SubnetFreshCount int    `json:"subnet_fresh_count"`
	SubnetCap        int    `json:"subnet_cap"`
}

// newWhoamiView maps the service WhoamiInfo to its json document. The internal
// "key:" identity prefix is stripped, leaving the "SHA256:<hex>" fingerprint
// the human render shows. The digest is hex, not `ssh-keygen -lf`'s base64.
func newWhoamiView(info service.WhoamiInfo) whoamiView {
	v := whoamiView{
		Key:          info.Owner.Fingerprint(),
		ActivePastes: info.Active,
		UsedBytes:    info.UsedBytes,
		RoomBytes:    info.RoomBytes,
	}
	if !info.FirstSeen.IsZero() {
		fs := info.FirstSeen.UTC().Format(time.RFC3339)
		v.FirstSeen = &fs
	}
	if info.QuotaBytes > 0 {
		q := info.QuotaBytes
		v.QuotaBytes = &q
	}
	if info.Session.Subnet != "" {
		v.Session = &sessionView{
			Subnet:           info.Session.Subnet,
			IdentitySubnets:  info.Session.IdentitySubnets,
			SubnetFreshCount: info.Session.SubnetFreshCount,
			SubnetCap:        info.Session.SubnetCap,
		}
	}
	return v
}

// servedVersion is the version the URL serves: the pin when set, else the
// latest.
func servedVersion(pinned, latest int) int {
	if pinned != 0 {
		return pinned
	}
	return latest
}
