// Package fakestorage is an in-memory Storage API covering everything brick's
// sync engine and remote agent call: resolve, children (paginated), folder
// create (409 on duplicates), soft-delete (cascading), file
// download (with Range)/upload/replace with ETags, node lookup, check-updates with a server clock and
// cursor pagination, quota, and client deregistration. Test helpers
// manipulate the tree "server-side" (as another device or the webapp would).
//
// It also models brick-api's packages (folders an app owns as one document,
// see PutPackage): rename/move (PATCH), restore, copy (cloning a package's
// contents, or failing with CopyStatus as when the app can't), the
// package-kind registry (SetPackageKinds), read-only package contents, and
// the refusal of pointer-file uploads.
package fakestorage

import (
	"bytes"
	"cmp"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Node mirrors the Storage API JSON node.
type Node struct {
	ID        string    `json:"id"`
	ParentID  string    `json:"parentId"`
	Name      string    `json:"name"`
	NodeType  string    `json:"nodeType"`
	SizeBytes int64     `json:"sizeBytes"`
	Etag      string    `json:"etag"`
	IsDeleted bool      `json:"isDeleted"`
	UpdatedAt time.Time `json:"updatedAt"`
	// ContentMD5 mirrors the real API: every write records the content's MD5
	// on the node, and it comes back with the ordinary children listing. Use
	// ClearMD5 to model a file uploaded before the server stored one.
	ContentMD5 string `json:"contentMd5,omitempty"`
	// Path is the node's full resolved path ("/docs/a.txt"), computed per
	// response rather than stored — brick-api does the same (every handler
	// calls node.ToResponse(path) with a path built from the ancestor chain).
	// It is what lets a sync client patch a cached tree from a check-updates
	// row instead of re-walking every folder to find out where the changed
	// node now lives. Set on serialization by withPathLocked; the stored node
	// never carries one, so a move only has to update ParentID/Name.
	Path string `json:"path,omitempty"`
	// PackageKind marks a package; AppURL (set on serialization) opens it.
	// PackageID is set on every node inside a package, at any depth, and is
	// filled from the parent when a node is created, as brick-api does.
	PackageKind string `json:"packageKind,omitempty"`
	AppURL      string `json:"appUrl,omitempty"`
	PackageID   string `json:"packageId,omitempty"`
}

// PackageKind is one entry of the package-kind registry, as GET
// /package-kinds serves it (the subset the clients read).
type PackageKind struct {
	Kind       string `json:"kind"`
	App        string `json:"app,omitempty"`
	Noun       string `json:"noun,omitempty"`
	NounPlural string `json:"nounPlural,omitempty"`
	PointerExt string `json:"pointerExt,omitempty"`
	AppURL     string `json:"appUrl,omitempty"`
}

// AppURLBase is the start of every package's appUrl here: the package's id
// follows it.
const AppURLBase = "https://write.example/d/"

// WriteDoc is a Webbite Write document's registry entry.
var WriteDoc = PackageKind{Kind: "writer.doc", App: "Webbite Write", Noun: "document", NounPlural: "documents", PointerExt: ".wdoc", AppURL: AppURLBase + "{nodeId}"}

type node struct {
	Node
	data      []byte
	changedAt int64
}

// Server is the fake. Use New, then point a storage.Client at URL.
type Server struct {
	*httptest.Server
	AccountID string

	// Authorize, if set, gates every request on the bearer token.
	Authorize func(token string) bool
	// OnDownload, if set, runs before each file download is served.
	OnDownload func(id string)
	// PageLimit, if > 0, caps the check-updates page size below whatever the
	// client asked for — the knob for forcing a multi-page feed from a handful
	// of changed nodes, e.g. to drive a client past its own page budget.
	PageLimit int
	mu        sync.Mutex
	kinds     []PackageKind
	// copyStatus, when set, answers every copy of a package with it; see
	// SetCopyStatus.
	copyStatus int
	nodes      map[string]*node
	nextID     int
	clock      int64
	quota      int64
	failNext   map[string]int // "METHOD /suffix" prefix → remaining failures
	failCode   map[string]int // the status failNext answers with; 500 if unset

	requests map[string]int
	// writes logs every request that changes something, as "METHOD /path"
	// plus, for a JSON body, " " and the body (see TakeWrites).
	writes []string
}

// New starts a fake for accountID with an empty root ("root").
func New(accountID string) *Server {
	s := newServer(accountID)
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

// NewOn starts a fake on ln (e.g. a fixed port for manual testing).
func NewOn(ln net.Listener, accountID string) *Server {
	s := newServer(accountID)
	s.Server = httptest.NewUnstartedServer(http.HandlerFunc(s.serve))
	s.Server.Listener.Close()
	s.Server.Listener = ln
	s.Server.Start()
	return s
}

func newServer(accountID string) *Server {
	s := &Server{
		AccountID: accountID,
		nodes:     map[string]*node{},
		clock:     1000,
		quota:     10 << 30,
		failNext:  map[string]int{},
		failCode:  map[string]int{},
		requests:  map[string]int{},
	}
	s.nodes["root"] = &node{Node: Node{ID: "root", NodeType: "root"}}
	return s
}

func (s *Server) tick() int64 { s.clock++; return s.clock }

func md5Hex(data []byte) string {
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:])
}

