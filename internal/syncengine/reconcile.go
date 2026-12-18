package syncengine

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/webbite-io/brick-wails/internal/auth"
	"github.com/webbite-io/brick-wails/internal/storage"
)

// TmpSuffix marks in-progress downloads; the tree walk and watcher skip them
// (see isIgnoredName).
const TmpSuffix = storage.TmpSuffix

// Ported 1:1 from brick-cli sync.go @ f3ef7bd: buildRemoteTree … recordUpload.

func (e *Engine) buildRemoteTree(ctx context.Context) (files, folders map[string]storage.Node, folderID map[string]string, err error) {
	files = map[string]storage.Node{}
	folders = map[string]storage.Node{}
	folderID = map[string]string{"": e.rootID}

	type item struct{ id, rel string }
	// Packages are named only once the walk is done (see namePackages): the
	// registry may need fetching first for a kind it doesn't list yet, and a
	// pointer's name must not take one a real file or folder has.
	var packages []walkedPackage
	queue := []item{{e.rootID, ""}}
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		cur := queue[0]
		queue = queue[1:]
		children, listErr := e.sc.ListChildren(ctx, cur.id)
		if listErr != nil {
			return nil, nil, nil, listErr
		}
		for _, ch := range children {
			if ch.IsDeleted || isIgnoredName(ch.Name) {
				continue
			}
			rel := ch.Name
			if cur.rel != "" {
				rel = cur.rel + "/" + ch.Name
			}
			if ch.IsPackage() {
				// One item, never walked into: its contents belong to its app.
				packages = append(packages, walkedPackage{parentRel: cur.rel, node: ch})
				continue
			}
			switch ch.NodeType {
			case "folder":
				folders[rel] = ch
				folderID[rel] = ch.ID
				queue = append(queue, item{ch.ID, rel})
			case "file":
				files[rel] = ch
			}
		}
	}
	e.namePackages(ctx, packages, files, folders)
	return files, folders, folderID, nil
}

// buildRemoteIDIndex returns the ID -> rel path index applyRemoteDelta needs,
// covering both files and folders. Rebuilt from scratch alongside every full
// buildRemoteTree walk.
func buildRemoteIDIndex(files, folders map[string]storage.Node) map[string]string {
	idx := make(map[string]string, len(files)+len(folders))
	for rel, n := range files {
		idx[n.ID] = rel
	}
	for rel, n := range folders {
		idx[n.ID] = rel
	}
	return idx
}

// applyRemoteDelta patches the cached remote tree in place from a batch of
// changed nodes CheckUpdatesDelta returned, in place of a full recursive
// ListChildren walk of every folder just to rediscover the handful of nodes the
// server already named. nodes is one CheckUpdatesDelta call's worth; a backlog
// too big for that is handled by falling back to a real walk instead of calling
// this, not by calling it repeatedly.
//
// A node with IsDeleted true is a trash (a soft delete, or a purge of something
// already trashed). The server bumps updated_at on every descendant of a
// trashed folder as well as the folder itself, so each one arrives here as its
// own row — no manual subtree cascade is needed, unlike pruneRemoteSubtree,
// which needs one because a trash this client performs is never reported back
// to it in time.
//
// A live node whose path differs from the rel it was cached under has moved or
// been renamed. For a folder that also has to carry its already-cached
// descendants along (rewriteRemotePrefix), because a move bumps only the moved
// row's own timestamp: the server's repointSubtree rewrites each descendant's
// ancestor chain without touching its updated_at, so the feed never mentions
// them even though all of their resolved paths just changed.
//
// Returns the rel path of every file-type node the delta touched — the new path
// for a live file, the path it left for a trashed one — which is what the file
// pass needs to know to react. Folders need no such list: the folder passes scan
// the whole, now up-to-date, folder maps unconditionally.
//
// Caller must hold e.mu.
func (e *Engine) applyRemoteDelta(nodes []storage.Node) (affectedFiles []string) {
	for _, n := range nodes {
		rel := strings.Trim(n.Path, "/")
		oldRel, hadOld := e.remoteTreeIDToRel[n.ID]

		if !n.IsDeleted && isIgnoredPath(rel) {
			// Created in, or moved/renamed into, an ignored path: from here on
			// it doesn't exist as far as sync is concerned. A move reports only
			// the moved row, so drop a moved folder's cached descendants too.
			if hadOld {
				prefix := oldRel + "/"
				for k, f := range e.remoteTreeFiles {
					if k == oldRel || strings.HasPrefix(k, prefix) {
						delete(e.remoteTreeFiles, k)
						delete(e.remoteTreeIDToRel, f.ID)
						affectedFiles = append(affectedFiles, k)
					}
				}
				for k, f := range e.remoteTreeFolders {
					if k == oldRel || strings.HasPrefix(k, prefix) {
						delete(e.remoteTreeFolders, k)
						delete(e.remoteTreeFolderID, k)
						delete(e.remoteTreeIDToRel, f.ID)
					}
				}
			}
			continue
		}

		if n.IsDeleted {
			removedRel := rel
			if hadOld {
				removedRel = oldRel
				delete(e.remoteTreeFiles, oldRel)
				delete(e.remoteTreeFolders, oldRel)
				delete(e.remoteTreeFolderID, oldRel)
				delete(e.remoteTreeIDToRel, n.ID)
			} else if rel != "" {
				// Never cached under any rel (it arrived and left inside one
				// delta, or predates this cache) — still delete at the
				// reported path, in case it sits there under a stale
				// assumption.
				delete(e.remoteTreeFiles, rel)
				delete(e.remoteTreeFolders, rel)
				delete(e.remoteTreeFolderID, rel)
			}
			if (n.NodeType == "file" || n.IsPackage()) && removedRel != "" {
				affectedFiles = append(affectedFiles, removedRel)
			}
			continue
		}

		if rel == "" {
			// A live node with no readable path shouldn't happen; skip it
			// rather than mis-file the whole subtree at the root.
			continue
		}
		if n.IsPackage() {
			// A package is cached as its pointer file, a virtual file entry;
			// a rename or move is then a file move, mirrored locally by
			// applyRemoteFileMoves.
			pkg, vrel := e.packageEntry(parentOf(rel), n, oldRel, func(vrel string) bool {
				if f, ok := e.remoteTreeFiles[vrel]; ok && f.ID != n.ID {
					return true
				}
				_, isFolder := e.remoteTreeFolders[vrel]
				return isFolder
			})
			if hadOld && oldRel != vrel {
				delete(e.remoteTreeFiles, oldRel)
				affectedFiles = append(affectedFiles, oldRel)
			}
			e.remoteTreeFiles[vrel] = pkg
			e.remoteTreeIDToRel[n.ID] = vrel
			affectedFiles = append(affectedFiles, vrel)
			continue
		}
		switch n.NodeType {
		case "folder":
			if hadOld && oldRel != rel {
				e.rewriteRemotePrefix(oldRel, rel)
				delete(e.remoteTreeFolders, oldRel)
				delete(e.remoteTreeFolderID, oldRel)
				if isExcludedPath(oldRel, e.excludeDirs) != isExcludedPath(rel, e.excludeDirs) {
					// Moved into or out of an excluded folder: pass 0 never
					// mirrors that locally (see applyRemoteFolderMoves), so
					// the file pass must visit every file under both paths —
					// to remove the local copies left at the old one, or to
					// download the ones that just became synced at the new.
					prefix := rel + "/"
					for k := range e.remoteTreeFiles {
						if strings.HasPrefix(k, prefix) {
							affectedFiles = append(affectedFiles, k, oldRel+"/"+strings.TrimPrefix(k, prefix))
						}
					}
				}
			}
			e.remoteTreeFolders[rel] = n
			e.remoteTreeFolderID[rel] = n.ID
			e.remoteTreeIDToRel[n.ID] = rel
		case "file":
			if hadOld && oldRel != rel {
				delete(e.remoteTreeFiles, oldRel)
				// Pass 0 (applyRemoteFileMoves) may already have mirrored this
				// move locally and migrated its index entry — but not always
				// (no local copy to move, or the destination was occupied).
				// Report the old rel too, so the file pass gets a chance to
				// clear up whatever was left behind at it either way.
				affectedFiles = append(affectedFiles, oldRel)
			}
			e.remoteTreeFiles[rel] = n
			e.remoteTreeIDToRel[n.ID] = rel
			affectedFiles = append(affectedFiles, rel)
		}
	}
	return affectedFiles
}

