package syncengine

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/webbite-io/brick-wails/internal/storage"
	"github.com/webbite-io/brick-wails/internal/testutil/fakestorage"
)

// Ported from brick-cli cmd/brick/sync_packages_test.go @ 3f4ebe5, against
// fakestorage instead of the CLI's own fake. Each case maps to the going-live
// plan's test plan (section 8).

// testSheet is a made-up second kind, configured only in the fake's
// registry: no client code knows it (plan case 18).
var testSheet = fakestorage.PackageKind{Kind: "test.sheet", Noun: "sheet", PointerExt: ".wsheet"}

// newPkgFixture is newFixture with the given kinds in the fake's registry.
func newPkgFixture(t *testing.T, kinds ...fakestorage.PackageKind) *fixture {
	t.Helper()
	f := newFixture(t, nil)
	f.fs.SetPackageKinds(kinds...)
	return f
}

// fullPass is a pass that walks both sides, as ForceReconcile's does.
func (f *fixture) fullPass() {
	f.t.Helper()
	if err := f.eng.reconcileAll(context.Background(), true, localScope{unknown: true}); err != nil {
		f.t.Fatalf("reconcileAll: %v", err)
	}
}

func (f *fixture) abs(rel string) string { return f.folder + "/" + rel }

func (f *fixture) pointer(rel string) *Pointer {
	f.t.Helper()
	p, ok := ReadPointerFile(f.abs(rel))
	if !ok {
		f.t.Fatalf("%s is not a pointer file", rel)
	}
	return p
}

func (f *fixture) rename(from, to string) {
	f.t.Helper()
	if err := os.MkdirAll(parentDir(f.abs(to)), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Rename(f.abs(from), f.abs(to)); err != nil {
		f.t.Fatal(err)
	}
}

func parentDir(abs string) string { return abs[:strings.LastIndex(abs, "/")] }

func (f *fixture) wantWrites(want ...string) {
	f.t.Helper()
	got := f.fs.TakeWrites()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		f.t.Fatalf("writes to Brick:\n  got  %q\n  want %q", got, want)
	}
}

// --- Pointer format ---

func TestPointerFormat(t *testing.T) {
	b := EncodePointer("writer.doc", "acct", "node", "https://w.example/d/node?a=1&b=2")
	want := `{"type":"webbite.package","kind":"writer.doc","v":1,"accountId":"acct","nodeId":"node","url":"https://w.example/d/node?a=1&b=2"}` + "\n"
	if string(b) != want {
		t.Fatalf("EncodePointer:\n got %s\nwant %s", b, want)
	}
	p, ok := ParsePointer(append([]byte("\xef\xbb\xbf  "), b...))
	if !ok || p.NodeID != "node" || p.Kind != "writer.doc" {
		t.Fatalf("ParsePointer = %+v, %v", p, ok)
	}
	for _, bad := range []string{"", "[]", `{"type":"other"}`, "not json", `{"type":"webbite.package"` + strings.Repeat(" ", PointerMaxBytes) + "}"} {
		if _, ok := ParsePointer([]byte(bad)); ok {
			t.Errorf("ParsePointer(%.30q) = ok, want not a pointer", bad)
		}
	}
	// Unknown fields from a later format are ignored.
	if _, ok := ParsePointer([]byte(`{"type":"webbite.package","v":2,"nodeId":"x","extra":true}`)); !ok {
		t.Error("a pointer with an unknown field was not recognised")
	}
}

func TestPointerNames(t *testing.T) {
	if got := pointerName("Report", ".wdoc", 1); got != "Report.wdoc" {
		t.Errorf("pointerName 1 = %q", got)
	}
	if got := pointerName("a/b", ".wdoc", 2); got != "a_b (2).wdoc" {
		t.Errorf("pointerName 2 = %q", got)
	}
	for name, want := range map[string]bool{"Report.wdoc": true, "Report (2).wdoc": true, "Report (1).wdoc": false, "Report (02).wdoc": false, "Report (x).wdoc": false, "Other.wdoc": false, "Report.webbite": false} {
		if got := isPointerNameFor(name, "Report", ".wdoc"); got != want {
			t.Errorf("isPointerNameFor(%q) = %v, want %v", name, got, want)
		}
	}
	var kinds *storage.PackageKinds // knows no kinds
	if got := kinds.TitleFromPointerName("Plan.WEBBITE", "x.y"); got != "Plan" {
		t.Errorf("TitleFromPointerName = %q, want Plan", got)
	}
	if got := kinds.Ext("x.y"); got != storage.FallbackPointerExt {
		t.Errorf("Ext of an unknown kind = %q", got)
	}
}

