package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
)

// Storage API calls the sync engine makes on packages. Ported from brick-cli
// cmd/brick/sync_packages.go @ 3f4ebe5 (getNodeIncludingTrashed, updateNode,
// restoreNode, copyNode, storageStatus, withFreeTitle).

// GetNodeIncludingTrashed is GetNode, but also finds a node in the trash (one
// the caller could restore), so a pointer to a trashed package can be told
// apart from one to a package that is gone.
func (c *Client) GetNodeIncludingTrashed(ctx context.Context, id string) (*Node, error) {
	var n Node
	if err := c.getJSON(ctx, "/nodes/"+url.PathEscape(id)+"?includeTrashed=true", &n); err != nil {
		return nil, err
	}
	return &n, nil
}

// nodeJSONCall sends a JSON body to path and decodes the node it answers
// with, wanting status want.
func (c *Client) nodeJSONCall(ctx context.Context, method, path string, body any, want int) (*Node, error) {
	b, _ := json.Marshal(body)
	resp, err := c.Request(ctx, method, path, b, map[string]string{"Content-Type": "application/json"})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		return nil, errFrom(resp)
	}
	var n Node
	if err := json.NewDecoder(resp.Body).Decode(&n); err != nil {
		return nil, err
	}
	return &n, nil
}

// UpdateNode renames and/or moves a node: name and parentID are each sent
// only when non-empty.
func (c *Client) UpdateNode(ctx context.Context, id, name, parentID string) (*Node, error) {
	body := map[string]string{}
	if name != "" {
		body["name"] = name
	}
	if parentID != "" {
		body["parentId"] = parentID
	}
	return c.nodeJSONCall(ctx, "PATCH", "/nodes/"+url.PathEscape(id), body, http.StatusOK)
}

// RestoreNode takes a node out of the trash into folder parentID.
func (c *Client) RestoreNode(ctx context.Context, id, parentID string) (*Node, error) {
	return c.nodeJSONCall(ctx, "POST", "/nodes/"+url.PathEscape(id)+"/restore", map[string]string{"parentId": parentID}, http.StatusOK)
}

// CopyNode copies a node into folder parentID as name. Copying a package asks
// its app to clone the content; when it can't, brick-api answers 502.
func (c *Client) CopyNode(ctx context.Context, id, parentID, name string) (*Node, error) {
	return c.nodeJSONCall(ctx, "POST", "/nodes/"+url.PathEscape(id)+"/copy", map[string]string{"parentId": parentID, "name": name}, http.StatusCreated)
}

// StatusCode is the HTTP status of a Storage API error, or 0.
func StatusCode(err error) int {
	var se *StatusError
	if errors.As(err, &se) {
		return se.Code
	}
	return 0
}

// WithFreeTitle calls try with title, then "title (2)", "title (3)", … for as
// long as Brick answers 409 (a sibling already has the name).
func WithFreeTitle(title string, try func(name string) (*Node, error)) (*Node, error) {
	var lastErr error
	for i := 1; i <= 20; i++ {
		name := title
		if i > 1 {
			name = fmt.Sprintf("%s (%d)", title, i)
		}
		n, err := try(name)
		if StatusCode(err) != http.StatusConflict {
			return n, err
		}
		lastErr = err
	}
	return nil, lastErr
}
