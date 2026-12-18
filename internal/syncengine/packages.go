package syncengine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/webbite-io/brick-wails/internal/auth"
	"github.com/webbite-io/brick-wails/internal/storage"
)

// --- Packages in the sync engine ---
//
// Ported from brick-cli cmd/brick/sync_packages.go @ 3f4ebe5. Semantics must
// stay identical; see internal/PARITY.md.
//
// A package (a Webbite Write document, or any later kind) is a folder in
// Brick that its app owns as one document. The sync engine never walks into
// one: it shows it locally as a pointer file (pointer.go), named
// `<title><ext>` with the kind's extension from the registry
// (storage.PackageKinds). The engine never branches on the kind itself.
//
// Remote -> local, a package is a virtual file entry in the remote tree at
// its pointer's path (packageEntry), with an etag and MD5 derived from the
// pointer's bytes. So the existing passes treat it like a file: a rename or
// move in Brick moves the pointer (applyRemoteFileMoves), a trash removes it,
// and "downloading" it is writing its bytes locally (writePointer).
//
// Local -> remote is where a pointer differs from a file: it can never be
// uploaded. reconcileLocalPointers matches each new local pointer to the
// package it names, so a moved, renamed or copied pointer moves, renames or
// copies the package in Brick; only a tracked pointer that vanished with no
// new pointer to match it trashes its package (in the file pass, afterwards).

// walkedPackage is a package met by buildRemoteTree, named once the walk is
// done (see namePackages).
type walkedPackage struct {
	parentRel string
	node      storage.Node
}

// --- Remote tree: packages as virtual pointer files ---

// packageEntry is the remote tree's entry for package n, whose folder sits in
// parentRel: a virtual file at its pointer's path, which it also returns.
// preferRel, when it is one of the package's candidate names in the same
// folder and not taken, is kept, so a pointer named "Title (2).wdoc" stays so
// named. Otherwise the first candidate name taken reports free is used.
func (e *Engine) packageEntry(parentRel string, n storage.Node, preferRel string, taken func(rel string) bool) (storage.Node, string) {
	ext := e.kinds.Ext(n.PackageKind)
	join := func(name string) string {
		if parentRel == "" {
			return name
		}
		return parentRel + "/" + name
	}
	vrel := ""
	if preferRel != "" && parentOf(preferRel) == parentRel && isPointerNameFor(baseName(preferRel), n.Name, ext) && !taken(preferRel) {
		vrel = preferRel
	}
	for i := 1; vrel == ""; i++ {
		if cand := join(pointerName(n.Name, ext, i)); !taken(cand) {
			vrel = cand
		}
	}

	appURL := n.AppURL
	if appURL == "" {
		appURL = e.kinds.AppURL(n.PackageKind, n.ID)
	}
	b := EncodePointer(n.PackageKind, e.accountID, n.ID, appURL)
	_, md5sum := pointerDigests(b)

	v := n
	v.NodeType = "file"
	v.Name = baseName(vrel)
	v.Path = "/" + vrel
	v.SizeBytes = int64(len(b))
	v.Etag = pointerEtag(b)
	v.ContentMD5 = md5sum
	v.PkgTitle = n.Name
	v.PkgFolderRel = join(n.Name)
	v.Pointer = string(b)
	return v, vrel
}

// rawPackage turns a virtual pointer entry back into the package node it
// stands for (its own title, a folder), for packageEntry to name again.
func rawPackage(v storage.Node) storage.Node {
	r := v
	if v.PkgTitle != "" {
		r.Name = v.PkgTitle
	}
	r.NodeType = "folder"
	r.PkgTitle, r.PkgFolderRel, r.Pointer = "", "", ""
	return r
}

