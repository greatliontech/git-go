package worktree_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/worktree"
	"pgregory.net/rapid"
)

func TestNewTreeWorkspaceValidation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	if _, err := worktree.NewTreeWorkspace(object.FormatUnset, nil, nil); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("FormatUnset error = %v, want ErrInvalidID", err)
	}

	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("not-a-tree"))
	if err != nil {
		t.Fatal(err)
	}
	// Create a fake Tree interface wrapping a non-tree object via lazy mismatch check:
	sha256Tree, err := object.NewTree(ctx, object.SHA256, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := worktree.NewTreeWorkspace(object.SHA1, sha256Tree, nil); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("base format mismatch error = %v, want ErrFormatMismatch", err)
	}

	sha256Store := newMemObjStore(object.SHA256)
	if _, err := worktree.NewTreeWorkspace(object.SHA1, nil, sha256Store); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("reader format mismatch error = %v, want ErrFormatMismatch", err)
	}

	// Persisting to a mismatched-format Persister must fail with ErrFormatMismatch.
	ws, err := worktree.NewTreeWorkspace(object.SHA1, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ws.Tree(ctx, sha256Store); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("Tree() format mismatch error = %v, want ErrFormatMismatch", err)
	}

	// Lazy base entry without an object.Reader fails with ErrStorageFailure wrapping CapabilityUnavailable.
	lazyLeaf, err := object.NewLazyObject(blob.ID(), object.KindBlob, nil, newMemObjStore(object.SHA1))
	if err != nil {
		t.Fatal(err)
	}
	baseWithMissing, err := object.PutPaths(ctx, object.SHA1, nil, object.MustNewPathEntry("missing.txt", object.ModeRegular, lazyLeaf))
	if err != nil {
		t.Fatal(err)
	}
	wsMissing, err := worktree.NewTreeWorkspace(object.SHA1, baseWithMissing, newMemObjStore(object.SHA1))
	if err != nil {
		t.Fatal(err)
	}
	_, err = wsMissing.ReadFile(ctx, "missing.txt")
	if !errors.Is(err, worktree.ErrStorageFailure) || !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("missing backing blob error = %v, want ErrStorageFailure + object.ErrNotFound", err)
	}
}