// rewriteRemotePrefix re-keys every cached remote entry under oldRel's subtree
// to sit under newRel instead — the remote-cache counterpart of rewritePrefix,
// and the step a folder move needs because the change feed reports only the
// moved folder's own row (see applyRemoteDelta). The folder's own entry is the
// caller's to handle.
//
// Caller must hold e.mu.
func (e *Engine) rewriteRemotePrefix(oldRel, newRel string) {
	oldPrefix, newPrefix := oldRel+"/", newRel+"/"
	// Re-keying while ranging is safe here: a rewritten key always starts with
	// newPrefix, and a folder can never be moved inside its own subtree (the
	// server rejects that), so a key this loop inserts can never match
	// oldPrefix and be rewritten twice.
	for k, n := range e.remoteTreeFolders {
		if !strings.HasPrefix(k, oldPrefix) {
			continue
		}
		nk := newPrefix + strings.TrimPrefix(k, oldPrefix)
		delete(e.remoteTreeFolders, k)
		e.remoteTreeFolders[nk] = n
		if id, ok := e.remoteTreeFolderID[k]; ok {
			delete(e.remoteTreeFolderID, k)
			e.remoteTreeFolderID[nk] = id
		}
		e.remoteTreeIDToRel[n.ID] = nk
	}
	for k, n := range e.remoteTreeFiles {
		if !strings.HasPrefix(k, oldPrefix) {
			continue
		}
		nk := newPrefix + strings.TrimPrefix(k, oldPrefix)
		delete(e.remoteTreeFiles, k)
		e.remoteTreeFiles[nk] = n
		e.remoteTreeIDToRel[n.ID] = nk
	}
}

// remoteTree is one pass's view of the remote side: buildRemoteTree's three
// maps, however this pass came by them.
type remoteTree struct {
	files    map[string]storage.Node
	folders  map[string]storage.Node
	folderID map[string]string
	// incremental is true when this pass knows the complete set of remote files
	// that changed — nothing changed at all, or a whole delta was patched in —
	// rather than having just rebuilt the tree from a walk. Then affected below
	// is that set.
	incremental bool
	affected    []string
}

// fetchRemoteTree returns the remote tree for one reconcile pass without
// walking it where it can be avoided. A cheap CheckUpdates probe against
// remoteTreeAsOf settles which of three things happens: nothing changed and the
// cache is handed back as-is; something changed but it fits CheckUpdatesDelta's
// page budget, so those nodes are patched straight into the cache
// (applyRemoteDelta); or the backlog is too big to patch safely (or the probe
// failed outright), and only then is a real recursive ListChildren walk of every
// folder paid for. See the remoteTree* fields for why carrying the cache across
// passes is safe, and reconcileAll's forceFullRemoteWalk for the one case that
// must bypass all of this.
//
// Caller must hold e.mu.
func (e *Engine) fetchRemoteTree(ctx context.Context, forceFullRemoteWalk bool) (remoteTree, error) {
	var walkSeed int64
	haveSeed := false
	// A changed package-kind registry can rename pointers (a kind's
	// extension), so it takes a walk to name every package afresh;
	// applyRemoteFileMoves then renames the pointers locally, and nothing is
	// sent to Brick.
	kindsChanged, kindsErr := e.kinds.RefreshIfStale(ctx)
	if kindsErr != nil {
		e.logf("%v", kindsErr)
	}
	if !forceFullRemoteWalk && !kindsChanged && e.remoteTreeAsOf > 0 {
		deltaNodes, serverTime, tooMany, checkErr := e.sc.CheckUpdatesDelta(ctx, e.remoteTreeAsOf)
		if checkErr == nil && !tooMany {
			unknownKindsChanged, err := e.kinds.EnsureKnown(ctx, packageKindsIn(deltaNodes))
			if err != nil {
				e.logf("%v", err)
			}
			if !unknownKindsChanged {
				affected := e.applyRemoteDelta(deltaNodes)
				e.remoteTreeAsOf = serverTime
				return remoteTree{e.remoteTreeFiles, e.remoteTreeFolders, e.remoteTreeFolderID, true, affected}, nil
			}
			// The delta met a kind the registry didn't list, and the
			// registry changed: walk, as above.
		}
		if checkErr == nil {
			// Too big a backlog to patch safely -> a real walk is needed
			// below, but this probe's serverTime still seeds the refreshed
			// cache, sparing a second request just to ask the same question
			// again.
			walkSeed, haveSeed = serverTime, true
		}
		// A failed probe falls through to a real walk too: the cache can't be
		// trusted without being able to ask whether it's still valid.
	}
	if !haveSeed {
		if serverTime, stErr := e.sc.ServerNow(ctx); stErr == nil {
			walkSeed, haveSeed = serverTime, true
		}
	}

	files, folders, folderID, err := e.buildRemoteTree(ctx)
	if err != nil {
		return remoteTree{}, err
	}
	e.remoteTreeFiles, e.remoteTreeFolders, e.remoteTreeFolderID = files, folders, folderID
	e.remoteTreeIDToRel = buildRemoteIDIndex(files, folders)
	if haveSeed {
		e.remoteTreeAsOf = walkSeed
	} else {
		// Couldn't establish a safe "as of" timestamp for this walk (the
		// ServerNow probe failed too) -> don't cache it, so the next
		// reconcile pays for a fresh walk rather than trusting an unstamped
		// snapshot.
		e.remoteTreeAsOf = 0
	}
	return remoteTree{files: files, folders: folders, folderID: folderID}, nil
}

func (e *Engine) buildLocalTree() (files map[string]int64, dirs map[string]bool, err error) {
	files = map[string]int64{}
	dirs = map[string]bool{}
	err = filepath.WalkDir(e.folder, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == e.folder {
			return nil
		}
		if isIgnoredName(d.Name()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel := filepath.ToSlash(mustRel(e.folder, path))
		if d.IsDir() {
			dirs[rel] = true
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return infoErr
		}
		files[rel] = info.Size()
		return nil
	})
	return files, dirs, err
}

// localScope is what a pass knows about the local side of the folder.
type localScope struct {
	// changed are the rel paths the filesystem watcher named since the last
	// pass — patched into the cached local tree in place of a full walk.
	changed []string
	// unknown says something touched the folder that the watcher could not
	// name, so changed cannot be treated as the complete set and the folder
	// has to be walked.
	unknown bool
}

// localTree is one pass's view of the local folder.
type localTree struct {
	files map[string]int64
	dirs  map[string]bool
	// incremental is true when files/dirs came from patching the cache for
	// known paths rather than from a walk — i.e. when affected below is the
	// complete set of local files that could have changed this round.
	incremental bool
	affected    []string
}