// namePackages adds the packages a walk met to files as virtual pointer
// entries. A kind the registry doesn't list makes it fetch the registry again
// first. A package keeps the name sync state records for it when it can; the
// rest take the first free candidate, in id order, so names are stable from
// one walk to the next.
func (e *Engine) namePackages(ctx context.Context, packages []walkedPackage, files, folders map[string]storage.Node) {
	if len(packages) == 0 {
		return
	}
	kinds := map[string]bool{}
	for _, p := range packages {
		kinds[p.node.PackageKind] = true
	}
	if _, err := e.kinds.EnsureKnown(ctx, kinds); err != nil {
		e.logf("%v", err)
	}

	stateRel := map[string]string{}
	if e.state != nil {
		for rel, en := range e.state.Entries {
			if en.PackageKind != "" {
				stateRel[en.NodeID] = rel
			}
		}
	}
	sort.Slice(packages, func(i, j int) bool { return packages[i].node.ID < packages[j].node.ID })

	takenBy := func(id string) func(string) bool {
		return func(rel string) bool {
			if f, ok := files[rel]; ok && f.ID != id {
				return true
			}
			_, isFolder := folders[rel]
			return isFolder
		}
	}
	// Names sync state already records go first, so a newcomer with the same
	// title never takes one from a package that had it.
	var rest []walkedPackage
	for _, p := range packages {
		prefer := stateRel[p.node.ID]
		if prefer == "" || parentOf(prefer) != p.parentRel || takenBy(p.node.ID)(prefer) ||
			!isPointerNameFor(baseName(prefer), p.node.Name, e.kinds.Ext(p.node.PackageKind)) {
			rest = append(rest, p)
			continue
		}
		v, vrel := e.packageEntry(p.parentRel, p.node, prefer, takenBy(p.node.ID))
		files[vrel] = v
	}
	for _, p := range rest {
		v, vrel := e.packageEntry(p.parentRel, p.node, "", takenBy(p.node.ID))
		files[vrel] = v
	}
}

// packageKindsIn lists the package kinds among nodes.
func packageKindsIn(nodes []storage.Node) map[string]bool {
	var kinds map[string]bool
	for _, n := range nodes {
		if n.IsPackage() && !n.IsDeleted {
			if kinds == nil {
				kinds = map[string]bool{}
			}
			kinds[n.PackageKind] = true
		}
	}
	return kinds
}

// --- Writing pointers locally ---

// writePointer writes package v's pointer at rel ("downloading" it: the bytes
// come from the node, not the network), and records it as synced. Marked as
// recently written so the watcher doesn't read it as a local edit. The file's
// modification time is set to the package's, which is cosmetic only.
func (e *Engine) writePointer(rel string, v storage.Node, localFiles map[string]int64, localDirs map[string]bool) error {
	abs := filepath.Join(e.folder, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return err
	}
	e.markRecentlyWritten(abs)
	tmp := abs + TmpSuffix
	if err := os.WriteFile(tmp, []byte(v.Pointer), 0o644); err != nil {
		return err
	}
	if !v.UpdatedAt.IsZero() {
		_ = os.Chtimes(tmp, v.UpdatedAt, v.UpdatedAt)
	}
	if err := os.Rename(tmp, abs); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	localFiles[rel] = int64(len(v.Pointer))
	if parent := parentOf(rel); parent != "" {
		localDirs[parent] = true
	}
	e.recordPointer(rel, v)
	return nil
}

// recordPointer records the pointer at rel as in sync with package v.
func (e *Engine) recordPointer(rel string, v storage.Node) {
	sha, _ := pointerDigests([]byte(v.Pointer))
	e.state.Entries[rel] = SyncEntry{
		RelPath:     rel,
		NodeID:      v.ID,
		RemoteEtag:  v.Etag,
		LocalHash:   sha,
		LocalSize:   int64(len(v.Pointer)),
		SyncedAt:    time.Now(),
		PackageKind: v.PackageKind,
	}
}

// freeAsidePath is where a local file at rel that has to make way is moved:
// "Name (copy).ext", then "Name (copy 2).ext", … whichever is free.
func freeAsidePath(rel string, localFiles map[string]int64, localDirs map[string]bool) string {
	cand := DupPath(rel)
	for i := 2; ; i++ {
		_, isFile := localFiles[cand]
		if !isFile && !localDirs[cand] {
			return cand
		}
		dir, base := parentOf(rel), baseName(rel)
		ext := filepath.Ext(base)
		cand = fmt.Sprintf("%s (copy %d)%s", strings.TrimSuffix(base, ext), i, ext)
		if dir != "" {
			cand = dir + "/" + cand
		}
	}
}

// moveLocalAside renames the local file at rel out of the way, returning
// where it went.
func (e *Engine) moveLocalAside(rel string, localFiles map[string]int64, localDirs map[string]bool) (string, error) {
	aside := freeAsidePath(rel, localFiles, localDirs)
	if err := os.Rename(filepath.Join(e.folder, filepath.FromSlash(rel)), filepath.Join(e.folder, filepath.FromSlash(aside))); err != nil {
		return "", err
	}
	localFiles[aside] = localFiles[rel]
	delete(localFiles, rel)
	return aside, nil
}

// --- File pass: a path where a package's pointer is, or was ---

