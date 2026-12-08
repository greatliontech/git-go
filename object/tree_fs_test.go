package object

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"testing"
	"testing/fstest"

	"pgregory.net/rapid"
)

func TestTreeFSConformanceAndGitlinkOmission(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	assertPanics(t, func() { _ = NewTreeFS(nil, nil) })
	emptyTree, err := NewTree(ctx, SHA1, nil)
	if err != nil {
		t.Fatal(err)
	}
	assertPanics(t, func() { _ = NewTreeFS(nil, emptyTree) })
	assertPanics(t, func() { _ = NewTreeFS(ctx, nil) })

	// Empty tree passes fstest.TestFS with zero expected files.
	if err := fstest.TestFS(NewTreeFS(ctx, emptyTree)); err != nil {
		t.Fatalf("fstest.TestFS(emptyTree) failed: %v", err)
	}

	emptyBlob := mustBuildTestBlob(t, SHA1, "")
	regBlob := mustBuildTestBlob(t, SHA1, "package foo\n")
	exeBlob := mustBuildTestBlob(t, SHA1, "#!/bin/sh\necho ok\n")
	symBlob := mustBuildTestBlob(t, SHA1, "../README.md")
	readmeBlob := mustBuildTestBlob(t, SHA1, "# Project\n")
	gitlinkID := mustParseTestID(t, SHA1, "fedcbafedcbafedcbafedcbafedcbafedcbafedc")
	gitlinkEntry, err := NewGitlink(SHA1, "submod", gitlinkID)
	if err != nil {
		t.Fatal(err)
	}
	nestedGitlink, err := NewGitlink(SHA1, "nested_mod", gitlinkID)
	if err != nil {
		t.Fatal(err)
	}

	// Include both a directory ("foo") and a dot-suffixed sibling regular file
	// to verify that TreeFS sorts ReadDir entries lexicographically by Name
	// even though Git tree wire order sorts the dot-suffixed file before directory "foo".
	root, err := PutPaths(ctx, SHA1, nil,
		MustNewPathEntry("README.md", ModeRegular, readmeBlob),
		MustNewPathEntry("empty.txt", ModeRegular, emptyBlob),
		MustNewPathEntry("foo.c", ModeRegular, regBlob),
		MustNewPathEntry("foo/bar.sh", ModeExecutable, exeBlob),
		MustNewPathEntry("foo/deep/link", ModeSymlink, symBlob),
		PathEntry{Path: "foo/nested_mod", Entry: nestedGitlink},
		PathEntry{Path: "submod", Entry: gitlinkEntry},
	)
	if err != nil {
		t.Fatal(err)
	}

	tfs := NewTreeFS(ctx, root)
	if err := fstest.TestFS(tfs,
		"README.md",
		"empty.txt",
		"foo.c",
		"foo/bar.sh",
		"foo/deep/link",
	); err != nil {
		t.Fatalf("fstest.TestFS(root) failed: %v", err)
	}

	// Verify exact mode mappings.
	modeChecks := []struct {
		path string
		want fs.FileMode
	}{
		{".", fs.ModeDir | 0o555},
		{"README.md", 0o444},
		{"foo/bar.sh", 0o555},
		{"foo/deep/link", fs.ModeSymlink | 0o777},
		{"foo", fs.ModeDir | 0o555},
	}
	for _, mc := range modeChecks {
		fi, err := tfs.Stat(mc.path)
		if err != nil {
			t.Fatalf("Stat(%q) failed: %v", mc.path, err)
		}
		if fi.Mode() != mc.want {
			t.Fatalf("Stat(%q).Mode() = %v, want %v", mc.path, fi.Mode(), mc.want)
		}
	}

	// Symlink payload is readable as blob target text via Open and ReadFile.
	linkBytes, err := tfs.ReadFile("foo/deep/link")
	if err != nil || string(linkBytes) != "../README.md" {
		t.Fatalf("ReadFile(foo/deep/link) = (%q, %v), want ../README.md", linkBytes, err)
	}

	// Gitlink entries and missing/non-directory traversals return fs.ErrNotExist.
	for _, notExist := range []string{
		"submod",
		"submod/inside",
		"foo/nested_mod",
		"missing.txt",
		"README.md/child",
	} {
		if _, err := tfs.Open(notExist); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("Open(%q) = %v, want fs.ErrNotExist", notExist, err)
		}
		if _, err := tfs.Stat(notExist); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("Stat(%q) = %v, want fs.ErrNotExist", notExist, err)
		}
		if _, err := tfs.ReadFile(notExist); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("ReadFile(%q) = %v, want fs.ErrNotExist", notExist, err)
		}
		if _, err := tfs.ReadDir(notExist); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("ReadDir(%q) = %v, want fs.ErrNotExist", notExist, err)
		}
	}

	// Invalid fs paths fail with fs.ErrInvalid.
	for _, invalid := range []string{"", "/README.md", "README.md/", "foo//bar.sh", "..", "../x", "foo/../bar.sh", "./README.md"} {
		var pe *fs.PathError
		if _, err := tfs.Open(invalid); !errors.Is(err, fs.ErrInvalid) || !errors.As(err, &pe) || pe.Path != invalid {
			t.Fatalf("Open(%q) = %v, want PathError{ErrInvalid}", invalid, err)
		}
		if _, err := tfs.Stat(invalid); !errors.Is(err, fs.ErrInvalid) {
			t.Fatalf("Stat(%q) = %v, want fs.ErrInvalid", invalid, err)
		}
		if _, err := tfs.ReadDir(invalid); !errors.Is(err, fs.ErrInvalid) {
			t.Fatalf("ReadDir(%q) = %v, want fs.ErrInvalid", invalid, err)
		}
		if _, err := tfs.ReadFile(invalid); !errors.Is(err, fs.ErrInvalid) {
			t.Fatalf("ReadFile(%q) = %v, want fs.ErrInvalid", invalid, err)
		}
	}

	// Reading a directory via opened fs.File.Read or TreeFS.ReadFile returns &fs.PathError{Op: "read", Path: name, Err: fs.ErrInvalid}.
	for _, dirPath := range []string{".", "foo", "foo/deep"} {
		df, err := tfs.Open(dirPath)
		if err != nil {
			t.Fatalf("Open(%q): %v", dirPath, err)
		}
		var buf [8]byte
		_, rErr := df.Read(buf[:])
		_ = df.Close()
		var pe *fs.PathError
		if !errors.Is(rErr, fs.ErrInvalid) || !errors.As(rErr, &pe) || pe.Op != "read" || pe.Path != dirPath {
			t.Fatalf("dir(%q).Read = %#v, want PathError{Op: \"read\", Path: %q, Err: ErrInvalid}", dirPath, rErr, dirPath)
		}

		_, rfErr := tfs.ReadFile(dirPath)
		if !errors.Is(rfErr, fs.ErrInvalid) || !errors.As(rfErr, &pe) || pe.Op != "read" || pe.Path != dirPath {
			t.Fatalf("ReadFile(%q) = %#v, want PathError{Op: \"read\", Path: %q, Err: ErrInvalid}", dirPath, rfErr, dirPath)
		}
	}

	// ReadDir on a regular file fails with fs.ErrInvalid.
	if _, err := tfs.ReadDir("README.md"); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("ReadDir(README.md) = %v, want fs.ErrInvalid", err)
	}

	// fs.WalkDir traverses cleanly without choking on submodule gitlinks.
	var walked []string
	if err := fs.WalkDir(tfs, ".", func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		walked = append(walked, p)
		return nil
	}); err != nil {
		t.Fatalf("fs.WalkDir failed: %v", err)
	}
	wantWalked := []string{".", "README.md", "empty.txt", "foo", "foo/bar.sh", "foo/deep", "foo/deep/link", "foo.c"}
	if len(walked) != len(wantWalked) {
		t.Fatalf("fs.WalkDir = %v, want %v", walked, wantWalked)
	}
	for i := range wantWalked {
		if walked[i] != wantWalked[i] {
			t.Fatalf("fs.WalkDir[%d] = %q, want %q (all=%v)", i, walked[i], wantWalked[i], walked)
		}
	}
}