func (s *Server) newID() string { s.nextID++; return fmt.Sprintf("n%d", s.nextID) }

func (s *Server) newEtag() string { s.nextID++; return fmt.Sprintf("etag-%d", s.nextID) }

// --- server-side helpers (must not hold mu) ---

func (s *Server) childLocked(parentID, name string) *node {
	for _, n := range s.nodes {
		if n.ParentID == parentID && n.Name == name && !n.IsDeleted {
			return n
		}
	}
	return nil
}

func (s *Server) lookupLocked(path string) *node {
	cur := s.nodes["root"]
	for _, seg := range split(path) {
		cur = s.childLocked(cur.ID, seg)
		if cur == nil {
			return nil
		}
	}
	return cur
}

func split(path string) []string {
	return strings.FieldsFunc(path, func(r rune) bool { return r == '/' })
}

// pathOfLocked returns n's full resolved path, leading slash included ("/" for
// the root). Trashed nodes keep their parent chain on the real server, so this
// resolves them too — a trashed node's check-updates row carries the path it
// was trashed from, which is how a client knows what to remove locally.
func (s *Server) pathOfLocked(n *node) string {
	var segs []string
	for cur := n; cur != nil && cur.ID != "root"; cur = s.nodes[cur.ParentID] {
		segs = append(segs, cur.Name)
	}
	var b strings.Builder
	for i := len(segs) - 1; i >= 0; i-- {
		b.WriteString("/")
		b.WriteString(segs[i])
	}
	if b.Len() == 0 {
		return "/"
	}
	return b.String()
}

// withPathLocked is the node as the API would serialize it: the stored fields
// plus the resolved Path. Every handler goes through this, so no response ever
// carries an empty path the way a hand-built Node literal would.
func (s *Server) withPathLocked(n *node) Node {
	out := n.Node
	out.Path = s.pathOfLocked(n)
	if out.PackageKind != "" {
		out.AppURL = AppURLBase + out.ID
	}
	return out
}

// newNodeLocked adds a node under its ParentID, filling PackageID from the
// parent as brick-api does.
func (s *Server) newNodeLocked(n Node) *node {
	n.PackageID = ""
	if p := s.nodes[n.ParentID]; p != nil {
		n.PackageID = p.PackageID
		if p.PackageKind != "" {
			n.PackageID = p.ID
		}
	}
	nn := &node{Node: n, changedAt: s.tick()}
	s.nodes[nn.ID] = nn
	return nn
}