func TestPointerURL(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, b []byte) string {
		p := dir + "/" + name
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if u, err := PointerURL(write("a.wdoc", EncodePointer("writer.doc", "acct", "n", "https://w.example/d/n"))); err != nil || u != "https://w.example/d/n" {
		t.Errorf("PointerURL = %q, %v", u, err)
	}
	if _, err := PointerURL(write("b.wdoc", EncodePointer("writer.doc", "acct", "n", "file:///etc/passwd"))); err != ErrPointerNoURL {
		t.Errorf("PointerURL of a file: URL = %v, want ErrPointerNoURL", err)
	}
	if _, err := PointerURL(write("c.txt", []byte("hello"))); err != ErrNotAPointer {
		t.Errorf("PointerURL of a text file = %v, want ErrNotAPointer", err)
	}
}

// --- Remote -> local (plan cases 1–4) ---

func TestPackageSyncsAsPointer(t *testing.T) {
	f := newPkgFixture(t, fakestorage.WriteDoc)
	f.fs.Mkdir("Docs")
	pkg := f.fs.PutPackage("Docs/Report", "writer.doc", map[string]string{"image.png": "image"})
	f.reconcile()

	p := f.pointer("Docs/Report.wdoc")
	if p.NodeID != pkg || p.AccountID != "acct-1" || p.URL != fakestorage.AppURLBase+pkg || p.Kind != "writer.doc" {
		t.Fatalf("pointer = %+v", p)
	}
	if f.localExists("Docs/Report") {
		t.Fatal("the package was synced as a folder")
	}
	if en := f.eng.State().Entries["Docs/Report.wdoc"]; en.NodeID != pkg || en.PackageKind != "writer.doc" {
		t.Fatalf("entry = %+v", en)
	}
	f.reconcile()
	f.wantWrites()
	if !f.sink.has("add-package:Docs/Report.wdoc") {
		t.Error("no add-package activity")
	}

	// Renamed in Brick: the pointer follows. Trashed: it goes. Restored: back.
	f.fs.Rename("Docs/Report", "Final")
	f.reconcile()
	if f.localExists("Docs/Report.wdoc") || f.pointer("Docs/Final.wdoc").NodeID != pkg {
		t.Fatal("rename in Brick wasn't mirrored")
	}
	f.fs.SetTrashed(pkg, true)
	f.reconcile()
	if f.localExists("Docs/Final.wdoc") {
		t.Fatal("pointer to a trashed package was kept")
	}
	f.fs.SetTrashed(pkg, false)
	f.reconcile()
	f.pointer("Docs/Final.wdoc")
	f.fullPass()
	f.wantWrites()

	// Never walked into, nor its assets downloaded.
	if n := f.fs.Requests("GET /nodes/" + pkg + "/children"); n != 0 {
		t.Errorf("listed the package's contents %d times", n)
	}
	if n := f.fs.Requests("GET /files/"); n != 0 {
		t.Errorf("downloaded %d files", n)
	}
}

func TestSameTitlesGetStableNames(t *testing.T) {
	f := newPkgFixture(t, fakestorage.WriteDoc)
	b := f.fs.PutPackage("Notes", "writer.doc", nil)
	c := f.fs.PutPackage("Notes", "writer.doc", nil)
	f.reconcile()
	if f.pointer("Notes.wdoc").NodeID != b || f.pointer("Notes (2).wdoc").NodeID != c {
		t.Fatal("same-title packages not named Notes.wdoc and Notes (2).wdoc")
	}
	// A newcomer whose id sorts first ("n10" < "n2") never takes a name
	// already given, by the delta or by a walk.
	for i := 0; i < 7; i++ {
		f.fs.Mkdir(fmt.Sprintf("pad%d", i))
	}
	a := f.fs.PutPackage("Notes", "writer.doc", nil)
	if !(a < c) {
		t.Fatalf("precondition: newcomer id %s should sort before %s", a, c)
	}
	f.reconcile()
	f.fullPass()
	if f.pointer("Notes.wdoc").NodeID != b || f.pointer("Notes (2).wdoc").NodeID != c || f.pointer("Notes (3).wdoc").NodeID != a {
		t.Fatal("names changed when a third package with the same title appeared")
	}
	f.wantWrites()
}

