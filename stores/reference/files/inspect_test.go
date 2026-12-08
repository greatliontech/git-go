package reffiles_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
	"github.com/greatliontech/git-go/stores/reference/files"
	"pgregory.net/rapid"
)

type physicalWalkCapture struct {
	gotStart      bool
	format        object.Format
	verifyRefName func(string, bool) bool
	examined      []string
	unexamined    []string
	rootRegular   map[string][]byte
	looseEntries  map[string]files.LoosePhysicalEntry
	packedCalls   int
	packed        files.PackedPhysicalFile
}

func newPhysicalWalkCapture() (*physicalWalkCapture, *files.PhysicalVisitor) {
	capOut := &physicalWalkCapture{
		rootRegular:  make(map[string][]byte),
		looseEntries: make(map[string]files.LoosePhysicalEntry),
	}
	v := &files.PhysicalVisitor{
		OnStart: func(format object.Format, verifyRefName func(string, bool) bool) {
			capOut.gotStart = true
			capOut.format = format
			capOut.verifyRefName = verifyRefName
		},
		OnExamined: func(relPath string) {
			capOut.examined = append(capOut.examined, relPath)
		},
		OnUnexamined: func(relPath string) {
			capOut.unexamined = append(capOut.unexamined, relPath)
		},
		OnRootRegular: func(relPath string, data []byte) {
			capOut.rootRegular[relPath] = bytes.Clone(data)
		},
		OnLooseEntry: func(entry files.LoosePhysicalEntry) {
			entry.Data = bytes.Clone(entry.Data)
			entry.UnresolvableEvidence = bytes.Clone(entry.UnresolvableEvidence)
			capOut.looseEntries[entry.RelPath] = entry
		},
		OnPackedRefs: func(packed files.PackedPhysicalFile) {
			capOut.packedCalls++
			packed.Data = bytes.Clone(packed.Data)
			capOut.packed = packed
		},
	}
	return capOut, v
}