// inPackageLocked reports whether id is a package or inside one: what
// brick-api's skipPackageContents leaves out of a listing, and where it
// refuses writes.
func (s *Server) inPackageLocked(id string) bool {
	n := s.nodes[id]
	return n != nil && (n.PackageKind != "" || n.PackageID != "")
}

// SetPackageKinds replaces the registry GET /package-kinds serves. Its
// version changes whenever the entries do.
func (s *Server) SetPackageKinds(kinds ...PackageKind) {
	s.mu.Lock()
	s.kinds = append([]PackageKind(nil), kinds...)
	s.mu.Unlock()
}

// SetCopyStatus makes every later copy of a package fail with status (0:
// succeed again), as brick-api answers 502 when the package's app can't
// clone it.
func (s *Server) SetCopyStatus(status int) {
	s.mu.Lock()
	s.copyStatus = status
	s.mu.Unlock()
}

// PutPackage creates a package of kind at a slash path (creating parents),
// holding the given assets (name -> content), and returns its node ID.
func (s *Server) PutPackage(path, kind string, assets map[string]string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	parts := split(path)
	parent := s.mkdirAllLocked(strings.Join(parts[:len(parts)-1], "/"))
	pkg := s.newNodeLocked(Node{ID: s.newID(), ParentID: parent.ID, Name: parts[len(parts)-1], NodeType: "folder", PackageKind: kind, UpdatedAt: time.Now()})
	names := make([]string, 0, len(assets))
	for name := range assets {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		data := []byte(assets[name])
		a := s.newNodeLocked(Node{ID: s.newID(), ParentID: pkg.ID, Name: name, NodeType: "file", SizeBytes: int64(len(data)), ContentMD5: md5Hex(data), Etag: s.newEtag(), UpdatedAt: time.Now()})
		a.data = data
	}
	return pkg.ID
}

// Node returns the node with id, trashed or not.
func (s *Server) Node(id string) (Node, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.nodes[id]
	if !ok {
		return Node{}, false
	}
	return s.withPathLocked(n), true
}

// Rename renames the node at path in place, as the webapp would.
func (s *Server) Rename(path, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.lookupLocked(path)
	if n == nil {
		panic("fakestorage.Rename: no node at " + path)
	}
	n.Name = name
	n.changedAt = s.tick()
}

// SetTrashed trashes or restores (in place) the node id and its subtree.
func (s *Server) SetTrashed(id string, trashed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if trashed {
		s.softDeleteLocked(id)
		return
	}
	s.restoreLocked(id)
}

func (s *Server) restoreLocked(id string) {
	t := s.tick()
	var mark func(id string)
	mark = func(id string) {
		n := s.nodes[id]
		n.IsDeleted = false
		n.changedAt = t
		for cid, c := range s.nodes {
			if c.ParentID == id && c.IsDeleted {
				mark(cid)
			}
		}
	}
	mark(id)
}

// isPointerUpload sniffs data as brick-api's pointer-upload guard does: under
// 4 KiB, JSON, declaring type "webbite.package".
func isPointerUpload(data []byte) bool {
	if len(data) >= 4<<10 {
		return false
	}
	var p struct {
		Type string `json:"type"`
	}
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")))
	return len(trimmed) > 0 && trimmed[0] == '{' && json.Unmarshal(trimmed, &p) == nil && p.Type == "webbite.package"
}

func apiError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"code": code, "error": msg})
}

func (s *Server) mkdirAllLocked(path string) *node {
	cur := s.nodes["root"]
	for _, seg := range split(path) {
		next := s.childLocked(cur.ID, seg)
		if next == nil {
			next = &node{Node: Node{ID: s.newID(), ParentID: cur.ID, Name: seg, NodeType: "folder", UpdatedAt: time.Now()}, changedAt: s.tick()}
			s.nodes[next.ID] = next
		}
		cur = next
	}
	return cur
}

