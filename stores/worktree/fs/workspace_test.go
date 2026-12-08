package wtfs_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/stores/worktree/fs"
	"github.com/greatliontech/git-go/worktree"
	"pgregory.net/rapid"
)

func TestOpenTreeErrorsAndOpenCloseOwnership(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Nil context panics on both Open and OpenTree.
	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{"Open", func() { _, _ = wtfs.Open(nil, t.TempDir(), wtfs.DefaultOptions()) }},
		{"OpenTree", func() { _, _ = wtfs.OpenTree(nil, filetree.NewMem(filetree.MemOptions{}), wtfs.DefaultOptions()) }},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatalf("expected %s(nil, ...) to panic", tc.name)
				}
			}()
			tc.fn()
		}()
	}

	// Nil tree returns *worktree.WorkspaceError (ErrStorageFailure).
	if _, err := wtfs.OpenTree(ctx, nil, wtfs.DefaultOptions()); !errors.Is(err, worktree.ErrStorageFailure) {
		t.Fatalf("OpenTree(nil) = %v, want worktree.ErrStorageFailure", err)
	}
	if _, err := wtfs.OpenTree(ctx, filetree.NewMem(filetree.MemOptions{}), wtfs.Options{ExcludeTopLevelEntry: "a/b"}); !errors.Is(err, worktree.ErrOutsideRoot) {
		t.Fatalf("OpenTree(invalid ExcludeTopLevelEntry) = %v, want worktree.ErrOutsideRoot", err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := wtfs.OpenTree(canceledCtx, filetree.NewMem(filetree.MemOptions{}), wtfs.DefaultOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("OpenTree(canceled) = %v, want context.Canceled", err)
	}
	if _, err := wtfs.Open(canceledCtx, t.TempDir(), wtfs.DefaultOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("Open(canceled) = %v, want context.Canceled", err)
	}

	// Empty or missing dir on Open fails as worktree.ErrStorageFailure (not ErrNoEntry).
	if _, err := wtfs.Open(ctx, "", wtfs.DefaultOptions()); !errors.Is(err, worktree.ErrStorageFailure) {
		t.Fatalf("Open(empty dir) = %v, want worktree.ErrStorageFailure", err)
	}
	missingErr := func() error {
		_, err := wtfs.Open(ctx, filepath.Join(t.TempDir(), "nonexistent"), wtfs.DefaultOptions())
		return err
	}()
	if !errors.Is(missingErr, worktree.ErrStorageFailure) || errors.Is(missingErr, worktree.ErrNoEntry) {
		t.Fatalf("Open(nonexistent dir) = %v, want worktree.ErrStorageFailure without ErrNoEntry", missingErr)
	}

	// Supplied tree via OpenTree is NOT owned/closed by Workspace.Close.
	rec := &recordingTree{Tree: filetree.NewMem(filetree.MemOptions{})}
	borrowed, err := wtfs.OpenTree(ctx, rec, wtfs.DefaultOptions())
	if err != nil {
		t.Fatalf("OpenTree(rec): %v", err)
	}
	if borrowed.Tree() != rec {
		t.Fatal("Tree() did not return underlying filetree.Tree")
	}
	if err := borrowed.Close(); err != nil {
		t.Fatalf("borrowed.Close: %v", err)
	}
	if rec.closeCalls != 0 {
		t.Fatalf("borrowed Tree closed %d times, want 0", rec.closeCalls)
	}

	// Open with dir owns the OSTree and closes it at most once.
	owned, err := wtfs.Open(ctx, t.TempDir(), wtfs.Options{
		SupportsSymlinks:   true,
		SupportsExecutable: true,
		HasStatIdentity:    true,
	})
	if err != nil {
		t.Fatalf("Open(Dir): %v", err)
	}
	if err := owned.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := owned.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	var nilWS *wtfs.Workspace
	if nilWS.Tree() != nil {
		t.Fatal("expected nil Workspace.Tree() == nil")
	}
	if err := nilWS.Close(); err != nil {
		t.Fatalf("nil Workspace.Close() = %v, want nil", err)
	}
}

func TestWriteFileCreateOnlyRoutingAndStatMapping(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	rec := &recordingTree{Tree: filetree.NewMem(filetree.MemOptions{})}
	ws, err := wtfs.OpenTree(ctx, rec, wtfs.DefaultOptions())
	if err != nil {
		t.Fatalf("OpenTree: %v", err)
	}

	modTime := time.Unix(1_710_000_000, 123_456_789).UTC()
	if err := ws.WriteFile(ctx, "sub/run.sh", strings.NewReader("#!/bin/sh\n"), worktree.WriteOptions{
		CreateOnly:    true,
		CreateParents: true,
		Executable:    true,
		ReadOnly:      true,
		ModTime:       modTime,
	}); err != nil {
		t.Fatalf("WriteFile(CreateOnly=true): %v", err)
	}
	if rec.writeStreamCalls != 1 || rec.publishStreamCalls != 0 {
		t.Fatalf("CreateOnly=true calls: writeStream=%d publishStream=%d, want (1, 0)", rec.writeStreamCalls, rec.publishStreamCalls)
	}

	// CreateOnly=true on occupied path fails with ErrEntryExists without overwriting.
	if err := ws.WriteFile(ctx, "sub/run.sh", strings.NewReader("overwrite"), worktree.WriteOptions{
		CreateOnly: true,
	}); !errors.Is(err, worktree.ErrEntryExists) {
		t.Fatalf("CreateOnly=true on existing file = %v, want ErrEntryExists", err)
	}

	// CreateOnly=false routes through PublishStream and atomically replaces the file.
	if err := ws.WriteFile(ctx, "sub/run.sh", strings.NewReader("#!/bin/sh\necho v2\n"), worktree.WriteOptions{
		CreateOnly: false,
		Executable: true,
		ReadOnly:   true,
		ModTime:    modTime,
	}); err != nil {
		t.Fatalf("WriteFile(CreateOnly=false): %v", err)
	}
	if rec.publishStreamCalls != 1 {
		t.Fatalf("CreateOnly=false publishStreamCalls = %d, want 1", rec.publishStreamCalls)
	}

	entry, err := ws.Lstat(ctx, "sub/run.sh")
	if err != nil {
		t.Fatalf("Lstat: %v", err)
	}
	if entry.Kind != worktree.KindRegular || !entry.Executable || !entry.ReadOnly || !entry.HasModTime || !entry.ModTime.Equal(modTime) {
		t.Fatalf("unexpected Lstat entry: %+v", entry)
	}
	if entry.Stat.Kind != index.ObservedRegular || !entry.Stat.Executable ||
		entry.Stat.Size != uint64(len("#!/bin/sh\necho v2\n")) ||
		entry.Stat.MTimeSec != uint32(modTime.Unix()) ||
		entry.Stat.MTimeNsec != uint32(modTime.Nanosecond()) ||
		entry.Stat.Dev == 0 || entry.Stat.Ino == 0 {
		t.Fatalf("unexpected ObservedStat mapping: %+v", entry.Stat)
	}

	// Verify OSTree stat mapping as well.
	osWS, err := wtfs.Open(context.Background(), t.TempDir(), wtfs.Options{
		SupportsSymlinks:   true,
		SupportsExecutable: true,
		HasStatIdentity:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = osWS.Close() }()

	if err := osWS.WriteFile(ctx, "file.txt", strings.NewReader("abc"), worktree.WriteOptions{
		CreateOnly: true,
		ModTime:    time.Unix(1_700_000_000, 0).UTC(),
	}); err != nil {
		t.Fatalf("osWS.WriteFile: %v", err)
	}
	osEntry, err := osWS.Lstat(ctx, "file.txt")
	if err != nil {
		t.Fatalf("osWS.Lstat: %v", err)
	}
	if osEntry.Kind != worktree.KindRegular || osEntry.Size != 3 || osEntry.Stat.MTimeSec != 1_700_000_000 || osEntry.Stat.Ino == 0 {
		t.Fatalf("unexpected OSTree Lstat: %+v", osEntry)
	}
}

func TestErrorTranslationAndPrecedence(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	rec := &recordingTree{Tree: filetree.NewMem(filetree.MemOptions{})}
	ws, err := wtfs.OpenTree(ctx, rec, wtfs.DefaultOptions())
	if err != nil {
		t.Fatalf("OpenTree: %v", err)
	}

	// 1. Path validation precedes cancellation (REQ-filesystem-path-first).
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	err = ws.WriteFile(cancelledCtx, "../escape", strings.NewReader("x"), worktree.WriteOptions{})
	if !errors.Is(err, worktree.ErrOutsideRoot) || !errors.Is(err, filetree.ErrOutsideRoot) {
		t.Fatalf("cancelled invalid path = %v, want ErrOutsideRoot wrapping filetree.ErrOutsideRoot", err)
	}

	// 2. Pure cancellation passes through unwrapped (REQ-worktree-cancel).
	err = ws.WriteFile(cancelledCtx, "valid.txt", strings.NewReader("x"), worktree.WriteOptions{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled valid path = %v, want context.Canceled", err)
	}
	var wsErr *worktree.WorkspaceError
	if errors.As(err, &wsErr) {
		t.Fatalf("pure context.Canceled must not be wrapped in *WorkspaceError, got %#v", wsErr)
	}

	// 3. OutcomeUnknown translates to worktree.ErrOutcomeUnknown preserving Cause.
	rec.injectErr = &filetree.OutcomeUnknownError{
		Path:            "f",
		RenameCompleted: true,
		Err:             os.ErrPermission,
	}
	err = ws.WriteFile(ctx, "f", strings.NewReader("x"), worktree.WriteOptions{})
	if !errors.Is(err, worktree.ErrOutcomeUnknown) || !errors.Is(err, filetree.ErrOutcomeUnknown) || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("OutcomeUnknown translation = %v", err)
	}

	// 4. Cancellation accompanied by cleanup failure classifies as ErrStorageFailure ahead of pure cancellation!
	cleanupBoom := errors.New("unlink temp failed")
	rec.injectErr = &filetree.StorageFailureError{
		Path:       "f",
		Op:         "publish",
		Err:        context.Canceled,
		PriorErr:   context.Canceled,
		CleanupErr: cleanupBoom,
	}
	err = ws.WriteFile(ctx, "f", strings.NewReader("x"), worktree.WriteOptions{})
	if !errors.Is(err, worktree.ErrStorageFailure) || !errors.Is(err, cleanupBoom) || !errors.Is(err, context.Canceled) {
		t.Fatalf("combined cancel+cleanup translation = %v, want ErrStorageFailure preserving both causes", err)
	}

	// 5. fsio.ErrBrokenFence translates to worktree.ErrStorageFailure.
	rec.injectErr = fsio.ErrBrokenFence
	if _, err := ws.Lstat(ctx, "f"); !errors.Is(err, worktree.ErrStorageFailure) || !errors.Is(err, fsio.ErrBrokenFence) {
		t.Fatalf("ErrBrokenFence translation = %v, want ErrStorageFailure wrapping ErrBrokenFence", err)
	}
}

func TestWorkspaceDifferentialRapid(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()

		treeWS, err := worktree.NewTreeWorkspace(object.SHA1, nil, nil)
		if err != nil {
			rt.Fatal(err)
		}
		memWS, err := wtfs.OpenTree(ctx, filetree.NewMem(filetree.MemOptions{}), wtfs.DefaultOptions())
		if err != nil {
			rt.Fatal(err)
		}

		osRoot, err := os.MkdirTemp(t.TempDir(), "ws-*")
		if err != nil {
			rt.Fatal(err)
		}
		osWS, err := wtfs.Open(context.Background(), osRoot, wtfs.Options{
			SupportsSymlinks:   true,
			SupportsExecutable: runtime.GOOS != "windows",
			HasStatIdentity:    true,
		})
		if err != nil {
			rt.Fatal(err)
		}
		defer func() { _ = osWS.Close() }()

		all := []struct {
			name string
			ws   worktree.Workspace
		}{
			{"tree", treeWS},
			{"mem", memWS},
			{"os", osWS},
		}

		paths := []string{
			"",
			"../escape",
			"/abs",
			"a",
			"b",
			"a/f1",
			"a/f2",
			"a/sub",
			"a/sub/leaf",
			"b/link",
			"linkroot",
			"linkroot/f1",
		}
		linkTargets := []string{
			"a",
			"../outside",
			"/abs/target",
			"a/f1",
		}

		steps := rapid.IntRange(1, 25).Draw(rt, "steps")
		for step := range steps {
			p := rapid.SampledFrom(paths).Draw(rt, "path")
			op := rapid.IntRange(0, 7).Draw(rt, "op")

			switch op {
			case 0: // WriteFile
				payload := rapid.SliceOfN(rapid.Byte(), 0, 12).Draw(rt, "payload")
				opts := worktree.WriteOptions{
					CreateOnly:    rapid.Bool().Draw(rt, "createOnly"),
					Executable:    rapid.Bool().Draw(rt, "exec"),
					CreateParents: rapid.Bool().Draw(rt, "createParents"),
				}
				var classes [3]string
				for i, impl := range all {
					classes[i] = classifyWorkspaceErr(impl.ws.WriteFile(ctx, p, bytes.NewReader(payload), opts))
				}
				if classes[0] != classes[1] || classes[1] != classes[2] {
					rt.Fatalf("step %d WriteFile(%q, %+v): classes=%v", step, p, opts, classes)
				}

			case 1: // PutSymlink
				target := rapid.SampledFrom(linkTargets).Draw(rt, "target")
				replace := rapid.Bool().Draw(rt, "replace")
				var classes [3]string
				for i, impl := range all {
					classes[i] = classifyWorkspaceErr(impl.ws.PutSymlink(ctx, p, target, replace))
				}
				if classes[0] != classes[1] || classes[1] != classes[2] {
					rt.Fatalf("step %d PutSymlink(%q -> %q, replace=%v): classes=%v", step, p, target, replace, classes)
				}

			case 2: // MkdirAll
				var classes [3]string
				for i, impl := range all {
					classes[i] = classifyWorkspaceErr(impl.ws.MkdirAll(ctx, p))
				}
				if classes[0] != classes[1] || classes[1] != classes[2] {
					rt.Fatalf("step %d MkdirAll(%q): classes=%v", step, p, classes)
				}

			case 3: // Remove
				var classes [3]string
				for i, impl := range all {
					classes[i] = classifyWorkspaceErr(impl.ws.Remove(ctx, p))
				}
				if classes[0] != classes[1] || classes[1] != classes[2] {
					rt.Fatalf("step %d Remove(%q): classes=%v", step, p, classes)
				}

			case 4: // Lstat
				var entries [3]worktree.WorkspaceEntry
				var classes [3]string
				for i, impl := range all {
					e, lErr := impl.ws.Lstat(ctx, p)
					entries[i] = e
					classes[i] = classifyWorkspaceErr(lErr)
				}
				if classes[0] != classes[1] || classes[1] != classes[2] {
					rt.Fatalf("step %d Lstat(%q): classes=%v", step, p, classes)
				}
				if classes[0] == "ok" {
					for i := 1; i < 3; i++ {
						if entries[0].Kind != entries[i].Kind || entries[0].Name != entries[i].Name || entries[0].Path != entries[i].Path {
							rt.Fatalf("step %d Lstat(%q) mismatch: tree=%+v vs %s=%+v", step, p, entries[0], all[i].name, entries[i])
						}
						if entries[0].Kind != worktree.KindDirectory {
							if entries[0].Size != entries[i].Size {
								rt.Fatalf("step %d Lstat(%q) size mismatch: tree=%+v vs %s=%+v", step, p, entries[0], all[i].name, entries[i])
							}
							if (i != 2 || runtime.GOOS != "windows") && entries[0].Executable != entries[i].Executable {
								rt.Fatalf("step %d Lstat(%q) exec mismatch: tree=%+v vs %s=%+v", step, p, entries[0], all[i].name, entries[i])
							}
						}
					}
				}

			case 5: // ReadFile + Open
				var data [3][]byte
				var classes [3]string
				for i, impl := range all {
					b, rErr := impl.ws.ReadFile(ctx, p)
					data[i] = b
					classes[i] = classifyWorkspaceErr(rErr)

					rc, oErr := impl.ws.Open(ctx, p)
					if classifyWorkspaceErr(oErr) != classes[i] {
						rt.Fatalf("step %d Open vs ReadFile(%q) class mismatch on %s: open=%v read=%v", step, p, impl.name, oErr, rErr)
					}
					if oErr == nil {
						streamBytes, sErr := io.ReadAll(rc)
						_ = rc.Close()
						if sErr != nil || !bytes.Equal(streamBytes, b) {
							rt.Fatalf("step %d Open stream mismatch on %s", step, impl.name)
						}
					}
				}
				if classes[0] != classes[1] || classes[1] != classes[2] {
					rt.Fatalf("step %d ReadFile(%q): classes=%v", step, p, classes)
				}
				if classes[0] == "ok" && (!bytes.Equal(data[0], data[1]) || !bytes.Equal(data[1], data[2])) {
					rt.Fatalf("step %d ReadFile(%q) bytes mismatch", step, p)
				}

			case 6: // Readlink
				var targets [3]string
				var classes [3]string
				for i, impl := range all {
					tgt, lErr := impl.ws.Readlink(ctx, p)
					targets[i] = tgt
					classes[i] = classifyWorkspaceErr(lErr)
				}
				if classes[0] != classes[1] || classes[1] != classes[2] {
					rt.Fatalf("step %d Readlink(%q): classes=%v", step, p, classes)
				}
				if classes[0] == "ok" && (targets[0] != targets[1] || targets[1] != targets[2]) {
					rt.Fatalf("step %d Readlink(%q) target mismatch: %v", step, p, targets)
				}

			case 7: // ReadDir
				var lists [3][]worktree.WorkspaceEntry
				var classes [3]string
				for i, impl := range all {
					ls, dErr := impl.ws.ReadDir(ctx, p)
					lists[i] = ls
					classes[i] = classifyWorkspaceErr(dErr)
				}
				if classes[0] != classes[1] || classes[1] != classes[2] {
					rt.Fatalf("step %d ReadDir(%q): classes=%v", step, p, classes)
				}
				if classes[0] == "ok" {
					if len(lists[0]) != len(lists[1]) || len(lists[1]) != len(lists[2]) {
						rt.Fatalf("step %d ReadDir(%q) lengths=%d,%d,%d", step, p, len(lists[0]), len(lists[1]), len(lists[2]))
					}
					for j := range lists[0] {
						for i := 1; i < 3; i++ {
							if lists[0][j].Name != lists[i][j].Name || lists[0][j].Path != lists[i][j].Path || lists[0][j].Kind != lists[i][j].Kind {
								rt.Fatalf("step %d ReadDir(%q)[%d] mismatch: tree=%+v vs %s=%+v", step, p, j, lists[0][j], all[i].name, lists[i][j])
							}
						}
					}
				}
			}
		}
	})
}