// fetchLocalTree returns the local folder for one reconcile pass, patching the
// cached tree for just the paths the watcher named instead of re-stat'ing every
// file in the folder — the local counterpart of fetchRemoteTree. It falls back
// to a full buildLocalTree walk whenever the cache cannot be trusted: the first
// time it is ever called, when the caller reports a change it could not locate,
// when no watcher is feeding notifyPath at all, or on ForceReconcile's periodic
// backstop pass.
//
// Caller must hold e.mu.
func (e *Engine) fetchLocalTree(scope localScope, forceFullWalk bool) (localTree, error) {
	if !forceFullWalk && !scope.unknown && e.localTreeValid && e.watching.Load() {
		affected := e.applyLocalChanges(scope.changed)
		return localTree{e.localTreeFiles, e.localTreeDirs, true, affected}, nil
	}
	files, dirs, err := e.buildLocalTree()
	if err != nil {
		return localTree{}, err
	}
	e.localTreeFiles, e.localTreeDirs, e.localTreeValid = files, dirs, true
	return localTree{files, dirs, false, nil}, nil
}

// applyLocalChanges patches the cached local tree for exactly the rel paths the
// watcher named, and returns the file rels the file pass has to look at as a
// result. That is more than the paths themselves:
//
//   - a directory that just appeared expands to a walk of that subtree alone,
//     because fsnotify reports one Create for a directory moved or copied in
//     from elsewhere, never one per file already inside it;
//   - a directory that is gone expands to every file this engine last knew to
//     live under it, read from the cache and the sync index rather than the
//     disk, since there is no disk copy left to walk.
//
// Caller must hold e.mu.
func (e *Engine) applyLocalChanges(changedPaths []string) []string {
	seen := map[string]bool{}
	var affected []string
	add := func(rel string) {
		if !seen[rel] {
			seen[rel] = true
			affected = append(affected, rel)
		}
	}

	for _, rel := range changedPaths {
		if rel == "" || rel == "." || isIgnoredPath(rel) {
			continue
		}
		abs := filepath.Join(e.folder, filepath.FromSlash(rel))
		info, err := os.Lstat(abs)
		if err != nil {
			if e.localTreeDirs[rel] {
				prefix := rel + "/"
				delete(e.localTreeDirs, rel)
				for k := range e.localTreeDirs {
					if strings.HasPrefix(k, prefix) {
						delete(e.localTreeDirs, k)
					}
				}
				for k := range e.localTreeFiles {
					if k == rel || strings.HasPrefix(k, prefix) {
						delete(e.localTreeFiles, k)
						add(k)
					}
				}
				// The index can know descendants the cache doesn't (a file only
				// ever seen by a walk, never by a patch) — sweep it too, so a
				// stale entry doesn't outlive the folder it described.
				for k := range e.state.Entries {
					if k == rel || strings.HasPrefix(k, prefix) {
						add(k)
					}
				}
				continue
			}
			delete(e.localTreeFiles, rel)
			add(rel)
			continue
		}
		if info.IsDir() {
			// Drop any stale file entry at this exact rel: a file replaced by a
			// directory of the same name must not appear as both.
			delete(e.localTreeFiles, rel)
			e.localTreeDirs[rel] = true
			_ = filepath.WalkDir(abs, func(p string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					return walkErr
				}
				if p == abs {
					return nil
				}
				if isIgnoredName(d.Name()) {
					if d.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
				childRel := filepath.ToSlash(mustRel(e.folder, p))
				if d.IsDir() {
					e.localTreeDirs[childRel] = true
					return nil
				}
				childInfo, infoErr := d.Info()
				if infoErr != nil {
					return infoErr
				}
				e.localTreeFiles[childRel] = childInfo.Size()
				add(childRel)
				return nil
			})
			continue
		}
		// Symmetric to the directory case: a directory replaced by a file of
		// the same name.
		delete(e.localTreeDirs, rel)
		e.localTreeFiles[rel] = info.Size()
		add(rel)
	}
	return affected
}

// applyRemoteFolderMoves mirrors server-side folder moves/renames (same node
// ID, new path) with one local os.Rename, shallowest first, re-pointing any
// nested pending move at wherever its ancestor's rename carried it.
func (e *Engine) applyRemoteFolderMoves(remoteFolders map[string]storage.Node, localDirs map[string]bool, localFiles map[string]int64) {
	oldRelByID := map[string]string{}
	for rel, id := range e.state.FolderIDs {
		oldRelByID[id] = rel
	}

	type move struct{ oldRel, newRel string }
	var moves []move
	for newRel, node := range remoteFolders {
		if oldRel, ok := oldRelByID[node.ID]; ok && oldRel != newRel {
			moves = append(moves, move{oldRel, newRel})
		}
	}
	sort.Slice(moves, func(i, j int) bool {
		return strings.Count(moves[i].newRel, "/") < strings.Count(moves[j].newRel, "/")
	})

	for i := range moves {
		m := moves[i]
		if m.oldRel == m.newRel {
			continue
		}
		if isExcludedPath(m.oldRel, e.excludeDirs) || isExcludedPath(m.newRel, e.excludeDirs) {
			// Into an excluded folder: it's no longer synced, so let the
			// normal passes treat the old path as deleted on the server
			// rather than carry a local copy into a folder sync ignores. Out
			// of one: there's no synced local copy to carry; the normal
			// passes download it at the new path.
			continue
		}
		if !localDirs[m.oldRel] || localDirs[m.newRel] {
			continue
		}
		oldAbs := filepath.Join(e.folder, filepath.FromSlash(m.oldRel))
		newAbs := filepath.Join(e.folder, filepath.FromSlash(m.newRel))
		if err := os.MkdirAll(filepath.Dir(newAbs), 0o755); err != nil {
			e.logf("move folder %s -> %s: %v", m.oldRel, m.newRel, err)
			continue
		}
		if err := os.Rename(oldAbs, newAbs); err != nil {
			e.logf("move folder %s -> %s: %v", m.oldRel, m.newRel, err)
			continue
		}
		e.rewritePrefix(m.oldRel, m.newRel, localDirs, localFiles)
		oldPrefix := m.oldRel + "/"
		for j := i + 1; j < len(moves); j++ {
			if moves[j].oldRel == m.oldRel || strings.HasPrefix(moves[j].oldRel, oldPrefix) {
				moves[j].oldRel = m.newRel + moves[j].oldRel[len(m.oldRel):]
			}
		}
		e.moved.Add(1)
		e.logf(syncLogPrefix+"Moved %s to %s", m.oldRel, m.newRel)
		e.publishActivity("move-folder", m.newRel)
	}
}

// applyRemoteFileMoves mirrors server-side file moves with a local rename.
func (e *Engine) applyRemoteFileMoves(remoteFiles map[string]storage.Node, localFiles map[string]int64) {
	oldRelByID := map[string]string{}
	for rel, entry := range e.state.Entries {
		oldRelByID[entry.NodeID] = rel
	}

	for newRel, node := range remoteFiles {
		oldRel, ok := oldRelByID[node.ID]
		if !ok || oldRel == newRel {
			continue
		}
		if isExcludedPath(oldRel, e.excludeDirs) || isExcludedPath(newRel, e.excludeDirs) {
			continue // as for folders; see applyRemoteFolderMoves
		}
		if _, stillLocal := localFiles[oldRel]; !stillLocal {
			continue
		}
		if _, occupied := localFiles[newRel]; occupied {
			continue
		}
		oldAbs := filepath.Join(e.folder, filepath.FromSlash(oldRel))
		newAbs := filepath.Join(e.folder, filepath.FromSlash(newRel))
		if err := os.MkdirAll(filepath.Dir(newAbs), 0o755); err != nil {
			e.logf("move %s -> %s: %v", oldRel, newRel, err)
			continue
		}
		if err := os.Rename(oldAbs, newAbs); err != nil {
			e.logf("move %s -> %s: %v", oldRel, newRel, err)
			continue
		}
		size := localFiles[oldRel]
		delete(localFiles, oldRel)
		localFiles[newRel] = size
		entry := e.state.Entries[oldRel]
		delete(e.state.Entries, oldRel)
		entry.RelPath = newRel
		entry.RemoteEtag = node.Etag
		e.state.Entries[newRel] = entry
		e.moved.Add(1)
		if node.IsPackage() {
			e.logf(syncLogPrefix+"Moved %s %s to %s", e.kinds.Noun(node.PackageKind), oldRel, newRel)
			e.publishPackageActivity("move-package", newRel, node.PackageKind)
		} else {
			e.logf(syncLogPrefix+"Moved %s to %s", oldRel, newRel)
			e.publishActivity("move", newRel)
		}
	}
}