// reconcilePackageFile is reconcileFile for a path where Brick has a package
// or sync state tracked one. handled false sends the caller on with the
// ordinary file rules, re-reading the maps this may have changed.
func (e *Engine) reconcilePackageFile(ctx context.Context, rel string, remoteFiles map[string]storage.Node, localFiles map[string]int64, localDirs map[string]bool) (handled bool, err error) {
	remoteNode, hasRemote := remoteFiles[rel]
	entry, hasEntry := e.state.Entries[rel]
	remotePkg := hasRemote && remoteNode.IsPackage()
	if !remotePkg && !(hasEntry && entry.PackageKind != "") {
		return false, nil
	}
	_, localExists := localFiles[rel]
	abs := filepath.Join(e.folder, filepath.FromSlash(rel))
	tracked := hasEntry && entry.PackageKind != "" && hasRemote && entry.NodeID == remoteNode.ID

	switch {
	case remotePkg && !localExists:
		if tracked {
			// A tracked pointer vanished, and reconcileLocalPointers found no
			// new pointer it moved to: the user deleted it. Trash the package
			// (restorable), as for a deleted file.
			if err := e.sc.Delete(ctx, remoteNode.ID); err != nil {
				return true, err
			}
			delete(e.state.Entries, rel)
			e.deleted.Add(1)
			e.logf(syncLogPrefix+"Trashed %s %s (deleted locally)", e.kinds.Noun(remoteNode.PackageKind), rel)
			e.publishPackageActivity("trash-package", rel, remoteNode.PackageKind)
			return true, nil
		}
		if err := e.writePointer(rel, remoteNode, localFiles, localDirs); err != nil {
			return true, err
		}
		e.downloaded.Add(1)
		e.logf(syncLogPrefix+"Added %s %s", e.kinds.Noun(remoteNode.PackageKind), rel)
		e.publishPackageActivity("add-package", rel, remoteNode.PackageKind)
		return true, nil

	case !remotePkg && localExists:
		// Tracked as a package's pointer, and the package is gone from here
		// (trashed, moved out, access revoked), or a file now has its path.
		p, isPointer := ReadPointerFile(abs)
		if !isPointer || p.NodeID != entry.NodeID {
			// No longer that pointer: the user put something else here. Forget
			// the pointer, and let the file rules sync what is here now.
			delete(e.state.Entries, rel)
			return false, nil
		}
		if err := os.Remove(abs); err != nil && !os.IsNotExist(err) {
			return true, err
		}
		delete(localFiles, rel)
		delete(e.state.Entries, rel)
		e.deleted.Add(1)
		e.logf(syncLogPrefix+"Removed %s %s (gone from Brick)", e.kinds.Noun(entry.PackageKind), rel)
		e.publishPackageActivity("remove-package", rel, entry.PackageKind)
		// A plain file may have taken its path in Brick: the file rules
		// download it.
		return !hasRemote, nil

	case remotePkg && localExists:
		data, readErr := os.ReadFile(abs)
		if readErr != nil {
			return true, readErr
		}
		if string(data) == remoteNode.Pointer {
			if !tracked || entry.RemoteEtag != remoteNode.Etag {
				e.recordPointer(rel, remoteNode)
			}
			return true, nil
		}
		if p, ok := ParsePointer(data); ok && p.NodeID == remoteNode.ID {
			// The same package's pointer with other bytes: edited locally, or
			// the package's link changed. A pointer has nothing to edit, so
			// write the canonical content back.
			if err := e.writePointer(rel, remoteNode, localFiles, localDirs); err != nil {
				return true, err
			}
			if tracked && entry.RemoteEtag == remoteNode.Etag {
				e.logf(syncLogPrefix+"Restored the link in %s (a %s's link can't be edited)", rel, e.kinds.Noun(remoteNode.PackageKind))
			}
			return true, nil
		}
		// Something else holds the pointer's name: keep both, the local file
		// under a new name (which the next pass syncs on its own).
		aside, err := e.moveLocalAside(rel, localFiles, localDirs)
		if err != nil {
			return true, err
		}
		if err := e.writePointer(rel, remoteNode, localFiles, localDirs); err != nil {
			return true, err
		}
		e.logf(syncLogPrefix+"Kept both: %s, and the local file that had its name as %s", rel, aside)
		e.publishActivity("keep-both", rel)
		return true, nil

	default:
		// Tracked as a pointer, gone locally, and no package here in Brick:
		// drop the entry. A plain file that took its path in Brick is then
		// downloaded by the file rules.
		delete(e.state.Entries, rel)
		return !hasRemote, nil
	}
}

// --- Local pointers: moves, renames, copies, restores ---

// pointerOp is what reconcileLocalPointers does about one new local pointer.
type pointerOp int