func TestTreeFSCancellationAndBackingErrors(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())

	blob := mustBuildTestBlob(t, SHA1, "streamed payload")
	root, err := PutPaths(ctx, SHA1, nil, MustNewPathEntry("dir/file.txt", ModeRegular, blob))
	if err != nil {
		t.Fatal(err)
	}

	// Open before cancel; lazy Blob.Open happens on first Read, so cancelling before Read surfaces context.Canceled.
	tfs := NewTreeFS(ctx, root)
	f, err := tfs.Open("dir/file.txt")
	if err != nil {
		t.Fatal(err)
	}
	cancel()

	if _, err := io.ReadAll(f); !errors.Is(err, context.Canceled) {
		t.Fatalf("ReadAll after cancel = %v, want context.Canceled", err)
	}
	_ = f.Close()

	if _, err := tfs.Open("."); !errors.Is(err, context.Canceled) {
		t.Fatalf("Open(.) after cancel = %v, want context.Canceled", err)
	}
	if _, err := tfs.Stat("."); !errors.Is(err, context.Canceled) {
		t.Fatalf("Stat(.) after cancel = %v, want context.Canceled", err)
	}

	// Invalid path still reports fs.ErrInvalid ahead of cancelled context.
	if _, err := tfs.Open("../escape"); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("Open(../escape) on cancelled ctx = %v, want fs.ErrInvalid", err)
	}

	// Dangling blob in store propagates backing ErrNotFound wrapped in *fs.PathError on Stat/Read.
	bg := context.Background()
	store := newMapReader(SHA1)
	missingBlobID := mustParseTestID(t, SHA1, "abababababababababababababababababababab")
	var rawTree bytes.Buffer
	writeRawTreeEntry(&rawTree, ModeRegular, "dangling.txt", missingBlobID)
	treeID := putRawTestObject(t, bg, store, KindTree, rawTree.String())
	lazyRootObj, err := store.Object(bg, treeID)
	if err != nil {
		t.Fatal(err)
	}
	lazyFS := NewTreeFS(bg, lazyRootObj.(Tree))
	if _, err := lazyFS.Stat("dangling.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Stat(dangling.txt) = %v, want backing ErrNotFound", err)
	}
	df, err := lazyFS.Open("dangling.txt")
	if err != nil {
		t.Fatalf("Open(dangling.txt) unexpected error before Read: %v", err)
	}
	if _, err := io.ReadAll(df); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Read(dangling.txt) = %v, want backing ErrNotFound", err)
	}
	_ = df.Close()

	// Regression: Stat(".") on a missing lazy root Tree fails with backing ErrNotFound just like Open(".") and ReadDir(".").
	missingRootID := mustParseTestID(t, SHA1, "efefefefefefefefefefefefefefefefefefefef")
	missingRootObj, err := NewLazyObject(missingRootID, KindTree, nil, store)
	if err != nil {
		t.Fatal(err)
	}
	missingRootFS := NewTreeFS(bg, missingRootObj.(Tree))
	if _, err := missingRootFS.Stat("."); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Stat(.) on missing lazy root = %v, want ErrNotFound", err)
	}
}