// PutFile creates or replaces a file at a slash path (creating parents) and
// returns its node ID.
func (s *Server) PutFile(path string, content string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	parts := split(path)
	parent := s.mkdirAllLocked(strings.Join(parts[:len(parts)-1], "/"))
	n := s.childLocked(parent.ID, parts[len(parts)-1])
	if n == nil {
		n = &node{Node: Node{ID: s.newID(), ParentID: parent.ID, Name: parts[len(parts)-1], NodeType: "file"}}
		s.nodes[n.ID] = n
	}
	n.data = []byte(content)
	n.SizeBytes = int64(len(content))
	n.ContentMD5 = md5Hex(n.data)
	n.Etag = s.newEtag()
	n.UpdatedAt = time.Now()
	n.changedAt = s.tick()
	return n.ID
}

// ClearMD5 drops the stored content-MD5 of the file at path, modelling one
// uploaded before the server recorded hashes (or whose resumable chunks
// arrived out of order) — the case sync must treat as unverifiable rather
// than as proof the content differs.
func (s *Server) ClearMD5(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n := s.lookupLocked(path); n != nil {
		n.ContentMD5 = ""
	}
}

// Mkdir creates a folder (and parents) and returns its ID.
func (s *Server) Mkdir(path string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mkdirAllLocked(path).ID
}

// Move renames/moves the node at from to to (same node ID, like the real API).
func (s *Server) Move(from, to string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.lookupLocked(from)
	if n == nil {
		panic("fakestorage.Move: no node at " + from)
	}
	parts := split(to)
	parent := s.mkdirAllLocked(strings.Join(parts[:len(parts)-1], "/"))
	n.ParentID = parent.ID
	n.Name = parts[len(parts)-1]
	n.changedAt = s.tick()
}

// Trash soft-deletes the node at path (and its subtree), as the webapp would.
func (s *Server) Trash(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n := s.lookupLocked(path); n != nil {
		s.softDeleteLocked(n.ID)
	}
}

// Purge hard-deletes path without recording a change — the case the
// incremental feed can't report and the periodic full reconcile must catch.
func (s *Server) Purge(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.lookupLocked(path)
	if n == nil {
		return
	}
	var drop func(id string)
	drop = func(id string) {
		for cid, c := range s.nodes {
			if c.ParentID == id {
				drop(cid)
			}
		}
		delete(s.nodes, id)
	}
	drop(n.ID)
}

func (s *Server) softDeleteLocked(id string) {
	t := s.tick()
	var mark func(id string)
	mark = func(id string) {
		n := s.nodes[id]
		n.IsDeleted = true
		n.changedAt = t
		for cid, c := range s.nodes {
			if c.ParentID == id && !c.IsDeleted {
				mark(cid)
			}
		}
	}
	mark(id)
}

// Read returns the content of the live file at path.
func (s *Server) Read(path string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.lookupLocked(path)
	if n == nil || n.NodeType != "file" {
		return "", false
	}
	return string(n.data), true
}

// Data returns the content of the file node id.
func (s *Server) Data(id string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.nodes[id]
	if !ok {
		return nil, false
	}
	return n.data, true
}

// Exists reports whether a live node exists at path.
func (s *Server) Exists(path string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lookupLocked(path) != nil
}

// ID returns the node ID at path ("" if none).
func (s *Server) ID(path string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n := s.lookupLocked(path); n != nil {
		return n.ID
	}
	return ""
}

// Paths lists every live node as "path" (folders suffixed with "/"), sorted.
func (s *Server) Paths() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	var walk func(id, prefix string)
	walk = func(id, prefix string) {
		for _, n := range s.nodes {
			if n.ParentID != id || n.IsDeleted || n.ID == "root" {
				continue
			}
			p := prefix + n.Name
			if n.PackageKind != "" {
				// One item: its contents belong to its app.
				out = append(out, p+" [package]")
			} else if n.NodeType == "folder" {
				out = append(out, p+"/")
				walk(n.ID, p+"/")
			} else {
				out = append(out, p)
			}
		}
	}
	walk("root", "")
	sort.Strings(out)
	return out
}