// --- Local -> remote (plan cases 5–12) ---

// TestLocalPointerRenameAndMove runs for Write documents and for a second
// kind only the fake's registry knows (plan case 18).
func TestLocalPointerRenameAndMove(t *testing.T) {
	for _, kind := range []fakestorage.PackageKind{fakestorage.WriteDoc, testSheet} {
		t.Run(kind.Kind, func(t *testing.T) {
			ext := kind.PointerExt
			f := newPkgFixture(t, fakestorage.WriteDoc, testSheet)
			other := f.fs.Mkdir("Other")
			pkg := f.fs.PutPackage("A", kind.Kind, map[string]string{"img.png": "image"})
			f.reconcile()
			f.wantWrites()

			f.rename("A"+ext, "B"+ext)
			f.reconcile()
			f.wantWrites(`PATCH /nodes/` + pkg + ` {"name":"B"}`)
			if n, _ := f.fs.Node(pkg); n.Name != "B" || n.IsDeleted {
				t.Fatalf("package after rename: %+v", n)
			}

			f.rename("B"+ext, "Other/B"+ext)
			f.reconcile()
			f.wantWrites(`PATCH /nodes/` + pkg + ` {"parentId":"` + other + `"}`)
			if n, _ := f.fs.Node(pkg); n.ParentID != other || n.IsDeleted {
				t.Fatalf("package after move: %+v", n)
			}

			// Into a new local folder, along with it: the folder is created,
			// the package moved, nothing trashed but the old folder.
			f.rename("Other", "New/Other")
			f.reconcile()
			newID, newOther := f.fs.ID("New"), f.fs.ID("New/Other")
			if n, _ := f.fs.Node(pkg); n.IsDeleted || n.ParentID != newOther {
				t.Fatalf("package after its folder moved locally: %+v", n)
			}
			f.pointer("New/Other/B" + ext)
			// The package is moved out of the old folder before that is trashed.
			f.wantWrites(`POST /nodes {"name":"New","parentId":"root"}`, `POST /nodes {"name":"Other","parentId":"`+newID+`"}`,
				`PATCH /nodes/`+pkg+` {"parentId":"`+newOther+`"}`, `DELETE /nodes/`+other)
			f.reconcile()
			f.fullPass()
			f.wantWrites()

			// An extension-only rename changes nothing in Brick, and is put back.
			f.rename("New/Other/B"+ext, "New/Other/B.webbite")
			f.reconcile()
			f.wantWrites()
			if !f.localExists("New/Other/B"+ext) || f.localExists("New/Other/B.webbite") {
				t.Fatal("extension-only rename wasn't put back")
			}
			if n, _ := f.fs.Node(pkg); n.Name != "B" || n.IsDeleted {
				t.Fatalf("package at the end: %+v", n)
			}
		})
	}
}

