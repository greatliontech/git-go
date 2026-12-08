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
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/fsck"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reftable"
	"github.com/greatliontech/git-go/stores/reference/reftable"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestVerifyReftableAndStack(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-reftable-verify", "REQ-reftable-verify-damage")

	ctx := context.Background()
	validID := hexID(t, object.SHA1, 'a')
	peeledID := hexID(t, object.SHA1, 'b')
	nullID := reference.NullID(object.SHA1)
	resolved, err := fsck.ResolveRefPolicy(check.Policy{})
	if err != nil {
		t.Fatalf("ResolvePolicy: %v", err)
	}

	defOpts := fsck.DefaultRefVerifyOptions()
	assertPanics(t, "VerifyReftable nil ctx", func() {
		_, _ = fsck.VerifyReftable(nil, "0x000000000001-0x000000000001-00000001.ref", nil, resolved, defOpts) //nolint:staticcheck // intentional misuse test
	})
	assertPanics(t, "VerifyReftableStack nil ctx", func() {
		_, _ = fsck.VerifyReftableStack(nil, object.SHA1, nil, resolved, "", nil, defOpts) //nolint:staticcheck // intentional misuse test
	})

	if rep, err := fsck.VerifyReftable(ctx, "0x000000000001-0x000000000001-00000001.ref", nil, resolved, defOpts); !errors.Is(err, reference.ErrStorageFailure) || !slices.Equal(rep.Unexamined, []string{"0x000000000001-0x000000000001-00000001.ref"}) {
		t.Fatalf("VerifyReftable(nil) = (%+v, %v), want ErrStorageFailure with Unexamined", rep, err)
	}
	if _, err := fsck.VerifyReftableStack(ctx, object.Format(0), nil, resolved, "", nil, defOpts); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("VerifyReftableStack(invalid format) = %v, want ErrInvalidID", err)
	}

	// Valid direct, peeled, symbolic, and tombstone tables pass VerifyReftable cleanly.
	cleanBytes, err := reftable.WriteTable(object.SHA1, 1, 2, []reftable.RefRecord{
		{Name: "HEAD", UpdateIndex: 2, Type: reftable.RefTypeSymbolic, Target: "refs/heads/main"},
		{Name: "refs/heads/deleted", UpdateIndex: 2, Type: reftable.RefTypeDelete},
		{Name: "refs/heads/main", UpdateIndex: 1, Type: reftable.RefTypeDirect, ID: validID},
		{Name: "refs/tags/v1", UpdateIndex: 2, Type: reftable.RefTypePeeled, ID: validID, PeeledID: peeledID},
	}, nil, reftable.WriterOptions{})
	if err != nil {
		t.Fatalf("WriteTable clean: %v", err)
	}
	trClean, err := reftable.OpenTable(bytes.NewReader(cleanBytes), int64(len(cleanBytes)), object.SHA1)
	if err != nil {
		t.Fatalf("OpenTable clean: %v", err)
	}
	if rep, err := fsck.VerifyReftable(ctx, "0x000000000001-0x000000000002-00000001.ref", trClean, resolved, defOpts); err != nil || len(rep.Findings) != 0 {
		t.Fatalf("VerifyReftable clean = (%+v, %v), want 0 findings", rep, err)
	}

	// Table with badReftableTableName, worktree-qualified badHeadTarget, direct & peeled badRefOid
	// (plus both-null peeled emitting 1 badRefOid rather than 2), badReferentName, and symrefTargetIsNotARef.
	tblBytes, err := reftable.WriteTable(object.SHA1, 1, 1, []reftable.RefRecord{
		{Name: "HEAD", UpdateIndex: 1, Type: reftable.RefTypeSymbolic, Target: "refs/tags/v1"},
		{Name: "refs/heads/badsym", UpdateIndex: 1, Type: reftable.RefTypeSymbolic, Target: "bad..target"},
		{Name: "refs/heads/nonrefsym", UpdateIndex: 1, Type: reftable.RefTypeSymbolic, Target: "other/branch"},
		{Name: "refs/heads/null", UpdateIndex: 1, Type: reftable.RefTypeDirect, ID: nullID},
		{Name: "refs/tags/bothnull", UpdateIndex: 1, Type: reftable.RefTypePeeled, ID: nullID, PeeledID: nullID},
		{Name: "refs/tags/nullpeel", UpdateIndex: 1, Type: reftable.RefTypePeeled, ID: validID, PeeledID: nullID},
	}, nil, reftable.WriterOptions{})
	if err != nil {
		t.Fatalf("WriteTable findings: %v", err)
	}
	tr, err := reftable.OpenTable(bytes.NewReader(tblBytes), int64(len(tblBytes)), object.SHA1)
	if err != nil {
		t.Fatalf("OpenTable findings: %v", err)
	}

	rep, err := fsck.VerifyReftableStack(ctx, object.SHA1, []reftable.StackTable{
		{Name: "odd.ref", Reader: tr},
	}, resolved, "worktrees/wt1/reftable", func(raw string) string {
		return "worktrees/wt1/" + raw
	}, defOpts)
	if err != nil {
		t.Fatalf("VerifyReftableStack: %v", err)
	}
	if len(rep.FindingsFor(fsck.CheckBadReftableTableName)) != 1 || rep.FindingsFor(fsck.CheckBadReftableTableName)[0].Path != "worktrees/wt1/reftable/odd.ref" {
		t.Fatalf("expected 1 badReftableTableName finding: %+v", rep.Findings)
	}
	if len(rep.FindingsFor(fsck.CheckBadHeadTarget)) != 1 || rep.FindingsFor(fsck.CheckBadHeadTarget)[0].RefName != "worktrees/wt1/HEAD" {
		t.Fatalf("expected 1 badHeadTarget finding on worktrees/wt1/HEAD: %+v", rep.Findings)
	}
	if len(rep.FindingsFor(fsck.CheckBadRefOid)) != 3 {
		t.Fatalf("expected 3 badRefOid findings (null + bothnull + nullpeel): %+v", rep.Findings)
	}
	if len(rep.FindingsFor(fsck.CheckBadReferentName)) != 1 {
		t.Fatalf("expected 1 badReferentName finding: %+v", rep.Findings)
	}
	if len(rep.FindingsFor(fsck.CheckSymrefTargetIsNotARef)) != 1 {
		t.Fatalf("expected 1 symrefTargetIsNotARef finding: %+v", rep.Findings)
	}

	// Initial cancellation, nil TableReader in stack, non-monotonic stack order, and corrupt section bytes (REQ-reftable-verify-damage).
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	repInitCancel, err := fsck.VerifyReftableStack(cancelCtx, object.SHA1, []reftable.StackTable{
		{Name: "0x000000000001-0x000000000001-00000001.ref", Reader: tr},
	}, resolved, "reftable", nil, defOpts)
	if !errors.Is(err, context.Canceled) || !slices.Equal(repInitCancel.Unexamined, []string{"reftable/0x000000000001-0x000000000001-00000001.ref", "reftable/<merged-refs>"}) {
		t.Fatalf("VerifyReftableStack initial cancel = (%+v, %v)", repInitCancel, err)
	}

	repNilSecond, err := fsck.VerifyReftableStack(ctx, object.SHA1, []reftable.StackTable{
		{Name: "0x000000000001-0x000000000001-00000001.ref", Reader: tr},
		{Name: "0x000000000002-0x000000000002-00000002.ref", Reader: nil},
	}, resolved, "reftable", nil, defOpts)
	if !errors.Is(err, reference.ErrStorageFailure) || !slices.Equal(repNilSecond.Examined, []string{"reftable/0x000000000001-0x000000000001-00000001.ref"}) || !slices.Equal(repNilSecond.Unexamined, []string{"reftable/0x000000000002-0x000000000002-00000002.ref", "reftable/<merged-refs>"}) {
		t.Fatalf("VerifyReftableStack nil second reader = (%+v, %v)", repNilSecond, err)
	}

	repNonMonotonic, err := fsck.VerifyReftableStack(ctx, object.SHA1, []reftable.StackTable{
		{Name: "0x000000000001-0x000000000002-00000001.ref", Reader: trClean},
		{Name: "0x000000000001-0x000000000001-00000002.ref", Reader: tr},
	}, resolved, "reftable", nil, defOpts)
	if !errors.Is(err, reference.ErrCorrupt) || !slices.Equal(repNonMonotonic.Unexamined, []string{"reftable/<merged-refs>"}) {
		t.Fatalf("VerifyReftableStack non-monotonic = (%+v, %v)", repNonMonotonic, err)
	}

	corruptBytes := bytes.Clone(tblBytes)
	corruptBytes[28] = 0x05 // nonzero prefixLen at first record of block 0 while header/footer CRC stay intact
	trCorrupt, err := reftable.OpenTable(bytes.NewReader(corruptBytes), int64(len(corruptBytes)), object.SHA1)
	if err != nil {
		t.Fatalf("OpenTable corrupt body: %v", err)
	}
	repCorrupt, err := fsck.VerifyReftable(ctx, "0x000000000001-0x000000000001-00000001.ref", trCorrupt, resolved, defOpts)
	if !errors.Is(err, reference.ErrCorrupt) || !slices.Equal(repCorrupt.Unexamined, []string{"0x000000000001-0x000000000001-00000001.ref", "<merged-refs>"}) {
		t.Fatalf("VerifyReftable corrupt = (%+v, %v), want ErrCorrupt with Unexamined", repCorrupt, err)
	}

	// Mid-scan cancellation during VerifyReftableStack's merged-reference pass marks <merged-refs> in Unexamined.
	multiBlkBytes, err := reftable.WriteTable(object.SHA1, 1, 1, []reftable.RefRecord{
		{Name: "HEAD", UpdateIndex: 1, Type: reftable.RefTypeSymbolic, Target: "refs/tags/v1"},
		{Name: "refs/heads/" + strings.Repeat("m", 120), UpdateIndex: 1, Type: reftable.RefTypeDirect, ID: validID},
		{Name: "refs/heads/" + strings.Repeat("z", 120), UpdateIndex: 1, Type: reftable.RefTypeDirect, ID: validID},
	}, nil, reftable.WriterOptions{BlockSize: 200, RestartInterval: 1})
	if err != nil {
		t.Fatalf("WriteTable multiBlkBytes: %v", err)
	}
	trMulti, err := reftable.OpenTable(bytes.NewReader(multiBlkBytes), int64(len(multiBlkBytes)), object.SHA1)
	if err != nil {
		t.Fatalf("OpenTable multiBlkBytes: %v", err)
	}
	midCtx, cancelMid := context.WithCancel(ctx)
	defer cancelMid()
	repCancel, err := fsck.VerifyReftableStack(midCtx, object.SHA1, []reftable.StackTable{
		{Name: "0x000000000001-0x000000000001-00000001.ref", Reader: trMulti},
	}, resolved, "worktrees/wt1/reftable", func(raw string) string {
		if raw == "HEAD" {
			cancelMid()
		}
		return "worktrees/wt1/" + raw
	}, defOpts)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("VerifyReftableStack mid-cancel err = %v, want context.Canceled", err)
	}
	if len(repCancel.Examined) == 0 || !slices.Contains(repCancel.Unexamined, "worktrees/wt1/reftable/<merged-refs>") {
		t.Fatalf("VerifyReftableStack mid-cancel coverage = (Examined=%v, Unexamined=%v)", repCancel.Examined, repCancel.Unexamined)
	}
}

