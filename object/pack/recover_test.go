package pack_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
)

func TestRecoverValidationCancellationLeavesEntryUnattempted(t *testing.T) {
	defOpts := pack.DefaultRecoveryOptions()
	if defOpts.Store != nil || defOpts.Policy != nil || defOpts.BaseSource != nil {
		t.Fatalf("unexpected DefaultRecoveryOptions(): %+v", defOpts)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srcStore, ids := buildSampleGraph(t, object.SHA1)
	wRes, err := pack.Write(ctx, srcStore, ids[:1], pack.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("Write: %v", err)
	}

	res, err := pack.Recover(ctx, object.SHA1, bytes.NewReader(wRes.PackBytes), pack.RecoveryOptions{
		Policy: cancellingValidator{cancel: cancel},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Recover err = %v, want context.Canceled", err)
	}
	if len(res.Entries) != 1 || res.Entries[0].Status != pack.RecoveryUnattempted {
		t.Fatalf("Recover entry status = %+v, want RecoveryUnattempted", res.Entries)
	}
}

func TestRecoverUnresolvedAndRejectedEntriesAndMultiHopWorklist(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	core := bytes.Repeat([]byte("recovery external base payload 0123456789abcdef\n"), 8)
	baseBlob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(core))
	if err != nil {
		t.Fatal(err)
	}
	targetBlob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(append(slices.Clone(core), []byte("child-1\n")...)))
	if err != nil {
		t.Fatal(err)
	}
	grandChild, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(append(slices.Clone(core), []byte("child-1\ngrandchild-2\n")...)))
	if err != nil {
		t.Fatal(err)
	}
	siblingChild, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(append(slices.Clone(core), []byte("sibling-child\n")...)))
	if err != nil {
		t.Fatal(err)
	}
	src := newStubPackStore(object.SHA1)
	if err := src.Persist(ctx, baseBlob, targetBlob, grandChild, siblingChild); err != nil {
		t.Fatal(err)
	}

	thinOpts := pack.DefaultWriteOptions()
	thinOpts.AllowThin = true
	thinOpts.ReceiverHasIDs = []object.ID{baseBlob.ID()}
	thinRes, err := pack.Write(ctx, src, []object.ID{targetBlob.ID(), grandChild.ID(), siblingChild.ID()}, thinOpts)
	if err != nil {
		t.Fatal(err)
	}

	// Missing external base yields RecoveryUnresolved across the entire multi-hop/fan-out chain.
	recRes, err := pack.Recover(ctx, object.SHA1, bytes.NewReader(thinRes.PackBytes), pack.RecoveryOptions{
		BaseSource: newStubPackStore(object.SHA1),
	})
	if !errors.Is(err, pack.ErrUnresolvedBase) {
		t.Fatalf("Recover missing base err = %v, want ErrUnresolvedBase", err)
	}
	if len(recRes.Entries) != 3 {
		t.Fatalf("Recover entries = %d, want 3", len(recRes.Entries))
	}
	for _, e := range recRes.Entries {
		if e.Status != pack.RecoveryUnresolved {
			t.Fatalf("Recover entry status = %+v, want RecoveryUnresolved", e)
		}
	}

	// Available external base resolves all multi-hop/fan-out dependents via reverse-adjacency worklist.
	dest := newStubPackStore(object.SHA1)
	pubRes, err := pack.Recover(ctx, object.SHA1, bytes.NewReader(thinRes.PackBytes), pack.RecoveryOptions{
		Store:      dest,
		BaseSource: src,
	})
	if err != nil {
		t.Fatalf("Recover with base source: %v", err)
	}
	if len(pubRes.PublishedIDs) != 3 {
		t.Fatalf("PublishedIDs = %v, want 3 objects", pubRes.PublishedIDs)
	}
	for _, wantObj := range []object.Blob{targetBlob, grandChild, siblingChild} {
		gotObj, err := dest.Object(ctx, wantObj.ID())
		if err != nil {
			t.Fatalf("dest.Object(%s): %v", wantObj.ID(), err)
		}
		gotBytes, _ := object.ReadAll(ctx, gotObj)
		wantBytes, _ := object.ReadAll(ctx, wantObj)
		if !bytes.Equal(gotBytes, wantBytes) {
			t.Fatalf("recovered payload mismatch for %s", wantObj.ID())
		}
	}
}