func TestWorkspaceRenamerParity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	treeWS, err := worktree.NewTreeWorkspace(object.SHA1, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	memWS, err := wtfs.OpenTree(ctx, filetree.NewMem(filetree.MemOptions{}), wtfs.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	osWS, err := wtfs.Open(context.Background(), t.TempDir(), wtfs.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = osWS.Close() })

	for _, ws := range []worktree.Workspace{treeWS, memWS, osWS} {
		if err := ws.WriteFile(ctx, "src/a.txt", strings.NewReader("alpha"), worktree.WriteOptions{CreateParents: true}); err != nil {
			t.Fatal(err)
		}
		if err := ws.WriteFile(ctx, "other.txt", strings.NewReader("beta"), worktree.WriteOptions{}); err != nil {
			t.Fatal(err)
		}
		ren := ws.(worktree.WorkspaceRenamer)
		if err := ren.Rename(ctx, "missing.txt", "dst.txt", false); !errors.Is(err, worktree.ErrNoEntry) {
			t.Fatalf("Rename(missing) = %v, want ErrNoEntry", err)
		}
		if err := ren.Rename(ctx, "src/a.txt", "other.txt", false); !errors.Is(err, worktree.ErrEntryExists) {
			t.Fatalf("Rename(occupied without replace) = %v, want ErrEntryExists", err)
		}
		if err := ren.Rename(ctx, "src/a.txt", "other.txt", true); err != nil {
			t.Fatalf("Rename(replace): %v", err)
		}
		got, err := ws.ReadFile(ctx, "other.txt")
		if err != nil || string(got) != "alpha" {
			t.Fatalf("ReadFile(other.txt) = (%q, %v)", got, err)
		}
	}

	type noRenamerTree struct{ filetree.Tree }
	noRenWS, err := wtfs.OpenTree(ctx, noRenamerTree{Tree: filetree.NewMem(filetree.MemOptions{})}, wtfs.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if noRenWS.CanRename() {
		t.Fatal("CanRename() = true on non-Renamer tree, want false")
	}
	if ren, ok := worktree.ResolveWorkspaceRenamer(noRenWS); ok || ren != nil {
		t.Fatalf("ResolveWorkspaceRenamer(noRenWS) = (%v, %v), want (nil, false)", ren, ok)
	}
	if ren, ok := worktree.UnwrapWorkspaceAs[worktree.WorkspaceRenamer](noRenWS); ok || ren != nil {
		t.Fatalf("UnwrapWorkspaceAs[WorkspaceRenamer](noRenWS) = (%v, %v), want (nil, false)", ren, ok)
	}
	if gotFS, ok := worktree.UnwrapWorkspaceAs[*wtfs.Workspace](noRenWS); !ok || gotFS != noRenWS {
		t.Fatalf("UnwrapWorkspaceAs[*Workspace](noRenWS) = (%v, %v), want (%v, true)", gotFS, ok, noRenWS)
	}
	if err := noRenWS.Rename(ctx, "a", "b", false); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("noRenWS.Rename = %v, want ErrCapabilityUnavailable", err)
	}
}

