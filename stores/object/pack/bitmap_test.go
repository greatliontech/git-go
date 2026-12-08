package objpack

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
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/bitmap"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func buildTestCommitHistory(
	t testing.TB,
	ctx context.Context,
	format object.Format,
	numCommits int,
) (*objmem.Store, []object.Commit, []object.ID) {
	t.Helper()
	ms, storeErr := objmem.New(format, objmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("objmem.New: %v", storeErr)
	}
	var commits []object.Commit
	var allIDs []object.ID
	seen := make(map[object.ID]bool)
	record := func(o object.Object) {
		if !seen[o.ID()] {
			seen[o.ID()] = true
			allIDs = append(allIDs, o.ID())
		}
	}

	entriesByName := make(map[string]object.Entry)
	var parents []object.Commit
	for i := range numCommits {
		blob, bErr := object.NewBlob(ctx, format, object.NewStringContent(fmt.Sprintf("blob-payload-%d", i)))
		if bErr != nil {
			t.Fatal(bErr)
		}
		if pErr := ms.Persist(ctx, blob); pErr != nil {
			t.Fatal(pErr)
		}
		record(blob)
		ent, eErr := object.NewEntry(fmt.Sprintf("file-%d.txt", i%4), object.ModeRegular, blob)
		if eErr != nil {
			t.Fatal(eErr)
		}
		entriesByName[ent.Name()] = ent

		treeEntries := make([]object.Entry, 0, len(entriesByName))
		for _, te := range entriesByName {
			treeEntries = append(treeEntries, te)
		}
		tr, tErr := object.NewTree(ctx, format, treeEntries)
		if tErr != nil {
			t.Fatal(tErr)
		}
		if pErr := ms.Persist(ctx, tr); pErr != nil {
			t.Fatal(pErr)
		}
		record(tr)

		ident := object.Identity{
			Name:  "Tester",
			Email: "tester@example.test",
			When:  object.RecordedTime{Seconds: int64(1_700_000_000 + i*60), OffsetMinutes: 0},
		}
		cm, cErr := object.NewCommit(ctx, format, object.CommitSpec{
			Tree:      tr,
			Parents:   parents,
			Author:    ident,
			Committer: ident,
			Message:   object.NewStringContent(fmt.Sprintf("commit %d\n", i)),
		})
		if cErr != nil {
			t.Fatal(cErr)
		}
		if pErr := ms.Persist(ctx, cm); pErr != nil {
			t.Fatal(pErr)
		}
		record(cm)
		bound := object.BindReader(cm, ms).(object.Commit)
		commits = append(commits, bound)
		parents = []object.Commit{bound}
	}
	return ms, commits, allIDs
}

func installPackInMemTree(
	t testing.TB,
	ctx context.Context,
	tr filetree.Tree,
	format object.Format,
	src object.Reader,
	ids []object.ID,
) (idxRelPath string, stem string) {
	t.Helper()
	wRes, err := pack.Write(ctx, src, ids, pack.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("pack.Write: %v", err)
	}
	idxEntries := make([]pack.IndexEntry, len(wRes.Entries))
	for i, e := range wRes.Entries {
		idxEntries[i] = pack.IndexEntry{ID: e.ID, Offset: e.Offset, CRC32: e.CRC32, HasCRC32: true}
	}
	idxBytes, err := pack.EncodeIndexV2(format, idxEntries, wRes.PackChecksum)
	if err != nil {
		t.Fatalf("EncodeIndexV2: %v", err)
	}
	decodedIdx, err := pack.DecodeIndex(format, idxBytes)
	if err != nil {
		t.Fatalf("DecodeIndex: %v", err)
	}
	revBytes, err := pack.EncodeReverseIndex(decodedIdx)
	if err != nil {
		t.Fatalf("EncodeReverseIndex: %v", err)
	}

	stem = "pack-" + wRes.PackChecksum.String()
	packRel := "pack/" + stem + ".pack"
	idxRelPath = "pack/" + stem + ".idx"
	revRel := "pack/" + stem + ".rev"

	if err := tr.PublishFile(ctx, packRel, wRes.PackBytes, filetree.WriteOptions{ReadOnly: true, CreateParents: true}); err != nil {
		t.Fatal(err)
	}
	if err := tr.PublishFile(ctx, revRel, revBytes, filetree.WriteOptions{ReadOnly: true, CreateParents: true}); err != nil {
		t.Fatal(err)
	}
	if err := tr.PublishFile(ctx, idxRelPath, idxBytes, filetree.WriteOptions{ReadOnly: true, CreateParents: true}); err != nil {
		t.Fatal(err)
	}
	return idxRelPath, stem
}

