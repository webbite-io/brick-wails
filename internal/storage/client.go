// Package storage is a client for the Webbite Storage API, covering what sync
// and the remote agent need.
//
// Ported from brick-cli cmd/brick/sync.go (storageClient), transfer.go and
// transfer_retry.go @ 54eafd2.
package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/webbite-io/brick-wails/internal/auth"
)

// Node is a Storage API node (subset of the OpenAPI schema).
type Node struct {
	ID        string    `json:"id"`
	ParentID  string    `json:"parentId"`
	Name      string    `json:"name"`
	NodeType  string    `json:"nodeType"` // file, folder, root
	SizeBytes int64     `json:"sizeBytes"`
	Etag      string    `json:"etag"`
	Path      string    `json:"path"`
	IsDeleted bool      `json:"isDeleted"`
	UpdatedAt time.Time `json:"updatedAt"`
	// ContentMD5 is the whole-file MD5 the server already has on record for
	// this node (brick-api's model.Node.ContentMD5), returned as part of the
	// ordinary node listing — empty when unknown (a file uploaded before
	// content-MD5 support existed, or whose resumable chunks arrived out of
	// order). Comparing it against a local file's own MD5 is how
	// Engine.verifyUnsyncedFileMatches confirms two files are identical
	// without any extra request: the node from ListChildren already carries
	// its own hash, so there's nothing left to ask the server.
	ContentMD5 string `json:"contentMd5,omitempty"`
	// PackageKind is set on a package: a folder an app owns as one document
	// ("writer.doc" is a Webbite Write document). Sync shows one as a pointer
	// file and never walks into it (see syncengine's packages.go). AppURL
	// opens it in its app. PackageID is set on a node inside a package, at
	// any depth.
	PackageKind string `json:"packageKind,omitempty"`
	AppURL      string `json:"appUrl,omitempty"`
	PackageID   string `json:"packageId,omitempty"`

	// Set only on the sync engine's virtual pointer entries in its remote
	// tree (syncengine's packageEntry), never by the API: the package's own
	// title and folder path, and the pointer file's canonical content.
	// brick-cli keeps these unexported on its storageNode; they are exported
	// here only because the engine lives in another package.
	PkgTitle     string `json:"-"`
	PkgFolderRel string `json:"-"`
	Pointer      string `json:"-"`
}

// IsPackage reports whether n is a package (of any kind). Client code
// compares PackageKind only to empty: everything that differs between kinds
// comes from the package-kind registry (PackageKinds).
func (n *Node) IsPackage() bool { return n.PackageKind != "" }

// NodeList is a paginated list response.
type NodeList struct {
	Data  []Node `json:"data"`
	Count int64  `json:"count"`
}

// UploadResult wraps the node returned by an upload/replace.
type UploadResult struct {
	Node Node `json:"node"`
}

// Quota is GET /v1/accounts/{id}/quota.
type Quota struct {
	QuotaBytes     int64     `json:"quotaBytes"`
	UsedBytes      int64     `json:"usedBytes"`
	RemainingBytes int64     `json:"remainingBytes"`
	CallingUser    QuotaUser `json:"callingUser"`
}

// QuotaUser is the calling user's share of the account usage.
type QuotaUser struct {
	UsedBytes      int64 `json:"usedBytes"`
	UsedVideoBytes int64 `json:"usedVideoBytes"`
	UsedImageBytes int64 `json:"usedImageBytes"`
	UsedOtherBytes int64 `json:"usedOtherBytes"`
}

// Client talks to the Storage API for one account.
type Client struct {
	BaseURL   string
	AccountID string
	Auth      *auth.Client
}

// Request performs an authenticated request against
// /v1/accounts/{accountId}{path}, refreshing once on 401/403.
func (c *Client) Request(ctx context.Context, method, path string, body []byte, headers map[string]string) (*http.Response, error) {
	full := strings.TrimRight(c.BaseURL, "/") + "/v1/accounts/" + c.AccountID + path
	return c.Auth.Do(ctx, method, full, body, headers, true)
}

// RawRequest is Request against an absolute path (e.g. /v1/accounts/{id}/clients/…).
func (c *Client) RawRequest(ctx context.Context, method, path string) (*http.Response, error) {
	return c.Auth.Do(ctx, method, strings.TrimRight(c.BaseURL, "/")+path, nil, nil, true)
}

// StatusError is a Storage API answer with an unexpected status.
type StatusError struct {
	Code   int
	Status string
	Body   string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("storage API %s: %s", e.Status, e.Body)
}

func errFrom(resp *http.Response) error {
	body, _ := io.ReadAll(resp.Body)
	return &StatusError{Code: resp.StatusCode, Status: resp.Status, Body: strings.TrimSpace(string(body))}
}

