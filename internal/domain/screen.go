package domain

import "io"

// ScreenShape names what a screening request carries (docs/spec/moderation.md
// "Pre-publish screening").
type ScreenShape string

const (
	// ScreenDocument is one paste file's decoded bytes.
	ScreenDocument ScreenShape = "document"
	// ScreenArchive is a gzip tar bundle of a site's files.
	ScreenArchive ScreenShape = "archive"
)

// ScreenRequest is one upload offered for screening.
type ScreenRequest struct {
	Shape ScreenShape
	Name  string
	// Truncated marks a document cut to its first ScreenDocumentMax bytes.
	Truncated bool
	// Uploader is the uploading key's fingerprint, for deployment policy.
	Uploader string
	Body     io.Reader
}

// ScreenVerdict is the screening service's answer.
type ScreenVerdict struct {
	Allow bool
	Rule  string
	File  string
	// Message, when set, is the service's explanation for the uploader.
	Message string
}

// ScreenDocumentMax bounds the document bytes sent for screening.
const ScreenDocumentMax = 12 << 20
