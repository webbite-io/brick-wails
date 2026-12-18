package syncengine

import (
	"bytes"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// --- Pointer files: a package's stand-in in the sync folder ---
//
// Ported from brick-cli cmd/brick/pointer.go @ 3f4ebe5.
//
// A package (see storage.PackageKinds) has no bytes a file on disk could
// hold: a Write document's text lives in Write, not in Brick. So the sync
// folder shows it as a small pointer file, `<title><pointerExt>`, holding only
// which package it is:
//
//	{"type":"webbite.package","kind":"writer.doc","v":1,"accountId":"…","nodeId":"…","url":"…"}
//
// The format is the same for every kind. The content never changes for the
// package's life (no title, size or timestamps), so a synced pointer never
// re-syncs; the title is the file name. A file is a pointer when it is under
// PointerMaxBytes, parses as JSON and declares pointerType — whatever its
// name or extension.

// pointerType is the "type" every pointer file declares.
const pointerType = "webbite.package"

// pointerVersion is the pointer format's version, "v".
const pointerVersion = 1

// PointerMaxBytes bounds a pointer file: anything this size or larger is
// never one. The same bound brick-api uses to refuse pointer uploads.
const PointerMaxBytes = 4 << 10

// Pointer is a pointer file's content. Fields a later format adds are
// ignored.
type Pointer struct {
	Type      string `json:"type"`
	Kind      string `json:"kind"`
	V         int    `json:"v"`
	AccountID string `json:"accountId"`
	NodeID    string `json:"nodeId"`
	URL       string `json:"url"`
}

// EncodePointer is the canonical bytes of a pointer to package nodeID: one
// JSON object, fields in a fixed order, URLs unescaped, ending in a newline.
// Every client must produce exactly these bytes for the same package, so a
// pointer written by one (brick-cli, say) never looks edited to another.
func EncodePointer(kind, accountID, nodeID, appURL string) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(Pointer{Type: pointerType, Kind: kind, V: pointerVersion, AccountID: accountID, NodeID: nodeID, URL: appURL})
	return buf.Bytes()
}

// ParsePointer reports whether b is a pointer file's content, and if so what
// it points at. A UTF-8 byte-order mark and surrounding whitespace are
// tolerated, since an editor may add them.
func ParsePointer(b []byte) (*Pointer, bool) {
	if len(b) >= PointerMaxBytes {
		return nil, false
	}
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(b, []byte("\xef\xbb\xbf")))
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false
	}
	var p Pointer
	if err := json.Unmarshal(trimmed, &p); err != nil || p.Type != pointerType {
		return nil, false
	}
	return &p, true
}

// ReadPointerFile reads abs and parses it as a pointer, without reading more
// than PointerMaxBytes of a file that is too large to be one.
func ReadPointerFile(abs string) (*Pointer, bool) {
	f, err := os.Open(abs)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, PointerMaxBytes))
	if err != nil || len(b) >= PointerMaxBytes {
		return nil, false
	}
	return ParsePointer(b)
}

// ErrNotAPointer is PointerURL's answer for a file that isn't a pointer.
var ErrNotAPointer = errors.New("not a link to a document in Brick")

// ErrPointerNoURL is PointerURL's answer for a pointer with no web address
// it is safe to open.
var ErrPointerNoURL = errors.New("the link has no web address to open")

// PointerURL is what opening the pointer file at abs opens: its url, for any
// kind. Only an http(s) URL is returned, since the file may have come from
// anywhere. The counterpart of brick-cli's `brick open`.
func PointerURL(abs string) (string, error) {
	p, ok := ReadPointerFile(abs)
	if !ok {
		return "", ErrNotAPointer
	}
	u, err := url.Parse(p.URL)
	if p.URL == "" || err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return "", ErrPointerNoURL
	}
	return u.String(), nil
}

// pointerDigests returns the hashes the sync engine compares a pointer by:
// SHA-256 (what SyncEntry.LocalHash records) and MD5 (what a remote node's
// ContentMD5 carries).
func pointerDigests(b []byte) (sha string, md5sum string) {
	s := sha256.Sum256(b)
	m := md5.Sum(b)
	return hex.EncodeToString(s[:]), hex.EncodeToString(m[:])
}

// pointerEtag is the synthetic etag of a package's pointer: stable for as
// long as the pointer's bytes are, so a synced pointer compares as unchanged
// on every later pass.
func pointerEtag(b []byte) string {
	s, _ := pointerDigests(b)
	return `"pointer-` + s[:32] + `"`
}

// localPointerTitle makes a package's title safe as a file name, by the same
// rule the rest of the client uses for names it writes: path separators and
// NULs become "_", and "." or ".." gets a "_" prefix.
func localPointerTitle(title string) string {
	t := strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == 0 || r == os.PathSeparator {
			return '_'
		}
		return r
	}, title)
	if t == "" || t == "." || t == ".." {
		t = "_" + t
	}
	return t
}

// pointerName is the n-th candidate file name for a package titled title
// (n = 1: "Title.wdoc"; n = 2: "Title (2).wdoc"; …), used to keep two
// packages with the same title in one folder apart.
func pointerName(title, ext string, n int) string {
	base := localPointerTitle(title)
	if n <= 1 {
		return base + ext
	}
	return base + " (" + strconv.Itoa(n) + ")" + ext
}

// isPointerNameFor reports whether name is one of pointerName's candidates
// for title and ext, so a pointer already named "Title (2).wdoc" keeps that
// name rather than being renamed on every pass.
func isPointerNameFor(name, title, ext string) bool {
	base := localPointerTitle(title)
	if !strings.HasSuffix(name, ext) {
		return false
	}
	stem := strings.TrimSuffix(name, ext)
	if stem == base {
		return true
	}
	rest, ok := strings.CutPrefix(stem, base+" (")
	if !ok {
		return false
	}
	num, ok := strings.CutSuffix(rest, ")")
	if !ok {
		return false
	}
	n, err := strconv.Atoi(num)
	return err == nil && n >= 2 && strconv.Itoa(n) == num
}