// ErrFrom reads resp's body into a *StatusError.
func ErrFrom(resp *http.Response) error { return errFrom(resp) }

func (c *Client) getJSON(ctx context.Context, path string, out any) error {
	resp, err := c.Request(ctx, "GET", path, nil, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errFrom(resp)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// ResolveRoot returns the account's root node.
func (c *Client) ResolveRoot(ctx context.Context) (*Node, error) {
	var n Node
	if err := c.getJSON(ctx, "/resolve", &n); err != nil {
		return nil, err
	}
	return &n, nil
}

// Quota fetches the account's storage usage.
func (c *Client) Quota(ctx context.Context) (*Quota, error) {
	var q Quota
	if err := c.getJSON(ctx, "/quota", &q); err != nil {
		return nil, err
	}
	return &q, nil
}

// ListChildren returns every child of parentID, following pagination.
func (c *Client) ListChildren(ctx context.Context, parentID string) ([]Node, error) {
	var all []Node
	const limit = 200
	for offset := 0; ; offset += limit {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var list NodeList
		// showHidden=true: without it the API follows the user's showHiddenFiles
		// setting, and a sync must see dot-files and dot-folders regardless.
		// skipPackageContents=true: a package is one item to this client, so
		// listing one (or a folder inside one) comes back empty rather than
		// with the assets its app keeps there.
		path := fmt.Sprintf("/nodes/%s/children?limit=%d&offset=%d&showHidden=true&skipPackageContents=true", url.PathEscape(parentID), limit, offset)
		if err := c.getJSON(ctx, path, &list); err != nil {
			return nil, err
		}
		all = append(all, list.Data...)
		if len(list.Data) < limit {
			return all, nil
		}
	}
}

// CheckUpdatesPageLimit is the page size for the incremental-sync feed.
const CheckUpdatesPageLimit = 500

// CheckUpdates reports whether anything visible changed at or after since, and
// the server clock to adopt as the next cursor. It stops at the first change,
// follows nextCursor past empty (server-filtered) pages, and always returns
// the first page's serverTime so a change landing mid-pagination is never
// skipped. See brick-cli's checkUpdates for the full rationale.
func (c *Client) CheckUpdates(ctx context.Context, since int64) (changed bool, serverTime int64, err error) {
	cursor := ""
	haveServerTime := false
	for {
		if err := ctx.Err(); err != nil {
			return false, 0, err
		}
		path := fmt.Sprintf("/check-updates?since=%d&limit=%d", since, CheckUpdatesPageLimit)
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		var out struct {
			Data       []Node `json:"data"`
			ServerTime int64  `json:"serverTime"`
			NextCursor string `json:"nextCursor"`
		}
		if err := c.getJSON(ctx, path, &out); err != nil {
			return false, 0, err
		}
		if !haveServerTime {
			serverTime, haveServerTime = out.ServerTime, true
		}
		if len(out.Data) > 0 {
			return true, serverTime, nil
		}
		if out.NextCursor == "" {
			return false, serverTime, nil
		}
		cursor = out.NextCursor
	}
}

// CheckUpdatesDeltaMaxPages bounds how many pages CheckUpdatesDelta collects
// before giving up and telling its caller to fall back to a real tree walk. A
// handful of pages covers the ordinary "someone edited a few files" case
// incremental patching exists for; a bigger backlog (a long time offline, a
// bulk operation on the account) is cheaper and far less risky to resolve with
// one real recursive walk than by replaying thousands of individual
// moves/renames onto an in-memory tree.
const CheckUpdatesDeltaMaxPages = 4

// CheckUpdatesDelta is CheckUpdates' payload-carrying sibling: instead of
// stopping at the first sign of a change, it collects every changed node from
// since onward, so a caller holding a cached remote tree can patch it directly
// (see Engine.applyRemoteDelta) instead of re-walking every folder with
// ListChildren just to rediscover the same handful of nodes the server already
// named. Each row carries its full resolved Path, which is what makes patching
// possible at all.
//
// tooManyPages is true when the feed didn't finish within
// CheckUpdatesDeltaMaxPages pages; nodes is nil in that case and the caller
// must fall back to a real walk rather than trust a partial delta. serverTime
// is always the first page's — the same "earliest snapshot" invariant
// CheckUpdates documents — so adopting it as the next cursor can never skip a
// change that landed mid-pagination.
func (c *Client) CheckUpdatesDelta(ctx context.Context, since int64) (nodes []Node, serverTime int64, tooManyPages bool, err error) {
	cursor := ""
	haveServerTime := false
	for pages := 0; ; pages++ {
		if err := ctx.Err(); err != nil {
			return nil, 0, false, err
		}
		path := fmt.Sprintf("/check-updates?since=%d&limit=%d", since, CheckUpdatesPageLimit)
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		var out struct {
			Data       []Node `json:"data"`
			ServerTime int64  `json:"serverTime"`
			NextCursor string `json:"nextCursor"`
		}
		if err := c.getJSON(ctx, path, &out); err != nil {
			return nil, 0, false, err
		}
		if !haveServerTime {
			serverTime, haveServerTime = out.ServerTime, true
		}
		nodes = append(nodes, out.Data...)
		if out.NextCursor == "" {
			return nodes, serverTime, false, nil
		}
		if pages+1 >= CheckUpdatesDeltaMaxPages {
			return nil, serverTime, true, nil
		}
		cursor = out.NextCursor
	}
}

// ServerNow returns the server clock via a far-future check-updates probe.
func (c *Client) ServerNow(ctx context.Context) (int64, error) {
	_, t, err := c.CheckUpdates(ctx, int64(1)<<62)
	return t, err
}

// Download returns a file's content and ETag.
func (c *Client) Download(ctx context.Context, nodeID string) ([]byte, string, error) {
	resp, err := c.Request(ctx, "GET", "/files/"+url.PathEscape(nodeID), nil, nil)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", errFrom(resp)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", err
	}
	return data, strings.Trim(resp.Header.Get("ETag"), `"`), nil
}

func decodeUpload(resp *http.Response, want int) (*Node, error) {
	defer resp.Body.Close()
	if resp.StatusCode != want {
		return nil, errFrom(resp)
	}
	var r UploadResult
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return nil, err
	}
	return &r.Node, nil
}