func TestExcludeTopLevelEntry(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".git", "objects"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "sub", ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", ".git", "HEAD"), []byte("nested\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := wtfs.Open(context.Background(), dir, wtfs.Options{ExcludeTopLevelEntry: "a/b"}); !errors.Is(err, worktree.ErrOutsideRoot) {
		t.Fatalf("Open(invalid ExcludeTopLevelEntry) = %v, want ErrOutsideRoot", err)
	}

	opts := wtfs.DefaultOptions()
	opts.ExcludeTopLevelEntry = ".git"
	opts.CaseInsensitive = true
	ws, err := wtfs.Open(context.Background(), dir, opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer ws.Close()

	entries, err := ws.ReadDir(ctx, "")
	if err != nil {
		t.Fatalf("ReadDir(root): %v", err)
	}
	for _, e := range entries {
		if strings.EqualFold(e.Name, ".git") {
			t.Fatalf("ReadDir(root) exposed excluded top-level entry %q", e.Name)
		}
	}

	// Nested sub/.git must remain visible for nested-repository detectors.
	subEntries, err := ws.ReadDir(ctx, "sub")
	if err != nil {
		t.Fatalf("ReadDir(sub): %v", err)
	}
	if len(subEntries) != 1 || subEntries[0].Name != ".git" {
		t.Fatalf("ReadDir(sub) = %+v, want nested .git", subEntries)
	}
	if _, err := ws.Lstat(ctx, "sub/.git"); err != nil {
		t.Fatalf("Lstat(sub/.git): %v", err)
	}

	for _, blocked := range []string{".git", ".git/HEAD", ".GIT/HEAD"} {
		if _, err := ws.Lstat(ctx, blocked); !errors.Is(err, worktree.ErrOutsideRoot) {
			t.Fatalf("Lstat(%q) = %v, want ErrOutsideRoot", blocked, err)
		}
		if _, err := ws.ReadFile(ctx, blocked); !errors.Is(err, worktree.ErrOutsideRoot) {
			t.Fatalf("ReadFile(%q) = %v, want ErrOutsideRoot", blocked, err)
		}
		if _, err := ws.Open(ctx, blocked); !errors.Is(err, worktree.ErrOutsideRoot) {
			t.Fatalf("Open(%q) = %v, want ErrOutsideRoot", blocked, err)
		}
		if _, err := ws.ReadDir(ctx, blocked); !errors.Is(err, worktree.ErrOutsideRoot) {
			t.Fatalf("ReadDir(%q) = %v, want ErrOutsideRoot", blocked, err)
		}
		if err := ws.WriteFile(ctx, blocked, strings.NewReader("x"), worktree.WriteOptions{}); !errors.Is(err, worktree.ErrOutsideRoot) {
			t.Fatalf("WriteFile(%q) = %v, want ErrOutsideRoot", blocked, err)
		}
		if err := ws.Remove(ctx, blocked); !errors.Is(err, worktree.ErrOutsideRoot) {
			t.Fatalf("Remove(%q) = %v, want ErrOutsideRoot", blocked, err)
		}
		if err := ws.Rename(ctx, "tracked.txt", blocked, true); !errors.Is(err, worktree.ErrOutsideRoot) {
			t.Fatalf("Rename(dst=%q) = %v, want ErrOutsideRoot", blocked, err)
		}
		if err := ws.Rename(ctx, blocked, "other.txt", true); !errors.Is(err, worktree.ErrOutsideRoot) {
			t.Fatalf("Rename(src=%q) = %v, want ErrOutsideRoot", blocked, err)
		}
	}
}

type unwrappingTreeDecorator struct {
	filetree.Tree
}

func (d unwrappingTreeDecorator) UnwrapTree() any { return d.Tree }

func TestWorkspaceExcludedSymlinkHopDecoratedRenameAndTeardown(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. ExcludeTopLevelEntry blocks relative symlink hops ("link" -> ".git" and "sub/link" -> "../.git")
	// on both OpenTree(MemTree) and Open(dir).
	mem := filetree.NewMem(filetree.MemOptions{})
	if err := mem.PublishFile(ctx, ".git/HEAD", []byte("ref: refs/heads/main\n"), filetree.WriteOptions{CreateParents: true}); err != nil {
		t.Fatal(err)
	}
	if err := mem.MkdirAll(ctx, ".git/refs"); err != nil {
		t.Fatal(err)
	}
	opts := wtfs.DefaultOptions()
	opts.ExcludeTopLevelEntry = ".git"
	opts.CaseInsensitive = true

	memWS, err := wtfs.OpenTree(ctx, unwrappingTreeDecorator{Tree: mem}, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := memWS.PutSymlink(ctx, "link", ".git", false); err != nil {
		t.Fatalf("PutSymlink(link -> .git): %v", err)
	}
	if err := mem.MkdirAll(ctx, "sub"); err != nil {
		t.Fatal(err)
	}
	if err := memWS.PutSymlink(ctx, "sub/link", "../.GIT", false); err != nil {
		t.Fatalf("PutSymlink(sub/link -> ../.GIT): %v", err)
	}
	for _, probe := range []string{"link/HEAD", "sub/link/HEAD"} {
		if _, err := memWS.ReadFile(ctx, probe); !errors.Is(err, worktree.ErrOutsideRoot) {
			t.Fatalf("memWS.ReadFile(%q) = %v, want ErrOutsideRoot", probe, err)
		}
		if _, err := memWS.Open(ctx, probe); !errors.Is(err, worktree.ErrOutsideRoot) {
			t.Fatalf("memWS.Open(%q) = %v, want ErrOutsideRoot", probe, err)
		}
		if _, err := memWS.Lstat(ctx, probe); !errors.Is(err, worktree.ErrOutsideRoot) {
			t.Fatalf("memWS.Lstat(%q) = %v, want ErrOutsideRoot", probe, err)
		}
	}
	for _, dirProbe := range []string{"link/refs", "sub/link/refs"} {
		if _, err := memWS.ReadDir(ctx, dirProbe); !errors.Is(err, worktree.ErrOutsideRoot) {
			t.Fatalf("memWS.ReadDir(%q) = %v, want ErrOutsideRoot", dirProbe, err)
		}
	}

	// 2. CanRename and Rename unwrap filetree.Renamer across TreeUnwrapper decorators!
	if !memWS.CanRename() {
		t.Fatal("CanRename() = false on TreeUnwrapper over MemTree, want true")
	}
	if err := memWS.WriteFile(ctx, "src.txt", strings.NewReader("hello"), worktree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := memWS.Rename(ctx, "src.txt", "dst.txt", true); err != nil {
		t.Fatalf("Rename across TreeUnwrapper: %v", err)
	}
	if got, err := memWS.ReadFile(ctx, "dst.txt"); err != nil || string(got) != "hello" {
		t.Fatalf("ReadFile(dst.txt) = (%q, %v), want hello", got, err)
	}

	// 3. Host Open(dir): symlink hop into .git is blocked AND Close() + os.RemoveAll(dir) succeeds cleanly!
	hostDir := filepath.Join(t.TempDir(), "wt")
	if err := os.MkdirAll(filepath.Join(hostDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostDir, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	hostWS, err := wtfs.Open(ctx, hostDir, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := hostWS.WriteFile(ctx, "tracked.txt", strings.NewReader("payload"), worktree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := hostWS.PutSymlink(ctx, "link", ".git", false); err == nil {
		if _, rErr := hostWS.ReadFile(ctx, "link/HEAD"); !errors.Is(rErr, worktree.ErrOutsideRoot) {
			t.Fatalf("hostWS.ReadFile(link/HEAD) = %v, want ErrOutsideRoot", rErr)
		}
	}
	if err := hostWS.Close(); err != nil {
		t.Fatalf("hostWS.Close(): %v", err)
	}
	if err := os.RemoveAll(hostDir); err != nil {
		t.Fatalf("os.RemoveAll(hostDir) after Close(): %v", err)
	}
}