func (e *Engine) rewritePrefix(oldRel, newRel string, localDirs map[string]bool, localFiles map[string]int64) {
	matches := func(rel string) bool { return rel == oldRel || strings.HasPrefix(rel, oldRel+"/") }
	rewrite := func(rel string) string {
		if rel == oldRel {
			return newRel
		}
		return newRel + rel[len(oldRel):]
	}

	var dirKeys []string
	for rel := range localDirs {
		if matches(rel) {
			dirKeys = append(dirKeys, rel)
		}
	}
	for _, rel := range dirKeys {
		delete(localDirs, rel)
		localDirs[rewrite(rel)] = true
	}

	var fileKeys []string
	for rel := range localFiles {
		if matches(rel) {
			fileKeys = append(fileKeys, rel)
		}
	}
	for _, rel := range fileKeys {
		size := localFiles[rel]
		delete(localFiles, rel)
		localFiles[rewrite(rel)] = size
	}

	var folderKeys []string
	for rel := range e.state.Folders {
		if matches(rel) {
			folderKeys = append(folderKeys, rel)
		}
	}
	for _, rel := range folderKeys {
		delete(e.state.Folders, rel)
		e.state.Folders[rewrite(rel)] = true
	}

	var folderIDKeys []string
	for rel := range e.state.FolderIDs {
		if matches(rel) {
			folderIDKeys = append(folderIDKeys, rel)
		}
	}
	for _, rel := range folderIDKeys {
		id := e.state.FolderIDs[rel]
		delete(e.state.FolderIDs, rel)
		e.state.FolderIDs[rewrite(rel)] = id
	}

	var entryKeys []string
	for rel := range e.state.Entries {
		if matches(rel) {
			entryKeys = append(entryKeys, rel)
		}
	}
	for _, rel := range entryKeys {
		entry := e.state.Entries[rel]
		delete(e.state.Entries, rel)
		newKey := rewrite(rel)
		entry.RelPath = newKey
		e.state.Entries[newKey] = entry
	}
}

// ReconcileAll performs one full two-way reconciliation. Idempotent; the sync
// index makes already-synced files free. Deletions push from whichever side
// removed a file to the other; on content conflicts remote wins.
func (e *Engine) ReconcileAll(ctx context.Context) error {
	// An external caller may have touched the folder itself (see PauseAndWait),
	// so this makes no claim about the local side and the pass walks it.
	return e.reconcileAll(ctx, false, localScope{unknown: true})
}

// reconcileLocalChanges is ReconcileAll for the pass a filesystem watcher
// triggers, where the paths that changed are known and the cached local tree can
// be patched for just those instead of the whole folder being walked.
func (e *Engine) reconcileLocalChanges(ctx context.Context, scope localScope) error {
	return e.reconcileAll(ctx, false, scope)
}

// reconcileRemoteChange is ReconcileAll for a pass the remote poll triggers: the
// cached local tree stands as it is, since nothing is known to have changed
// locally.
//
// Unless something is, in which case it walks. A report the watcher has filed
// but the debounce worker hasn't acted on yet makes the cache knowably stale,
// and acting on a stale local tree is not merely slow: a file just created
// locally would look remote-only to this pass, which would then download over
// it instead of treating it as the two-sided conflict it is. The reports are
// left pending rather than drained here — coalescing them is the debounce
// worker's job, and uploading a file still being written is the thing its quiet
// period exists to prevent.
func (e *Engine) reconcileRemoteChange(ctx context.Context) error {
	return e.reconcileAll(ctx, false, localScope{unknown: e.hasPendingLocal()})
}