const (
	pointerMove    pointerOp = iota // move/rename the package to the pointer's place
	pointerCopy                     // copy the package there
	pointerRestore                  // take the package out of the trash, to there
	pointerReject                   // leave the file be: not a package of this account
	pointerRetry                    // couldn't find out (network); try again next pass
)

// pointerAction is one new local pointer and what to do about it.
type pointerAction struct {
	rel     string
	aside   bool // something else holds rel in Brick: move the local pointer aside first
	pointer *Pointer
	op      pointerOp
	fromRel string        // pointerMove: the vanished tracked pointer it matches ("" = from outside the synced tree)
	node    *storage.Node // the package as fetched, when it had to be
	err     error         // pointerRetry's cause
}

// planLocalPointers decides, for each new pointer file among candidates (nil:
// every local file), what it means. A new pointer is one sync state doesn't
// track as that package's pointer at that path. Reads only: the dry run
// shows the plan, and reconcileLocalPointers carries it out.
//
//   - Its package's tracked pointer vanished this pass: the user moved or
//     renamed the pointer, so move or rename the package.
//   - Its package's tracked pointer is still in place: the user copied it,
//     so copy the package.
//   - Untracked, and the package is in the trash: restore it to here.
//   - Untracked and live: a move if the package sits outside the synced
//     tree, otherwise a copy.
//   - Another account's, gone, or not a package: leave the file, never upload.
func (e *Engine) planLocalPointers(ctx context.Context, candidates []string, remoteFiles map[string]storage.Node, localFiles map[string]int64) []pointerAction {
	vanished := map[string]string{} // package id -> rel of its tracked pointer, now missing locally
	present := map[string]bool{}    // package ids whose tracked pointer is still in place
	for rel, en := range e.state.Entries {
		if en.PackageKind == "" || isExcludedPath(rel, e.excludeDirs) {
			continue
		}
		if _, ok := localFiles[rel]; ok {
			present[en.NodeID] = true
		} else if r, ok := remoteFiles[rel]; ok && r.ID == en.NodeID {
			vanished[en.NodeID] = rel
		}
	}

	if candidates == nil {
		candidates = make([]string, 0, len(localFiles))
		for rel := range localFiles {
			candidates = append(candidates, rel)
		}
	}
	sort.Strings(candidates)

	var actions []pointerAction
	for _, rel := range candidates {
		size, ok := localFiles[rel]
		if !ok || size >= PointerMaxBytes || isExcludedPath(rel, e.excludeDirs) || isIgnoredPath(rel) {
			continue
		}
		p, isPointer := ReadPointerFile(filepath.Join(e.folder, filepath.FromSlash(rel)))
		if !isPointer {
			continue
		}
		if en, ok := e.state.Entries[rel]; ok && en.PackageKind != "" && en.NodeID == p.NodeID {
			continue // already this package's pointer; the file pass keeps it so
		}
		a := pointerAction{rel: rel, pointer: p}
		if r, ok := remoteFiles[rel]; ok {
			if r.ID == p.NodeID {
				continue // already where Brick has it; the file pass records it
			}
			a.aside = true
		}
		switch {
		case p.AccountID != e.accountID:
			a.op = pointerReject
		case vanished[p.NodeID] != "":
			a.op, a.fromRel = pointerMove, vanished[p.NodeID]
			delete(vanished, p.NodeID)
			present[p.NodeID] = true
		case present[p.NodeID]:
			a.op = pointerCopy
		default:
			node, err := e.sc.GetNodeIncludingTrashed(ctx, p.NodeID)
			switch code := storage.StatusCode(err); {
			case err != nil && (code == http.StatusNotFound || code == http.StatusForbidden || code == http.StatusBadRequest):
				a.op = pointerReject
			case err != nil:
				a.op, a.err = pointerRetry, err
			case !node.IsPackage():
				a.op = pointerReject
			case node.IsDeleted:
				a.op, a.node = pointerRestore, node
			default:
				a.node = node
				if inTree, ok := e.remoteTreeIDToRel[node.ID]; ok && !isExcludedPath(inTree, e.excludeDirs) {
					a.op = pointerCopy
				} else {
					a.op = pointerMove // in from outside every synced path
				}
				present[p.NodeID] = true
			}
		}
		actions = append(actions, a)
	}
	return actions
}