// FailNext makes the next n requests whose "METHOD path-suffix" starts with
// key fail with 500 (e.g. "GET /files/", "POST /files").
func (s *Server) FailNext(key string, n int) {
	s.FailNextWith(key, n, http.StatusInternalServerError)
}

// FailNextWith is FailNext answering with status code instead of 500.
func (s *Server) FailNextWith(key string, n, code int) {
	s.mu.Lock()
	s.failNext[key] = n
	s.failCode[key] = code
	s.mu.Unlock()
}

// Requests returns how many requests matched "METHOD path-suffix-prefix".
func (s *Server) Requests(prefix string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	total := 0
	for k, v := range s.requests {
		if strings.HasPrefix(k, prefix) {
			total += v
		}
	}
	return total
}

// TakeWrites returns the writes logged since the last call, and clears them:
// "METHOD /path" for each request that changes something, followed by its
// JSON body, if it had one ("PATCH /nodes/n3 {\"name\":\"B\"}").
func (s *Server) TakeWrites() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	w := s.writes
	s.writes = nil
	return w
}

// ResetRequests clears the request counters.
func (s *Server) ResetRequests() {
	s.mu.Lock()
	s.requests = map[string]int{}
	s.mu.Unlock()
}

// --- HTTP ---

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	if s.Authorize != nil && !s.Authorize(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	base := "/v1/accounts/" + s.AccountID
	if !strings.HasPrefix(r.URL.Path, base) {
		http.NotFound(w, r)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, base)
	key := r.Method + " " + rest

	if r.Method != "GET" && r.Method != "HEAD" {
		entry := key
		if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			var compact bytes.Buffer
			if json.Compact(&compact, body) == nil {
				entry += " " + compact.String()
			}
		}
		s.mu.Lock()
		s.writes = append(s.writes, entry)
		s.mu.Unlock()
	}

	s.mu.Lock()
	s.requests[key]++
	for k, n := range s.failNext {
		if n > 0 && strings.HasPrefix(key, k) {
			s.failNext[k] = n - 1
			code := cmp.Or(s.failCode[k], http.StatusInternalServerError)
			s.mu.Unlock()
			http.Error(w, "injected failure", code)
			return
		}
	}
	s.mu.Unlock()

	switch {
	case r.Method == "GET" && rest == "/resolve":
		s.mu.Lock()
		n := s.lookupLocked(r.URL.Query().Get("path"))
		var out Node
		if n != nil {
			out = s.withPathLocked(n)
		}
		s.mu.Unlock()
		if n == nil {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, 200, out)

	case r.Method == "GET" && rest == "/quota":
		s.mu.Lock()
		var used int64
		for _, n := range s.nodes {
			if !n.IsDeleted {
				used += n.SizeBytes
			}
		}
		q := s.quota
		s.mu.Unlock()
		writeJSON(w, 200, map[string]any{"quotaBytes": q, "usedBytes": used, "remainingBytes": q - used, "callingUser": map[string]any{"usedBytes": used}})

	case r.Method == "GET" && rest == "/check-updates":
		s.checkUpdates(w, r)

	case r.Method == "GET" && rest == "/package-kinds":
		s.mu.Lock()
		kinds := append([]PackageKind{}, s.kinds...)
		s.mu.Unlock()
		b, _ := json.Marshal(kinds)
		writeJSON(w, 200, map[string]any{"version": md5Hex(b), "data": kinds})

	case r.Method == "GET" && strings.HasPrefix(rest, "/nodes/") && strings.HasSuffix(rest, "/children"):
		id := strings.TrimSuffix(strings.TrimPrefix(rest, "/nodes/"), "/children")
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		if limit <= 0 {
			limit = 200
		}
		skipPkg, _ := strconv.ParseBool(r.URL.Query().Get("skipPackageContents"))
		s.mu.Lock()
		var kids []Node
		if !skipPkg || !s.inPackageLocked(id) {
			for _, n := range s.nodes {
				if n.ParentID == id && !n.IsDeleted && n.ID != "root" {
					kids = append(kids, s.withPathLocked(n))
				}
			}
		}
		s.mu.Unlock()
		sort.Slice(kids, func(i, j int) bool { return kids[i].Name < kids[j].Name })
		total := len(kids)
		if offset > len(kids) {
			offset = len(kids)
		}
		kids = kids[offset:]
		if len(kids) > limit {
			kids = kids[:limit]
		}
		if kids == nil {
			kids = []Node{}
		}
		writeJSON(w, 200, map[string]any{"data": kids, "count": total})

	case r.Method == "GET" && strings.HasPrefix(rest, "/nodes/"):
		id := strings.TrimPrefix(rest, "/nodes/")
		s.mu.Lock()
		n, ok := s.nodes[id]
		var out Node
		if ok {
			out = s.withPathLocked(n)
		}
		s.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, 200, out)

	case r.Method == "POST" && rest == "/nodes":
		var body struct{ ParentID, Name string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		s.mu.Lock()
		if s.inPackageLocked(body.ParentID) {
			s.mu.Unlock()
			apiError(w, 403, "PACKAGE_CONTENTS_READ_ONLY", "package contents are read-only")
			return
		}
		if s.childLocked(body.ParentID, body.Name) != nil {
			s.mu.Unlock()
			writeJSON(w, 409, map[string]string{"error": "conflict"})
			return
		}
		n := s.newNodeLocked(Node{ID: s.newID(), ParentID: body.ParentID, Name: body.Name, NodeType: "folder", UpdatedAt: time.Now()})
		out := s.withPathLocked(n)
		s.mu.Unlock()
		writeJSON(w, 201, out)

	case r.Method == "PATCH" && strings.HasPrefix(rest, "/nodes/"):
		s.updateNode(w, r, strings.TrimPrefix(rest, "/nodes/"))

	case r.Method == "POST" && strings.HasPrefix(rest, "/nodes/") && strings.HasSuffix(rest, "/restore"):
		s.restoreNode(w, r, strings.TrimSuffix(strings.TrimPrefix(rest, "/nodes/"), "/restore"))

	case r.Method == "POST" && strings.HasPrefix(rest, "/nodes/") && strings.HasSuffix(rest, "/copy"):
		s.copyNode(w, r, strings.TrimSuffix(strings.TrimPrefix(rest, "/nodes/"), "/copy"))

	case r.Method == "DELETE" && strings.HasPrefix(rest, "/nodes/"):
		id := strings.TrimPrefix(rest, "/nodes/")
		s.mu.Lock()
		n, ok := s.nodes[id]
		if !ok || n.IsDeleted {
			s.mu.Unlock()
			http.NotFound(w, r)
			return
		}
		if n.PackageID != "" {
			s.mu.Unlock()
			apiError(w, 403, "PACKAGE_CONTENTS_READ_ONLY", "package contents are read-only")
			return
		}
		s.softDeleteLocked(id)
		s.mu.Unlock()
		w.WriteHeader(204)

	case r.Method == "POST" && rest == "/files":
		data, _ := io.ReadAll(r.Body)
		parentID, name := r.Header.Get("X-Parent-ID"), r.Header.Get("X-Filename")
		if isPointerUpload(data) {
			apiError(w, 400, "PACKAGE_POINTER_UPLOAD", "a package's pointer file can't be uploaded")
			return
		}
		s.mu.Lock()
		if _, ok := s.nodes[parentID]; !ok {
			s.mu.Unlock()
			http.Error(w, "parent not found", 404)
			return
		}
		if s.inPackageLocked(parentID) {
			s.mu.Unlock()
			apiError(w, 403, "PACKAGE_CONTENTS_READ_ONLY", "package contents are read-only")
			return
		}
		n := s.newNodeLocked(Node{ID: s.newID(), ParentID: parentID, Name: name, NodeType: "file", SizeBytes: int64(len(data)), ContentMD5: md5Hex(data), Etag: s.newEtag(), UpdatedAt: time.Now()})
		n.data = data
		out := s.withPathLocked(n)
		s.mu.Unlock()
		writeJSON(w, 201, map[string]any{"node": out})

	case strings.HasPrefix(rest, "/files/"):
		id := strings.TrimPrefix(rest, "/files/")
		if r.Method == "GET" && s.OnDownload != nil {
			s.OnDownload(id)
		}
		s.mu.Lock()
		n, ok := s.nodes[id]
		if !ok || n.IsDeleted || n.NodeType != "file" {
			s.mu.Unlock()
			http.NotFound(w, r)
			return
		}
		switch r.Method {
		case "GET":
			data, etag := n.data, n.Etag
			s.mu.Unlock()
			// ServeContent answers Range/If-Range, as the real API does.
			w.Header().Set("ETag", `"`+etag+`"`)
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
		case "PUT":
			readOnly := n.PackageID != ""
			s.mu.Unlock()
			data, _ := io.ReadAll(r.Body)
			if isPointerUpload(data) {
				apiError(w, 400, "PACKAGE_POINTER_UPLOAD", "a package's pointer file can't be uploaded")
				return
			}
			if readOnly {
				apiError(w, 403, "PACKAGE_CONTENTS_READ_ONLY", "package contents are read-only")
				return
			}
			s.mu.Lock()
			n.data = data
			n.SizeBytes = int64(len(data))
			n.ContentMD5 = md5Hex(data)
			n.Etag = s.newEtag()
			n.changedAt = s.tick()
			out := s.withPathLocked(n)
			s.mu.Unlock()
			writeJSON(w, 200, map[string]any{"node": out})
		default:
			s.mu.Unlock()
			w.WriteHeader(405)
		}

	case r.Method == "DELETE" && strings.HasPrefix(rest, "/clients/"):
		w.WriteHeader(204)

	default:
		http.NotFound(w, r)
	}
}