func TestWalkPhysicalScopeSymlinksAndPacked(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	repoRoot := t.TempDir()
	opts := reffiles.DefaultOptions()
	opts.RepoDir = repoRoot
	opts.AccessBoundary = repoRoot
	opts.VerifyRefName = testVerifyRefName
	s, err := reffiles.Open(ctx, repoRoot, object.SHA1, opts)
	if err != nil {
		t.Fatal(err)
	}

	inspector, ok := reference.UnwrapAs[files.PhysicalInspector](s)
	if !ok {
		t.Fatalf("*reffiles.Store does not satisfy files.PhysicalInspector")
	}

	// Nil visitor is safely ignored; cancelled context records rootDir in OnUnexamined.
	if err := inspector.WalkPhysical(ctx, nil); err != nil {
		t.Fatalf("WalkPhysical(nil visitor): %v", err)
	}
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	cancelCap, cancelVis := newPhysicalWalkCapture()
	if err := inspector.WalkPhysical(cancelledCtx, cancelVis); !errors.Is(err, context.Canceled) {
		t.Fatalf("WalkPhysical(cancelled) = %v, want context.Canceled", err)
	}
	if !cancelCap.gotStart || !slices.Contains(cancelCap.unexamined, s.RootDir()) {
		t.Fatalf("cancelled WalkPhysical capture = %+v, want OnStart and rootDir in unexamined", cancelCap)
	}

	c1 := oid(t, object.SHA1, '1')
	nullID, _ := object.SHA1.NullID()

	hasFIFO := true
	if mkErr := fsio.MakeFIFO(filepath.Join(repoRoot, "AUTO_MERGE"), 0o644); errors.Is(mkErr, errors.ErrUnsupported) {
		hasFIFO = false
	} else if mkErr != nil {
		t.Fatalf("MakeFIFO root: %v", mkErr)
	}
	headBytes := []byte("ref: refs/tags/not-a-branch")
	if err := os.WriteFile(filepath.Join(repoRoot, "HEAD"), headBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoRoot, "HEAD.lock"), []byte("lock"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(repoRoot, "refs", "heads", ".dotdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoRoot, "refs", "heads", ".dotdir", "bad"), []byte(c1.String()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoRoot, "refs", "heads", "skip.lock"), []byte("active lock"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoRoot, "refs", "heads", ".dot.lock"), []byte("not-hex\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if hasFIFO {
		if mkErr := fsio.MakeFIFO(filepath.Join(repoRoot, "refs", "heads", "fifo-ref"), 0o644); mkErr != nil {
			t.Fatalf("MakeFIFO under refs: %v", mkErr)
		}
	}
	if err := os.WriteFile(filepath.Join(repoRoot, "refs", "heads", "null-oid"), []byte(nullID.String()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoRoot, "refs", "heads", "extra-suffix"), []byte(c1.String()+" extra\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink("does/not/exist", filepath.Join(repoRoot, "refs", "heads", "sym-missing")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("null-oid/child", filepath.Join(repoRoot, "refs", "heads", "sym-notdir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("sym-loop-b", filepath.Join(repoRoot, "refs", "heads", "sym-loop-a")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("sym-loop-a", filepath.Join(repoRoot, "refs", "heads", "sym-loop-b")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("extra-suffix", filepath.Join(repoRoot, "refs", "heads", "sym-valid")); err != nil {
		t.Fatal(err)
	}

	packedRaw := fmt.Sprintf("# pack-refs with: sorted \n%s refs/heads/z\n%s refs/heads/a\n", c1, c1)
	if err := os.WriteFile(filepath.Join(repoRoot, "packed-refs"), []byte(packedRaw), 0o644); err != nil {
		t.Fatal(err)
	}

	capOut, vis := newPhysicalWalkCapture()
	if err := s.WalkPhysical(ctx, vis); err != nil {
		t.Fatalf("WalkPhysical: %v", err)
	}

	if !capOut.gotStart || capOut.format != object.SHA1 || capOut.verifyRefName == nil {
		t.Fatalf("OnStart = (got=%v, format=%v, verifyNil=%v)", capOut.gotStart, capOut.format, capOut.verifyRefName == nil)
	}
	if !capOut.verifyRefName("HEAD", false) || capOut.verifyRefName("HEAD", true) {
		t.Fatalf("unexpected VerifyRefName callback behavior on HEAD")
	}
	if !bytes.Equal(capOut.rootRegular["HEAD"], headBytes) {
		t.Fatalf("OnRootRegular[HEAD] = %q, want %q", capOut.rootRegular["HEAD"], headBytes)
	}
	if _, hasAutoMerge := capOut.rootRegular["AUTO_MERGE"]; hasAutoMerge || slices.Contains(capOut.examined, "AUTO_MERGE") {
		t.Fatalf("root FIFO AUTO_MERGE should be skipped, examined=%v", capOut.examined)
	}
	if _, hasSkipLock := capOut.looseEntries["refs/heads/skip.lock"]; hasSkipLock || slices.Contains(capOut.examined, "refs/heads/skip.lock") {
		t.Fatalf("non-dot .lock should be skipped")
	}
	if e, ok := capOut.looseEntries["refs/heads/.dot.lock"]; !ok || e.Kind != files.PhysicalEntryRegular || string(e.Data) != "not-hex\n" {
		t.Fatalf(".dot.lock entry = (%+v, %v), want regular with payload", e, ok)
	}
	if e, ok := capOut.looseEntries["refs/heads/.dotdir/bad"]; !ok || e.Kind != files.PhysicalEntryRegular {
		t.Fatalf(".dotdir/bad entry = (%+v, %v), want regular", e, ok)
	}
	if hasFIFO {
		if e, ok := capOut.looseEntries["refs/heads/fifo-ref"]; !ok || e.Kind != files.PhysicalEntryOther || e.ModeString == "" {
			t.Fatalf("fifo-ref entry = (%+v, %v), want PhysicalEntryOther", e, ok)
		}
	}
	for _, unres := range []string{
		"refs/heads/sym-missing",
		"refs/heads/sym-notdir",
		"refs/heads/sym-loop-a",
		"refs/heads/sym-loop-b",
	} {
		e, ok := capOut.looseEntries[unres]
		if !ok || e.Kind != files.PhysicalEntrySymlink || e.UnresolvableDetail == "" || len(e.UnresolvableEvidence) == 0 {
			t.Fatalf("unresolvable symlink %s = (%+v, %v)", unres, e, ok)
		}
		if !slices.Contains(capOut.unexamined, unres+":target") {
			t.Fatalf("missing %s:target in unexamined=%v", unres, capOut.unexamined)
		}
	}
	if sv, ok := capOut.looseEntries["refs/heads/sym-valid"]; !ok || sv.Kind != files.PhysicalEntrySymlink || sv.SymlinkTarget != "refs/heads/extra-suffix" {
		t.Fatalf("sym-valid = (%+v, %v), want SymlinkTarget=refs/heads/extra-suffix", sv, ok)
	}
	if capOut.packedCalls != 1 || !capOut.packed.Regular || string(capOut.packed.Data) != packedRaw {
		t.Fatalf("packed capture = (calls=%d, %+v), want 1 regular packed-refs", capOut.packedCalls, capOut.packed)
	}

	// Symlink escaping AccessBoundary aborts WalkPhysical with ErrStorageFailure and marks :target unexamined.
	outside := filepath.Join(t.TempDir(), "outside-target")
	if err := os.WriteFile(outside, []byte(c1.String()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repoRoot, "refs", "heads", "sym-escape")); err != nil {
		t.Fatal(err)
	}
	escCap, escVis := newPhysicalWalkCapture()
	if err := s.WalkPhysical(ctx, escVis); !errors.Is(err, reference.ErrStorageFailure) {
		t.Fatalf("WalkPhysical on boundary-escaping symlink = %v, want ErrStorageFailure", err)
	}
	if !slices.Contains(escCap.unexamined, "refs/heads/sym-escape:target") {
		t.Fatalf("boundary-escaping symlink unexamined = %v, want refs/heads/sym-escape:target", escCap.unexamined)
	}
}

func TestWalkPhysicalZeroOptionsCustomNamesAndPruning(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c1 := oid(t, object.SHA1, '1')

	t.Run("zero-option WalkPhysical omits packed-refs and nil VerifyRefName while visiting custom loose names", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "FOO"), []byte(c1.String()+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, "meta"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "meta", "one-level"), []byte(c1.String()+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "packed-refs"), []byte("corrupt-packed-ignored-under-zero-opts\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		sZero, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{})
		if err != nil {
			t.Fatal(err)
		}
		capZero, visZero := newPhysicalWalkCapture()
		if err := sZero.WalkPhysical(ctx, visZero); err != nil {
			t.Fatalf("WalkPhysical(zero Options): %v", err)
		}
		if capZero.verifyRefName != nil {
			t.Fatalf("zero Options VerifyRefName != nil")
		}
		if capZero.packedCalls != 0 || slices.Contains(capZero.examined, "packed-refs") {
			t.Fatalf("zero Options visited packed-refs: calls=%d examined=%v", capZero.packedCalls, capZero.examined)
		}
		if !slices.Equal(capZero.examined, []string{"FOO", "meta/one-level"}) {
			t.Fatalf("zero Options examined = %v, want [FOO meta/one-level]", capZero.examined)
		}
	})

	t.Run("IgnorePath and MemberFilter prune directories in O(1) and RawStore preserves IgnorePath", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "reftable", "nested"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "reftable", "nested", "table.ref"), []byte("binary-table\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, "view_hidden", "nested"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "view_hidden", "nested", "damaged"), []byte("corrupt\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, "channels"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "channels", "ok"), []byte(c1.String()+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		var visitedIgnore, visitedMember []string
		s, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{
			EnablePackedRefs: true,
			IgnorePath: func(relPath string, isDir bool) bool {
				visitedIgnore = append(visitedIgnore, relPath)
				return isDir && relPath == "reftable"
			},
			MemberFilter: func(relPath string, isDir bool) bool {
				visitedMember = append(visitedMember, relPath)
				return !(isDir && relPath == "view_hidden")
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		capS, visS := newPhysicalWalkCapture()
		if err := s.WalkPhysical(ctx, visS); err != nil {
			t.Fatalf("WalkPhysical(s): %v", err)
		}
		if !slices.Equal(capS.examined, []string{"channels/ok"}) {
			t.Fatalf("WalkPhysical(s) examined = %v, want [channels/ok]", capS.examined)
		}
		if slices.Contains(visitedIgnore, "reftable/nested") || slices.Contains(visitedMember, "view_hidden/nested") {
			t.Fatalf("WalkPhysical(s) failed O(1) pruning: visitedIgnore=%v visitedMember=%v", visitedIgnore, visitedMember)
		}

		visitedIgnore = nil
		rawInsp, ok := reference.UnwrapAs[files.PhysicalInspector](s.RawStore())
		if !ok {
			t.Fatalf("RawStore() does not satisfy files.PhysicalInspector")
		}
		capRaw, visRaw := newPhysicalWalkCapture()
		if err := rawInsp.WalkPhysical(ctx, visRaw); err != nil {
			t.Fatalf("WalkPhysical(s.RawStore()): %v", err)
		}
		if !slices.Equal(capRaw.examined, []string{"channels/ok", "view_hidden/nested/damaged"}) {
			t.Fatalf("WalkPhysical(RawStore) examined = %v, want [channels/ok view_hidden/nested/damaged]", capRaw.examined)
		}
		if slices.Contains(visitedIgnore, "reftable/nested") {
			t.Fatalf("WalkPhysical(RawStore) failed to preserve IgnorePath O(1) pruning: visitedIgnore=%v", visitedIgnore)
		}
	})

	rapid.Check(t, func(rt *rapid.T) {
		dir := t.TempDir()
		enablePacked := rapid.Bool().Draw(rt, "enablePacked")
		hasHead := rapid.Bool().Draw(rt, "hasHead")
		hasPackedFile := rapid.Bool().Draw(rt, "hasPackedFile")
		var wantExamined []string

		if hasHead {
			if err := os.WriteFile(filepath.Join(dir, "HEAD"), []byte(c1.String()+"\n"), 0o644); err != nil {
				rt.Fatal(err)
			}
			wantExamined = append(wantExamined, "HEAD")
		}
		if err := os.MkdirAll(filepath.Join(dir, "refs", "heads"), 0o755); err != nil {
			rt.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "refs", "heads", "a.lock"), []byte("lock"), 0o644); err != nil {
			rt.Fatal(err)
		}
		for _, branch := range []string{"alpha", "beta"} {
			if rapid.Bool().Draw(rt, "branch_"+branch) {
				if err := os.WriteFile(filepath.Join(dir, "refs", "heads", branch), []byte(c1.String()+"\n"), 0o644); err != nil {
					rt.Fatal(err)
				}
				wantExamined = append(wantExamined, "refs/heads/"+branch)
			}
		}
		if hasPackedFile {
			pb, err := files.FormatPackedRefs(object.SHA1, []files.PackedRecord{
				{Name: reference.MustNewName("refs/tags/v1"), ID: c1},
			}, false, false)
			if err != nil {
				rt.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "packed-refs"), pb, 0o644); err != nil {
				rt.Fatal(err)
			}
			if enablePacked {
				wantExamined = append(wantExamined, "packed-refs")
			}
		}

		st, err := reffiles.Open(ctx, dir, object.SHA1, reffiles.Options{EnablePackedRefs: enablePacked})
		if err != nil {
			rt.Fatal(err)
		}
		capR, visR := newPhysicalWalkCapture()
		if err := st.WalkPhysical(ctx, visR); err != nil {
			rt.Fatal(err)
		}
		if !slices.Equal(capR.examined, wantExamined) {
			rt.Fatalf("WalkPhysical examined = %v, want %v", capR.examined, wantExamined)
		}
	})
}