// Upload creates a new file under parentID.
func (c *Client) Upload(ctx context.Context, parentID, name string, data []byte) (*Node, error) {
	resp, err := c.Request(ctx, "POST", "/files", data, map[string]string{
		"Content-Type": "application/octet-stream",
		"X-Parent-ID":  parentID,
		"X-Filename":   name,
	})
	if err != nil {
		return nil, err
	}
	return decodeUpload(resp, http.StatusCreated)
}

// Replace uploads new content for an existing file.
func (c *Client) Replace(ctx context.Context, nodeID string, data []byte) (*Node, error) {
	resp, err := c.Request(ctx, "PUT", "/files/"+url.PathEscape(nodeID), data, map[string]string{"Content-Type": "application/octet-stream"})
	if err != nil {
		return nil, err
	}
	return decodeUpload(resp, http.StatusOK)
}

// Delete soft-deletes (trashes) a node; 404 counts as success.
func (c *Client) Delete(ctx context.Context, nodeID string) error {
	resp, err := c.Request(ctx, "DELETE", "/nodes/"+url.PathEscape(nodeID), nil, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusNotFound {
		return errFrom(resp)
	}
	return nil
}

// CreateFolder creates a folder, reusing an existing one on 409.
func (c *Client) CreateFolder(ctx context.Context, parentID, name string) (*Node, error) {
	body, _ := json.Marshal(map[string]string{"parentId": parentID, "name": name})
	resp, err := c.Request(ctx, "POST", "/nodes", body, map[string]string{"Content-Type": "application/json"})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusConflict {
		children, err := c.ListChildren(ctx, parentID)
		if err != nil {
			return nil, err
		}
		for _, ch := range children {
			if ch.Name == name && ch.NodeType == "folder" && !ch.IsDeleted && !ch.IsPackage() {
				n := ch
				return &n, nil
			}
		}
		return nil, fmt.Errorf("folder %q reported as conflict but not found", name)
	}
	if resp.StatusCode != http.StatusCreated {
		return nil, errFrom(resp)
	}
	var n Node
	if err := json.NewDecoder(resp.Body).Decode(&n); err != nil {
		return nil, err
	}
	return &n, nil
}

// TopFolders returns the folders directly under rootID (for the sync-scope
// step), skipping trashed ones and packages: a package is a document, never a
// folder to pick.
func (c *Client) TopFolders(ctx context.Context, rootID string) ([]Node, error) {
	children, err := c.ListChildren(ctx, rootID)
	if err != nil {
		return nil, err
	}
	var folders []Node
	for _, ch := range children {
		if ch.NodeType == "folder" && !ch.IsDeleted && !ch.IsPackage() {
			folders = append(folders, ch)
		}
	}
	return folders, nil
}

// HumanSize renders bytes as e.g. "12.3 GB".
func HumanSize(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}
	div, exp := int64(unit), 0
	for n := bytes / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(bytes)/float64(div), "KMGTPE"[exp])
}