func TestPackRetireRemovesBitmapImmediateAndPinned(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-name",
		"REQ-bitmap-write-record",
	)

	ctx := context.Background()
	ms, commits, _ := buildTestCommitHistory(t, ctx, object.SHA1, 3)

	// 1. Immediate RetirePackfile(stem, true) removes <stem>.bitmap.
	dir1 := t.TempDir()
	opts := DefaultOptions()
	opts.WriteReverseIndex = true
	ps1, err := Open(context.Background(), dir1, object.SHA1, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ps1.Close() }()

	if err := ps1.Persist(ctx, commits[len(commits)-1]); err != nil {
		t.Fatal(err)
	}
	pf1 := ps1.Packfiles()[0]
	if wantBM := filepath.Join(dir1, PackBitmapFilename(pf1.Name())); pf1.BitmapPath() != wantBM {
		t.Fatalf("BitmapPath() = %q, want %q", pf1.BitmapPath(), wantBM)
	}

	wRes, err := ps1.WritePackBitmap(ctx, ms, pf1.Name(), DefaultBitmapWriteOptions())
	if err != nil {
		t.Fatalf("WritePackBitmap: %v", err)
	}
	if _, err := os.Stat(wRes.Path); err != nil {
		t.Fatalf("expected .bitmap on disk before retirement: %v", err)
	}

	retiredNow, err := ps1.RetirePackfile(pf1.Name(), true)
	if err != nil || !retiredNow {
		t.Fatalf("RetirePackfile immediate = (%v, %v), want (true, nil)", retiredNow, err)
	}
	if _, err := os.Stat(wRes.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected .bitmap unlinked on immediate RetirePackfile, stat err = %v", err)
	}

	// 2. Pin-deferred RetirePackfile(stem, true) retains <stem>.bitmap until pin release, then unlinks it.
	dir2 := t.TempDir()
	ps2, err := Open(context.Background(), dir2, object.SHA1, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ps2.Close() }()

	if err := ps2.Persist(ctx, commits[len(commits)-1]); err != nil {
		t.Fatal(err)
	}
	pf2 := ps2.Packfiles()[0]
	wRes2, err := ps2.WritePackBitmap(ctx, ms, pf2.Name(), DefaultBitmapWriteOptions())
	if err != nil {
		t.Fatalf("WritePackBitmap(2): %v", err)
	}

	pin, ok := ps2.Pins().AcquirePin(pf2.Name(), commits[0].ID(), nil)
	if !ok {
		t.Fatal("Pins().AcquirePin failed")
	}
	retiredNow2, err := ps2.RetirePackfile(pf2.Name(), true)
	if err != nil || retiredNow2 {
		t.Fatalf("RetirePackfile pinned = (%v, %v), want (false, nil)", retiredNow2, err)
	}
	if _, err := os.Stat(wRes2.Path); err != nil {
		t.Fatalf("expected .bitmap still on disk while pinned: %v", err)
	}

	pin.Release()
	if _, err := os.Stat(wRes2.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected .bitmap unlinked after pin.Release(), stat err = %v", err)
	}
}

func TestPackBitmapPreflightPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-inputs",
		"REQ-bitmap-preflight",
		"REQ-bitmap-outcomes",
		"REQ-bitmap-truthful",
	)

	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	msSHA1, commitsSHA1, _ := buildTestCommitHistory(t, ctx, object.SHA1, 1)
	_, commitsSHA256, _ := buildTestCommitHistory(t, ctx, object.SHA256, 1)
	sha256ID := commitsSHA256[0].ID()

	memTr := filetree.NewMem(filetree.MemOptions{})
	storeDir := t.TempDir()
	ps, err := Open(context.Background(), storeDir, object.SHA1, DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ps.Close() }()

	allBadOpts := DefaultBitmapWriteOptions()
	allBadOpts.Build.Selection = bitmap.SelectionMode(99)
	allBadOpts.Build.SelectedCommits = []object.ID{sha256ID, {}}

	// 1. Invalid tree path beats missing capability, invalid options, wrong-format ID, unset ID, and canceled ctx.
	for _, badIdx := range []string{"", "../evil.idx", "/abs/pack.idx", "pack/a\x00b.idx"} {
		if _, err := OpenPackBitmapTree(canceledCtx, nil, badIdx, object.FormatUnset, BitmapOpenOptions{Damage: bitmap.DamagePolicy(99)}); !errors.Is(err, filetree.ErrOutsideRoot) {
			t.Fatalf("OpenPackBitmapTree(%q) = %v, want ErrOutsideRoot", badIdx, err)
		}
		if _, err := WritePackBitmapTree(canceledCtx, nil, nil, badIdx, object.FormatUnset, allBadOpts); !errors.Is(err, filetree.ErrOutsideRoot) {
			t.Fatalf("WritePackBitmapTree(%q) = %v, want ErrOutsideRoot", badIdx, err)
		}
		if _, err := VerifyPackBitmapTree(canceledCtx, nil, badIdx, object.FormatUnset, nil, DefaultBitmapVerifyOptions()); !errors.Is(err, filetree.ErrOutsideRoot) {
			t.Fatalf("VerifyPackBitmapTree(%q) = %v, want ErrOutsideRoot", badIdx, err)
		}
	}
	for _, badStem := range []string{"", ".", "..", "../evil", "sub/pack-1", "pack\x00bad"} {
		var nilStore *Store
		if _, err := nilStore.OpenPackBitmap(canceledCtx, badStem, BitmapOpenOptions{Damage: bitmap.DamagePolicy(99)}); !errors.Is(err, filetree.ErrOutsideRoot) {
			t.Fatalf("Store.OpenPackBitmap(%q) = %v, want ErrOutsideRoot", badStem, err)
		}
		if _, err := nilStore.WritePackBitmap(canceledCtx, nil, badStem, allBadOpts); !errors.Is(err, filetree.ErrOutsideRoot) {
			t.Fatalf("Store.WritePackBitmap(%q) = %v, want ErrOutsideRoot", badStem, err)
		}
		if _, err := nilStore.VerifyPackBitmap(canceledCtx, badStem, nil, DefaultBitmapVerifyOptions()); !errors.Is(err, filetree.ErrOutsideRoot) {
			t.Fatalf("Store.VerifyPackBitmap(%q) = %v, want ErrOutsideRoot", badStem, err)
		}
	}

	// 2. Missing required capability beats invalid options, wrong-format ID, unset ID, and canceled ctx.
	if _, err := OpenPackBitmapTree(canceledCtx, nil, "pack/not-idx", object.FormatUnset, BitmapOpenOptions{Damage: bitmap.DamagePolicy(99)}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("OpenPackBitmapTree nil tree = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := WritePackBitmapTree(canceledCtx, msSHA1, nil, "pack/not-idx", object.SHA1, allBadOpts); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("WritePackBitmapTree nil tree = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := WritePackBitmapTree(canceledCtx, nil, memTr, "pack/not-idx", object.SHA1, allBadOpts); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("WritePackBitmapTree nil source = %v, want ErrCapabilityUnavailable", err)
	}
	pmMissingComp := DefaultBitmapWriteOptions()
	pmMissingComp.Build.PseudoMergeGroups = []bitmap.PseudoMergeGroup{bitmap.DefaultPseudoMergeGroup("g", "refs/heads/", time.Unix(1_700_000_000, 0))}
	pmMissingComp.Build.RegexCompiler = regex.CompilerFunc(nil)
	pmMissingComp.Build.Selection = bitmap.SelectionMode(99)
	if _, err := WritePackBitmapTree(canceledCtx, msSHA1, memTr, "pack/pack-a.idx", object.SHA1, pmMissingComp); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("WritePackBitmapTree typed-nil RegexCompiler = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := VerifyPackBitmapTree(canceledCtx, memTr, "pack/not-idx", object.SHA1, nil, DefaultBitmapVerifyOptions()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("VerifyPackBitmapTree nil source with VerifyAgainstObjects = %v, want ErrCapabilityUnavailable", err)
	}

	// 3. Invalid bitmap options beats wrong-format ID, unset ID, and canceled ctx.
	if _, err := WritePackBitmapTree(canceledCtx, msSHA1, memTr, "pack/not-an-index", object.SHA1, allBadOpts); !errors.Is(err, bitmap.ErrInvalidOptions) {
		t.Fatalf("WritePackBitmapTree non-.idx = %v, want ErrInvalidOptions", err)
	}
	if _, err := WritePackBitmapTree(canceledCtx, msSHA1, memTr, "pack/pack-a.idx", object.SHA1, allBadOpts); !errors.Is(err, bitmap.ErrInvalidOptions) {
		t.Fatalf("WritePackBitmapTree invalid Selection = %v, want ErrInvalidOptions", err)
	}
	if _, err := ps.OpenPackBitmap(canceledCtx, "pack-a", BitmapOpenOptions{Damage: bitmap.DamagePolicy(99)}); !errors.Is(err, bitmap.ErrInvalidOptions) {
		t.Fatalf("Store.OpenPackBitmap invalid Damage = %v, want ErrInvalidOptions", err)
	}

	// 4. Supplied wrong-format ID beats unset ID and canceled ctx.
	wrongFmtOpts := DefaultBitmapWriteOptions()
	wrongFmtOpts.Build.Selection = bitmap.SelectExplicit
	wrongFmtOpts.Build.SelectedCommits = []object.ID{{}, sha256ID}
	if _, err := WritePackBitmapTree(canceledCtx, msSHA1, memTr, "pack/pack-a.idx", object.SHA1, wrongFmtOpts); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("WritePackBitmapTree wrong-format ID = %v, want ErrFormatMismatch", err)
	}

	// 5. Supplied unset or null ID beats canceled ctx.
	nullSHA1, err := object.ParseID(object.SHA1, strings.Repeat("0", object.SHA1.HexSize()))
	if err != nil {
		t.Fatal(err)
	}
	for _, badID := range []object.ID{{}, nullSHA1} {
		unsetOpts := DefaultBitmapWriteOptions()
		unsetOpts.Build.Selection = bitmap.SelectExplicit
		unsetOpts.Build.SelectedCommits = []object.ID{badID}
		if _, err := WritePackBitmapTree(canceledCtx, msSHA1, memTr, "pack/pack-a.idx", object.SHA1, unsetOpts); !errors.Is(err, object.ErrInvalidLookupArgument) {
			t.Fatalf("WritePackBitmapTree absent/null ID (%v) = %v, want ErrInvalidLookupArgument", badID, err)
		}
	}

	// 6. Already-raised cancellation fails before touching storage.
	validOpts := DefaultBitmapWriteOptions()
	validOpts.Build.Selection = bitmap.SelectExplicit
	validOpts.Build.SelectedCommits = []object.ID{commitsSHA1[0].ID()}
	if _, err := WritePackBitmapTree(canceledCtx, msSHA1, memTr, "pack/pack-a.idx", object.SHA1, validOpts); !errors.Is(err, context.Canceled) {
		t.Fatalf("WritePackBitmapTree canceled ctx = %v, want context.Canceled", err)
	}
}