// dryRunLabel is how DryRun reports a.
func (e *Engine) dryRunLabel(a pointerAction) string {
	noun := e.kinds.NounTitle(a.pointer.Kind)
	var label string
	switch a.op {
	case pointerMove:
		if a.fromRel != "" {
			label = fmt.Sprintf("%s to be moved in Brick (from %s).", noun, a.fromRel)
		} else {
			label = fmt.Sprintf("%s to be moved here in Brick.", noun)
		}
	case pointerCopy:
		label = fmt.Sprintf("%s to be copied in Brick.", noun)
	case pointerRestore:
		label = fmt.Sprintf("%s to be restored from the trash, to here.", noun)
	case pointerReject:
		label = fmt.Sprintf("Not a %s in this account. Left here, not uploaded.", e.kinds.Noun(a.pointer.Kind))
	default:
		label = fmt.Sprintf("Could not be checked: %v", a.err)
	}
	if a.aside {
		label += " (Renamed aside first: something else has its name in Brick.)"
	}
	return label
}

// reconcileLocalPointers carries out planLocalPointers' plan. It runs before
// any folder or file is trashed in a pass, so a pointer moved along with its
// folder, or to another folder, moves its package rather than having it
// trashed with the old folder. failed reports a pointer it couldn't settle,
// for the pass not to count as converged.
func (e *Engine) reconcileLocalPointers(ctx context.Context, candidates []string, remoteFiles map[string]storage.Node, localFiles map[string]int64, localDirs map[string]bool, remoteFolders map[string]storage.Node, folderID map[string]string) (failed bool, err error) {
	for rel, id := range e.rejectedPointers {
		if _, ok := localFiles[rel]; !ok {
			delete(e.rejectedPointers, rel)
		} else if en, ok := e.state.Entries[rel]; ok && en.NodeID == id {
			delete(e.rejectedPointers, rel)
		}
	}
	for _, a := range e.planLocalPointers(ctx, candidates, remoteFiles, localFiles) {
		if err := e.checkInterrupted(ctx); err != nil {
			return failed, err
		}
		if a.op == pointerRetry {
			failed = true
			e.logf("could not check %s: %v", a.rel, a.err)
			continue
		}
		if a.aside {
			// Something else has this name in Brick: move the pointer out of
			// its way, then act on it there. The file pass then brings back
			// what Brick has at rel.
			aside, err := e.moveLocalAside(a.rel, localFiles, localDirs)
			if err != nil {
				failed = true
				e.logf("move %s aside: %v", a.rel, err)
				continue
			}
			delete(e.state.Entries, a.rel)
			a.rel = aside
		}
		var opErr error
		switch a.op {
		case pointerReject:
			e.rejectPointer(a.rel, a.pointer)
		case pointerCopy:
			opErr = e.copyPackageTo(ctx, a, remoteFiles, localFiles, localDirs, remoteFolders, folderID)
		default:
			opErr = e.movePackageTo(ctx, a, remoteFiles, localFiles, localDirs, remoteFolders, folderID)
		}
		if opErr != nil {
			if errors.Is(opErr, auth.ErrSessionExpired) {
				return true, opErr
			}
			failed = true
			e.logf("sync %s: %v", a.rel, opErr)
		}
	}
	return failed, nil
}

// isUnsyncablePointer reports whether the local file at rel, about to be
// uploaded, is a pointer file — which is never uploaded (Brick would refuse
// it). reconcileLocalPointers has acted on it, will once it can, or reports
// it here as not one this client can act on.
func (e *Engine) isUnsyncablePointer(rel string, localFiles map[string]int64) bool {
	if size, ok := localFiles[rel]; !ok || size >= PointerMaxBytes {
		return false
	}
	p, ok := ReadPointerFile(filepath.Join(e.folder, filepath.FromSlash(rel)))
	if !ok {
		return false
	}
	if p.AccountID != e.accountID {
		e.rejectPointer(rel, p)
	}
	return true
}

// rejectPointer reports, once, a pointer this client won't act on.
func (e *Engine) rejectPointer(rel string, p *Pointer) {
	if e.rejectedPointers == nil {
		e.rejectedPointers = map[string]string{}
	}
	if e.rejectedPointers[rel] == p.NodeID {
		return
	}
	e.rejectedPointers[rel] = p.NodeID
	e.logf(syncLogPrefix+"%s: not a %s in this account. Left here, not uploaded.", rel, e.kinds.Noun(p.Kind))
	e.publishPackageActivity("reject-pointer", rel, p.Kind)
}

// pointerTitle is the title a pointer at rel gives package src: src's own
// title while the name is one of its candidates ("Title (2).wdoc" in a folder
// with another "Title"), otherwise the name without its pointer extension.
func (e *Engine) pointerTitle(rel, srcTitle, kind string) string {
	if isPointerNameFor(baseName(rel), srcTitle, e.kinds.Ext(kind)) {
		return srcTitle
	}
	return e.kinds.TitleFromPointerName(baseName(rel), kind)
}