// reconcileAll is ReconcileAll's body. forceFullWalk, when true, makes both
// tree fetches below perform a real walk — a recursive ListChildren of every
// folder, and a filepath.WalkDir of the sync folder — bypassing both caches
// entirely. Set only by ForceReconcile, for its periodic backstop pass: the
// remote hard deletes check-updates can never report, and, symmetrically, any
// local change a watcher gap might have missed. scope says what this pass knows
// about the local side; see localScope.
//
// Both are deliberately parameters rather than engine fields: e.mu below only
// serializes the body, not however a caller decided to invoke it, and
// ForceReconcile runs on a different goroutine than the debounce worker — a
// field set outside the lock could race a concurrent call reading it inside the
// lock.
func (e *Engine) reconcileAll(ctx context.Context, forceFullWalk bool, scope localScope) (err error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if err := e.checkInterrupted(ctx); err != nil {
		return err
	}

	if dirs := e.pendingExcludeDirs.Swap(nil); dirs != nil {
		e.excludeDirs = *dirs
	}
	e.reconcileExcludeDirsChange()

	// Whether the *previous* pass got through its file pass intact. Cleared the
	// moment this one starts and set again only if this one does; see the file
	// pass for why a scoped set of rels is only safe on top of a complete
	// previous pass.
	wasConverged := e.filesConverged
	e.filesConverged = false

	e.setState("syncing")
	defer func() {
		if err != nil {
			// A pass that didn't finish may have drained local reports it never
			// got as far as patching in, and they will not be reported again.
			// Make the next pass walk the folder rather than trust a cache that
			// may be missing them. Covers a pause as much as a failure: the cost
			// is one walk, on a path that is already the exception.
			e.localTreeValid = false
		}
		if err != nil && !errors.Is(err, auth.ErrSessionExpired) && !errors.Is(err, ErrPausedMidPass) && ctx.Err() == nil {
			e.setSyncError(err)
		} else if err == nil {
			e.setSynced()
		}
	}()

	rt, err := e.fetchRemoteTree(ctx, forceFullWalk)
	if err != nil {
		return err
	}
	remoteFiles, remoteFolders, folderID := rt.files, rt.folders, rt.folderID

	// A client from before packages synced each package's assets as a local
	// folder; clean that up before the local tree is read, so no pass mistakes
	// the assets for files deleted on either side (see migratePackageFolders).
	if _, changedDisk := e.migratePackageFolders(remoteFiles, e.localTreeFiles, false); changedDisk {
		e.localTreeValid = false
	}

	lt, err := e.fetchLocalTree(scope, forceFullWalk)
	if err != nil {
		return err
	}
	localFiles, localDirs := lt.files, lt.dirs

	// 0. Mirror server-side moves/renames with local renames.
	e.applyRemoteFolderMoves(remoteFolders, localDirs, localFiles)
	e.applyRemoteFileMoves(remoteFiles, localFiles)

	// 0b. Act on pointer files that are new locally: a pointer moved, renamed
	//     or copied moves, renames or copies its package in Brick (see
	//     reconcileLocalPointers). Before pass 1, so a pointer carried along
	//     with a folder moved locally moves its package out of the old folder
	//     before that folder is trashed; and before pass 3, so a pointer that
	//     moved is never read as one deleted. Scoped like pass 3 below.
	scoped := rt.incremental && lt.incremental && wasConverged
	var pointerCandidates []string
	if scoped {
		pointerCandidates = append([]string{}, lt.affected...)
	}
	pointersFailed, err := e.reconcileLocalPointers(ctx, pointerCandidates, remoteFiles, localFiles, localDirs, remoteFolders, folderID)
	if err != nil {
		return err
	}

	// 1. Previously-synced folders now missing locally -> trash remotely
	//    (shallowest first; the server cascades, so prune the subtree).
	var deletedDirs []string
	for rel := range e.state.Folders {
		if isExcludedPath(rel, e.excludeDirs) {
			continue
		}
		if _, ok := remoteFolders[rel]; !ok {
			continue
		}
		if localDirs[rel] {
			continue
		}
		deletedDirs = append(deletedDirs, rel)
	}
	sort.Slice(deletedDirs, func(i, j int) bool {
		return strings.Count(deletedDirs[i], "/") < strings.Count(deletedDirs[j], "/")
	})
	handledDeletes := map[string]bool{}
	for _, rel := range deletedDirs {
		if err := e.checkInterrupted(ctx); err != nil {
			return err
		}
		if isUnderAny(rel, handledDeletes) {
			continue
		}
		if err := e.sc.Delete(ctx, remoteFolders[rel].ID); err != nil {
			if errors.Is(err, auth.ErrSessionExpired) {
				return err
			}
			e.logf("delete folder %s: %v", rel, err)
			continue
		}
		handledDeletes[rel] = true
		e.pruneRemoteSubtree(rel, remoteFolders, remoteFiles, folderID)
		e.deleted.Add(1)
		e.logf(syncLogPrefix+"Trashed folder %s (deleted locally)", rel)
		e.publishActivity("trash-folder", rel)
	}

	// 2. Create local dirs for remote folders (never for excluded ones) and
	//    record every remote folder in the index.
	for rel, node := range remoteFolders {
		if !isExcludedPath(rel, e.excludeDirs) {
			if err := os.MkdirAll(filepath.Join(e.folder, filepath.FromSlash(rel)), 0o755); err != nil {
				e.logf("mkdir %s: %v", rel, err)
			} else {
				// localDirs may be the carried cache rather than a fresh walk,
				// and the watcher never reports our own writes — so record the
				// directory here, as downloadFile does for the files it writes.
				localDirs[rel] = true
			}
		}
		e.state.Folders[rel] = true
		e.state.FolderIDs[rel] = node.ID
	}

	// 3. Reconcile every file the remote ∪ local ∪ index union could have
	//    something to say about.
	//
	//    That full union is always correct — reconcileFile is a no-op for a rel
	//    nothing changed for — but hashing every file on both sides just to
	//    confirm as much is the cost this method exists to avoid. When both
	//    sides know the complete set of files that could have changed this round
	//    (rt.incremental: nothing changed remotely, or a whole delta was patched
	//    in; lt.incremental: the watcher's paths were patched in) and the last
	//    pass actually finished (wasConverged), scope this one to just those
	//    rels. Every other rel is by construction unchanged on both sides since
	//    a pass that already reconciled it.
	//
	//    wasConverged is the subtle half: a pass that was interrupted (a
	//    mid-batch pause, a cancellation) or that failed on a file leaves
	//    already-known files unprocessed, and those reappear in no later delta
	//    or watcher event, because nothing about them changes again. Only a full
	//    scan is guaranteed to come back to them — which is exactly what used to
	//    retry a failed transfer on the next pass.
	keys := map[string]struct{}{}
	if scoped {
		for _, rel := range rt.affected {
			keys[rel] = struct{}{}
		}
		for _, rel := range lt.affected {
			keys[rel] = struct{}{}
		}
	} else {
		for k := range remoteFiles {
			keys[k] = struct{}{}
		}
		for k := range localFiles {
			keys[k] = struct{}{}
		}
		for k := range e.state.Entries {
			keys[k] = struct{}{}
		}
	}
	// A file present on both sides with no sync-state entry — whether that's
	// because this is the account's very first sync, or because the state
	// file was reset/lost, or a folder was repopulated from another
	// already-synced device after onboarding — would otherwise always be
	// blindly transferred (per e.conflictMode on a true first sync, or
	// "remote wins" otherwise; see reconcileFile). Check up front, once,
	// whether such files are already byte-identical to their remote
	// counterpart (by comparing the content-MD5 the remote tree walk above
	// already returned — no extra request) so the transfer can be skipped.
	verifiedIdentical := e.verifyUnsyncedFileMatches(remoteFiles, localFiles)
	filesFailed := pointersFailed
	for rel := range keys {
		if err := e.checkInterrupted(ctx); err != nil {
			return err
		}
		if err := e.reconcileFile(ctx, rel, remoteFiles, localFiles, localDirs, remoteFolders, folderID, verifiedIdentical); err != nil {
			if errors.Is(err, auth.ErrSessionExpired) {
				return err
			}
			filesFailed = true
			e.logf("sync %s: %v", rel, err)
		}
	}
	// Every known file has now been reconciled, so the next pass may trust a
	// scoped set of rels. A file this pass failed on leaves that false, which
	// puts the next pass back on the full union and retries it there.
	e.filesConverged = !filesFailed

	// 4. Push genuinely new local folders (carries up empty directories).
	for rel := range localDirs {
		if err := e.checkInterrupted(ctx); err != nil {
			return err
		}
		if _, ok := remoteFolders[rel]; ok {
			continue
		}
		if e.state.Folders[rel] {
			continue
		}
		if _, err := e.ensureRemoteFolder(ctx, rel, remoteFolders, folderID); err != nil {
			if errors.Is(err, auth.ErrSessionExpired) {
				return err
			}
			e.logf("create folder %s: %v", rel, err)
		}
	}

	// 5. Remove local folders that were synced but are gone remotely (deepest
	//    first; only if empty — non-empty ones are dropped from the index so
	//    the next pass re-pushes their unsynced content).
	var goneDirs []string
	for rel := range e.state.Folders {
		if _, ok := remoteFolders[rel]; !ok {
			goneDirs = append(goneDirs, rel)
		}
	}
	sort.Slice(goneDirs, func(i, j int) bool {
		return strings.Count(goneDirs[i], "/") > strings.Count(goneDirs[j], "/")
	})
	for _, rel := range goneDirs {
		delete(e.state.Folders, rel)
		delete(e.state.FolderIDs, rel)
		if isIgnoredPath(rel) {
			continue // synced before its name was ignored; leave the local copy be
		}
		abs := filepath.Join(e.folder, filepath.FromSlash(rel))
		info, err := os.Stat(abs)
		if err != nil || !info.IsDir() {
			continue
		}
		if err := os.Remove(abs); err != nil {
			if !os.IsNotExist(err) {
				e.logf("keeping %s: %v", rel, err)
			}
			continue
		}
		delete(localDirs, rel)
		e.deleted.Add(1)
		e.logf(syncLogPrefix+"Removed folder %s (deleted on server)", rel)
		e.publishActivity("remove-folder", rel)
	}

	e.saveStateLocked()
	// Cleared only on genuine completion, so a paused first pass keeps
	// applying the onboarding conflict mode on resume.
	e.firstSync = false
	return nil
}

func (e *Engine) cursor() int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.state.ServerTime
}

// setCursor advances (never rewinds) the check-updates cursor and persists it.
func (e *Engine) setCursor(serverTime int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if serverTime > e.state.ServerTime {
		e.state.ServerTime = serverTime
		e.saveStateLocked()
	}
}