func TestPackBitmapOpenWriteVerifyAndDamagePolicies(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-name",
		"REQ-bitmap-checks",
		"REQ-bitmap-damage",
		"REQ-bitmap-readonly",
		"REQ-bitmap-write-guarantee",
		"REQ-bitmap-publish",
		"REQ-bitmap-write-record",
		"REQ-bitmap-publish-association",
		"REQ-bitmap-verify",
		"REQ-bitmap-verify-sets",
		"REQ-bitmap-open-success",
		"REQ-bitmap-write-success",
		"REQ-bitmap-verify-success",
		"REQ-bitmap-live",
		"REQ-bitmap-finite",
	)

	ctx := context.Background()

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		t.Run(format.String(), func(t *testing.T) {
			t.Parallel()
			ms, commits, allIDs := buildTestCommitHistory(t, ctx, format, 4)

			// A. Refusal when target .idx or .pack is not yet installed (REQ-bitmap-publish-association).
			emptyTree := filetree.NewMem(filetree.MemOptions{})
			if _, err := WritePackBitmapTree(ctx, ms, emptyTree, "pack/pack-missing.idx", format, DefaultBitmapWriteOptions()); !errors.Is(err, bitmap.ErrWritingRefused) {
				t.Fatalf("WritePackBitmapTree missing .idx = %v, want ErrWritingRefused", err)
			}

			// B. MemTree lifecycle: Absent -> Write -> Rewrite -> Open -> Verify -> Damage policies.
			tr := filetree.NewMem(filetree.MemOptions{})
			idxRel, stem := installPackInMemTree(t, ctx, tr, format, ms, allIDs)
			bmRel := PackBitmapTreePath(stem)

			openAbs, err := OpenPackBitmapTree(ctx, tr, idxRel, format, DefaultBitmapOpenOptions())
			if err != nil || !openAbs.Absent || openAbs.Ignored || openAbs.Family != nil {
				t.Fatalf("OpenPackBitmapTree absent = (%+v, %v), want Absent=true", openAbs, err)
			}
			verAbs, err := VerifyPackBitmapTree(ctx, tr, idxRel, format, ms, DefaultBitmapVerifyOptions())
			if err != nil || !verAbs.Absent {
				t.Fatalf("VerifyPackBitmapTree absent = (%+v, %v), want Absent=true", verAbs, err)
			}

			origPackBytes, _ := tr.ReadFile(ctx, "pack/"+stem+".pack")
			origIdxBytes, _ := tr.ReadFile(ctx, idxRel)

			wOpts := DefaultBitmapWriteOptions()
			wOpts.Build.WriteLookupTable = true
			wRes1, err := WritePackBitmapTree(ctx, ms, tr, idxRel, format, wOpts)
			if err != nil {
				t.Fatalf("WritePackBitmapTree(1): %v", err)
			}
			if wRes1.Path != bmRel || !slices.Equal(wRes1.Summary.Written, []string{bmRel}) || len(wRes1.Summary.Rewritten) != 0 || len(wRes1.Summary.Removed) != 0 {
				t.Fatalf("unexpected first write summary: %+v", wRes1.Summary)
			}
			// No .bitmap.lock file created!
			if _, err := tr.Lstat(ctx, bmRel+".lock"); !errors.Is(err, filetree.ErrNoEntry) {
				t.Fatalf("unexpected .bitmap.lock entry: %v", err)
			}
			// Target pack & idx bytes untouched (REQ-bitmap-write-success).
			afterPackBytes, _ := tr.ReadFile(ctx, "pack/"+stem+".pack")
			afterIdxBytes, _ := tr.ReadFile(ctx, idxRel)
			if !bytes.Equal(origPackBytes, afterPackBytes) || !bytes.Equal(origIdxBytes, afterIdxBytes) {
				t.Fatal("pack or idx bytes changed during bitmap write")
			}

			// Second write reports Rewritten.
			wRes2, err := WritePackBitmapTree(ctx, ms, tr, idxRel, format, wOpts)
			if err != nil {
				t.Fatalf("WritePackBitmapTree(2): %v", err)
			}
			if !slices.Equal(wRes2.Summary.Rewritten, []string{bmRel}) || len(wRes2.Summary.Written) != 0 || len(wRes2.Summary.Removed) != 0 {
				t.Fatalf("unexpected rewrite summary: %+v", wRes2.Summary)
			}

			openOK, err := OpenPackBitmapTree(ctx, tr, idxRel, format, DefaultBitmapOpenOptions())
			if err != nil || openOK.Absent || openOK.Ignored || openOK.Family == nil {
				t.Fatalf("OpenPackBitmapTree valid = (%+v, %v)", openOK, err)
			}
			verOK, err := VerifyPackBitmapTree(ctx, tr, idxRel, format, ms, DefaultBitmapVerifyOptions())
			if err != nil || verOK.Absent || !verOK.Clean() {
				t.Fatalf("VerifyPackBitmapTree valid = (%+v, %v)", verOK, err)
			}

			// C. OS Store + Packfile.BitmapFamily + WrapReader acceleration + association mismatch rejection.
			packDir := t.TempDir()
			sOpts := DefaultOptions()
			sOpts.WriteReverseIndex = true
			ps, err := Open(context.Background(), packDir, format, sOpts)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = ps.Close() }()

			if err := ps.Persist(ctx, commits[len(commits)-1]); err != nil {
				t.Fatal(err)
			}
			pf := ps.Packfiles()[0]

			if fam, err := pf.BitmapFamily(ctx); err != nil || fam != nil {
				t.Fatalf("Packfile.BitmapFamily before write = (%v, %v), want (nil, nil)", fam, err)
			}

			osWriteRes, err := ps.WritePackBitmap(ctx, ps, pf.Name(), wOpts)
			if err != nil {
				t.Fatalf("Store.WritePackBitmap: %v", err)
			}
			if _, err := os.Stat(osWriteRes.Path + ".lock"); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unexpected .bitmap.lock in packDir: %v", err)
			}

			wrapped, err := bitmap.WrapReader(ps, pf, bitmap.DefaultReaderOptions())
			if err != nil {
				t.Fatal(err)
			}
			tipInWrapObj, err := wrapped.Object(ctx, commits[len(commits)-1].ID())
			if err != nil {
				t.Fatal(err)
			}
			baseInWrapObj, err := wrapped.Object(ctx, commits[0].ID())
			if err != nil {
				t.Fatal(err)
			}
			accelEntries, _, err := revision.CollectObjects(ctx, wrapped, revision.ObjectWalkDefinition{
				Commits: revision.WalkDefinition{
					Starts:   []object.Commit{tipInWrapObj.(object.Commit)},
					Excludes: []object.Commit{baseInWrapObj.(object.Commit)},
				},
			})
			if err != nil {
				t.Fatalf("accelerated CollectObjects: %v", err)
			}
			plainEntries, _, err := revision.CollectObjects(ctx, ps, revision.ObjectWalkDefinition{
				Commits: revision.WalkDefinition{
					Starts:   []object.Commit{commits[len(commits)-1]},
					Excludes: []object.Commit{commits[0]},
				},
				Options: revision.ObjectWalkOptions{Exclusion: revision.ExclusionExact},
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(accelEntries) != len(plainEntries) {
				t.Fatalf("accelerated entry count = %d, want %d", len(accelEntries), len(plainEntries))
			}

			// Verify via Packfile and Store.
			if rep, err := pf.VerifyBitmap(ctx, ps, DefaultBitmapVerifyOptions()); err != nil || !rep.Clean() {
				t.Fatalf("pf.VerifyBitmap = (%+v, %v)", rep, err)
			}
			if rep, err := ps.VerifyPackBitmap(ctx, pf.Name(), nil, BitmapVerifyOptions{VerifyAgainstObjects: false}); err != nil || !rep.Clean() {
				t.Fatalf("ps.VerifyPackBitmap structural = (%+v, %v)", rep, err)
			}

			// D. Replace target .idx with a different pack's .idx (association checksum mismatch, REQ-bitmap-publish-association).
			msOther, _, otherIDs := buildTestCommitHistory(t, ctx, format, 1)
			otherTree := filetree.NewMem(filetree.MemOptions{})
			otherIdxRel, _ := installPackInMemTree(t, ctx, otherTree, format, msOther, otherIDs)
			otherIdxBytes, _ := otherTree.ReadFile(ctx, otherIdxRel)
			if err := tr.PublishFile(ctx, idxRel, otherIdxBytes, filetree.WriteOptions{ReadOnly: true}); err != nil {
				t.Fatal(err)
			}

			// DamageFallback returns Ignored=true without modifying files; DamageError returns CorruptError.
			bmBeforeRead, _ := tr.ReadFile(ctx, bmRel)
			fbRes, err := OpenPackBitmapTree(ctx, tr, idxRel, format, DefaultBitmapOpenOptions())
			if err != nil || !fbRes.Ignored || fbRes.Family != nil {
				t.Fatalf("OpenPackBitmapTree mismatched idx (DamageFallback) = (%+v, %v), want Ignored=true", fbRes, err)
			}
			if _, err := OpenPackBitmapTree(ctx, tr, idxRel, format, BitmapOpenOptions{Damage: bitmap.DamageError}); !errors.Is(err, object.ErrCorrupt) {
				t.Fatalf("OpenPackBitmapTree mismatched idx (DamageError) = %v, want ErrCorrupt", err)
			}
			verMismatch, err := VerifyPackBitmapTree(ctx, tr, idxRel, format, msOther, DefaultBitmapVerifyOptions())
			if err != nil || verMismatch.Clean() {
				t.Fatalf("VerifyPackBitmapTree mismatched idx = (%+v, %v), want association finding", verMismatch, err)
			}
			bmAfterRead, _ := tr.ReadFile(ctx, bmRel)
			if !bytes.Equal(bmBeforeRead, bmAfterRead) {
				t.Fatal("Open/Verify mutated stored .bitmap bytes")
			}
		})
	}
}