func TestLocalPointerCopyDeleteAndRestore(t *testing.T) {
	f := newPkgFixture(t, fakestorage.WriteDoc)
	pkg := f.fs.PutPackage("Plan", "writer.doc", map[string]string{"img.png": "image"})
	f.reconcile()

	data, _ := os.ReadFile(f.abs("Plan.wdoc"))
	if err := os.WriteFile(f.abs("Plan copy.wdoc"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	f.reconcile()
	f.wantWrites(`POST /nodes/` + pkg + `/copy {"name":"Plan copy","parentId":"root"}`)
	copyID := f.fs.ID("Plan copy")
	if p := f.pointer("Plan copy.wdoc"); copyID == "" || p.NodeID != copyID || p.URL != fakestorage.AppURLBase+copyID {
		t.Fatalf("copied pointer = %+v, want the copy %q", p, copyID)
	}
	if f.pointer("Plan.wdoc").NodeID != pkg {
		t.Fatal("the original pointer changed")
	}
	if n, _ := f.fs.Node(copyID); n.PackageKind != "writer.doc" {
		t.Fatalf("the copy isn't a package: %+v", n)
	}
	f.reconcile()
	f.wantWrites()

	// Deleted: trashed, restorably.
	saved, _ := os.ReadFile(f.abs("Plan.wdoc"))
	if err := os.Remove(f.abs("Plan.wdoc")); err != nil {
		t.Fatal(err)
	}
	f.reconcile()
	f.wantWrites(`DELETE /nodes/` + pkg)
	if n, _ := f.fs.Node(pkg); !n.IsDeleted {
		t.Fatal("deleting the pointer didn't trash the package")
	}

	// Moved back in later (it was moved out of the sync folder): restored.
	if err := os.WriteFile(f.abs("Back.wdoc"), saved, 0o644); err != nil {
		t.Fatal(err)
	}
	f.reconcile()
	f.wantWrites(`POST /nodes/`+pkg+`/restore {"parentId":"root"}`, `PATCH /nodes/`+pkg+` {"name":"Back"}`)
	if n, _ := f.fs.Node(pkg); n.IsDeleted || n.Name != "Back" {
		t.Fatalf("package after restore: %+v", n)
	}
	f.reconcile()
	f.wantWrites()
}

func TestCopyCloneFailureDropsThePointer(t *testing.T) {
	f := newPkgFixture(t, fakestorage.WriteDoc)
	f.fs.PutPackage("Plan", "writer.doc", nil)
	f.reconcile()
	f.fs.SetCopyStatus(http.StatusBadGateway)
	data, _ := os.ReadFile(f.abs("Plan.wdoc"))
	_ = os.WriteFile(f.abs("Dup.wdoc"), data, 0o644)
	f.reconcile()
	if f.localExists("Dup.wdoc") {
		t.Fatal("pointer of a failed copy was kept")
	}
	if !f.sink.has("copy-package-failed:Dup.wdoc") {
		t.Error("no copy-package-failed activity")
	}
	f.fs.TakeWrites()
	f.reconcile()
	f.wantWrites()
}

func TestForeignAndEditedPointers(t *testing.T) {
	f := newPkgFixture(t, fakestorage.WriteDoc)
	pkg := f.fs.PutPackage("Mine", "writer.doc", nil)
	f.reconcile()

	// Another account's pointer, and one to a package that is gone: nothing
	// is uploaded or changed.
	_ = os.WriteFile(f.abs("Theirs.wdoc"), EncodePointer("writer.doc", "acct-2", "x", "https://w/x"), 0o644)
	_ = os.WriteFile(f.abs("Gone.wdoc"), EncodePointer("writer.doc", "acct-1", "purged", "https://w/p"), 0o644)
	// Edited: written back.
	_ = os.WriteFile(f.abs("Mine.wdoc"), []byte(`{"type":"webbite.package","nodeId":"`+pkg+`","note":"hi"}`), 0o644)
	f.reconcile()
	f.reconcile()
	f.fullPass()
	f.wantWrites()
	if !f.localExists("Theirs.wdoc") || !f.localExists("Gone.wdoc") {
		t.Fatal("a rejected pointer was removed")
	}
	if !f.sink.has("reject-pointer:Theirs.wdoc") || !f.sink.has("reject-pointer:Gone.wdoc") {
		t.Errorf("rejections not reported: %v", f.sink.kinds)
	}
	data, _ := os.ReadFile(f.abs("Mine.wdoc"))
	if want := string(EncodePointer("writer.doc", "acct-1", pkg, fakestorage.AppURLBase+pkg)); string(data) != want {
		t.Fatalf("edited pointer not rewritten: %s", data)
	}
}

// --- Migrating a folder an older client synced (plan case 13) ---

func TestMigratePackageFolders(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(fmt.Sprintf("changed=%v", changed), func(t *testing.T) {
			f := newPkgFixture(t, fakestorage.WriteDoc)
			pkg := f.fs.PutPackage("Report", "writer.doc", map[string]string{"img.png": "image"})
			f.writeLocal("Report/img.png", "image")
			hash, _ := hashFile(f.abs("Report/img.png"))
			f.eng.state.Folders["Report"] = true
			f.eng.state.FolderIDs["Report"] = pkg
			f.eng.state.Entries["Report/img.png"] = SyncEntry{RelPath: "Report/img.png", NodeID: "asset", RemoteEtag: `"asset"`, LocalHash: hash}
			if changed {
				f.writeLocal("Report/mine.txt", "local")
			}
			f.reconcile()
			f.pointer("Report.wdoc")
			if f.localExists("Report") {
				t.Fatal("the old folder is still there")
			}
			if got := f.localExists("Report (old copy)/mine.txt"); got != changed {
				t.Fatalf("old copy kept = %v, want %v", got, changed)
			}
			for _, w := range f.fs.TakeWrites() {
				// Only the kept old copy may be pushed, as a new folder and its files.
				if !changed || !(strings.HasPrefix(w, "POST /nodes ") || strings.HasPrefix(w, "POST /files")) {
					t.Errorf("migration wrote to Brick: %s", w)
				}
			}
			if _, tracked := f.eng.State().Entries["Report/img.png"]; tracked {
				t.Error("the asset's state entry survived")
			}
			f.reconcile()
			f.wantWrites()
		})
	}
}

// TestDryRunReportsPackages checks the dry run's labels for a package that
// would be added and a local pointer that would move one.
func TestDryRunReportsPackages(t *testing.T) {
	f := newPkgFixture(t, fakestorage.WriteDoc)
	f.fs.PutPackage("A", "writer.doc", nil)
	f.reconcile()
	f.fs.PutPackage("New", "writer.doc", nil)
	f.rename("A.wdoc", "B.wdoc")

	changes, err := f.eng.DryRun(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, c := range changes {
		got[c.RelPath] = c.Label
	}
	want := map[string]string{
		"B.wdoc":   "Document to be moved in Brick (from A.wdoc).",
		"New.wdoc": "Document to be added as a link.",
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("dry run:\n  got  %v\n  want %v", got, want)
	}
	f.wantWrites()
}

// --- Kinds the client doesn't know (plan cases 19–22) ---

func TestUnknownKindUsesFallbackThenRenamesLocally(t *testing.T) {
	f := newPkgFixture(t, fakestorage.WriteDoc)
	s := f.fs.PutPackage("Budget", "test.sheet", nil)
	f.reconcile()
	if f.pointer("Budget.webbite").Kind != "test.sheet" {
		t.Fatal("unknown kind not synced with the fallback extension")
	}

	// Moved locally like any package, by content alone.
	f.rename("Budget.webbite", "Sheets/Budget.webbite")
	f.reconcile()
	if n, _ := f.fs.Node(s); n.IsDeleted || n.ParentID != f.fs.ID("Sheets") {
		t.Fatalf("unknown-kind package after a local move: %+v", n)
	}
	f.fs.TakeWrites()

	// Its registry entry arrives: renamed locally, nothing sent to Brick.
	f.fs.SetPackageKinds(fakestorage.WriteDoc, testSheet)
	f.eng.kinds.SetFetchedAtForTest(2 * time.Hour)
	f.reconcile()
	f.reconcile()
	f.wantWrites()
	if f.localExists("Sheets/Budget.webbite") || f.pointer("Sheets/Budget.wsheet").NodeID != s {
		t.Fatal("pointer not renamed to the kind's extension")
	}

	// Its pointerExt changes: local renames only (case 21).
	f.fs.SetPackageKinds(fakestorage.WriteDoc, fakestorage.PackageKind{Kind: "test.sheet", Noun: "sheet", PointerExt: ".wsht"})
	f.eng.kinds.SetFetchedAtForTest(2 * time.Hour)
	f.reconcile()
	f.wantWrites()
	if f.localExists("Sheets/Budget.wsheet") || f.pointer("Sheets/Budget.wsht").NodeID != s {
		t.Fatal("pointer not renamed after the kind's extension changed")
	}
}

func TestRegistryUnreachableDoesNotFailAPass(t *testing.T) {
	f := newPkgFixture(t, fakestorage.WriteDoc)
	f.fs.PutPackage("Doc", "writer.doc", nil)
	f.fs.FailNext("GET /package-kinds", 100)
	f.reconcile()
	f.reconcile()
	// Generic names until the registry answers; never a failed pass.
	if f.pointer("Doc.webbite").Kind != "writer.doc" {
		t.Fatal("no pointer while the registry was unreachable")
	}
	f.wantWrites()
}

// --- Remote delta ---

func TestRemoteDeltaMapsPackageToPointer(t *testing.T) {
	e := New(Config{AccountID: "acct-1"})
	e.remoteTreeFiles = map[string]storage.Node{}
	e.remoteTreeFolders = map[string]storage.Node{"Docs": {ID: "docs"}}
	e.remoteTreeFolderID = map[string]string{"Docs": "docs"}
	e.remoteTreeIDToRel = map[string]string{"docs": "Docs"}
	pkg := storage.Node{ID: "pkg", Name: "Report", NodeType: "folder", PackageKind: "writer.doc", Path: "/Docs/Report"}
	got := e.applyRemoteDelta([]storage.Node{pkg})
	if _, ok := e.remoteTreeFiles["Docs/Report.webbite"]; !ok || len(got) != 1 || got[0] != "Docs/Report.webbite" {
		t.Fatalf("delta: files=%v affected=%v", e.remoteTreeFiles, got)
	}
	if _, isFolder := e.remoteTreeFolders["Docs/Report"]; isFolder {
		t.Fatal("package cached as a folder")
	}
	pkg.Path, pkg.Name = "/Report 2", "Report 2"
	got = e.applyRemoteDelta([]storage.Node{pkg})
	if _, ok := e.remoteTreeFiles["Report 2.webbite"]; !ok || len(e.remoteTreeFiles) != 1 {
		t.Fatalf("moved package: files=%v affected=%v", e.remoteTreeFiles, got)
	}
	pkg.IsDeleted = true
	got = e.applyRemoteDelta([]storage.Node{pkg})
	if len(e.remoteTreeFiles) != 0 || len(got) != 1 || got[0] != "Report 2.webbite" {
		t.Fatalf("trashed package: files=%v affected=%v", e.remoteTreeFiles, got)
	}
}

// TestIncrementalPassMovesRatherThanTrashes is a watcher-driven pass: only
// the two paths of a rename are reported, and the remote tree comes from
// cache. The vanished pointer must be matched to the new one, never trashed
// (plan case 16).
func TestIncrementalPassMovesRatherThanTrashes(t *testing.T) {
	f := newPkgFixture(t, fakestorage.WriteDoc)
	pkg := f.fs.PutPackage("A", "writer.doc", nil)
	f.eng.watching.Store(true)
	ctx := context.Background()
	f.reconcile()
	f.reconcile() // converged, caches in place
	f.wantWrites()

	f.rename("A.wdoc", "B.wdoc")
	if err := f.eng.reconcileLocalChanges(ctx, localScope{changed: []string{"A.wdoc", "B.wdoc"}}); err != nil {
		t.Fatal(err)
	}
	f.wantWrites(`PATCH /nodes/` + pkg + ` {"name":"B"}`)
	if en := f.eng.State().Entries["B.wdoc"]; en.NodeID != pkg || en.PackageKind == "" {
		t.Fatalf("entry at the new name = %+v", en)
	}

	if err := os.Remove(f.abs("B.wdoc")); err != nil {
		t.Fatal(err)
	}
	if err := f.eng.reconcileLocalChanges(ctx, localScope{changed: []string{"B.wdoc"}}); err != nil {
		t.Fatal(err)
	}
	f.wantWrites(`DELETE /nodes/` + pkg)
}

// TestPointerNeverUploaded is plan case 15 from the client side: a pointer
// in a folder excluded from sync, or one whose package this client can't
// act on, is never sent to Brick as a file.
func TestPointerNeverUploaded(t *testing.T) {
	f := newPkgFixture(t, fakestorage.WriteDoc)
	f.writeLocal("notes.txt", "plain")
	_ = os.WriteFile(f.abs("Stray.wdoc"), EncodePointer("writer.doc", "acct-1", "missing", "https://w/m"), 0o644)
	f.reconcile()
	for _, w := range f.fs.TakeWrites() {
		if strings.HasPrefix(w, "POST /files") && f.fs.Exists("Stray.wdoc") {
			t.Fatalf("pointer uploaded: %s", w)
		}
	}
	f.wantRemote("notes.txt", "plain")
	if f.fs.Exists("Stray.wdoc") {
		t.Fatal("a pointer became a file in Brick")
	}
}