// PollRemoteChanges asks check-updates whether anything changed since the
// cursor and runs a full reconcile only if so. The cursor advances only after
// a triggered reconcile succeeds.
func (e *Engine) PollRemoteChanges(ctx context.Context) (reconciled bool, err error) {
	changed, serverTime, err := e.sc.CheckUpdates(ctx, e.cursor())
	if err != nil {
		return false, err
	}
	if !changed {
		e.setCursor(serverTime)
		return false, nil
	}
	if err := e.reconcileRemoteChange(ctx); err != nil {
		return false, err
	}
	e.setCursor(serverTime)
	return true, nil
}

// ForceReconcile runs a full reconcile unconditionally — the periodic backstop
// for what the incremental path on either side cannot see. Remotely: a hard
// delete, since a permanently deleted or purged node leaves no row to ever
// surface as changed. Locally: anything a filesystem watcher gap missed — a
// dropped inotify event, a file landing in a brand-new directory before its
// watch was added, or no watcher at all (see NewWatcherWithRetry). It walks
// both sides for real rather than letting reconcileAll consult its caches,
// whose own incremental checks are precisely the ones blind to these cases.
func (e *Engine) ForceReconcile(ctx context.Context) error {
	serverTime, stErr := e.sc.ServerNow(ctx)
	if stErr != nil {
		serverTime = 0
	}
	if err := e.reconcileAll(ctx, true, localScope{unknown: true}); err != nil {
		return err
	}
	if serverTime > 0 {
		e.setCursor(serverTime)
	}
	return nil
}

func (e *Engine) pruneRemoteSubtree(rel string, remoteFolders, remoteFiles map[string]storage.Node, folderID map[string]string) {
	prefix := rel + "/"
	if n, ok := remoteFolders[rel]; ok {
		delete(e.remoteTreeIDToRel, n.ID)
	}
	delete(remoteFolders, rel)
	delete(folderID, rel)
	delete(e.state.Folders, rel)
	delete(e.state.FolderIDs, rel)
	for k, n := range remoteFolders {
		if strings.HasPrefix(k, prefix) {
			delete(e.remoteTreeIDToRel, n.ID)
			delete(remoteFolders, k)
			delete(folderID, k)
			delete(e.state.Folders, k)
			delete(e.state.FolderIDs, k)
		}
	}
	for k, n := range remoteFiles {
		if strings.HasPrefix(k, prefix) {
			delete(e.remoteTreeIDToRel, n.ID)
			delete(remoteFiles, k)
			delete(e.state.Entries, k)
		}
	}
}

func isUnderAny(rel string, handled map[string]bool) bool {
	for h := range handled {
		if strings.HasPrefix(rel, h+"/") {
			return true
		}
	}
	return false
}

// isExcludedPath reports whether rel is one of excludeDirs or nested under one.
func isExcludedPath(rel string, excludeDirs []string) bool {
	for _, dir := range excludeDirs {
		dir = strings.Trim(filepath.ToSlash(dir), "/")
		if dir == "" {
			continue
		}
		if rel == dir || strings.HasPrefix(rel, dir+"/") {
			return true
		}
	}
	return false
}

// QueueExcludeDirs hands the engine a new excludeDirs list, which the next
// reconcile pass adopts. The caller should then trigger a pass (Notify).
func (e *Engine) QueueExcludeDirs(dirs []string) {
	dirs = slices.Clone(dirs)
	e.pendingExcludeDirs.Store(&dirs)
}

// ExcludeAndRemove adopts dirs as the excludeDirs list at once and deletes the
// local copy of each folder in remove (slash-separated, relative to the sync
// folder) — the tray's Selective Sync, brick-cli's `brick sync -s` for a
// running engine. A folder in remove that dirs doesn't exclude is left alone.
//
// It runs under e.mu, between passes: a pass still working from the old list
// would read the deleted folders as removed locally and trash them on the
// server. A pass in flight is asked to unwind between files, so this waits at
// most for the transfer under way; a follow-up pass is then triggered.
func (e *Engine) ExcludeAndRemove(dirs, remove []string) error {
	e.interrupts.Add(1)
	e.mu.Lock()
	e.interrupts.Add(-1)

	e.pendingExcludeDirs.Store(nil) // superseded by dirs
	e.excludeDirs = slices.Clone(dirs)
	e.reconcileExcludeDirsChange()

	var errs []error
	for _, rel := range remove {
		rel = strings.Trim(filepath.ToSlash(rel), "/")
		if !filepath.IsLocal(filepath.FromSlash(rel)) || !isExcludedPath(rel, e.excludeDirs) {
			continue
		}
		abs := filepath.Join(e.folder, filepath.FromSlash(rel))
		if _, err := os.Lstat(abs); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err := os.RemoveAll(abs); err != nil {
			e.logf("remove excluded folder %s: %v", rel, err)
			errs = append(errs, fmt.Errorf("could not remove %s: %w", rel, err))
			continue
		}
		e.deleted.Add(1)
		e.logf(syncLogPrefix+"Removed local copy of %s (excluded from sync)", rel)
		e.publishActivity("remove-folder", rel)
	}
	e.saveStateLocked()
	e.mu.Unlock()

	e.Notify()
	return errors.Join(errs...)
}

// reconcileExcludeDirsChange brings the sync index in line with an
// excludeDirs change since it was last reconciled: one made mid-session via
// PATCH /settings, or between runs by the setup wizard, brick-cli or a
// config edit. Must be called with e.mu held, before anything reads the
// index. Ported from brick-cli sync.go @ 54eafd2.
//
// While a folder is excluded the index keeps recording it: the folder pass
// records the remote folder even though it's never created locally, and
// reconcileExcludedFile records each file with whichever sides it exists on.
// Once the folder is un-excluded, an entry for a folder or file missing
// locally would read as "synced before, deleted locally since" and get
// trashed on the server, and a file entry with no remote node as "deleted
// remotely" and get removed locally. So those entries are dropped, leaving
// the paths looking new, to be downloaded or uploaded instead. Entries for
// files on both sides stay: they're current, and spare a re-transfer.
//
// Any change also forces the next file pass over every path, since an
// un-exclude changes nothing an incremental pass would otherwise notice.
func (e *Engine) reconcileExcludeDirsChange() {
	prev := e.state.ExcludeDirs
	if slices.Equal(prev, e.excludeDirs) {
		return
	}
	e.state.ExcludeDirs = slices.Clone(e.excludeDirs)
	e.filesConverged = false
	e.localTreeValid = false

	unexcluded := func(rel string) bool {
		return isExcludedPath(rel, prev) && !isExcludedPath(rel, e.excludeDirs)
	}
	missingLocally := func(rel string) bool {
		_, err := os.Lstat(filepath.Join(e.folder, filepath.FromSlash(rel)))
		return errors.Is(err, fs.ErrNotExist)
	}
	for rel := range e.state.Folders {
		if unexcluded(rel) && missingLocally(rel) {
			delete(e.state.Folders, rel)
			delete(e.state.FolderIDs, rel)
		}
	}
	for rel, entry := range e.state.Entries {
		if unexcluded(rel) && (entry.NodeID == "" || missingLocally(rel)) {
			delete(e.state.Entries, rel)
		}
	}
}

