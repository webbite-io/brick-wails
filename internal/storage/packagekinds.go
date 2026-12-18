package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// --- Package kinds: how to present each kind of package ---
//
// Ported from brick-cli cmd/brick/packagekinds.go @ 3f4ebe5.
//
// A package is a folder in Brick that an app owns as one document (a Webbite
// Write document is the first kind, "writer.doc"). The sync engine shows one
// as a small pointer file and never walks into it. Nothing here, nor anywhere
// else in the client, is specific to one kind: what differs between kinds —
// the pointer file's extension and the words used for one — comes from
// brick-api's registry, GET /package-kinds, cached on disk per account.
//
// Correctness never depends on the registry: a kind it doesn't list (a new
// kind, or a registry that can't be reached) still syncs, moves and opens as a
// package, with the fallback extension and generic words. A failed fetch
// never fails or holds up a sync pass; only names and words wait for it.

// FallbackPointerExt is the pointer extension for a kind the registry doesn't
// list. brick-api refuses it as any kind's own extension.
const FallbackPointerExt = ".webbite"

// packageKindsMaxAge is how long a fetched registry is trusted before the
// next pass fetches it again.
const packageKindsMaxAge = time.Hour

// packageKindsRetryAfter rate-limits fetches forced by meeting a kind not in
// the cache (or by a failed fetch), so a kind the registry genuinely doesn't
// list doesn't cost a request on every pass.
const packageKindsRetryAfter = time.Minute

// packageKindsFetchTimeout bounds one registry fetch: names can wait, a sync
// pass shouldn't.
const packageKindsFetchTimeout = 10 * time.Second

// PackageKind is one registry entry: the client-safe part of brick-api's
// PACKAGE_APPS entry for a kind. Every field but Kind is optional.
type PackageKind struct {
	Kind         string              `json:"kind"`
	App          string              `json:"app,omitempty"`
	Noun         string              `json:"noun,omitempty"`
	NounPlural   string              `json:"nounPlural,omitempty"`
	PointerExt   string              `json:"pointerExt,omitempty"`
	Icon         string              `json:"icon,omitempty"`
	OpenLabel    string              `json:"openLabel,omitempty"`
	AppURL       string              `json:"appUrl,omitempty"`
	Download     *PackageKindLink    `json:"download,omitempty"`
	Exports      []PackageKindLink   `json:"exports,omitempty"`
	Imports      *PackageKindImports `json:"imports,omitempty"`
	ShowContents bool                `json:"showContents"`
}

// PackageKindLink is a download a kind offers.
type PackageKindLink struct {
	Ext   string `json:"ext"`
	Label string `json:"label,omitempty"`
	URL   string `json:"url,omitempty"`
}

// PackageKindImports is which files a kind's app imports as a new package.
type PackageKindImports struct {
	Exts  []string `json:"exts"`
	Label string   `json:"label,omitempty"`
	URL   string   `json:"url,omitempty"`
}

// PackageKindsCache is GET /package-kinds' body, plus when it was fetched;
// also the on-disk cache's format (the same as brick-cli's).
type PackageKindsCache struct {
	Version   string        `json:"version"`
	Data      []PackageKind `json:"data"`
	FetchedAt time.Time     `json:"fetchedAt,omitempty"`
}

// PackageKindsCachePath is where an account's registry is cached:
// <configDir>/package-kinds-<accountID>.json, the file brick-cli uses too.
func PackageKindsCachePath(configDir, accountID string) string {
	return filepath.Join(configDir, fmt.Sprintf("package-kinds-%s.json", accountID))
}

// PackageKinds is one account's registry: cached on disk, refreshed from the
// Storage API. A nil *PackageKinds is valid and knows no kinds, so every
// lookup falls back to the defaults.
type PackageKinds struct {
	sc        *Client
	cachePath string // "" = no disk cache

	mu          sync.Mutex
	cache       PackageKindsCache
	byKind      map[string]PackageKind
	lastAttempt time.Time // last fetch attempted by this process, zero = none yet
}

// NewPackageKinds returns sc's account's registry, loaded from the disk cache
// at cachePath ("" for none). Share one between the sync engine and the agent
// so both see the same names.
func NewPackageKinds(sc *Client, cachePath string) *PackageKinds {
	r := &PackageKinds{sc: sc, cachePath: cachePath}
	if cachePath != "" {
		if data, err := os.ReadFile(cachePath); err == nil {
			var c PackageKindsCache
			if json.Unmarshal(data, &c) == nil {
				r.setLocked(c)
			}
		}
	}
	return r
}

func (r *PackageKinds) setLocked(c PackageKindsCache) {
	r.cache = c
	r.byKind = make(map[string]PackageKind, len(c.Data))
	for _, k := range c.Data {
		if k.Kind != "" {
			r.byKind[k.Kind] = k
		}
	}
}