// checkUpdates serves nodes changed at or after ?since, ordered by
// (changedAt, ID) like brick-api's keyset pagination, each row carrying its
// resolved path. serverTime is clock+1, so a returned change is never reported
// again once its serverTime is adopted as the cursor.
//
// Pages hold ?limit rows (further capped by PageLimit, which tests set to
// force pagination). Soft-deleted rows are included — their changedAt is
// bumped on deletion, cascading to descendants, exactly as the real server's
// SoftDeleteNode does — so a client can propagate a trashing. Hard deletes
// (Purge) leave no row and so are invisible here, which is what the periodic
// full walk exists to catch.
func (s *Server) checkUpdates(w http.ResponseWriter, r *http.Request) {
	since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	offset, _ := strconv.Atoi(r.URL.Query().Get("cursor"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 500
	}

	s.mu.Lock()
	var changed []*node
	for _, n := range s.nodes {
		// A package's own row is reported; its contents never are.
		if n.changedAt >= since && n.ID != "root" && n.PackageID == "" {
			changed = append(changed, n)
		}
	}
	sort.Slice(changed, func(i, j int) bool {
		if changed[i].changedAt != changed[j].changedAt {
			return changed[i].changedAt < changed[j].changedAt
		}
		return changed[i].ID < changed[j].ID
	})
	if s.PageLimit > 0 && limit > s.PageLimit {
		limit = s.PageLimit
	}
	if offset > len(changed) {
		offset = len(changed)
	}
	rows := changed[offset:]
	next := ""
	if len(rows) > limit {
		rows = rows[:limit]
		next = strconv.Itoa(offset + limit)
	}
	page := make([]Node, 0, len(rows))
	for _, n := range rows {
		page = append(page, s.withPathLocked(n))
	}
	serverTime := s.clock + 1
	s.mu.Unlock()

	writeJSON(w, 200, map[string]any{"data": page, "count": len(page), "serverTime": serverTime, "nextCursor": next})
}

// updateNode is PATCH /nodes/{id}: rename and/or move, 409 when the name is
// taken in the destination, 403 for a package's contents.
func (s *Server) updateNode(w http.ResponseWriter, r *http.Request, id string) {
	var body struct {
		Name     *string `json:"name"`
		ParentID *string `json:"parentId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.nodes[id]
	if !ok || n.IsDeleted {
		http.NotFound(w, r)
		return
	}
	name, parent := n.Name, n.ParentID
	if body.Name != nil {
		name = *body.Name
	}
	if body.ParentID != nil {
		parent = *body.ParentID
	}
	if n.PackageID != "" || s.inPackageLocked(parent) {
		apiError(w, 403, "PACKAGE_CONTENTS_READ_ONLY", "package contents are read-only")
		return
	}
	if name == "" || strings.ContainsAny(name, "/\x00") {
		apiError(w, 400, "INVALID_NAME", "invalid name")
		return
	}
	if _, ok := s.nodes[parent]; !ok {
		http.NotFound(w, r)
		return
	}
	if c := s.childLocked(parent, name); c != nil && c.ID != n.ID {
		writeJSON(w, 409, map[string]string{"error": "conflict"})
		return
	}
	n.Name, n.ParentID = name, parent
	n.changedAt = s.tick()
	writeJSON(w, 200, s.withPathLocked(n))
}

// restoreNode is POST /nodes/{id}/restore: out of the trash, with its
// subtree, into body.parentId (the root when absent).
func (s *Server) restoreNode(w http.ResponseWriter, r *http.Request, id string) {
	var body struct {
		ParentID string `json:"parentId"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.nodes[id]
	if !ok || !n.IsDeleted {
		http.NotFound(w, r)
		return
	}
	parent := cmp.Or(body.ParentID, "root")
	if s.childLocked(parent, n.Name) != nil {
		writeJSON(w, 409, map[string]string{"error": "conflict"})
		return
	}
	n.ParentID = parent
	s.restoreLocked(id)
	writeJSON(w, 200, s.withPathLocked(n))
}

// copyNode is POST /nodes/{id}/copy: the node (and, for a folder or package,
// its subtree) into body.parentId as body.name. A package's copy clones its
// contents, unless CopyStatus makes it fail as its app would.
func (s *Server) copyNode(w http.ResponseWriter, r *http.Request, id string) {
	var body struct {
		ParentID string `json:"parentId"`
		Name     string `json:"name"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.mu.Lock()
	defer s.mu.Unlock()
	src, ok := s.nodes[id]
	if !ok || src.IsDeleted {
		http.NotFound(w, r)
		return
	}
	if src.PackageKind != "" && s.copyStatus != 0 {
		apiError(w, s.copyStatus, "PACKAGE_CLONE_FAILED", "the package's app could not clone it")
		return
	}
	if s.inPackageLocked(body.ParentID) {
		apiError(w, 403, "PACKAGE_CONTENTS_READ_ONLY", "package contents are read-only")
		return
	}
	name := cmp.Or(body.Name, src.Name)
	if s.childLocked(body.ParentID, name) != nil {
		writeJSON(w, 409, map[string]string{"error": "conflict"})
		return
	}
	var clone func(src *node, parentID, name string) *node
	clone = func(src *node, parentID, name string) *node {
		c := src.Node
		c.ID, c.ParentID, c.Name, c.UpdatedAt = s.newID(), parentID, name, time.Now()
		if c.NodeType == "file" {
			c.Etag = s.newEtag()
		}
		cn := s.newNodeLocked(c)
		cn.data = append([]byte(nil), src.data...)
		var kids []*node
		for _, k := range s.nodes {
			if k.ParentID == src.ID && !k.IsDeleted {
				kids = append(kids, k)
			}
		}
		sort.Slice(kids, func(i, j int) bool { return kids[i].Name < kids[j].Name })
		for _, k := range kids {
			clone(k, cn.ID, k.Name)
		}
		return cn
	}
	writeJSON(w, 201, s.withPathLocked(clone(src, body.ParentID, name)))
}