func TestPackBitmapPublishCancellationAndOutcomeUnknown(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-bitmap-publish",
		"REQ-bitmap-publish-cancel",
		"REQ-bitmap-write-guarantee",
	)

	ctx := context.Background()
	ms, commits, allIDs := buildTestCommitHistory(t, ctx, object.SHA1, 3)

	// 1. OS Store: pre-rename cancel leaves existing .bitmap untouched and cleans up temp sibling files.
	packDir := t.TempDir()
	ps, err := Open(context.Background(), packDir, object.SHA1, DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ps.Close() }()
	if err := ps.Persist(ctx, commits[len(commits)-1]); err != nil {
		t.Fatal(err)
	}
	pf := ps.Packfiles()[0]

	seedOpts := DefaultBitmapWriteOptions()
	seedOpts.Build.Selection = bitmap.SelectExplicit
	seedOpts.Build.SelectedCommits = []object.ID{commits[0].ID()}
	seedRes, err := ps.WritePackBitmap(ctx, ms, pf.Name(), seedOpts)
	if err != nil {
		t.Fatal(err)
	}
	seedBytes, err := os.ReadFile(seedRes.Path)
	if err != nil {
		t.Fatal(err)
	}

	preCancelCtx, preCancel := context.WithCancel(ctx)
	cancelingReader := readerFunc(func(rCtx context.Context, id object.ID) (object.Object, error) {
		preCancel()
		return ms.Object(rCtx, id)
	})
	if _, err := ps.WritePackBitmap(preCancelCtx, cancelingReader, pf.Name(), DefaultBitmapWriteOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-rename cancel err = %v, want context.Canceled", err)
	}
	afterPreCancel, err := os.ReadFile(seedRes.Path)
	if err != nil || !bytes.Equal(seedBytes, afterPreCancel) {
		t.Fatal("preexisting .bitmap changed on pre-rename cancellation")
	}
	entries, _ := os.ReadDir(packDir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "tmp_") || strings.HasSuffix(e.Name(), ".lock") {
			t.Fatalf("leftover temporary or lock file in packDir: %s", e.Name())
		}
	}

	// 2. Post-rename cancellation when directory sync succeeds completes durability & bookkeeping and returns success!
	postCancelCtx, postCancel := context.WithCancel(ctx)
	postOpts := DefaultBitmapWriteOptions()
	postOpts.afterRename = func() {
		postCancel()
	}
	postRes, err := ps.WritePackBitmap(postCancelCtx, ms, pf.Name(), postOpts)
	if err != nil {
		t.Fatalf("WritePackBitmap post-rename cancel with successful sync = %v, want nil", err)
	}
	if !slices.Equal(postRes.Summary.Rewritten, []string{seedRes.Path}) {
		t.Fatalf("unexpected Summary after post-rename cancel: %+v", postRes.Summary)
	}

	// 3. Post-rename directory sync failure returns *object.OutcomeUnknownError{Subject: path, RenameCompleted: true}.
	failSyncOpts := DefaultBitmapWriteOptions()
	failSyncOpts.syncDir = func(string) error {
		return errors.New("injected fsync dir error")
	}
	_, syncErr := ps.WritePackBitmap(ctx, ms, pf.Name(), failSyncOpts)
	var ouErr *object.OutcomeUnknownError
	if !errors.Is(syncErr, object.ErrOutcomeUnknown) || !errors.As(syncErr, &ouErr) || ouErr.Subject != seedRes.Path || !ouErr.RenameCompleted {
		t.Fatalf("WritePackBitmap syncDir failure = %+v (%v), want OutcomeUnknownError{Subject: %q, RenameCompleted: true}", ouErr, syncErr, seedRes.Path)
	}

	// 4. Same post-rename cancel & OutcomeUnknown guarantees on WritePackBitmapTree.
	tr := filetree.NewMem(filetree.MemOptions{})
	idxRel, stem := installPackInMemTree(t, ctx, tr, object.SHA1, ms, allIDs)
	bmRel := PackBitmapTreePath(stem)

	treePostCtx, treePostCancel := context.WithCancel(ctx)
	treePostOpts := DefaultBitmapWriteOptions()
	treePostOpts.afterRename = func() {
		treePostCancel()
	}
	treeRes, err := WritePackBitmapTree(treePostCtx, ms, tr, idxRel, object.SHA1, treePostOpts)
	if err != nil || !slices.Equal(treeRes.Summary.Written, []string{bmRel}) {
		t.Fatalf("WritePackBitmapTree post-rename cancel = (%+v, %v)", treeRes, err)
	}

	treeFailOpts := DefaultBitmapWriteOptions()
	treeFailOpts.syncDir = func(string) error {
		return errors.New("injected tree syncDir error")
	}
	_, treeSyncErr := WritePackBitmapTree(ctx, ms, tr, idxRel, object.SHA1, treeFailOpts)
	var treeOU *object.OutcomeUnknownError
	if !errors.Is(treeSyncErr, object.ErrOutcomeUnknown) || !errors.As(treeSyncErr, &treeOU) || treeOU.Subject != bmRel || !treeOU.RenameCompleted {
		t.Fatalf("WritePackBitmapTree syncDir failure = %+v (%v), want OutcomeUnknownError{Subject: %q, RenameCompleted: true}", treeOU, treeSyncErr, bmRel)
	}
}

