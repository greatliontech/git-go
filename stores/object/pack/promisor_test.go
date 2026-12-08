package objpack_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/stores/object/pack"
)

func TestPackPromisorRefsLinksAndUnion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	b1, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("promised-leaf\n"))
	e1, _ := object.NewEntry("leaf.txt", object.ModeRegular, b1)
	tr, _ := object.NewTree(ctx, object.SHA1, []object.Entry{e1})

	src, err := objpack.Open(context.Background(), t.TempDir(), object.SHA1, objpack.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Close() }()
	if err := src.Persist(ctx, b1, tr); err != nil {
		t.Fatal(err)
	}

	ps, err := objpack.Open(context.Background(), t.TempDir(), object.SHA1, objpack.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ps.Close() }()

	if ev, hasEv, err := ps.HasPromisorEvidence(ctx); err != nil || hasEv || ev != "" {
		t.Fatalf("initial HasPromisorEvidence = (%q, %v, %v), want empty/false", ev, hasEv, err)
	}

	ref := promisor.Ref{ID: tr.ID(), RefName: "refs/heads/main"}
	pf, err := ps.WriteAndPublishPackWithOptions(ctx, src, []object.ID{tr.ID()}, pack.DefaultWriteOptions(), objpack.PackPublishOptions{
		Promisor:     true,
		PromisorRefs: []promisor.Ref{ref},
	})
	if err != nil {
		t.Fatal(err)
	}
	if refs := pf.PromisorRefs(); len(refs) != 1 || refs[0] != ref {
		t.Fatalf("PromisorRefs = %+v", refs)
	}
	if storeRefs, err := ps.PromisorRefs(ctx); err != nil || !slices.Equal(storeRefs, []promisor.Ref{ref}) {
		t.Fatalf("Store.PromisorRefs = (%+v, %v), want [%+v]", storeRefs, err, ref)
	}
	if ev, hasEv, err := ps.HasPromisorEvidence(ctx); err != nil || !hasEv || ev == "" {
		t.Fatalf("HasPromisorEvidence = (%q, %v, %v), want non-empty/true", ev, hasEv, err)
	}
	links, err := pf.PromisedLinkMap(ctx)
	if err != nil || links[b1.ID()] != tr.ID() || links[tr.ID()] != tr.ID() {
		t.Fatalf("PromisedLinkMap = (%v, %v)", links, err)
	}
	pObjs, err := ps.PromisorObjects(ctx)
	if err != nil || !slices.Equal(pObjs, []object.ID{tr.ID()}) {
		t.Fatalf("PromisorObjects = (%v, %v)", pObjs, err)
	}
	// PromisedIDs and IsPromised must include ONLY absent promised targets (b1), NEVER locally held tr!
	pIDs, err := ps.PromisedIDs(ctx)
	if err != nil || !slices.Equal(pIDs, []object.ID{b1.ID()}) {
		t.Fatalf("PromisedIDs = (%v, %v), want [%s] (excluding held %s)", pIDs, err, b1.ID(), tr.ID())
	}
	if srcID, ok, err := ps.IsPromised(ctx, tr.ID()); err != nil || ok || srcID.IsSet() {
		t.Fatalf("IsPromised(held tr) = (%s, %v, %v), want (unset, false, nil)", srcID, ok, err)
	}
	if srcID, ok, err := ps.IsPromised(ctx, b1.ID()); err != nil || !ok || srcID != tr.ID() {
		t.Fatalf("IsPromised(absent b1) = (%s, %v, %v), want (%s, true, nil)", srcID, ok, err, tr.ID())
	}
	b256, _ := object.NewBlob(ctx, object.SHA256, object.NewStringContent("sha256\n"))
	cancCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := ps.IsPromised(cancCtx, b256.ID()); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("IsPromised(canceled, SHA256) = %v, want ErrFormatMismatch", err)
	}
	union := promisor.UnionRefs([]promisor.Ref{ref}, []promisor.Ref{ref})
	if len(union) != 1 || union[0] != ref {
		t.Fatalf("UnionPromisorRefs = %+v", union)
	}
}