// verifyUnsyncedFileMatches checks, for every file present on both sides with
// no sync-state entry (the case reconcileFile would otherwise resolve by
// blind transfer — per e.conflictMode on a true first sync, or "remote wins"
// on any later pass), whether its content already matches the specific remote
// file at that path — so a folder that ends up holding files with no
// sync-state entry (the account's very first sync, the state file having been
// reset, or files copied in from another already-synced device well after
// onboarding) doesn't pay to re-transfer every one of them just to record
// them as synced.
//
// This costs no extra request: the remote tree walk that produced remoteFiles
// (buildRemoteTree, backed by ListChildren) already returns each node's own
// stored content-MD5 (storage.Node.ContentMD5), so verifying is just hashing
// the local file and comparing two strings.
//
// Returns the set of rel paths confirmed identical. A rel's absence from the
// returned set is not proof its content differs: the remote node may simply
// have no stored MD5 to compare against — callers must keep falling back to
// the ordinary resolution for those.
func (e *Engine) verifyUnsyncedFileMatches(remoteFiles map[string]storage.Node, localFiles map[string]int64) map[string]bool {
	var verified map[string]bool
	for rel := range localFiles {
		if isExcludedPath(rel, e.excludeDirs) {
			continue // reconcileExcludedFile handles these, never the conflict case
		}
		remoteNode, hasRemote := remoteFiles[rel]
		if !hasRemote || remoteNode.ContentMD5 == "" {
			continue
		}
		if _, hasEntry := e.state.Entries[rel]; hasEntry {
			continue
		}
		h, err := hashFileMD5(filepath.Join(e.folder, filepath.FromSlash(rel)))
		if err != nil {
			continue // unreadable right now -> let the ordinary path handle/report it
		}
		if h == remoteNode.ContentMD5 {
			if verified == nil {
				verified = map[string]bool{}
			}
			verified[rel] = true
		}
	}
	return verified
}

func (e *Engine) reconcileFile(ctx context.Context, rel string, remoteFiles map[string]storage.Node, localFiles map[string]int64, localDirs map[string]bool, remoteFolders map[string]storage.Node, folderID map[string]string, verifiedIdentical map[string]bool) error {
	if isExcludedPath(rel, e.excludeDirs) {
		return e.reconcileExcludedFile(rel, remoteFiles, localFiles)
	}
	if handled, err := e.reconcilePackageFile(ctx, rel, remoteFiles, localFiles, localDirs); handled {
		return err
	}

	abs := filepath.Join(e.folder, filepath.FromSlash(rel))
	remoteNode, hasRemote := remoteFiles[rel]
	_, localExists := localFiles[rel]
	entry, hasEntry := e.state.Entries[rel]

	switch {
	case hasRemote && !localExists:
		if hasEntry {
			// Synced before, gone locally -> user deleted it -> trash remotely.
			return e.deleteRemoteFile(ctx, rel, remoteNode.ID)
		}
		return e.downloadFile(ctx, rel, remoteNode, localFiles, localDirs)

	case !hasRemote && localExists:
		localHash, err := hashFile(abs)
		if err != nil {
			return err
		}
		if hasEntry && entry.LocalHash == localHash {
			// Deleted on server, unchanged locally -> remove local.
			if err := os.Remove(abs); err != nil && !os.IsNotExist(err) {
				return err
			}
			delete(localFiles, rel)
			delete(e.state.Entries, rel)
			e.deleted.Add(1)
			e.logf(syncLogPrefix+"Removed %s (deleted on server)", rel)
			e.publishActivity("remove", rel)
			return nil
		}
		// Local-only new file (or locally changed after a server delete) -> upload.
		if e.isUnsyncablePointer(rel, localFiles) {
			if hasEntry {
				delete(e.state.Entries, rel)
			}
			return nil
		}
		return e.uploadNewFile(ctx, rel, remoteFolders, folderID)

	case hasRemote && localExists:
		localHash, err := hashFile(abs)
		if err != nil {
			return err
		}
		remoteChanged := !hasEntry || entry.RemoteEtag != remoteNode.Etag
		localChanged := !hasEntry || entry.LocalHash != localHash
		switch {
		case !remoteChanged && !localChanged:
			return nil
		case !hasEntry && verifiedIdentical[rel]:
			// No local record of this file being synced, but the remote
			// node's own content-MD5 confirms it's byte-identical to the
			// local file at this exact path (see verifyUnsyncedFileMatches)
			// -> nothing to transfer, just record it as synced. Applies
			// whether or not this is the account's very first sync: a folder
			// can end up holding files with no sync-state entry well after
			// onboarding too. Deliberately silent: nothing changed, so there
			// is nothing to report in the activity feed or brick.log.
			e.state.Entries[rel] = SyncEntry{
				RelPath:    rel,
				NodeID:     remoteNode.ID,
				RemoteEtag: remoteNode.Etag,
				LocalHash:  localHash,
				LocalSize:  localFiles[rel],
				SyncedAt:   time.Now(),
			}
			return nil
		case e.firstSync && !hasEntry:
			// Present on both sides with no prior sync history and not
			// verified identical above: this is the pre-existing-folder
			// conflict the onboarding wizard asked about.
			if e.conflictMode != "device" && e.isUnsyncablePointer(rel, localFiles) {
				return e.downloadFile(ctx, rel, remoteNode, localFiles, localDirs)
			}
			return e.applyFirstSyncConflict(ctx, rel, remoteNode, localFiles, localDirs, remoteFolders, folderID)
		case localChanged && !remoteChanged:
			if e.isUnsyncablePointer(rel, localFiles) {
				return nil // Brick's copy stays; the pointer is reported and left alone
			}
			return e.replaceFile(ctx, rel, remoteNode.ID)
		default:
			return e.downloadFile(ctx, rel, remoteNode, localFiles, localDirs)
		}

	default:
		if hasEntry {
			delete(e.state.Entries, rel)
		}
		return nil
	}
}

func (e *Engine) reconcileExcludedFile(rel string, remoteFiles map[string]storage.Node, localFiles map[string]int64) error {
	remoteNode, hasRemote := remoteFiles[rel]
	_, localExists := localFiles[rel]
	entry, hasEntry := e.state.Entries[rel]

	if !hasRemote && !localExists {
		if hasEntry {
			delete(e.state.Entries, rel)
		}
		return nil
	}

	var localHash string
	if localExists {
		h, err := hashFile(filepath.Join(e.folder, filepath.FromSlash(rel)))
		if err != nil {
			return err
		}
		localHash = h
	}
	if hasEntry && entry.LocalHash == localHash && entry.RemoteEtag == remoteNode.Etag {
		return nil
	}
	e.state.Entries[rel] = SyncEntry{RelPath: rel, NodeID: remoteNode.ID, RemoteEtag: remoteNode.Etag, LocalHash: localHash, SyncedAt: time.Now()}
	return nil
}

func (e *Engine) applyFirstSyncConflict(ctx context.Context, rel string, remoteNode storage.Node, localFiles map[string]int64, localDirs map[string]bool, remoteFolders map[string]storage.Node, folderID map[string]string) error {
	switch e.conflictMode {
	case "brick":
		return e.replaceFile(ctx, rel, remoteNode.ID)
	case "copy":
		return e.keepBothFile(ctx, rel, remoteNode, localFiles, localDirs, remoteFolders, folderID)
	default: // "device" or unset
		return e.downloadFile(ctx, rel, remoteNode, localFiles, localDirs)
	}
}

func (e *Engine) keepBothFile(ctx context.Context, rel string, remoteNode storage.Node, localFiles map[string]int64, localDirs map[string]bool, remoteFolders map[string]storage.Node, folderID map[string]string) error {
	abs := filepath.Join(e.folder, filepath.FromSlash(rel))
	copyRel := DupPath(rel)
	copyAbs := filepath.Join(e.folder, filepath.FromSlash(copyRel))
	if err := os.Rename(abs, copyAbs); err != nil {
		return err
	}
	if size, ok := localFiles[rel]; ok {
		delete(localFiles, rel)
		localFiles[copyRel] = size
	}
	if err := e.downloadFile(ctx, rel, remoteNode, localFiles, localDirs); err != nil {
		return err
	}
	if err := e.uploadNewFile(ctx, copyRel, remoteFolders, folderID); err != nil {
		return err
	}
	e.logf(syncLogPrefix+"Kept both copies of %s (as %s)", rel, copyRel)
	e.publishActivity("keep-both", rel)
	return nil
}