type readerFunc func(ctx context.Context, id object.ID) (object.Object, error)

func (f readerFunc) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return f(ctx, id)
}

func TestPackBitmapRoundTripProperty(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		nCommits := rapid.IntRange(1, 6).Draw(rt, "nCommits")
		useLookup := rapid.Bool().Draw(rt, "useLookup")
		useHashCache := rapid.Bool().Draw(rt, "useHashCache")

		ms, commits, allIDs := buildTestCommitHistory(t, ctx, object.SHA1, nCommits)
		tr := filetree.NewMem(filetree.MemOptions{})
		idxRel, _ := installPackInMemTree(t, ctx, tr, object.SHA1, ms, allIDs)

		wOpts := DefaultBitmapWriteOptions()
		wOpts.Build.WriteLookupTable = useLookup
		wOpts.Build.WriteHashCache = useHashCache

		wRes, err := WritePackBitmapTree(ctx, ms, tr, idxRel, object.SHA1, wOpts)
		if err != nil {
			rt.Fatalf("WritePackBitmapTree: %v", err)
		}
		openRes, err := OpenPackBitmapTree(ctx, tr, idxRel, object.SHA1, DefaultBitmapOpenOptions())
		if err != nil || openRes.Family == nil {
			rt.Fatalf("OpenPackBitmapTree: %v", err)
		}
		verRep, err := VerifyPackBitmapTree(ctx, tr, idxRel, object.SHA1, ms, DefaultBitmapVerifyOptions())
		if err != nil || !verRep.Clean() {
			rt.Fatalf("VerifyPackBitmapTree: %+v (%v)", verRep, err)
		}
		if openRes.File.Checksum() != wRes.Checksum {
			rt.Fatalf("Checksum mismatch: %s vs %s", openRes.File.Checksum(), wRes.Checksum)
		}

		wrapped, err := bitmap.WrapReader(ms, openRes.Family, bitmap.DefaultReaderOptions())
		if err != nil {
			rt.Fatal(err)
		}
		tipObj, err := wrapped.Object(ctx, commits[len(commits)-1].ID())
		if err != nil {
			rt.Fatal(err)
		}
		got, _, err := revision.CollectObjects(ctx, wrapped, revision.ObjectWalkDefinition{
			Commits: revision.WalkDefinition{Starts: []object.Commit{tipObj.(object.Commit)}},
		})
		if err != nil {
			rt.Fatal(err)
		}
		if len(got) != len(allIDs) {
			rt.Fatalf("accelerated walk count = %d, want %d", len(got), len(allIDs))
		}
	})
}