func TestVerifyPhysicalReftableStoreAndWorktreeViews(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	commonDir, wt1Dir, _ := initWorktreeRefLayout(t, true)
	wtStore, err := refreftable.OpenPartition(ctx, refreftable.PartitionOptions{
		PrivateStackDir:   filepath.Join(wt1Dir, "reftable"),
		SharedStackDir:    filepath.Join(commonDir, "reftable"),
		Format:            object.SHA1,
		Reftable:          refreftable.DefaultOptions(),
		PrivateNames:      isWorktreePrivateName,
		QualifyPrivate:    func(raw string) string { return "worktrees/wt1/" + raw },
		PrivateStackLabel: "worktrees/wt1/reftable",
		SharedUnexamined:  "reftable/<merged-refs>",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Pre-cancelled context on linked worktree reports private stack + shared merged-refs unexamined.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	cancelRep, err := fsck.VerifyRefs(canceledCtx, wtStore, check.Policy{}, fsck.DefaultRefVerifyOptions())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Verify(canceledCtx, wtStore) err = %v, want context.Canceled", err)
	}
	if !slices.Equal(cancelRep.Unexamined, []string{"worktrees/wt1/reftable/<merged-refs>", "reftable/<merged-refs>"}) {
		t.Fatalf("Unexamined on cancel = %v, want [worktrees/wt1/reftable/<merged-refs> reftable/<merged-refs>]", cancelRep.Unexamined)
	}

	// Empty stacks have zero findings, zero examined, and zero unexamined.
	emptyRep, err := fsck.VerifyRefs(ctx, wtStore, check.Policy{}, fsck.DefaultRefVerifyOptions())
	if err != nil || len(emptyRep.Findings) != 0 || len(emptyRep.Examined) != 0 || len(emptyRep.Unexamined) != 0 {
		t.Fatalf("empty Verify(wtStore) = (%+v, %v)", emptyRep, err)
	}

	c1 := sampleID(object.SHA1, 0x11)
	c2 := sampleID(object.SHA1, 0x22)
	if err := reference.Apply(ctx, wtStore,
		reference.Update{Name: reference.MustNewName("refs/heads/main"), Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)},
		reference.Update{Name: reference.MustNewName("HEAD"), NoDeref: true, Old: reference.ExpectNoRef(), New: reference.SetSymbolic(reference.MustNewName("refs/tags/v1"))},
		reference.Update{Name: reference.MustNewName("refs/worktree/sym"), NoDeref: true, Old: reference.ExpectNoRef(), New: reference.SetSymbolic(reference.RawName("refs/heads/bad..target"))},
	); err != nil {
		t.Fatal(err)
	}

	viewRep, err := fsck.VerifyRefs(ctx, wtStore, check.Policy{}, fsck.DefaultRefVerifyOptions())
	if err != nil {
		t.Fatalf("Verify(wtStore): %v", err)
	}
	if !slices.Contains(viewRep.Examined, "worktrees/wt1/HEAD") ||
		!slices.Contains(viewRep.Examined, "worktrees/wt1/refs/worktree/sym") ||
		!slices.Contains(viewRep.Examined, "refs/heads/main") {
		t.Fatalf("Verify(wtStore) Examined = %v", viewRep.Examined)
	}
	badHeadFindings := viewRep.FindingsFor(fsck.CheckBadHeadTarget)
	if len(badHeadFindings) != 1 || badHeadFindings[0].RefName != "worktrees/wt1/HEAD" {
		t.Fatalf("Verify(wtStore) badHeadTarget findings = %+v", badHeadFindings)
	}
	badReferentFindings := viewRep.FindingsFor(fsck.CheckBadReferentName)
	if len(badReferentFindings) != 1 || badReferentFindings[0].RefName != "worktrees/wt1/refs/worktree/sym" {
		t.Fatalf("Verify(wtStore) badReferentName findings = %+v", badReferentFindings)
	}

	// Standalone refreftable.Store damage cases: non-native listed basename, missing listed table,
	// directory at listed table path, and corrupt non-native table after valid prefix.
	stackDir := filepath.Join(t.TempDir(), "reftable")
	if err := os.MkdirAll(stackDir, 0o755); err != nil {
		t.Fatal(err)
	}
	store, err := refreftable.Open(ctx, stackDir, object.SHA1, refreftable.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	oddBytes, err := reftable.WriteTable(object.SHA1, 1, 1, []reftable.RefRecord{{
		Name:        "refs/heads/main",
		UpdateIndex: 1,
		Type:        reftable.RefTypeDirect,
		ID:          c2,
	}}, nil, reftable.WriterOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stackDir, "odd.ref"), oddBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	listBytes, _ := reftable.FormatTablesList([]string{"odd.ref"})
	if err := os.WriteFile(filepath.Join(stackDir, "tables.list"), listBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	topRep, err := fsck.VerifyRefs(ctx, store, check.Policy{}, fsck.DefaultRefVerifyOptions())
	if err != nil || len(topRep.FindingsFor(fsck.CheckBadReftableTableName)) != 1 {
		t.Fatalf("Verify(odd.ref) = (%+v, %v), want 1 badReftableTableName", topRep, err)
	}

	// Missing table returns StorageFailureError and records missing table + <merged-refs> in Unexamined.
	missingName := reftable.FormatTableName(2, 2, 0x12345678)
	missingList, _ := reftable.FormatTablesList([]string{"odd.ref", missingName})
	if err := os.WriteFile(filepath.Join(stackDir, "tables.list"), missingList, 0o644); err != nil {
		t.Fatal(err)
	}
	missRep, missErr := fsck.VerifyRefs(ctx, store, check.Policy{}, fsck.DefaultRefVerifyOptions())
	if !errors.Is(missErr, reference.ErrStorageFailure) {
		t.Fatalf("missing table Verify err = %v, want ErrStorageFailure", missErr)
	}
	if !slices.Contains(missRep.Unexamined, missingName) || !slices.Contains(missRep.Unexamined, "<merged-refs>") {
		t.Fatalf("missing table Unexamined = %v, want %s and <merged-refs>", missRep.Unexamined, missingName)
	}

	// Directory at listed table path fails with ErrStorageFailure.
	dirTable := reftable.FormatTableName(2, 2, 0x87654321)
	if err := os.MkdirAll(filepath.Join(stackDir, dirTable), 0o755); err != nil {
		t.Fatal(err)
	}
	dirList, _ := reftable.FormatTablesList([]string{"odd.ref", dirTable})
	if err := os.WriteFile(filepath.Join(stackDir, "tables.list"), dirList, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, dirErr := fsck.VerifyRefs(ctx, store, check.Policy{}, fsck.DefaultRefVerifyOptions()); !errors.Is(dirErr, reference.ErrStorageFailure) {
		t.Fatalf("directory table Verify err = %v, want ErrStorageFailure", dirErr)
	}

	// Corrupt non-native table after valid prefix examines prefix, emits CheckBadReftableTableName on both,
	// and marks corrupt table + remaining tables + <merged-refs> in Unexamined.
	afterName := reftable.FormatTableName(3, 3, 0x11111111)
	if err := os.WriteFile(filepath.Join(stackDir, "corrupt.ref"), []byte("not-a-reftable"), 0o644); err != nil {
		t.Fatal(err)
	}
	corruptList, _ := reftable.FormatTablesList([]string{"odd.ref", "corrupt.ref", afterName})
	if err := os.WriteFile(filepath.Join(stackDir, "tables.list"), corruptList, 0o644); err != nil {
		t.Fatal(err)
	}
	corruptRep, corruptErr := fsck.VerifyRefs(ctx, store, check.Policy{}, fsck.DefaultRefVerifyOptions())
	if !errors.Is(corruptErr, reference.ErrCorrupt) {
		t.Fatalf("corrupt.ref Verify err = %v, want ErrCorrupt", corruptErr)
	}
	if !slices.Equal(corruptRep.Examined, []string{"odd.ref"}) {
		t.Fatalf("corrupt.ref Examined = %v, want [odd.ref]", corruptRep.Examined)
	}
	if !slices.Equal(corruptRep.Unexamined, []string{"corrupt.ref", afterName, "<merged-refs>"}) {
		t.Fatalf("corrupt.ref Unexamined = %v, want [corrupt.ref %s <merged-refs>]", corruptRep.Unexamined, afterName)
	}
	if len(corruptRep.FindingsFor(fsck.CheckBadReftableTableName)) != 2 {
		t.Fatalf("expected 2 badReftableTableName findings (odd.ref + corrupt.ref), got %+v", corruptRep.Findings)
	}
}

func TestVerifyPhysicalReftableProperties(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	rapid.Check(t, func(rt *rapid.T) {
		stackDir := filepath.Join(t.TempDir(), "reftable")
		if err := os.MkdirAll(stackDir, 0o755); err != nil {
			rt.Fatal(err)
		}
		store, err := refreftable.Open(ctx, stackDir, object.SHA1, refreftable.DefaultOptions())
		if err != nil {
			rt.Fatal(err)
		}

		tableCount := rapid.IntRange(0, 4).Draw(rt, "tableCount")
		var listed []string
		wantBadTableNames := 0
		wantBadReferents := 0

		for i := range tableCount {
			idx := uint64(i + 1)
			badBase := rapid.Bool().Draw(rt, "badBase")
			var base string
			if badBase {
				base = fmt.Sprintf("custom_%d.ref", idx)
				wantBadTableNames++
			} else {
				base = reftable.FormatTableName(idx, idx, uint32(0x1000+i))
			}

			badReferent := rapid.Bool().Draw(rt, "badReferent")
			refName := fmt.Sprintf("refs/heads/r-%d", i)
			var rec reftable.RefRecord
			if badReferent {
				wantBadReferents++
				rec = reftable.RefRecord{
					Name:        refName,
					UpdateIndex: idx,
					Type:        reftable.RefTypeSymbolic,
					Target:      fmt.Sprintf("refs/heads/bad..%d", i),
				}
			} else {
				rec = reftable.RefRecord{
					Name:        refName,
					UpdateIndex: idx,
					Type:        reftable.RefTypeDirect,
					ID:          sampleID(object.SHA1, byte(0x20+i)),
				}
			}

			tblBytes, wErr := reftable.WriteTable(object.SHA1, idx, idx, []reftable.RefRecord{rec}, nil, reftable.WriterOptions{})
			if wErr != nil {
				rt.Fatal(wErr)
			}
			if err := os.WriteFile(filepath.Join(stackDir, base), tblBytes, 0o644); err != nil {
				rt.Fatal(err)
			}
			listed = append(listed, base)
		}

		if len(listed) > 0 {
			listBytes, fErr := reftable.FormatTablesList(listed)
			if fErr != nil {
				rt.Fatal(fErr)
			}
			if err := os.WriteFile(filepath.Join(stackDir, "tables.list"), listBytes, 0o644); err != nil {
				rt.Fatal(err)
			}
		}

		rep, vErr := fsck.VerifyRefs(ctx, store, check.Policy{}, fsck.DefaultRefVerifyOptions())
		if vErr != nil {
			rt.Fatalf("Verify: %v", vErr)
		}
		if len(rep.Unexamined) != 0 {
			rt.Fatalf("Unexamined = %v, want empty", rep.Unexamined)
		}
		if len(rep.Examined) != 2*tableCount {
			rt.Fatalf("len(Examined) = %d, want %d (%v)", len(rep.Examined), 2*tableCount, rep.Examined)
		}
		if got := len(rep.FindingsFor(fsck.CheckBadReftableTableName)); got != wantBadTableNames {
			rt.Fatalf("badReftableTableName count = %d, want %d", got, wantBadTableNames)
		}
		if got := len(rep.FindingsFor(fsck.CheckBadReferentName)); got != wantBadReferents {
			rt.Fatalf("badReferentName count = %d, want %d (%+v)", got, wantBadReferents, rep.Findings)
		}
	})
}