func TestTreeWorkspacePathFirstAndCancellation(t *testing.T) {
	t.Parallel()

	ws, err := worktree.NewTreeWorkspace(object.SHA1, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := ws.WriteFile(context.Background(), "keep.txt", strings.NewReader("intact"), worktree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	// REQ-filesystem-path-first: invalid paths MUST fail with ErrOutsideRoot even when ctx is cancelled.
	if _, err := ws.Lstat(cancelledCtx, "../escape"); !errors.Is(err, worktree.ErrOutsideRoot) {
		t.Fatalf("Lstat(../escape) with cancelled ctx = %v, want ErrOutsideRoot", err)
	}
	if _, err := ws.Open(cancelledCtx, ""); !errors.Is(err, worktree.ErrOutsideRoot) {
		t.Fatalf("Open(\"\") with cancelled ctx = %v, want ErrOutsideRoot", err)
	}
	if _, err := ws.ReadFile(cancelledCtx, "/abs"); !errors.Is(err, worktree.ErrOutsideRoot) {
		t.Fatalf("ReadFile(/abs) with cancelled ctx = %v, want ErrOutsideRoot", err)
	}
	if _, err := ws.Readlink(cancelledCtx, "a\x00b"); !errors.Is(err, worktree.ErrOutsideRoot) {
		t.Fatalf("Readlink(NUL) with cancelled ctx = %v, want ErrOutsideRoot", err)
	}
	if _, err := ws.ReadDir(cancelledCtx, "a//b"); !errors.Is(err, worktree.ErrOutsideRoot) {
		t.Fatalf("ReadDir(a//b) with cancelled ctx = %v, want ErrOutsideRoot", err)
	}
	if err := ws.WriteFile(cancelledCtx, "../escape", strings.NewReader("x"), worktree.WriteOptions{}); !errors.Is(err, worktree.ErrOutsideRoot) {
		t.Fatalf("WriteFile(../escape) with cancelled ctx = %v, want ErrOutsideRoot", err)
	}
	if err := ws.PutSymlink(cancelledCtx, "", "target", true); !errors.Is(err, worktree.ErrOutsideRoot) {
		t.Fatalf("PutSymlink(\"\") with cancelled ctx = %v, want ErrOutsideRoot", err)
	}
	if err := ws.MkdirAll(cancelledCtx, "./dir"); !errors.Is(err, worktree.ErrOutsideRoot) {
		t.Fatalf("MkdirAll(./dir) with cancelled ctx = %v, want ErrOutsideRoot", err)
	}
	if err := ws.Remove(cancelledCtx, ""); !errors.Is(err, worktree.ErrOutsideRoot) {
		t.Fatalf("Remove(\"\") with cancelled ctx = %v, want ErrOutsideRoot", err)
	}

	// REQ-worktree-cancel: valid paths with cancelled ctx MUST fail with context.Canceled without mutating state.
	if _, err := ws.Lstat(cancelledCtx, "keep.txt"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Lstat with cancelled ctx = %v, want context.Canceled", err)
	}
	if err := ws.WriteFile(cancelledCtx, "keep.txt", strings.NewReader("overwritten"), worktree.WriteOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("WriteFile with cancelled ctx = %v, want context.Canceled", err)
	}
	if err := ws.Remove(cancelledCtx, "keep.txt"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Remove with cancelled ctx = %v, want context.Canceled", err)
	}
	if _, err := ws.Tree(cancelledCtx, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("Tree with cancelled ctx = %v, want context.Canceled", err)
	}

	got, err := ws.ReadFile(context.Background(), "keep.txt")
	if err != nil || string(got) != "intact" {
		t.Fatalf("keep.txt after cancelled mutations = (%q, %v), want (\"intact\", nil)", got, err)
	}
}

func TestTreeWorkspaceSymlinkConfinementAndOperations(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store := newMemObjStore(object.SHA1)

	// Build an initial persisted base tree in store.
	seedWS, err := worktree.NewTreeWorkspace(object.SHA1, nil, store)
	if err != nil {
		t.Fatal(err)
	}
	modTime := time.Unix(1_700_000_123, 456_000_000).UTC()
	if err := seedWS.WriteFile(ctx, "real/hello.sh", strings.NewReader("#!/bin/sh\necho hi\n"), worktree.WriteOptions{
		CreateParents: true,
		Executable:    true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := seedWS.PutSymlink(ctx, "linkdir", "real", false); err != nil {
		t.Fatal(err)
	}
	if err := seedWS.PutSymlink(ctx, "escapelink", "../outside", false); err != nil {
		t.Fatal(err)
	}
	if err := seedWS.PutSymlink(ctx, "abslink", "/etc", false); err != nil {
		t.Fatal(err)
	}
	if err := seedWS.PutSymlink(ctx, "loop1", "loop2", false); err != nil {
		t.Fatal(err)
	}
	if err := seedWS.PutSymlink(ctx, "loop2", "loop1", false); err != nil {
		t.Fatal(err)
	}
	baseTree, err := seedWS.Tree(ctx, store)
	if err != nil {
		t.Fatal(err)
	}

	// Re-open lazy tree from store to prove lazy resolution through objs.
	lazyBaseObj, err := store.Object(ctx, baseTree.ID())
	if err != nil {
		t.Fatal(err)
	}
	ws, err := worktree.NewTreeWorkspace(object.SHA1, lazyBaseObj.(object.Tree), store)
	if err != nil {
		t.Fatal(err)
	}

	props := ws.Properties()
	if !props.SupportsSymlinks || !props.SupportsExecutable || props.HasStatIdentity {
		t.Fatalf("unexpected Properties(): %+v", props)
	}

	// Read through in-root leading symlink succeeds (REQ-filesystem-no-escape).
	data, err := ws.ReadFile(ctx, "linkdir/hello.sh")
	if err != nil || string(data) != "#!/bin/sh\necho hi\n" {
		t.Fatalf("ReadFile(linkdir/hello.sh) = (%q, %v)", data, err)
	}
	rc, err := ws.Open(ctx, "linkdir/hello.sh")
	if err != nil {
		t.Fatalf("Open(linkdir/hello.sh): %v", err)
	}
	streamed, err := io.ReadAll(rc)
	if err != nil || string(streamed) != "#!/bin/sh\necho hi\n" {
		t.Fatalf("Open ReadAll = (%q, %v)", streamed, err)
	}
	if err := rc.Close(); err != nil {
		t.Fatalf("Open Close: %v", err)
	}
	entry, err := ws.Lstat(ctx, "linkdir/hello.sh")
	if err != nil {
		t.Fatalf("Lstat(linkdir/hello.sh): %v", err)
	}
	if entry.Kind != worktree.KindRegular || !entry.Executable || entry.Path != "linkdir/hello.sh" || entry.Name != "hello.sh" || !entry.ContentID.IsSet() {
		t.Fatalf("unexpected Lstat entry: %+v", entry)
	}

	// Leading symlink escapes fail as ErrOutsideRoot; loops fail as ErrNoEntry.
	if _, err := ws.ReadFile(ctx, "escapelink/secret"); !errors.Is(err, worktree.ErrOutsideRoot) {
		t.Fatalf("ReadFile(escapelink/secret) = %v, want ErrOutsideRoot", err)
	}
	if _, err := ws.ReadFile(ctx, "abslink/passwd"); !errors.Is(err, worktree.ErrOutsideRoot) {
		t.Fatalf("ReadFile(abslink/passwd) = %v, want ErrOutsideRoot", err)
	}
	if _, err := ws.ReadFile(ctx, "loop1/file"); !errors.Is(err, worktree.ErrNoEntry) {
		t.Fatalf("ReadFile(loop1/file) = %v, want ErrNoEntry", err)
	}

	// Final symlink inspection vs file/dir operations (REQ-filesystem-final-link).
	linkInfo, err := ws.Lstat(ctx, "linkdir")
	if err != nil || linkInfo.Kind != worktree.KindSymlink || linkInfo.Stat.Kind != index.ObservedSymlink {
		t.Fatalf("Lstat(linkdir) = (%+v, %v), want KindSymlink", linkInfo, err)
	}
	if target, err := ws.Readlink(ctx, "linkdir"); err != nil || target != "real" {
		t.Fatalf("Readlink(linkdir) = (%q, %v), want (\"real\", nil)", target, err)
	}
	if _, err := ws.Open(ctx, "linkdir"); !errors.Is(err, worktree.ErrNoEntry) {
		t.Fatalf("Open(linkdir) = %v, want ErrNoEntry", err)
	}
	if _, err := ws.ReadFile(ctx, "linkdir"); !errors.Is(err, worktree.ErrNoEntry) {
		t.Fatalf("ReadFile(linkdir) = %v, want ErrNoEntry", err)
	}
	if _, err := ws.ReadDir(ctx, "linkdir"); !errors.Is(err, worktree.ErrNoEntry) {
		t.Fatalf("ReadDir(linkdir) = %v, want ErrNoEntry", err)
	}

	// REQ-filesystem-no-write-through-link: mutating through ANY leading symlink fails as ErrOutsideRoot.
	if err := ws.WriteFile(ctx, "linkdir/new.txt", strings.NewReader("no"), worktree.WriteOptions{}); !errors.Is(err, worktree.ErrOutsideRoot) {
		t.Fatalf("WriteFile through symlink = %v, want ErrOutsideRoot", err)
	}
	if err := ws.PutSymlink(ctx, "linkdir/sub", "x", true); !errors.Is(err, worktree.ErrOutsideRoot) {
		t.Fatalf("PutSymlink through symlink = %v, want ErrOutsideRoot", err)
	}
	if err := ws.MkdirAll(ctx, "linkdir/subdir"); !errors.Is(err, worktree.ErrOutsideRoot) {
		t.Fatalf("MkdirAll through symlink = %v, want ErrOutsideRoot", err)
	}
	if err := ws.Remove(ctx, "linkdir/hello.sh"); !errors.Is(err, worktree.ErrOutsideRoot) {
		t.Fatalf("Remove through symlink = %v, want ErrOutsideRoot", err)
	}

	// CreateOnly vs replace, ModTime/ReadOnly metadata, empty directories, and ReadDir byte ordering ("foo" < "foo-bar").
	if err := ws.MkdirAll(ctx, "foo/empty"); err != nil {
		t.Fatal(err)
	}
	if err := ws.WriteFile(ctx, "foo-bar", strings.NewReader("dash"), worktree.WriteOptions{
		CreateOnly: true,
		ReadOnly:   true,
		ModTime:    modTime,
	}); err != nil {
		t.Fatal(err)
	}
	if err := ws.WriteFile(ctx, "foo-bar", strings.NewReader("dup"), worktree.WriteOptions{CreateOnly: true}); !errors.Is(err, worktree.ErrEntryExists) {
		t.Fatalf("CreateOnly on existing file = %v, want ErrEntryExists", err)
	}

	fbInfo, err := ws.Lstat(ctx, "foo-bar")
	if err != nil {
		t.Fatal(err)
	}
	if !fbInfo.ReadOnly || !fbInfo.HasModTime || !fbInfo.ModTime.Equal(modTime) || fbInfo.Stat.MTimeSec != uint32(modTime.Unix()) {
		t.Fatalf("unexpected foo-bar metadata: %+v", fbInfo)
	}

	rootEntries, err := ws.ReadDir(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range rootEntries {
		names = append(names, e.Name)
	}
	fooIdx := -1
	fooBarIdx := -1
	for i, n := range names {
		if n == "foo" {
			fooIdx = i
		}
		if n == "foo-bar" {
			fooBarIdx = i
		}
	}
	if fooIdx < 0 || fooBarIdx < 0 || fooIdx >= fooBarIdx {
		t.Fatalf("ReadDir byte-order failed: names=%v (want \"foo\" before \"foo-bar\")", names)
	}

	// Removing non-empty directory fails with ErrEntryExists; removing last file in "real" leaves "real" as empty dir.
	if err := ws.Remove(ctx, "foo"); !errors.Is(err, worktree.ErrEntryExists) {
		t.Fatalf("Remove non-empty empty-child dir = %v, want ErrEntryExists", err)
	}
	if err := ws.Remove(ctx, "real"); !errors.Is(err, worktree.ErrEntryExists) {
		t.Fatalf("Remove non-empty blob-child dir = %v, want ErrEntryExists", err)
	}
	if err := ws.Remove(ctx, "real/hello.sh"); err != nil {
		t.Fatalf("Remove(real/hello.sh): %v", err)
	}
	if dirInfo, err := ws.Lstat(ctx, "real"); err != nil || dirInfo.Kind != worktree.KindDirectory {
		t.Fatalf("Lstat(real) after removing last child = (%+v, %v), want KindDirectory", dirInfo, err)
	}
	if err := ws.Remove(ctx, "real"); err != nil {
		t.Fatalf("Remove empty dir real: %v", err)
	}
	if _, err := ws.Lstat(ctx, "real"); !errors.Is(err, worktree.ErrNoEntry) {
		t.Fatalf("Lstat(real) after dir removal = %v, want ErrNoEntry", err)
	}

	// Stream read errors leave workspace unchanged and classify as ErrStorageFailure.
	readBoom := errors.New("broken stream")
	if err := ws.WriteFile(ctx, "foo-bar", errReader{err: readBoom}, worktree.WriteOptions{}); !errors.Is(err, worktree.ErrStorageFailure) || !errors.Is(err, readBoom) {
		t.Fatalf("WriteFile errReader = %v, want ErrStorageFailure wrapping readBoom", err)
	}
	if got, err := ws.ReadFile(ctx, "foo-bar"); err != nil || string(got) != "dash" {
		t.Fatalf("foo-bar after failed WriteFile = (%q, %v), want (\"dash\", nil)", got, err)
	}

	// Flush Tree(ctx, dstStore) omits empty directories ("foo/empty") and persists new blobs/trees.
	dstStore := newMemObjStore(object.SHA1)
	flushed, err := ws.Tree(ctx, dstStore)
	if err != nil {
		t.Fatalf("Tree(dstStore): %v", err)
	}
	if _, err := flushed.Entry(ctx, "foo"); !errors.Is(err, object.ErrMissingField) {
		t.Fatalf("expected empty directory foo to be omitted from flushed Git tree, got err=%v", err)
	}
	fbEntry, err := flushed.Entry(ctx, "foo-bar")
	if err != nil {
		t.Fatalf("flushed.Entry(foo-bar): %v", err)
	}
	if has, err := dstStore.Has(ctx, fbEntry.TargetID()); err != nil || !has {
		t.Fatalf("expected foo-bar blob persisted in dstStore, has=%v err=%v", has, err)
	}
}

func TestTreeWorkspaceConcurrentAccess(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	ws, err := worktree.NewTreeWorkspace(object.SHA256, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(2)
		go func(id int) {
			defer wg.Done()
			p := fmt.Sprintf("dir-%d/file.txt", id)
			payload := fmt.Sprintf("payload-%d", id)
			if wErr := ws.WriteFile(ctx, p, strings.NewReader(payload), worktree.WriteOptions{CreateParents: true}); wErr != nil {
				t.Errorf("WriteFile(%s): %v", p, wErr)
			}
		}(i)
		go func() {
			defer wg.Done()
			_, _ = ws.ReadDir(ctx, "")
			_, _ = ws.Tree(ctx, nil)
		}()
	}
	wg.Wait()

	store := newMemObjStore(object.SHA256)
	tr, err := ws.Tree(ctx, store)
	if err != nil {
		t.Fatalf("Tree: %v", err)
	}
	entries, err := tr.Entries(ctx)
	if err != nil || len(entries) != 8 {
		t.Fatalf("Entries len = %d, err = %v, want 8", len(entries), err)
	}
}

func TestTreeWorkspaceRapidProperties(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		ws, err := worktree.NewTreeWorkspace(object.SHA1, nil, nil)
		if err != nil {
			rt.Fatal(err)
		}

		// Simple reference model without symlinks: map of file paths -> content, and directory set.
		files := make(map[string][]byte)
		dirs := map[string]bool{"": true}

		parentOf := func(p string) string {
			if idx := strings.LastIndexByte(p, '/'); idx >= 0 {
				return p[:idx]
			}
			return ""
		}
		hasChildren := func(dir string) bool {
			pfx := dir + "/"
			for f := range files {
				if strings.HasPrefix(f, pfx) {
					return true
				}
			}
			for d := range dirs {
				if strings.HasPrefix(d, pfx) {
					return true
				}
			}
			return false
		}
		ancestorsValidDirs := func(p string, createParents bool) (missingParent bool, nonDirAncestor bool) {
			parts := strings.Split(p, "/")
			var cur string
			for _, seg := range parts[:len(parts)-1] {
				if cur == "" {
					cur = seg
				} else {
					cur = cur + "/" + seg
				}
				if _, isFile := files[cur]; isFile {
					return false, true
				}
				if !dirs[cur] && !createParents {
					return true, false
				}
			}
			return false, false
		}
		ensureAncestors := func(p string) {
			parts := strings.Split(p, "/")
			var cur string
			for _, seg := range parts[:len(parts)-1] {
				if cur == "" {
					cur = seg
				} else {
					cur = cur + "/" + seg
				}
				dirs[cur] = true
			}
		}

		candidates := []string{"a", "b", "a/x", "a/y", "a/x/leaf", "b/sub"}
		steps := rapid.IntRange(1, 25).Draw(rt, "steps")
		for range steps {
			p := rapid.SampledFrom(candidates).Draw(rt, "path")
			op := rapid.IntRange(0, 3).Draw(rt, "op")
			switch op {
			case 0: // WriteFile
				data := rapid.SliceOfN(rapid.Byte(), 0, 16).Draw(rt, "data")
				createOnly := rapid.Bool().Draw(rt, "createOnly")
				createParents := rapid.Bool().Draw(rt, "createParents")
				err := ws.WriteFile(ctx, p, bytes.NewReader(data), worktree.WriteOptions{
					CreateOnly:    createOnly,
					CreateParents: createParents,
				})
				missP, nonDir := ancestorsValidDirs(p, createParents)
				_, fileExists := files[p]
				dirExists := dirs[p]
				if nonDir || missP {
					if !errors.Is(err, worktree.ErrNoEntry) {
						rt.Fatalf("WriteFile(%q) = %v, want ErrNoEntry", p, err)
					}
				} else if dirExists || (createOnly && fileExists) {
					if !errors.Is(err, worktree.ErrEntryExists) {
						rt.Fatalf("WriteFile(%q) = %v, want ErrEntryExists", p, err)
					}
				} else {
					if err != nil {
						rt.Fatalf("WriteFile(%q) unexpected err: %v", p, err)
					}
					ensureAncestors(p)
					files[p] = bytes.Clone(data)
				}
			case 1: // MkdirAll
				err := ws.MkdirAll(ctx, p)
				_, nonDir := ancestorsValidDirs(p, true)
				_, fileExists := files[p]
				if nonDir {
					if !errors.Is(err, worktree.ErrNoEntry) {
						rt.Fatalf("MkdirAll(%q) = %v, want ErrNoEntry", p, err)
					}
				} else if fileExists {
					if !errors.Is(err, worktree.ErrEntryExists) {
						rt.Fatalf("MkdirAll(%q) = %v, want ErrEntryExists", p, err)
					}
				} else {
					if err != nil {
						rt.Fatalf("MkdirAll(%q) unexpected err: %v", p, err)
					}
					ensureAncestors(p)
					dirs[p] = true
				}
			case 2: // Remove
				err := ws.Remove(ctx, p)
				missP, nonDir := ancestorsValidDirs(p, false)
				_, fileExists := files[p]
				dirExists := dirs[p]
				if nonDir || missP || (!fileExists && !dirExists) {
					if !errors.Is(err, worktree.ErrNoEntry) {
						rt.Fatalf("Remove(%q) = %v, want ErrNoEntry", p, err)
					}
				} else if dirExists && hasChildren(p) {
					if !errors.Is(err, worktree.ErrEntryExists) {
						rt.Fatalf("Remove(%q) on non-empty dir = %v, want ErrEntryExists", p, err)
					}
				} else {
					if err != nil {
						rt.Fatalf("Remove(%q) unexpected err: %v", p, err)
					}
					delete(files, p)
					delete(dirs, p)
					_ = parentOf(p)
				}
			case 3: // ReadFile
				got, err := ws.ReadFile(ctx, p)
				if want, ok := files[p]; ok {
					if err != nil || !bytes.Equal(got, want) {
						rt.Fatalf("ReadFile(%q) = (%q, %v), want (%q, nil)", p, got, err, want)
					}
				} else if !errors.Is(err, worktree.ErrNoEntry) {
					rt.Fatalf("ReadFile(%q) absent/dir = %v, want ErrNoEntry", p, err)
				}
			}
		}

		store := newMemObjStore(object.SHA1)
		tr, err := ws.Tree(ctx, store)
		if err != nil {
			rt.Fatalf("Tree: %v", err)
		}
		if len(files) == 0 {
			entries, err := tr.Entries(ctx)
			if err != nil || len(entries) != 0 {
				rt.Fatalf("expected empty tree when no files exist, got %d entries (err=%v)", len(entries), err)
			}
		}
	})
}

func TestTreeWorkspaceRenameFileSymlinkAndDirectory(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newMemObjStore(object.SHA1)
	ws, err := worktree.NewTreeWorkspace(object.SHA1, nil, store)
	if err != nil {
		t.Fatal(err)
	}
	if err := ws.WriteFile(ctx, "dir/sub/f.txt", strings.NewReader("payload"), worktree.WriteOptions{CreateParents: true, Executable: true}); err != nil {
		t.Fatal(err)
	}
	if err := ws.PutSymlink(ctx, "dir/lnk", "sub/f.txt", false); err != nil {
		t.Fatal(err)
	}
	if err := ws.MkdirAll(ctx, "dst"); err != nil {
		t.Fatal(err)
	}

	if err := ws.Rename(ctx, "dir", "dir/child", true); !errors.Is(err, worktree.ErrEntryExists) {
		t.Fatalf("Rename dir into itself = %v, want ErrEntryExists", err)
	}
	if err := ws.Rename(ctx, "dir", "dst", true); !errors.Is(err, worktree.ErrEntryExists) {
		t.Fatalf("Rename dir onto existing dir = %v, want ErrEntryExists", err)
	}
	if err := ws.Rename(ctx, "dir", "dst/moved", false); err != nil {
		t.Fatalf("Rename dir: %v", err)
	}
	data, err := ws.ReadFile(ctx, "dst/moved/sub/f.txt")
	if err != nil || string(data) != "payload" {
		t.Fatalf("ReadFile after dir rename = (%q, %v)", data, err)
	}
	lnkTarget, err := ws.Readlink(ctx, "dst/moved/lnk")
	if err != nil || lnkTarget != "sub/f.txt" {
		t.Fatalf("Readlink after dir rename = (%q, %v)", lnkTarget, err)
	}

	// Equal-length overwrite without ModTime must advance Stat.Ino so stat-cached
	// callers detect in-memory content replacements (`REQ-worktree-file-tree`).
	if err := ws.WriteFile(ctx, "same-len.txt", strings.NewReader("aaaa\n"), worktree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	st1, err := ws.Lstat(ctx, "same-len.txt")
	if err != nil {
		t.Fatal(err)
	}
	if err := ws.WriteFile(ctx, "same-len.txt", strings.NewReader("bbbb\n"), worktree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	st2, err := ws.Lstat(ctx, "same-len.txt")
	if err != nil {
		t.Fatal(err)
	}
	if st1.Stat.Size != st2.Stat.Size || st1.Stat.Ino == st2.Stat.Ino {
		t.Fatalf("equal-length overwrite did not advance Stat.Ino: st1=%+v st2=%+v", st1.Stat, st2.Stat)
	}
}

func TestTreeWorkspaceRenameWireParsedNilReaderAndGitlink(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hello"))
	if err != nil {
		t.Fatal(err)
	}
	blobEntry, err := object.NewEntry("file.txt", object.ModeRegular, blob)
	if err != nil {
		t.Fatal(err)
	}
	subCommitID, err := object.ParseID(object.SHA1, strings.Repeat("1", 40))
	if err != nil {
		t.Fatal(err)
	}
	glEntry, err := object.NewGitlink(object.SHA1, "submod", subCommitID)
	if err != nil {
		t.Fatal(err)
	}
	builtTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{blobEntry, glEntry})
	if err != nil {
		t.Fatal(err)
	}
	wireBytes, err := object.ReadAll(ctx, builtTree)
	if err != nil {
		t.Fatal(err)
	}
	wireObj, err := object.NewLazyObject(builtTree.ID(), object.KindTree, object.NewBytesContent(wireBytes), nil)
	if err != nil {
		t.Fatal(err)
	}
	wireTree := wireObj.(object.Tree)

	// Rename over a wire-parsed base tree with nil object.Reader and a gitlink entry.
	ws, err := worktree.NewTreeWorkspace(object.SHA1, wireTree, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := ws.Rename(ctx, "file.txt", "renamed.txt", false); err != nil {
		t.Fatalf("Rename wire-parsed file with nil reader: %v", err)
	}
	if err := ws.Rename(ctx, "submod", "submod-moved", false); err != nil {
		t.Fatalf("Rename gitlink entry: %v", err)
	}
	if err := ws.MkdirAll(ctx, "pkg"); err != nil {
		t.Fatal(err)
	}
	if err := ws.Rename(ctx, "submod-moved", "pkg/submod", false); err != nil {
		t.Fatalf("Rename gitlink into dir: %v", err)
	}
	if err := ws.Rename(ctx, "pkg", "pkg2", false); err != nil {
		t.Fatalf("Rename dir containing gitlink: %v", err)
	}

	outTree, err := ws.Tree(ctx, nil)
	if err != nil {
		t.Fatalf("ws.Tree(nil): %v", err)
	}
	gotFile, err := object.LookupPath(ctx, outTree, "renamed.txt")
	if err != nil || gotFile.TargetID() != blob.ID() {
		t.Fatalf("LookupPath(renamed.txt) = (%v, %v), want %s", gotFile, err, blob.ID())
	}
	gotSub, err := object.LookupPath(ctx, outTree, "pkg2/submod")
	if err != nil || gotSub.Mode() != object.ModeGitlink || gotSub.TargetID() != subCommitID {
		t.Fatalf("LookupPath(pkg2/submod) = (%v, %v), want gitlink %s", gotSub, err, subCommitID)
	}
}

func TestTreeWorkspaceLazyOverlayCloneIsolationAndDefaultOptions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	defWrite := worktree.DefaultWriteOptions()
	if defWrite != (worktree.WriteOptions{}) {
		t.Fatalf("DefaultWriteOptions() = %+v, want zero value", defWrite)
	}

	rawObjs := newMemObjStore(object.SHA1)
	cntObjs := newCountingObjStore(rawObjs)

	// Build a base tree with untouched sibling subtree "untouched/deep/file.txt"
	// and modified subtree "active/one.txt", then re-open as lazy store-backed root tree
	// so reading "untouched" would trigger cntObjs.Object reads if eagerly expanded!
	baseBuilt := persistTestTree(t, ctx, rawObjs, map[string]struct {
		mode object.Mode
		data []byte
		id   object.ID
	}{
		"untouched/deep/file.txt": {mode: object.ModeRegular, data: []byte("untouched\n")},
		"active/one.txt":          {mode: object.ModeRegular, data: []byte("v1\n")},
	})
	lazyRootObj, err := cntObjs.Object(ctx, baseBuilt.ID())
	if err != nil {
		t.Fatal(err)
	}
	lazyRoot := lazyRootObj.(object.Tree)
	cntObjs.objectReads.Store(0)

	ws, err := worktree.NewTreeWorkspace(object.SHA1, lazyRoot, cntObjs)
	if err != nil {
		t.Fatal(err)
	}

	// Mutating "active/*" + MkdirAll("empty-only/sub") + directory Rename MUST NOT read "untouched/deep"!
	for i := range 20 {
		p := fmt.Sprintf("active/f%02d.txt", i)
		if err := ws.WriteFile(ctx, p, strings.NewReader("payload\n"), worktree.DefaultWriteOptions()); err != nil {
			t.Fatal(err)
		}
	}
	if err := ws.MkdirAll(ctx, "empty-only/sub"); err != nil {
		t.Fatal(err)
	}
	if err := ws.Rename(ctx, "active", "moved-active", false); err != nil {
		t.Fatal(err)
	}

	// Clone BEFORE further edits on ws: clone must stay isolated via lazy copy-on-write!
	snapClone := ws.Clone()
	if err := ws.WriteFile(ctx, "moved-active/f00.txt", strings.NewReader("after-clone\n"), worktree.DefaultWriteOptions()); err != nil {
		t.Fatal(err)
	}
	cloneData, err := snapClone.ReadFile(ctx, "moved-active/f00.txt")
	if err != nil || string(cloneData) != "payload\n" {
		t.Fatalf("Clone() leaked post-clone write: got (%q, %v), want payload", cloneData, err)
	}

	// Materialize Tree() into cntObjs (which already holds untouched/*):
	// empty-only directory collapses away, and untouched/* is NEVER read!
	readsBeforeTree := cntObjs.objectReads.Load()
	if readsBeforeTree > 2 {
		t.Fatalf("expected <= 2 tree reads (active only) before Tree(), got %d", readsBeforeTree)
	}
	matTree, err := ws.Tree(ctx, cntObjs)
	if err != nil {
		t.Fatal(err)
	}
	if cntObjs.objectReads.Load() != readsBeforeTree {
		t.Fatalf("Tree(cntObjs) read untouched sibling subtrees: before=%d after=%d", readsBeforeTree, cntObjs.objectReads.Load())
	}
	if _, err := matTree.Entry(ctx, "empty-only"); !errors.Is(err, object.ErrMissingField) {
		t.Fatalf("empty directory leaked into materialized Git tree: %v", err)
	}
	untouchedEnt, err := matTree.Entry(ctx, "untouched")
	if err != nil {
		t.Fatalf("missing untouched subtree entry: %v", err)
	}
	origUntouched, _ := baseBuilt.Entry(ctx, "untouched")
	if untouchedEnt.TargetID() != origUntouched.TargetID() {
		t.Fatalf("untouched subtree OID changed: got %s, want %s", untouchedEnt.TargetID(), origUntouched.TargetID())
	}

	// Deep (>8 segments) non-symlink path and chained relative symlinks containing "." and "..".
	deepPath := "d01/d02/d03/d04/d05/d06/d07/d08/d09/d10/d11/d12/leaf.txt"
	if err := ws.WriteFile(ctx, deepPath, strings.NewReader("deep-ok\n"), worktree.WriteOptions{CreateParents: true}); err != nil {
		t.Fatal(err)
	}
	deepData, err := ws.ReadFile(ctx, deepPath)
	if err != nil || string(deepData) != "deep-ok\n" {
		t.Fatalf("ReadFile(deepPath) = (%q, %v)", deepData, err)
	}
	if err := ws.WriteFile(ctx, "a/c/d/target.txt", strings.NewReader("via-symlink\n"), worktree.WriteOptions{CreateParents: true}); err != nil {
		t.Fatal(err)
	}
	if err := ws.MkdirAll(ctx, "a/b"); err != nil {
		t.Fatal(err)
	}
	if err := ws.PutSymlink(ctx, "a/c/sym2", "d", false); err != nil {
		t.Fatal(err)
	}
	if err := ws.PutSymlink(ctx, "a/b/sym1", "../c/./sym2", false); err != nil {
		t.Fatal(err)
	}
	symData, err := ws.ReadFile(ctx, "a/b/sym1/target.txt")
	if err != nil || string(symData) != "via-symlink\n" {
		t.Fatalf("ReadFile(chained symlink) = (%q, %v)", symData, err)
	}
}