// placePackage records package node (as Brick now has it, in folder
// parentOf(rel)) at the pointer the user put at rel: the remote tree, the
// sync state, and the local file, renamed when Brick's name for it differs
// and rewritten when its bytes do.
func (e *Engine) placePackage(rel string, node storage.Node, remoteFiles map[string]storage.Node, localFiles map[string]int64, localDirs map[string]bool) (string, error) {
	if old, ok := e.remoteTreeIDToRel[node.ID]; ok {
		if f, ok := remoteFiles[old]; ok && f.ID == node.ID {
			delete(remoteFiles, old)
		}
	}
	v, vrel := e.packageEntry(parentOf(rel), node, rel, func(r string) bool {
		if f, ok := remoteFiles[r]; ok && f.ID != node.ID {
			return true
		}
		_, isFile := localFiles[r]
		return r != rel && isFile
	})
	remoteFiles[vrel] = v
	e.remoteTreeIDToRel[node.ID] = vrel
	if vrel != rel {
		if err := os.Rename(filepath.Join(e.folder, filepath.FromSlash(rel)), filepath.Join(e.folder, filepath.FromSlash(vrel))); err != nil {
			return rel, err
		}
		localFiles[vrel] = localFiles[rel]
		delete(localFiles, rel)
	}
	data, _ := os.ReadFile(filepath.Join(e.folder, filepath.FromSlash(vrel)))
	if string(data) != v.Pointer {
		return vrel, e.writePointer(vrel, v, localFiles, localDirs)
	}
	e.recordPointer(vrel, v)
	return vrel, nil
}

// movePackageTo moves (pointerMove) or restores (pointerRestore) the package
// a.pointer names to the folder a.rel is in, titled after a.rel's name. With
// nothing to change in Brick (a pointer renamed only in its extension, say),
// it sends nothing.
func (e *Engine) movePackageTo(ctx context.Context, a pointerAction, remoteFiles map[string]storage.Node, localFiles map[string]int64, localDirs map[string]bool, remoteFolders map[string]storage.Node, folderID map[string]string) error {
	var src storage.Node
	switch {
	case a.fromRel != "":
		src = rawPackage(remoteFiles[a.fromRel])
	case a.node != nil:
		src = *a.node
	default:
		return fmt.Errorf("no package to move")
	}
	kind, noun := src.PackageKind, e.kinds.Noun(src.PackageKind)
	destID, err := e.ensureRemoteFolder(ctx, parentOf(a.rel), remoteFolders, folderID)
	if err != nil {
		return err
	}
	title := e.pointerTitle(a.rel, src.Name, kind)

	node := src
	if a.op == pointerRestore {
		restored, err := e.sc.RestoreNode(ctx, src.ID, destID)
		if err != nil {
			return err
		}
		node = *restored
	}
	if node.ParentID != destID || node.Name != title {
		parent := ""
		if node.ParentID != destID {
			parent = destID
		}
		moved, err := storage.WithFreeTitle(title, func(name string) (*storage.Node, error) {
			if name == node.Name {
				name = ""
			}
			return e.sc.UpdateNode(ctx, src.ID, name, parent)
		})
		if storage.StatusCode(err) == http.StatusBadRequest && parent != "" {
			// The title isn't one Brick takes: move it, keeping its title.
			moved, err = e.sc.UpdateNode(ctx, src.ID, "", parent)
		}
		if err != nil && storage.StatusCode(err) != http.StatusBadRequest {
			return err
		}
		if moved != nil {
			node = *moved
		}
	}

	if a.fromRel != "" {
		delete(e.state.Entries, a.fromRel)
	}
	vrel, err := e.placePackage(a.rel, node, remoteFiles, localFiles, localDirs)
	if err != nil {
		return err
	}
	e.moved.Add(1)
	switch {
	case a.op == pointerRestore:
		e.logf(syncLogPrefix+"Restored %s %s from the trash", noun, vrel)
	case a.fromRel == "":
		e.logf(syncLogPrefix+"Moved %s %s here in Brick", noun, vrel)
	case parentOf(a.fromRel) == parentOf(vrel):
		e.logf(syncLogPrefix+"Renamed %s %s to %s in Brick", noun, a.fromRel, baseName(vrel))
	default:
		e.logf(syncLogPrefix+"Moved %s %s to %s in Brick", noun, a.fromRel, vrel)
	}
	e.publishPackageActivity("move-package", vrel, kind)
	return nil
}