func TestTreeFSRapid(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]Format{SHA1, SHA256}).Draw(rt, "format")
		fileCount := rapid.IntRange(0, 6).Draw(rt, "fileCount")
		expectedContents := make(map[string][]byte, fileCount)
		var edits []TreeEdit

		for i := 0; i < fileCount; i++ {
			dir := rapid.SampledFrom([]string{"", "src/", "src/sub/", "docs/"}).Draw(rt, fmt.Sprintf("dir_%d", i))
			p := fmt.Sprintf("%sf%d.txt", dir, i)
			payload := rapid.SliceOfN(rapid.Byte(), 0, 64).Draw(rt, fmt.Sprintf("payload_%d", i))
			mode := rapid.SampledFrom([]Mode{ModeRegular, ModeExecutable, ModeSymlink}).Draw(rt, fmt.Sprintf("mode_%d", i))
			b, err := NewBlob(ctx, format, NewBytesContent(payload))
			if err != nil {
				rt.Fatal(err)
			}
			edits = append(edits, MustNewTreeEdit(p, mode, b))
			expectedContents[p] = payload
		}
		if rapid.Bool().Draw(rt, "includeGitlink") {
			raw := make([]byte, format.RawSize())
			raw[0] = 0x42
			gid, err := IDFromRawBytes(format, raw)
			if err != nil {
				rt.Fatal(err)
			}
			ge, err := NewGitlink(format, "submodule", gid)
			if err != nil {
				rt.Fatal(err)
			}
			edits = append(edits, TreeEdit{Path: "vendor/submodule", Entry: ge})
		}

		tr, err := ModifyTree(ctx, format, nil, edits...)
		if err != nil {
			rt.Fatal(err)
		}
		tfs := NewTreeFS(ctx, tr)
		for p, want := range expectedContents {
			got, err := tfs.ReadFile(p)
			if err != nil {
				rt.Fatalf("ReadFile(%q): %v", p, err)
			}
			if !bytes.Equal(got, want) {
				rt.Fatalf("ReadFile(%q) = %q, want %q", p, got, want)
			}
			fi, err := tfs.Stat(p)
			if err != nil || fi.Size() != int64(len(want)) {
				rt.Fatalf("Stat(%q) = (%v, %v), want size %d", p, fi, err, len(want))
			}
		}
		if _, err := tfs.Stat("vendor/submodule"); !errors.Is(err, fs.ErrNotExist) {
			rt.Fatalf("Stat(vendor/submodule) = %v, want fs.ErrNotExist", err)
		}
	})
}