func TestVerifyAllBitmapsBoundariesAndBrokenSiblingIdxIsolation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	ms, commits, _ := buildTestCommitHistory(t, ctx, object.SHA1, 3)

	// 1. Nil/empty-packDir receiver, nil source when VerifyAgainstObjects=true, format mismatch, cancelled context.
	var nilStore *Store
	if _, err := nilStore.VerifyAllBitmaps(ctx, ms, DefaultBitmapVerifyOptions()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("nilStore.VerifyAllBitmaps = %v, want ErrCapabilityUnavailable", err)
	}
	emptyStore, err := NewEmpty(object.SHA1, DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := emptyStore.VerifyAllBitmaps(ctx, ms, DefaultBitmapVerifyOptions()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("emptyStore.VerifyAllBitmaps = %v, want ErrCapabilityUnavailable", err)
	}

	packDir := filepath.Join(t.TempDir(), "pack")
	ps, err := Open(context.Background(), packDir, object.SHA1, DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ps.Close() }()

	if _, err := ps.VerifyAllBitmaps(ctx, nil, DefaultBitmapVerifyOptions()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("VerifyAllBitmaps(nil source, VerifyAgainstObjects=true) = %v, want ErrCapabilityUnavailable", err)
	}
	sha256Objs, err := objmem.New(object.SHA256, objmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ps.VerifyAllBitmaps(ctx, sha256Objs, DefaultBitmapVerifyOptions()); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("VerifyAllBitmaps(SHA256 reader on SHA1 store) = %v, want ErrFormatMismatch", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := ps.VerifyAllBitmaps(cctx, ms, DefaultBitmapVerifyOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("VerifyAllBitmaps(canceled) = %v, want context.Canceled", err)
	}

	// 2. Absent packDir returns Absent=true, Clean()=true; created empty packDir also returns Absent=true.
	absentRep, err := ps.VerifyAllBitmaps(ctx, ms, DefaultBitmapVerifyOptions())
	if err != nil || !absentRep.Absent || !absentRep.Clean() {
		t.Fatalf("VerifyAllBitmaps(absent dir) = (%+v, %v), want Absent=true, Clean=true", absentRep, err)
	}
	if err := os.MkdirAll(packDir, 0o755); err != nil {
		t.Fatal(err)
	}
	emptyRep, err := ps.VerifyAllBitmaps(ctx, ms, DefaultBitmapVerifyOptions())
	if err != nil || !emptyRep.Absent || !emptyRep.Clean() {
		t.Fatalf("VerifyAllBitmaps(no .bitmap files) = (%+v, %v), want Absent=true, Clean=true", emptyRep, err)
	}

	// 3. Valid pack + .bitmap alongside BOTH a corrupt sibling .idx AND an orphaned sibling .idx:
	// VerifyAllBitmaps inspects the valid .bitmap cleanly without opening unaffected broken sibling .idx files.
	if err := ps.Persist(ctx, commits[len(commits)-1]); err != nil {
		t.Fatal(err)
	}
	pf := ps.Packfiles()[0]
	if _, err := ps.WritePackBitmap(ctx, ms, pf.Name(), DefaultBitmapWriteOptions()); err != nil {
		t.Fatalf("WritePackBitmap: %v", err)
	}
	corruptSiblingIdx := filepath.Join(packDir, "pack-"+strings.Repeat("0", 40)+".idx")
	corruptSiblingPack := filepath.Join(packDir, "pack-"+strings.Repeat("0", 40)+".pack")
	if err := os.WriteFile(corruptSiblingIdx, []byte("corrupt-sibling-idx"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(corruptSiblingPack, []byte("corrupt-sibling-pack"), 0o644); err != nil {
		t.Fatal(err)
	}
	orphanSiblingIdx := filepath.Join(packDir, "pack-"+strings.Repeat("f", 40)+".idx")
	if err := os.WriteFile(orphanSiblingIdx, []byte("orphan-sibling-idx"), 0o644); err != nil {
		t.Fatal(err)
	}

	okRep, err := ps.VerifyAllBitmaps(ctx, ms, DefaultBitmapVerifyOptions())
	if err != nil || okRep.Absent || !okRep.Clean() {
		t.Fatalf("VerifyAllBitmaps(valid .bitmap + broken sibling .idx) = (%+v, %v), want Clean=true, Absent=false", okRep, err)
	}
}

func TestOpenTreeBitmapsConfinement(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	ms, commits, _ := buildTestCommitHistory(t, ctx, object.SHA1, 3)
	memTree := filetree.NewMem(filetree.MemOptions{})
	ps, err := OpenTree(ctx, memTree, object.SHA1, DefaultOptions())
	if err != nil {
		t.Fatalf("OpenTree: %v", err)
	}
	defer func() { _ = ps.Close() }()

	if err := ps.Persist(ctx, commits[len(commits)-1]); err != nil {
		t.Fatalf("Persist: %v", err)
	}
	pf := ps.Packfiles()[0]
	stem := pf.Name()

	if fam, err := pf.BitmapFamily(ctx); err != nil || fam != nil {
		t.Fatalf("BitmapFamily(before write) = (%v, %v), want (nil, nil)", fam, err)
	}
	if _, err := ps.WritePackBitmap(ctx, ms, stem, DefaultBitmapWriteOptions()); err != nil {
		t.Fatalf("WritePackBitmap(OpenTree): %v", err)
	}
	openRes, err := ps.OpenPackBitmap(ctx, stem, DefaultBitmapOpenOptions())
	if err != nil || openRes.Absent || openRes.Family == nil {
		t.Fatalf("OpenPackBitmap(OpenTree) = (%+v, %v), want Family != nil", openRes, err)
	}
	if fam, err := pf.BitmapFamily(ctx); err != nil || fam == nil {
		t.Fatalf("Packfile.BitmapFamily(OpenTree) = (%v, %v), want non-nil", fam, err)
	}
	if rep, err := pf.VerifyBitmap(ctx, ms, DefaultBitmapVerifyOptions()); err != nil || rep.Absent || !rep.Clean() {
		t.Fatalf("Packfile.VerifyBitmap(OpenTree) = (%+v, %v)", rep, err)
	}
	if rep, err := ps.VerifyPackBitmap(ctx, stem, ms, DefaultBitmapVerifyOptions()); err != nil || rep.Absent || !rep.Clean() {
		t.Fatalf("Store.VerifyPackBitmap(OpenTree) = (%+v, %v)", rep, err)
	}
	if rep, err := ps.VerifyAllBitmaps(ctx, ms, DefaultBitmapVerifyOptions()); err != nil || rep.Absent || !rep.Clean() {
		t.Fatalf("Store.VerifyAllBitmaps(OpenTree) = (%+v, %v)", rep, err)
	}
}

func TestPackBitmapInventoryBindingRevokedOnRetireAndNeverBoundWhenAlreadyRetired(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	ms, commits, _ := buildTestCommitHistory(t, ctx, object.SHA1, 3)
	dir := t.TempDir()
	ps, err := Open(ctx, dir, object.SHA1, DefaultOptions())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = ps.Close() }()

	if err := ps.Persist(ctx, commits[len(commits)-1]); err != nil {
		t.Fatalf("Persist: %v", err)
	}
	pf := ps.Packfiles()[0]
	stem := pf.Name()
	if _, err := ps.WritePackBitmap(ctx, ms, stem, DefaultBitmapWriteOptions()); err != nil {
		t.Fatalf("WritePackBitmap: %v", err)
	}

	// 1. Active pack binds inventory on both OpenPackBitmap and Packfile.OpenBitmap.
	storeBM, err := ps.OpenPackBitmap(ctx, stem, DefaultBitmapOpenOptions())
	if err != nil || storeBM.Family == nil || !storeBM.Family.IsInventoryBound(ps) {
		t.Fatalf("OpenPackBitmap(active) IsInventoryBound = (%+v, %v), want true", storeBM, err)
	}
	pfBM, err := pf.OpenBitmap(ctx, DefaultBitmapOpenOptions())
	if err != nil || pfBM.Family == nil || !pfBM.Family.IsInventoryBound(ps) {
		t.Fatalf("Packfile.OpenBitmap(active) IsInventoryBound = (%+v, %v), want true", pfBM, err)
	}

	wrapped, err := bitmap.WrapReader(ps, storeBM.Family, bitmap.DefaultReaderOptions())
	if err != nil {
		t.Fatalf("WrapReader: %v", err)
	}
	tipLazy, err := revision.LazyCommit(commits[len(commits)-1].ID(), wrapped)
	if err != nil {
		t.Fatal(err)
	}

	// 2. Pin pack and schedule retirement with file deletion (moves pf to ps.retired while pinned).
	pin, pinned := ps.Pins().AcquirePin(stem, commits[0].ID(), nil)
	if !pinned {
		t.Fatal("expected AcquirePin to succeed on active pack")
	}

	if retiredNow, err := ps.RetirePackfile(stem, true); err != nil || retiredNow {
		_ = pin.Release()
		t.Fatalf("RetirePackfile(pinned) = (retiredNow=%v, err=%v), want (false, nil)", retiredNow, err)
	}

	// Previously opened Families must immediately report IsInventoryBound(ps) == false!
	if storeBM.Family.IsInventoryBound(ps) {
		_ = pin.Release()
		t.Fatal("storeBM.Family.IsInventoryBound(ps) remained true after RetirePackfile")
	}
	if pfBM.Family.IsInventoryBound(ps) {
		_ = pin.Release()
		t.Fatal("pfBM.Family.IsInventoryBound(ps) remained true after RetirePackfile")
	}

	// Opening pf.OpenBitmap while pf is in ps.retired must NOT bind ps!
	retiredBM, err := pf.OpenBitmap(ctx, DefaultBitmapOpenOptions())
	if err != nil || retiredBM.Family == nil {
		_ = pin.Release()
		t.Fatalf("Packfile.OpenBitmap(while pinned+retired): %v", err)
	}
	if retiredBM.Family.IsInventoryBound(ps) {
		_ = pin.Release()
		t.Fatal("Packfile.OpenBitmap bound already-retired pack to owner store")
	}

	// Release pin so deferred retirement unlinks the pack files on disk; WalkObjects over
	// wrapped reader (still backed by storeBM.Family!) must NOT emit deleted objects!
	if err := pin.Release(); err != nil {
		t.Fatalf("pin.Release: %v", err)
	}
	if _, _, err := revision.CollectObjects(ctx, wrapped, revision.ObjectWalkDefinition{
		Commits: revision.WalkDefinition{Starts: []object.Commit{tipLazy}},
	}); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("CollectObjects after RetirePackfile = %v, want ErrNotFound", err)
	}
}