// copyPackageTo copies the package a.pointer names to the folder a.rel is in,
// titled after a.rel's name, and rewrites the pointer there to name the copy.
// If the package's app can't clone it, the copied pointer is removed.
func (e *Engine) copyPackageTo(ctx context.Context, a pointerAction, remoteFiles map[string]storage.Node, localFiles map[string]int64, localDirs map[string]bool, remoteFolders map[string]storage.Node, folderID map[string]string) error {
	srcTitle, kind := "", a.pointer.Kind
	if rel, ok := e.remoteTreeIDToRel[a.pointer.NodeID]; ok {
		if f, ok := remoteFiles[rel]; ok && f.ID == a.pointer.NodeID {
			srcTitle, kind = f.PkgTitle, f.PackageKind
		}
	}
	if srcTitle == "" && a.node != nil {
		srcTitle, kind = a.node.Name, a.node.PackageKind
	}
	noun := e.kinds.Noun(kind)
	destID, err := e.ensureRemoteFolder(ctx, parentOf(a.rel), remoteFolders, folderID)
	if err != nil {
		return err
	}
	title := e.pointerTitle(a.rel, srcTitle, kind)
	copied, err := storage.WithFreeTitle(title, func(name string) (*storage.Node, error) {
		return e.sc.CopyNode(ctx, a.pointer.NodeID, destID, name)
	})
	if storage.StatusCode(err) == http.StatusBadGateway {
		if rmErr := os.Remove(filepath.Join(e.folder, filepath.FromSlash(a.rel))); rmErr == nil {
			delete(localFiles, a.rel)
		}
		e.logf(syncLogPrefix+"Could not copy %s %s: its app couldn't clone it. Removed the copied link.", noun, a.rel)
		e.publishPackageActivity("copy-package-failed", a.rel, kind)
		return nil
	}
	if err != nil {
		return err
	}
	vrel, err := e.placePackage(a.rel, *copied, remoteFiles, localFiles, localDirs)
	if err != nil {
		return err
	}
	e.uploaded.Add(1)
	e.logf(syncLogPrefix+"Copied %s to %s in Brick", noun, vrel)
	e.publishPackageActivity("copy-package", vrel, kind)
	return nil
}

// --- Migrating from a client that synced packages as folders ---

// migratePackageFolders cleans up after a client from before packages, which
// walked into a package and synced its assets as a local folder named after
// its title. For each package whose folder sync state still records:
//
//  1. drop the state entries for that folder and everything in it, so the
//     passes never read the assets as deleted on either side;
//  2. delete the local folder when it holds only the files that client
//     downloaded, unchanged; otherwise move it aside as "<title> (old copy)",
//     so nothing local is lost.
//
// The pointer is then written by the file pass. With dryRun, it changes only
// state (never saved by a dry run) and localFiles, and returns what it would
// do. changedDisk reports whether it moved or deleted anything locally.
func (e *Engine) migratePackageFolders(remoteFiles map[string]storage.Node, localFiles map[string]int64, dryRun bool) (notes []Change, changedDisk bool) {
	var folders []string
	pkgOf := map[string]storage.Node{}
	for _, n := range remoteFiles {
		if n.IsPackage() && n.PkgFolderRel != "" && e.state.Folders[n.PkgFolderRel] {
			if _, dup := pkgOf[n.PkgFolderRel]; !dup {
				folders = append(folders, n.PkgFolderRel)
			}
			pkgOf[n.PkgFolderRel] = n
		}
	}
	sort.Strings(folders)
	for _, f := range folders {
		pkg := pkgOf[f]
		noun := e.kinds.Noun(pkg.PackageKind)
		under := func(rel string) bool { return rel == f || strings.HasPrefix(rel, f+"/") }
		for rel := range e.state.Folders {
			if under(rel) {
				delete(e.state.Folders, rel)
				delete(e.state.FolderIDs, rel)
			}
		}
		synced := map[string]string{} // rel -> hash when downloaded
		for rel, en := range e.state.Entries {
			if under(rel) {
				synced[rel] = en.LocalHash
				delete(e.state.Entries, rel)
			}
		}

		abs := filepath.Join(e.folder, filepath.FromSlash(f))
		if info, err := os.Lstat(abs); err != nil || !info.IsDir() {
			continue
		}
		unchanged := true
		_ = filepath.WalkDir(abs, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				unchanged = false
				return filepath.SkipAll
			}
			if d.IsDir() || isIgnoredName(d.Name()) {
				return nil
			}
			rel := filepath.ToSlash(mustRel(e.folder, p))
			want, ok := synced[rel]
			if !ok || want == "" {
				unchanged = false
				return filepath.SkipAll
			}
			if h, err := hashFile(p); err != nil || h != want {
				unchanged = false
				return filepath.SkipAll
			}
			return nil
		})
		aside := f + " (old copy)"
		for i := 2; ; i++ {
			if _, err := os.Lstat(filepath.Join(e.folder, filepath.FromSlash(aside))); errors.Is(err, fs.ErrNotExist) {
				break
			}
			aside = fmt.Sprintf("%s (old copy %d)", f, i)
		}
		for rel := range localFiles {
			if under(rel) {
				delete(localFiles, rel)
			}
		}
		if dryRun {
			label := fmt.Sprintf("Old copy of %s %q's contents, to be removed locally.", noun, pkg.PkgTitle)
			if !unchanged {
				label = fmt.Sprintf("Old copy of %s %q's contents, with local changes: to be kept as %s/.", noun, pkg.PkgTitle, aside)
			}
			notes = append(notes, Change{RelPath: f + "/", Label: label})
			continue
		}
		changedDisk = true
		if unchanged {
			if err := os.RemoveAll(abs); err != nil {
				e.logf("remove %s: %v", f, err)
				continue
			}
			e.logf(syncLogPrefix+"Removed %s/, an old copy of %s %q's contents (it's now %s)", f, noun, pkg.PkgTitle, strings.TrimPrefix(pkg.Path, "/"))
			continue
		}
		if err := os.Rename(abs, filepath.Join(e.folder, filepath.FromSlash(aside))); err != nil {
			e.logf("move %s aside: %v", f, err)
			continue
		}
		e.logf(syncLogPrefix+"Kept %s/ as %s/: an old copy of %s %q's contents, with local changes (it's now %s)", f, aside, noun, pkg.PkgTitle, strings.TrimPrefix(pkg.Path, "/"))
		e.publishActivity("keep-both", aside)
	}
	return notes, changedDisk
}

