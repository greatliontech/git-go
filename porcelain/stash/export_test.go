package stash_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	porcstash "github.com/greatliontech/git-go/porcelain/stash"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type readerPersisterOnly struct {
	r object.Reader
	p object.Persister
}

func (rp readerPersisterOnly) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return rp.r.Object(ctx, id)
}

func (rp readerPersisterOnly) Persist(ctx context.Context, objs ...object.Object) error {
	return rp.p.Persist(ctx, objs...)
}

func TestExportAndImportValidationAndOrdering(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-stash-export-root",
		"REQ-stash-export-entry",
		"REQ-stash-export-order",
		"REQ-stash-export-topology",
		"REQ-stash-export-compose",
		"REQ-stash-export-guarantee",
		"REQ-stash-import-validate",
		"REQ-stash-import-root",
		"REQ-stash-import-compose",
		"REQ-stash-import-guarantee",
	)

	rig := newStashRig(t)
	c1 := rig.seedMainAt(t, map[string]string{"a.txt": "v1\n"}, "c1\n", 1700000100)
	_ = rig.seedMainAt(t, map[string]string{"a.txt": "v2\n"}, "c2\n", 1700000150)
	tgt := rig.target(t)

	// 1. Export on empty stack returns fixed root commit (`git stash <git@stash> 1000684800 +0000`, `""` message, empty tree) (`REQ-stash-export-root`, `REQ-stash-export-order`)!
	if _, err := porcstash.Export(rig.ctx, tgt, porcstash.ExportOptions{
		TargetRef: reference.MustNewName("HEAD"),
	}); !errors.Is(err, porcstash.ErrInvalidOptions) {
		t.Fatalf("Export(TargetRef=HEAD) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcstash.Export(rig.ctx, tgt, porcstash.ExportOptions{
		TargetRef: reference.MustNewName("refs/stash"),
	}); !errors.Is(err, porcstash.ErrInvalidOptions) {
		t.Fatalf("Export(TargetRef=refs/stash) = %v, want ErrInvalidOptions", err)
	}
	empExp, err := porcstash.Export(rig.ctx, tgt, porcstash.ExportOptions{
		TargetRef: reference.MustNewName("refs/stash-export/empty"),
	})
	if err != nil || empExp.TipCommitID != empExp.RootCommitID || !empExp.RefUpdated {
		t.Fatalf("Export(empty) = (%+v, %v)", empExp, err)
	}
	rawRoot, err := rig.objs.Object(rig.ctx, empExp.RootCommitID)
	if err != nil {
		t.Fatal(err)
	}
	rootCm := object.BindReader(rawRoot, rig.objs).(object.Commit)
	auth, err := rootCm.Author(rig.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if auth.Name != "git stash" || auth.Email != "git@stash" || auth.When.Seconds != 1000684800 || auth.When.OffsetMinutes != 0 {
		t.Fatalf("unexpected export root identity: %+v", auth)
	}

	// 2. Non-stash ordinary 2-parent merge commit whose second parent's parent != H must be rejected as ErrInvalidStash (`REQ-stash-export-topology`)!
	cIndep, err := object.NewCommit(rig.ctx, object.SHA1, object.CommitSpec{
		Tree:      rig.buildNestedTree(t, map[string]string{"a.txt": "indep\n"}),
		Parents:   nil,
		Author:    auth,
		Committer: auth,
		Message:   object.NewStringContent("indep\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	badMerge, err := object.NewCommit(rig.ctx, object.SHA1, object.CommitSpec{
		Tree:      rig.buildNestedTree(t, map[string]string{"a.txt": "bad\n"}),
		Parents:   []object.Commit{c1, cIndep},
		Author:    auth,
		Committer: auth,
		Message:   object.NewStringContent("bad\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = rig.objs.Persist(rig.ctx, cIndep, badMerge)

	if _, err := porcstash.Export(rig.ctx, tgt, porcstash.ExportOptions{
		Operands: []porcstash.Selector{porcstash.AtID(badMerge.ID())},
	}); !errors.Is(err, porcstash.ErrInvalidStash) {
		t.Fatalf("Export(non-stash merge) = %v, want ErrInvalidStash", err)
	}

	// 3. Push two stashes (one default no-LF message, one custom LF-terminated message), Export, Clear, and Import (`REQ-stash-export-entry`, `REQ-stash-import-compose`)!
	rig.writeFile(t, "a.txt", "older\n")
	pOld, err := porcstash.Push(rig.ctx, tgt, porcstash.PushOptions{
		Author:    rig.actor(1700000200),
		Committer: rig.actor(1700000200),
	})
	if err != nil {
		t.Fatal(err)
	}
	rig.writeFile(t, "a.txt", "newer\n")
	pNew, err := porcstash.Push(rig.ctx, tgt, porcstash.PushOptions{
		Message:   "custom with lf\n",
		Author:    rig.actor(1700000300),
		Committer: rig.actor(1700000300),
	})
	if err != nil {
		t.Fatal(err)
	}

	exportRef := reference.MustNewName("refs/stash-export/all")
	expRes, err := porcstash.Export(rig.ctx, tgt, porcstash.ExportOptions{
		TargetRef: exportRef,
	})
	if err != nil || len(expRes.ExportedIDs) != 2 {
		t.Fatalf("Export = (%+v, %v)", expRes, err)
	}
	// Oldest-first in ExportedIDs: pOld then pNew!
	if !slices.Equal(expRes.ExportedIDs, []object.ID{pOld.StashCommitID, pNew.StashCommitID}) {
		t.Fatalf("ExportedIDs = %v, want [%s, %s]", expRes.ExportedIDs, pOld.StashCommitID, pNew.StashCommitID)
	}

	if _, err := porcstash.Clear(rig.ctx, tgt, porcstash.DefaultClearOptions()); err != nil {
		t.Fatal(err)
	}

	if _, err := porcstash.Import(rig.ctx, tgt, porcstash.ImportOptions{
		Revision: "refs/stash-export/all",
		TipRef:   exportRef,
	}); !errors.Is(err, porcstash.ErrInvalidOptions) {
		t.Fatalf("Import(Revision + TipRef) = %v, want ErrInvalidOptions", err)
	}

	impRes, err := porcstash.Import(rig.ctx, tgt, porcstash.ImportOptions{
		TipRef:    exportRef,
		Committer: rig.actor(1700000400),
	})
	if err != nil || impRes.Unchanged || len(impRes.ImportedEntries) != 2 {
		t.Fatalf("Import = (%+v, %v)", impRes, err)
	}
	restoredList, err := porcstash.List(rig.ctx, tgt)
	if err != nil || len(restoredList) != 2 {
		t.Fatalf("List after Import = (%+v, %v)", restoredList, err)
	}
	// Newest-first on stack: pNew at 0, pOld at 1!
	if restoredList[0].CommitID != pNew.StashCommitID || restoredList[1].CommitID != pOld.StashCommitID {
		t.Fatalf("stack order after Import = [%s, %s], want [%s, %s]",
			restoredList[0].CommitID, restoredList[1].CommitID, pNew.StashCommitID, pOld.StashCommitID)
	}

	// 4. Import leniency on non-empty root message (`REQ-stash-import-root`) & rejection of missing `git stash: ` prefix (`REQ-stash-import-validate`)!
	emptyTree, _ := object.NewTree(rig.ctx, object.SHA1, nil)
	rootActor := merge.ActorFromIdentity(auth)
	customRootPrep, err := merge.PrepareCommit(rig.ctx, rig.objs, merge.PrepareCommitRequest{
		Format:            object.SHA1,
		Tree:              emptyTree,
		Author:            rootActor,
		Committer:         rootActor,
		Message:           []byte("custom non-empty root message\n"),
		CleanupMode:       merge.CleanupVerbatim,
		AllowEmpty:        true,
		AllowEmptyMessage: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = rig.objs.Persist(rig.ctx, customRootPrep.Commit)
	rootImp, err := porcstash.Import(rig.ctx, tgt, porcstash.ImportOptions{
		CommitID: customRootPrep.Commit.ID(),
	})
	if err != nil || !rootImp.Unchanged {
		t.Fatalf("Import(custom-message root) = (%+v, %v), want nil error", rootImp, err)
	}

	badPrefixLink, err := merge.PrepareCommit(rig.ctx, rig.objs, merge.PrepareCommitRequest{
		Format:            object.SHA1,
		Tree:              emptyTree,
		Parents:           []object.Commit{customRootPrep.Commit, pOld.Capture.StashCommit},
		Author:            rootActor,
		Committer:         rootActor,
		Message:           []byte("wrong prefix: oops\n"),
		CleanupMode:       merge.CleanupVerbatim,
		AllowEmpty:        true,
		AllowEmptyMessage: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = rig.objs.Persist(rig.ctx, badPrefixLink.Commit)
	if _, err := porcstash.Import(rig.ctx, tgt, porcstash.ImportOptions{
		CommitID: badPrefixLink.Commit.ID(),
	}); !errors.Is(err, porcstash.ErrInvalidStash) {
		t.Fatalf("Import(bad link prefix) = %v, want ErrInvalidStash", err)
	}

	// 5. Export succeeds over (object.Reader + object.Persister, reference.Reader)
	//    without object.Deleter, object.Scanner, or reference.Store!
	rpTgt, err := porcstash.ForStores(readerPersisterOnly{r: rig.objs, p: rig.objs}, rig.refs, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	rpExp, err := porcstash.Export(rig.ctx, rpTgt, porcstash.DefaultExportOptions())
	if err != nil || len(rpExp.ExportedIDs) != 2 {
		t.Fatalf("Export(readerPersisterOnly) = (%+v, %v)", rpExp, err)
	}

	// 6. Static validation across ALL Export Operands and Import CommitID runs BEFORE canceled ctx and BEFORE IdentityResolver!
	canceledCtx, cancel := context.WithCancel(rig.ctx)
	cancel()
	spyCalls := 0
	spyResolver := merge.IdentityResolverFunc(func(_ context.Context, _ merge.IdentityRole) (merge.Actor, error) {
		spyCalls++
		return merge.Actor{Name: "Spy", Email: "spy@example.com"}, nil
	})
	sha256ID, _ := object.ParseID(object.SHA256, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")

	if _, err := porcstash.Export(canceledCtx, tgt, porcstash.ExportOptions{
		Operands:         []porcstash.Selector{porcstash.AtOrdinal(0), porcstash.AtOrdinal(-1)},
		TargetRef:        reference.MustNewName("refs/heads/exp"),
		IdentityResolver: spyResolver,
	}); !errors.Is(err, porcstash.ErrInvalidOptions) {
		t.Fatalf("Export(canceled, bad second operand) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcstash.Export(canceledCtx, tgt, porcstash.ExportOptions{
		Operands:         []porcstash.Selector{porcstash.AtOrdinal(0), porcstash.AtID(sha256ID)},
		TargetRef:        reference.MustNewName("refs/heads/exp"),
		IdentityResolver: spyResolver,
	}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("Export(canceled, SHA256 second operand) = %v, want ErrFormatMismatch", err)
	}
	if _, err := porcstash.Import(canceledCtx, tgt, porcstash.ImportOptions{
		CommitID:         reference.NullID(object.SHA1),
		IdentityResolver: spyResolver,
	}); !errors.Is(err, porcstash.ErrInvalidOptions) {
		t.Fatalf("Import(canceled, null CommitID) = %v, want ErrInvalidOptions", err)
	}
	if _, err := porcstash.Import(canceledCtx, tgt, porcstash.ImportOptions{
		CommitID:         sha256ID,
		IdentityResolver: spyResolver,
	}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("Import(canceled, SHA256 CommitID) = %v, want ErrFormatMismatch", err)
	}
	if spyCalls != 0 {
		t.Fatalf("IdentityResolver called %d times on static invalid Export/Import options, want 0", spyCalls)
	}
}

func TestExportImportRoundTripProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-stash-export-order", "REQ-stash-import-compose")

	rapid.Check(t, func(rt *rapid.T) {
		rig := newStashRig(t)
		rig.seedMainAt(t, map[string]string{"f.txt": "initial\n"}, "init\n", 1700000100)
		tgt := rig.target(t)

		count := rapid.IntRange(0, 4).Draw(rt, "count")
		var pushedNewestFirst []object.ID
		for i := range count {
			val := fmt.Sprintf("edit-%d-%s\n", i, strings.Repeat("x", i))
			rig.writeFile(t, "f.txt", val)
			res, err := porcstash.Push(rig.ctx, tgt, porcstash.PushOptions{
				Message:   fmt.Sprintf("msg-%d", i),
				Author:    rig.actor(1700000200 + int64(i)),
				Committer: rig.actor(1700000200 + int64(i)),
			})
			if err != nil {
				rt.Fatal(err)
			}
			pushedNewestFirst = slices.Insert(pushedNewestFirst, 0, res.StashCommitID)
		}

		expRes, err := porcstash.Export(rig.ctx, tgt, porcstash.DefaultExportOptions())
		if err != nil {
			rt.Fatalf("Export: %v", err)
		}
		if _, err := porcstash.Clear(rig.ctx, tgt, porcstash.DefaultClearOptions()); err != nil {
			rt.Fatalf("Clear: %v", err)
		}
		impRes, err := porcstash.Import(rig.ctx, tgt, porcstash.ImportOptions{
			CommitID:  expRes.TipCommitID,
			Committer: rig.actor(1700000900),
		})
		if err != nil {
			rt.Fatalf("Import: %v", err)
		}
		_ = impRes
		after, err := porcstash.List(rig.ctx, tgt)
		if err != nil {
			rt.Fatalf("List: %v", err)
		}
		var gotIDs []object.ID
		for _, e := range after {
			gotIDs = append(gotIDs, e.CommitID)
		}
		if !slices.Equal(gotIDs, pushedNewestFirst) {
			rt.Fatalf("round-trip stack mismatch: got %v, want %v", gotIDs, pushedNewestFirst)
		}
	})
}