// Lookup returns kind's registry entry, if the registry lists it.
func (r *PackageKinds) Lookup(kind string) (PackageKind, bool) {
	if r == nil {
		return PackageKind{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	k, ok := r.byKind[kind]
	return k, ok
}

// Version is the cached registry's version, "" when there is none.
func (r *PackageKinds) Version() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cache.Version
}

// Ext is the pointer extension for kind: its registry entry's, or the
// fallback for a kind the registry doesn't list.
func (r *PackageKinds) Ext(kind string) string {
	if k, ok := r.Lookup(kind); ok && ValidPointerExt(k.PointerExt) {
		return k.PointerExt
	}
	return FallbackPointerExt
}

// Noun is what one package of kind is called ("document"), or "item".
func (r *PackageKinds) Noun(kind string) string {
	if k, ok := r.Lookup(kind); ok && k.Noun != "" {
		return k.Noun
	}
	return "item"
}

// NounTitle is Noun with its first letter capitalised, to start a sentence.
func (r *PackageKinds) NounTitle(kind string) string {
	n := r.Noun(kind)
	return strings.ToUpper(n[:1]) + n[1:]
}

// AppURL fills kind's appUrl template for nodeID, for a node response that
// carries no resolved appUrl of its own. "" when there is no template.
func (r *PackageKinds) AppURL(kind, nodeID string) string {
	k, ok := r.Lookup(kind)
	if !ok || k.AppURL == "" {
		return ""
	}
	u := strings.ReplaceAll(k.AppURL, "{nodeId}", nodeID)
	if r.sc != nil {
		u = strings.ReplaceAll(u, "{accountId}", r.sc.AccountID)
	}
	return u
}

// ValidPointerExt accepts what brick-api's startup validation accepts: a dot
// and something after it, usable in a file name.
func ValidPointerExt(ext string) bool {
	return len(ext) > 1 && ext[0] == '.' && ext != "." && ext != ".." &&
		!strings.ContainsAny(ext, "/\\\x00") && !strings.ContainsRune(ext, os.PathSeparator)
}

// RefreshIfStale fetches the registry when this process hasn't yet (so once
// at startup) or the cached copy is older than packageKindsMaxAge, and
// reports whether the registry's version changed. err is the failed fetch's,
// for the caller to log; the cached copy then stands.
func (r *PackageKinds) RefreshIfStale(ctx context.Context) (changed bool, err error) {
	if r == nil {
		return false, nil
	}
	r.mu.Lock()
	stale := r.lastAttempt.IsZero() || time.Since(r.cache.FetchedAt) > packageKindsMaxAge
	if !stale || time.Since(r.lastAttempt) < packageKindsRetryAfter {
		r.mu.Unlock()
		return false, nil
	}
	r.mu.Unlock()
	return r.Refresh(ctx)
}

// EnsureKnown fetches the registry again when any of kinds is missing from it
// (at most once per packageKindsRetryAfter), and reports whether the
// registry's version changed.
func (r *PackageKinds) EnsureKnown(ctx context.Context, kinds map[string]bool) (changed bool, err error) {
	if r == nil || len(kinds) == 0 {
		return false, nil
	}
	r.mu.Lock()
	missing := false
	for k := range kinds {
		if _, ok := r.byKind[k]; !ok {
			missing = true
			break
		}
	}
	recent := !r.lastAttempt.IsZero() && time.Since(r.lastAttempt) < packageKindsRetryAfter
	r.mu.Unlock()
	if !missing || recent {
		return false, nil
	}
	return r.Refresh(ctx)
}

// Refresh fetches the registry now, and reports whether its version changed.
// A failure leaves the cached copy as it was.
func (r *PackageKinds) Refresh(ctx context.Context) (changed bool, err error) {
	r.mu.Lock()
	r.lastAttempt = time.Now()
	r.mu.Unlock()

	fetched, err := r.fetch(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return false, nil
		}
		return false, fmt.Errorf("could not read package kinds: %w", err)
	}
	fetched.FetchedAt = time.Now()

	r.mu.Lock()
	changed = fetched.Version != r.cache.Version
	r.setLocked(*fetched)
	path := r.cachePath
	r.mu.Unlock()
	if path != "" {
		if data, err := json.MarshalIndent(fetched, "", "  "); err == nil {
			_ = os.WriteFile(path, data, 0o600)
		}
	}
	return changed, nil
}

func (r *PackageKinds) fetch(ctx context.Context) (*PackageKindsCache, error) {
	if r.sc == nil {
		return nil, fmt.Errorf("no storage client")
	}
	ctx, cancel := context.WithTimeout(ctx, packageKindsFetchTimeout)
	defer cancel()
	resp, err := r.sc.Request(ctx, "GET", "/package-kinds", nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		// A Brick from before packages: no kinds to list.
		return &PackageKindsCache{}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, errFrom(resp)
	}
	var c PackageKindsCache
	if err := json.NewDecoder(resp.Body).Decode(&c); err != nil {
		return nil, err
	}
	return &c, nil
}

// pointerExts lists every extension a pointer of kind may carry and still
// have it stripped from its file name to give the title: the kind's own and
// the fallback.
func (r *PackageKinds) pointerExts(kind string) []string {
	ext := r.Ext(kind)
	if ext == FallbackPointerExt {
		return []string{FallbackPointerExt}
	}
	return []string{ext, FallbackPointerExt}
}

// TitleFromPointerName is the title a pointer file's name gives its package:
// the name with a trailing pointer extension (the kind's own, or the
// fallback) removed, compared case-insensitively.
func (r *PackageKinds) TitleFromPointerName(name, kind string) string {
	lower := strings.ToLower(name)
	for _, ext := range r.pointerExts(kind) {
		if strings.HasSuffix(lower, strings.ToLower(ext)) && len(name) > len(ext) {
			return name[:len(name)-len(ext)]
		}
	}
	return name
}

// SetFetchedAtForTest backdates the cache and the last fetch attempt by age,
// so the next RefreshIfStale fetches again. Test-only.
func (r *PackageKinds) SetFetchedAtForTest(age time.Duration) {
	r.mu.Lock()
	r.cache.FetchedAt = time.Now().Add(-age)
	r.lastAttempt = time.Now().Add(-age)
	r.mu.Unlock()
}