// --- Dry run ---

// planDryRunPointers fills e.dryRunPointerLabels from planLocalPointers, for
// dryRunClassify: a label for each new pointer, and "" (nothing to report)
// for a vanished pointer a new one is a move of.
func (e *Engine) planDryRunPointers(ctx context.Context, remoteFiles map[string]storage.Node, localFiles map[string]int64) {
	e.dryRunPointerLabels = map[string]string{}
	for _, a := range e.planLocalPointers(ctx, nil, remoteFiles, localFiles) {
		e.dryRunPointerLabels[a.rel] = e.dryRunLabel(a)
		if a.op == pointerMove && a.fromRel != "" {
			e.dryRunPointerLabels[a.fromRel] = ""
		}
	}
}

// dryRunPackageLabel is dryRunClassify for a path where Brick has a package
// or sync state tracked one; handled false for any other path.
func (e *Engine) dryRunPackageLabel(rel string, remoteFiles map[string]storage.Node, localFiles map[string]int64) (label string, ok, handled bool) {
	if label, planned := e.dryRunPointerLabels[rel]; planned {
		return label, label != "", true
	}
	remoteNode, hasRemote := remoteFiles[rel]
	entry, hasEntry := e.state.Entries[rel]
	remotePkg := hasRemote && remoteNode.IsPackage()
	if !remotePkg && !(hasEntry && entry.PackageKind != "") {
		return "", false, false
	}
	_, localExists := localFiles[rel]
	abs := filepath.Join(e.folder, filepath.FromSlash(rel))
	kind := remoteNode.PackageKind
	if !remotePkg {
		kind = entry.PackageKind
	}
	noun := e.kinds.NounTitle(kind)
	switch {
	case remotePkg && !localExists:
		if hasEntry && entry.PackageKind != "" && entry.NodeID == remoteNode.ID {
			return noun + " to be trashed in Brick. Its link was deleted locally.", true, true
		}
		return noun + " to be added as a link.", true, true
	case !remotePkg && localExists:
		if p, isPointer := ReadPointerFile(abs); isPointer && p.NodeID == entry.NodeID {
			return "To be removed locally. " + noun + " gone from Brick.", true, true
		}
		return "", false, false
	case remotePkg && localExists:
		data, err := os.ReadFile(abs)
		if err != nil {
			return fmt.Sprintf("Could not be checked: %v", err), true, true
		}
		if string(data) == remoteNode.Pointer {
			return "", false, true
		}
		if p, isPointer := ParsePointer(data); isPointer && p.NodeID == remoteNode.ID {
			return "Link to be rewritten. A " + e.kinds.Noun(kind) + "'s link can't be edited.", true, true
		}
		return "To be kept as both: the local file renamed aside, and a link to the " + e.kinds.Noun(kind) + " here.", true, true
	default:
		return "", false, true
	}
}