// DupPath inserts " (copy)" before the extension.
func DupPath(rel string) string {
	dir, base := parentOf(rel), baseName(rel)
	ext := filepath.Ext(base)
	newBase := strings.TrimSuffix(base, ext) + " (copy)" + ext
	if dir == "" {
		return newBase
	}
	return dir + "/" + newBase
}

// downloadFile fetches node's content and writes it to rel. localFiles and
// localDirs are patched in place to reflect the write, the way
// ensureRemoteFolder patches remoteFolders on the remote side: a pass may be
// working from the carried local-tree cache rather than a fresh walk, and the
// watcher never reports this write back (markRecentlyWritten deliberately
// suppresses it, so our own download isn't mistaken for a local edit and echoed
// back as an upload) — so without this the cache would not learn the file exists
// until the next full walk.
//
// The file streams to disk rather than through memory, in one attempt: a
// download that fails is left for the next pass, as before (see
// storage.WithSingleAttempt).
func (e *Engine) downloadFile(ctx context.Context, rel string, node storage.Node, localFiles map[string]int64, localDirs map[string]bool) error {
	e.setInFlight(rel, "download")
	defer e.clearInFlight()

	abs := filepath.Join(e.folder, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return err
	}
	e.markRecentlyWritten(abs)
	got, err := e.sc.DownloadForSync(storage.WithSingleAttempt(ctx), node.ID, abs, node.SizeBytes)
	if err != nil {
		return err
	}
	etag := got.ETag
	if etag == "" {
		etag = node.Etag
	}
	localFiles[rel] = got.Size
	if parent := parentOf(rel); parent != "" {
		localDirs[parent] = true
	}
	e.state.Entries[rel] = SyncEntry{RelPath: rel, NodeID: node.ID, RemoteEtag: etag, LocalHash: got.SHA256, LocalSize: got.Size, SyncedAt: time.Now()}
	e.downloaded.Add(1)
	e.logf(syncLogPrefix+"Downloaded %s", rel)
	e.publishActivity("download", rel)
	return nil
}

func (e *Engine) deleteRemoteFile(ctx context.Context, rel, nodeID string) error {
	if err := e.sc.Delete(ctx, nodeID); err != nil {
		return err
	}
	delete(e.state.Entries, rel)
	e.deleted.Add(1)
	e.logf(syncLogPrefix+"Trashed %s (deleted locally)", rel)
	e.publishActivity("trash", rel)
	return nil
}

func (e *Engine) ensureRemoteFolder(ctx context.Context, rel string, remoteFolders map[string]storage.Node, folderID map[string]string) (string, error) {
	if rel == "" {
		return e.rootID, nil
	}
	if id, ok := folderID[rel]; ok {
		return id, nil
	}
	parentID, err := e.ensureRemoteFolder(ctx, parentOf(rel), remoteFolders, folderID)
	if err != nil {
		return "", err
	}
	node, err := e.sc.CreateFolder(ctx, parentID, baseName(rel))
	if err != nil {
		return "", err
	}
	folderID[rel] = node.ID
	remoteFolders[rel] = *node
	// The ID index has to learn about a folder we create as surely as about
	// one the change feed reports, because the two can race: if this folder is
	// moved remotely before its creation ever shows up in a delta, the delta
	// would carry only its new path, with nothing to say which rel it is
	// moving *from* — leaving the old rel cached as a folder that no longer
	// exists, recreated locally by pass 2 and then fought over by
	// applyRemoteFolderMoves, which would see two rels claiming one node ID.
	e.remoteTreeIDToRel[node.ID] = rel
	e.state.Folders[rel] = true
	e.state.FolderIDs[rel] = node.ID
	return node.ID, nil
}

func (e *Engine) uploadNewFile(ctx context.Context, rel string, remoteFolders map[string]storage.Node, folderID map[string]string) error {
	e.setInFlight(rel, "upload")
	defer e.clearInFlight()

	body, size, err := openUpload(filepath.Join(e.folder, filepath.FromSlash(rel)))
	if err != nil {
		return err
	}
	defer body.Close()
	parentID, err := e.ensureRemoteFolder(ctx, parentOf(rel), remoteFolders, folderID)
	if err != nil {
		return err
	}
	node, err := e.sc.UploadStream(storage.WithSingleAttempt(ctx), parentID, baseName(rel), body, size, nil)
	if err != nil {
		return err
	}
	e.recordUpload(rel, node, body)
	e.logf(syncLogPrefix+"Uploaded %s", rel)
	e.publishActivity("upload", rel)
	return nil
}

func (e *Engine) replaceFile(ctx context.Context, rel, nodeID string) error {
	e.setInFlight(rel, "upload")
	defer e.clearInFlight()

	body, size, err := openUpload(filepath.Join(e.folder, filepath.FromSlash(rel)))
	if err != nil {
		return err
	}
	defer body.Close()
	node, err := e.sc.ReplaceStream(storage.WithSingleAttempt(ctx), nodeID, body, size, nil)
	if err != nil {
		return err
	}
	e.recordUpload(rel, node, body)
	e.logf(syncLogPrefix+"Uploaded %s (updated)", rel)
	e.publishActivity("update", rel)
	return nil
}

func (e *Engine) recordUpload(rel string, node *storage.Node, sent *uploadBody) {
	e.state.Entries[rel] = SyncEntry{RelPath: rel, NodeID: node.ID, RemoteEtag: node.Etag, LocalHash: sent.sum(), LocalSize: sent.n, SyncedAt: time.Now()}
	e.uploaded.Add(1)
}

// uploadBody streams a file to the server, hashing what it reads so the sync
// entry records exactly the bytes sent, not what the file holds by the time
// the upload finishes. A resent request reads the body again from the start
// (see auth.Client.DoStream), which starts the hash over.
type uploadBody struct {
	f *os.File
	r *io.SectionReader // the file's first size bytes: what Content-Length promised
	h hash.Hash
	n int64
}

// openUpload opens path to be uploaded, returning its size.
func openUpload(path string) (*uploadBody, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, err
	}
	return &uploadBody{f: f, r: io.NewSectionReader(f, 0, fi.Size()), h: sha256.New()}, fi.Size(), nil
}

func (b *uploadBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.h.Write(p[:n])
	b.n += int64(n)
	return n, err
}

func (b *uploadBody) Seek(offset int64, whence int) (int64, error) {
	pos, err := b.r.Seek(offset, whence)
	if err != nil {
		return pos, err
	}
	if pos != 0 {
		return pos, errors.New("upload body can only seek back to the start")
	}
	b.h.Reset()
	b.n = 0
	return 0, nil
}

func (b *uploadBody) Close() error { return b.f.Close() }

func (b *uploadBody) sum() string { return hex.EncodeToString(b.h.Sum(nil)) }

// --- helpers ---

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// hashFileMD5 returns the whole-file MD5 of path, hex-encoded, in the same
// form the server stores as a node's contentMd5 — compared directly against
// storage.Node.ContentMD5 by verifyUnsyncedFileMatches. Distinct from
// hashFile's sha256, which is purely local bookkeeping and never sent to the
// server.
func hashFileMD5(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := md5.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func mustRel(base, target string) string {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return target
	}
	return rel
}

func parentOf(rel string) string {
	if i := strings.LastIndex(rel, "/"); i >= 0 {
		return rel[:i]
	}
	return ""
}

func baseName(rel string) string {
	if i := strings.LastIndex(rel, "/"); i >= 0 {
		return rel[i+1:]
	}
	return rel
}
