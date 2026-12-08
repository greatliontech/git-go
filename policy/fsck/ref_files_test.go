package fsck_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/fsck"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
	"github.com/greatliontech/git-go/stores/reference/files"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestVerifyLooseRefPayloadAndPackedRefs(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-reference-files-verify-loose", "REQ-reference-files-verify-packed")

	c1 := hexID(t, object.SHA1, '1')
	c2 := hexID(t, object.SHA1, '2')
	nullID := reference.NullID(object.SHA1)
	rp, err := fsck.ResolveRefPolicy(check.Policy{})
	if err != nil {
		t.Fatalf("ResolvePolicy: %v", err)
	}

	defOpts := fsck.DefaultRefVerifyOptions()
	assertPanics(t, "VerifyLooseRefPayload invalid format", func() {
		_ = fsck.VerifyLooseRefPayload(object.Format(0), rp, "HEAD", "HEAD", []byte("x"), defOpts)
	})
	assertPanics(t, "VerifyPackedRefs invalid format", func() {
		_, _ = fsck.VerifyPackedRefs(object.Format(0), rp, "packed-refs", []byte("x"), defOpts)
	})

	// Loose payload forensic checks (REQ-reference-files-verify-loose).
	badBytes := []byte("not-a-ref")
	if fs := fsck.VerifyLooseRefPayload(object.SHA1, rp, "refs/heads/main", "refs/heads/main", badBytes, defOpts); len(fs) != 1 || fs[0].Check != fsck.CheckBadRefContent || !bytes.Equal(fs[0].Evidence, badBytes) {
		t.Fatalf("unparseable loose = %+v", fs)
	}
	formattedC1, err := files.FormatLoose(object.SHA1, reference.MustDirect(c1))
	if err != nil {
		t.Fatal(err)
	}
	if fs := fsck.VerifyLooseRefPayload(object.SHA1, rp, "refs/heads/main", "refs/heads/main", formattedC1, defOpts); len(fs) != 0 {
		t.Fatalf("valid direct loose = %+v, want empty", fs)
	}
	if fs := fsck.VerifyLooseRefPayload(object.SHA1, rp, "refs/heads/main", "refs/heads/main", []byte(c1.String()), defOpts); len(fs) != 1 || fs[0].Check != fsck.CheckRefMissingNewline {
		t.Fatalf("missing newline direct = %+v", fs)
	}
	if fs := fsck.VerifyLooseRefPayload(object.SHA1, rp, "refs/heads/main", "refs/heads/main", []byte(c1.String()+"\r\n"), defOpts); len(fs) != 1 || fs[0].Check != fsck.CheckTrailingRefContent || string(fs[0].Evidence) != "\r\n" {
		t.Fatalf("CRLF direct = %+v", fs)
	}
	if fs := fsck.VerifyLooseRefPayload(object.SHA1, rp, "refs/heads/main", "refs/heads/main", []byte(c1.String()+"\nextra"), defOpts); len(fs) != 1 || fs[0].Check != fsck.CheckTrailingRefContent {
		t.Fatalf("extra trailing direct = %+v", fs)
	}
	if fs := fsck.VerifyLooseRefPayload(object.SHA1, rp, "refs/heads/main", "refs/heads/main", []byte(nullID.String()+"\n"), defOpts); len(fs) != 1 || fs[0].Check != fsck.CheckBadRefOid {
		t.Fatalf("null direct verify = %+v", fs)
	}
	if fs := fsck.VerifyLooseRefPayload(object.SHA1, rp, "HEAD", "HEAD", []byte("ref: refs/heads/main\n"), defOpts); len(fs) != 0 {
		t.Fatalf("valid symbolic loose = %+v, want empty", fs)
	}
	if fs := fsck.VerifyLooseRefPayload(object.SHA1, rp, "HEAD", "HEAD", []byte("ref: refs/tags/v1\r\n"), defOpts); len(fs) != 2 || fs[0].Check != fsck.CheckTrailingRefContent || fs[1].Check != fsck.CheckBadHeadTarget {
		t.Fatalf("symbolic CRLF + badHeadTarget = %+v", fs)
	}
	if fs := fsck.VerifyLooseRefPayload(object.SHA1, rp, "refs/heads/alias", "refs/heads/alias", []byte("ref: refs/heads/main "), defOpts); len(fs) != 1 || fs[0].Check != fsck.CheckRefMissingNewline {
		t.Fatalf("symbolic single trailing space without LF = %+v, want [refMissingNewline]", fs)
	}
	if fs := fsck.VerifyLooseRefPayload(object.SHA1, rp, "refs/heads/alias", "refs/heads/alias", []byte("ref: refs/heads/main  "), defOpts); len(fs) != 2 || fs[0].Check != fsck.CheckRefMissingNewline || fs[1].Check != fsck.CheckTrailingRefContent {
		t.Fatalf("symbolic missing LF + trailing spaces = %+v, want [refMissingNewline, trailingRefContent]", fs)
	}
	if fs := fsck.VerifyLooseRefPayload(object.SHA1, rp, "refs/heads/alias", "refs/heads/alias", []byte("ref: refs/heads/a\x00b\n"), defOpts); len(fs) != 1 || fs[0].Check != fsck.CheckBadReferentName {
		t.Fatalf("symbolic embedded NUL verify = %+v, want [badReferentName]", fs)
	}

	// Packed-refs forensic checks (REQ-reference-files-verify-packed).
	if fs, ex := fsck.VerifyPackedRefs(object.SHA1, rp, "packed-refs", nil, defOpts); !ex || len(fs) != 1 || fs[0].Check != fsck.CheckEmptyPackedRefsFile {
		t.Fatalf("empty packed-refs = (%+v, %v)", fs, ex)
	}
	if fs, ex := fsck.VerifyPackedRefs(object.SHA1, rp, "packed-refs", []byte("# bad-header\n"+c1.String()+" refs/heads/a"), defOpts); !ex || len(fs) != 2 || fs[0].Check != fsck.CheckBadPackedRefHeader || fs[1].Check != fsck.CheckPackedRefEntryNotTerminated || fs[1].Line != 2 {
		t.Fatalf("bad header + unterminated line = (%+v, %v)", fs, ex)
	}
	if fs, ex := fsck.VerifyPackedRefs(object.SHA1, rp, "packed-refs", []byte(c1.String()+" refs/heads/z\n"+c2.String()+" refs/heads/a\n"), defOpts); !ex || len(fs) != 0 {
		t.Fatalf("no-header unsorted = (%+v, %v), want empty & true", fs, ex)
	}
	validSortedPeeled := []byte("# pack-refs with: peeled fully-peeled sorted \n" +
		c1.String() + " refs/heads/a\n" +
		c1.String() + " refs/tags/v1\n" +
		"^" + c2.String() + "\n")
	if fs, ex := fsck.VerifyPackedRefs(object.SHA1, rp, "packed-refs", validSortedPeeled, defOpts); !ex || len(fs) != 0 {
		t.Fatalf("valid sorted peeled = (%+v, %v), want empty & true", fs, ex)
	}
	doublePeel := append(bytes.Clone(validSortedPeeled), []byte("^"+c2.String()+"\n")...)
	if fs, ex := fsck.VerifyPackedRefs(object.SHA1, rp, "packed-refs", doublePeel, defOpts); ex || len(fs) != 1 || fs[0].Check != fsck.CheckBadPackedRefEntry {
		t.Fatalf("double peel line = (%+v, %v), want ([badPackedRefEntry], false)", fs, ex)
	}

	for _, badLine := range []string{
		"short\n",
		strings.Repeat("z", 40) + " refs/heads/a\n",
		c1.String() + ":refs/heads/a\n",
	} {
		data := []byte("# pack-refs with: sorted \n" + badLine + c2.String() + " refs/heads/a\n")
		if fs, ex := fsck.VerifyPackedRefs(object.SHA1, rp, "packed-refs", data, defOpts); ex || len(fs) != 1 || fs[0].Check != fsck.CheckBadPackedRefEntry {
			t.Fatalf("bad main line %q = (%+v, %v), want ([badPackedRefEntry], false)", badLine, fs, ex)
		}
	}

	emptyNameSorted := []byte("# pack-refs with: sorted \n" + c1.String() + "\n" + c2.String() + " refs/heads/a\n")
	if fs, ex := fsck.VerifyPackedRefs(object.SHA1, rp, "packed-refs", emptyNameSorted, defOpts); !ex || len(fs) != 1 || fs[0].Check != fsck.CheckBadRefName {
		t.Fatalf("empty name sorted = (%+v, %v), want ([badRefName], true)", fs, ex)
	}
	oneLevelUnsorted := []byte("# pack-refs with: sorted \n" + c1.String() + " Z_ONELEVEL\n" + c2.String() + " A_ONELEVEL\n")
	if fs, ex := fsck.VerifyPackedRefs(object.SHA1, rp, "packed-refs", oneLevelUnsorted, fsck.RefVerifyOptions{CheckNames: false}); !ex || len(fs) != 1 || fs[0].Check != fsck.CheckPackedRefUnsorted {
		t.Fatalf("VerifyPackedRefs(CheckNames=false) = (%+v, %v), want ([packedRefUnsorted], true)", fs, ex)
	}
	if fs, ex := fsck.VerifyPackedRefs(object.SHA1, rp, "packed-refs", []byte(c1.String()+" custom/ok\n"+c2.String()+" custom/deny\n"), fsck.RefVerifyOptions{
		CheckNames: true,
		VerifyRefName: func(s string, _ bool) bool {
			return s == "custom/ok"
		},
	}); !ex || len(fs) != 1 || fs[0].Check != fsck.CheckBadRefName || fs[0].RefName != "custom/deny" {
		t.Fatalf("VerifyPackedRefs(custom VerifyRefName) = (%+v, %v)", fs, ex)
	}

	nulNameSorted := []byte("# pack-refs with: sorted \n" + c1.String() + " refs/heads/z\x00bad\n" + c2.String() + " refs/heads/a\n")
	if fs, ex := fsck.VerifyPackedRefs(object.SHA1, rp, "packed-refs", nulNameSorted, defOpts); !ex || len(fs) != 1 || fs[0].Check != fsck.CheckBadPackedRefEntry {
		t.Fatalf("NUL name sorted = (%+v, %v), want ([badPackedRefEntry], true)", fs, ex)
	}

	demoted, err := fsck.ResolveRefPolicy(check.Policy{
		Overrides: map[check.ID]check.Severity{
			fsck.CheckBadRefName: check.SeverityWarning,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	demotedUnsorted := []byte("# pack-refs with: sorted \n" +
		c1.String() + " refs/heads/z..bad\n" +
		c2.String() + " refs/heads/a\n")
	if fs, ex := fsck.VerifyPackedRefs(object.SHA1, demoted, "packed-refs", demotedUnsorted, defOpts); !ex || len(fs) != 2 || fs[0].Check != fsck.CheckBadRefName || fs[1].Check != fsck.CheckPackedRefUnsorted || fs[1].Line != 3 {
		t.Fatalf("demoted badRefName unsorted = (%+v, examined=%v)", fs, ex)
	}
	equalNamesSorted := []byte("# pack-refs with: sorted \n" +
		c1.String() + " refs/heads/dup\n" +
		c2.String() + " refs/heads/dup\n")
	if fs, ex := fsck.VerifyPackedRefs(object.SHA1, rp, "packed-refs", equalNamesSorted, defOpts); !ex || len(fs) != 1 || fs[0].Check != fsck.CheckPackedRefUnsorted || fs[0].Line != 3 {
		t.Fatalf("equal adjacent names sorted = (%+v, examined=%v)", fs, ex)
	}
}

func TestVerifyCodecsRapidProperties(t *testing.T) {
	t.Parallel()

	rp, err := fsck.ResolveRefPolicy(check.Policy{})
	if err != nil {
		t.Fatalf("ResolvePolicy: %v", err)
	}
	rapid.Check(t, func(rt *rapid.T) {
		format := object.SHA1
		if rapid.Bool().Draw(rt, "sha256") {
			format = object.SHA256
		}
		ch := byte('1' + rapid.IntRange(0, 8).Draw(rt, "digit"))
		id, err := object.ParseID(format, strings.Repeat(string(ch), format.HexSize()))
		if err != nil {
			rt.Fatal(err)
		}
		branch := "refs/heads/" + rapid.StringMatching(`[a-z0-9_-]{1,12}`).Draw(rt, "branch")
		looseBytes, err := files.FormatLoose(format, reference.MustDirect(id))
		if err != nil {
			rt.Fatal(err)
		}
		defOpts := fsck.DefaultRefVerifyOptions()
		if fs := fsck.VerifyLooseRefPayload(format, rp, branch, branch, looseBytes, defOpts); len(fs) != 0 {
			rt.Fatalf("VerifyLooseRefPayload on FormatLoose output = %+v", fs)
		}

		packedBytes, err := files.FormatPackedRefs(format, []files.PackedRecord{
			{Name: reference.MustNewName(branch), ID: id},
		}, true, true)
		if err != nil {
			rt.Fatal(err)
		}
		if fs, ex := fsck.VerifyPackedRefs(format, rp, "packed-refs", packedBytes, defOpts); !ex || len(fs) != 0 {
			rt.Fatalf("VerifyPackedRefs on FormatPackedRefs output = (%+v, %v)", fs, ex)
		}
	})
}

func TestVerifyPhysicalScopeSymlinksAndPacked(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-reference-files-verify-scope", "REQ-reference-files-verify-symlink-path")

	ctx := context.Background()
	repoRoot := t.TempDir()
	opts := reffiles.DefaultOptions()
	opts.RepoDir = repoRoot
	opts.VerifyRefName = nativeVerifyRefName
	s, err := reffiles.Open(ctx, repoRoot, object.SHA1, opts)
	if err != nil {
		t.Fatal(err)
	}

	c1 := hexID(t, object.SHA1, '1')
	nullID := reference.NullID(object.SHA1)

	// Root non-regular entry (FIFO) is skipped; root HEAD missing newline is checked (REQ-reference-files-verify-scope).
	hasFIFO := true
	if mkErr := fsio.MakeFIFO(filepath.Join(repoRoot, "AUTO_MERGE"), 0o644); errors.Is(mkErr, errors.ErrUnsupported) {
		hasFIFO = false
	} else if mkErr != nil {
		t.Fatalf("MakeFIFO root: %v", mkErr)
	}
	if err := os.WriteFile(filepath.Join(repoRoot, "HEAD"), []byte("ref: refs/tags/not-a-branch"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Below refs/: dot-dirs, badRefName, badRefFiletype (FIFO), badRefContent, refMissingNewline,
	// trailingRefContent, badRefOid, and unresolvable symlinks (missing, non-dir, loop).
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

	// Symlinks: (1) missing component, (2) non-directory component, (3) loop, (4) valid resolved symlink.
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

	// Unsorted packed-refs claiming sorted trait -> packedRefUnsorted.
	packedRaw := fmt.Sprintf("# pack-refs with: sorted \n%s refs/heads/z\n%s refs/heads/a\n", c1, c1)
	if err := os.WriteFile(filepath.Join(repoRoot, "packed-refs"), []byte(packedRaw), 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := fsck.VerifyRefs(ctx, s, check.Policy{}, fsck.DefaultRefVerifyOptions())
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}

	wantChecks := []check.ID{
		fsck.CheckBadHeadTarget,
		fsck.CheckRefMissingNewline,
		fsck.CheckBadRefName,
		fsck.CheckBadRefContent,
		fsck.CheckBadRefOid,
		fsck.CheckTrailingRefContent,
		fsck.CheckSymlinkRef,
		fsck.CheckUnresolvableRefSymlink,
		fsck.CheckPackedRefUnsorted,
	}
	if hasFIFO {
		wantChecks = append(wantChecks, fsck.CheckBadRefFiletype)
	}
	for _, wantCheck := range wantChecks {
		if len(rep.FindingsFor(wantCheck)) == 0 {
			t.Errorf("expected at least 1 %s finding, got 0 (all findings: %+v)", wantCheck, rep.Findings)
		}
	}
	if got := len(rep.FindingsFor(fsck.CheckUnresolvableRefSymlink)); got != 4 {
		t.Fatalf("unresolvableRefSymlink count = %d, want 4 (sym-missing, sym-notdir, sym-loop-a, sym-loop-b)", got)
	}
	for _, f := range rep.Findings {
		if f.RefName == "refs/heads/skip.lock" || f.RefName == "AUTO_MERGE" {
			t.Fatalf("Verify should skip non-dot .lock and root FIFO, got finding: %+v", f)
		}
	}
}

func TestVerifyPhysicalZeroOptionCustomNamesAndPruning(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c1 := hexID(t, object.SHA1, '1')
	nullID := reference.NullID(object.SHA1)

	t.Run("default-packed files store without VerifyRefName allows custom names and catches payload damage", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		s, err := reffiles.Open(ctx, root, object.SHA1, reffiles.DefaultOptions())
		if err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(root, "FOO"), []byte(c1.String()+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, "meta"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "meta", "one-level"), []byte(c1.String()+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		packedClean := fmt.Sprintf("# pack-refs with: sorted \n%s FOO\n%s meta/packed-one\n", c1, c1)
		if err := os.WriteFile(filepath.Join(root, "packed-refs"), []byte(packedClean), 0o644); err != nil {
			t.Fatal(err)
		}

		cleanRep, err := fsck.VerifyRefs(ctx, s, check.Policy{}, fsck.DefaultRefVerifyOptions())
		if err != nil {
			t.Fatalf("Verify clean custom store: %v", err)
		}
		if len(cleanRep.Findings) != 0 {
			t.Fatalf("Verify without store VerifyRefName emitted unexpected findings on custom names: %+v", cleanRep.Findings)
		}
		if slices.Contains(cleanRep.Examined, "refs") || slices.Contains(cleanRep.Examined, "refs/") {
			t.Fatalf("Verify synthesized absent refs directory in Examined: %v", cleanRep.Examined)
		}

		// Opt-in VerifyRefName flags single-level packed FOO and non-root loose FOO with CheckBadRefName.
		natOpts := reffiles.DefaultOptions()
		natOpts.VerifyRefName = nativeVerifyRefName
		sNative, err := reffiles.Open(ctx, root, object.SHA1, natOpts)
		if err != nil {
			t.Fatal(err)
		}
		natRep, err := fsck.VerifyRefs(ctx, sNative, check.Policy{}, fsck.DefaultRefVerifyOptions())
		if err != nil {
			t.Fatalf("Verify with VerifyRefName: %v", err)
		}
		if got := len(natRep.FindingsFor(fsck.CheckBadRefName)); got < 2 {
			t.Fatalf("Verify with nativeVerifyRefName CheckBadRefName count = %d, want >= 2 (loose FOO + packed FOO); findings=%+v", got, natRep.Findings)
		}

		if err := os.WriteFile(filepath.Join(root, "meta", "bad-content"), []byte("not-an-oid\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "meta", "null-oid"), []byte(nullID.String()+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		packedDamaged := fmt.Sprintf("# pack-refs with: sorted \n%s meta/z\n%s FOO\n%s meta/null\n", c1, c1, nullID)
		if err := os.WriteFile(filepath.Join(root, "packed-refs"), []byte(packedDamaged), 0o644); err != nil {
			t.Fatal(err)
		}
		dmgRep, err := fsck.VerifyRefs(ctx, s, check.Policy{}, fsck.DefaultRefVerifyOptions())
		if err != nil {
			t.Fatalf("Verify damaged custom store: %v", err)
		}
		if got := len(dmgRep.FindingsFor(fsck.CheckBadRefName)); got != 0 {
			t.Fatalf("Verify emitted CheckBadRefName = %d, want 0: %+v", got, dmgRep.Findings)
		}
		for _, wantCheck := range []check.ID{
			fsck.CheckBadRefContent,
			fsck.CheckBadRefOid,
			fsck.CheckPackedRefUnsorted,
		} {
			if len(dmgRep.FindingsFor(wantCheck)) == 0 {
				t.Fatalf("Verify missed %s on damaged custom store: %+v", wantCheck, dmgRep.Findings)
			}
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

		rep, err := fsck.VerifyRefs(ctx, s, check.Policy{}, fsck.DefaultRefVerifyOptions())
		if err != nil {
			t.Fatalf("Verify(s): %v", err)
		}
		if len(rep.Findings) != 0 {
			t.Fatalf("Verify(s) findings = %+v, want empty", rep.Findings)
		}
		if slices.Contains(visitedIgnore, "reftable/nested") || slices.Contains(visitedMember, "view_hidden/nested") {
			t.Fatalf("Verify(s) failed O(1) pruning: visitedIgnore=%v visitedMember=%v", visitedIgnore, visitedMember)
		}

		visitedIgnore = nil
		rawRep, err := fsck.VerifyRefs(ctx, s.RawStore(), check.Policy{}, fsck.DefaultRefVerifyOptions())
		if err != nil {
			t.Fatalf("Verify(s.RawStore()): %v", err)
		}
		if len(rawRep.FindingsFor(fsck.CheckBadRefContent)) != 1 || rawRep.Findings[0].RefName != "view_hidden/nested/damaged" {
			t.Fatalf("Verify(s.RawStore()) findings = %+v, want [view_hidden/nested/damaged badRefContent]", rawRep.Findings)
		}
		if slices.Contains(visitedIgnore, "reftable/nested") {
			t.Fatalf("Verify(s.RawStore()) failed to preserve IgnorePath O(1) pruning: visitedIgnore=%v", visitedIgnore)
		}
	})
}
