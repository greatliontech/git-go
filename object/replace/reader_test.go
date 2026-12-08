package replace_test

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/replace"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestReaderOptInAndStorePreservation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-replace-inputs",
		"REQ-replace-store",
		"REQ-replace-opt-in",
		"REQ-replace-no-write",
	)

	ctx := context.Background()
	bOrig := mustBlob(t, object.SHA1, "original payload")
	bRep := mustBlob(t, object.SHA1, "replacement payload with different length")
	bUnreplaced := mustBlob(t, object.SHA1, "untouched payload")
	base := newFakeSource(object.SHA1, bOrig, bRep, bUnreplaced)

	// Nil base panics.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatalf("expected panic on nil base reader")
			}
		}()
		_, _ = replace.NewReader(nil, nil)
	}()

	// Format mismatch between base and mapping fails upfront.
	map256, err := replace.NewMap(object.SHA256)
	if err != nil {
		t.Fatalf("NewMap(SHA256): %v", err)
	}
	if _, err := replace.NewReader(base, map256); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("NewReader(SHA1 base, SHA256 map) = %v, want ErrFormatMismatch", err)
	}

	// Nil mapping constructs an empty mapping from base.Format(), or fails when base lacks Formatter.
	rNilMap, err := replace.NewReader(base, nil)
	if err != nil || rNilMap.Format() != object.SHA1 || rNilMap.Mapping().Len() != 0 {
		t.Fatalf("NewReader(base, nil) = (%v, %v)", rNilMap, err)
	}
	minStub := &readerOnlyStub{objects: map[object.ID]object.Object{bOrig.ID(): bOrig, bRep.ID(): bRep}}
	if _, err := replace.NewReader(minStub, nil); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("NewReader(readerOnlyStub, nil) = %v, want ErrInvalidID", err)
	}

	// Explicit mapping works even when base lacks Formatter.
	mapping, err := replace.NewMap(object.SHA1, replace.Entry{
		OriginalID: bOrig.ID(),
		TargetID:   bRep.ID(),
	})
	if err != nil {
		t.Fatalf("NewMap: %v", err)
	}
	rMin := replace.MustNewReader(minStub, mapping)
	if rMin.Format() != object.SHA1 {
		t.Fatalf("rMin.Format() = %s, want sha1", rMin.Format())
	}

	// Unwrapped base reads and object.UnwrapStore reads retain original content without replacement (REQ-replace-opt-in, REQ-replace-store).
	r := replace.MustNewReader(base, mapping)
	if object.UnwrapStore(r) != base {
		t.Fatalf("UnwrapStore(r) != base")
	}
	rawObj, err := base.Object(ctx, bOrig.ID())
	if err != nil {
		t.Fatalf("base.Object(bOrig): %v", err)
	}
	rawBytes, err := object.ReadAll(ctx, rawObj)
	if err != nil || string(rawBytes) != "original payload" {
		t.Fatalf("unwrapped ReadAll(bOrig) = (%q, %v), want original payload", rawBytes, err)
	}

	repObj, err := r.Object(ctx, bOrig.ID())
	if err != nil {
		t.Fatalf("r.Object(bOrig): %v", err)
	}
	repBytes, err := object.ReadAll(ctx, repObj)
	if err != nil || string(repBytes) != "replacement payload with different length" {
		t.Fatalf("replaced ReadAll(bOrig) = (%q, %v)", repBytes, err)
	}

	// Store writes retain their computed IDs without consulting replacements.
	bNew := mustBlob(t, object.SHA1, "newly persisted")
	if err := base.Persist(ctx, bNew); err != nil {
		t.Fatalf("base.Persist: %v", err)
	}
	if len(base.persisted) != 1 || base.persisted[0] != bNew.ID() {
		t.Fatalf("persisted = %v, want [%s]", base.persisted, bNew.ID())
	}

	// Verifying reader ABOVE r detects intentional digest mismatch for replaced IDs (replace.md:68-72),
	// whereas unreplaced objects still verify cleanly.
	verifyAbove := object.NewVerifyingReader(r)
	vRepObj, err := verifyAbove.Object(ctx, bOrig.ID())
	if err != nil {
		t.Fatalf("verifyAbove.Object(bOrig): %v", err)
	}
	if _, err := object.ReadAll(ctx, vRepObj); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("verifyAbove ReadAll(replaced) = %v, want ErrCorrupt", err)
	} else {
		var ce *object.CorruptError
		if !errors.As(err, &ce) || ce.ID != bOrig.ID() {
			t.Fatalf("verifyAbove CorruptError = %#v, want ID=%s", err, bOrig.ID())
		}
	}
	vPlainObj, err := verifyAbove.Object(ctx, bUnreplaced.ID())
	if err != nil {
		t.Fatalf("verifyAbove.Object(bUnreplaced): %v", err)
	}
	if got, err := object.ReadAll(ctx, vPlainObj); err != nil || string(got) != "untouched payload" {
		t.Fatalf("verifyAbove ReadAll(unreplaced) = (%q, %v)", got, err)
	}

	// Verifying reader BELOW r checks unwrapped target Y under Y and succeeds!
	verifyBelow := replace.MustNewReader(object.NewVerifyingReader(base), mapping)
	vbObj, err := verifyBelow.Object(ctx, bOrig.ID())
	if err != nil {
		t.Fatalf("verifyBelow.Object(bOrig): %v", err)
	}
	if got, err := object.ReadAll(ctx, vbObj); err != nil || string(got) != "replacement payload with different length" {
		t.Fatalf("verifyBelow ReadAll(replaced) = (%q, %v)", got, err)
	}

	// And if target Y itself is corrupt in base, verifyBelow fails with ErrCorrupt carrying ID=X and BaseID=Y!
	corruptTarget := &trackedObject{
		id:      bRep.ID(),
		kind:    object.KindBlob,
		payload: []byte("tampered bytes not matching bRep digest"),
	}
	corruptBase := newFakeSource(object.SHA1, bOrig, corruptTarget)
	verifyBelowBad := replace.MustNewReader(object.NewVerifyingReader(corruptBase), mapping)
	vbBadObj, err := verifyBelowBad.Object(ctx, bOrig.ID())
	if err != nil {
		t.Fatalf("verifyBelowBad.Object: %v", err)
	}
	if _, err := object.ReadAll(ctx, vbBadObj); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("verifyBelowBad ReadAll = %v, want ErrCorrupt", err)
	} else {
		var ce *object.CorruptError
		if !errors.As(err, &ce) || ce.ID != bOrig.ID() || ce.BaseID != bRep.ID() {
			t.Fatalf("CorruptError = %#v, want ID=%s BaseID=%s", ce, bOrig.ID(), bRep.ID())
		}
		if info, ok := replace.ExtractErrorInfo(err); !ok || info.RequestedID != bOrig.ID() || info.SelectedID != bRep.ID() {
			t.Fatalf("ExtractErrorInfo = (%+v, %v)", info, ok)
		}
	}
}

func TestReaderChainDepthsCyclesAndSelfReplacement(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-replace-chain", "REQ-replace-read")

	ctx := context.Background()
	bA := mustBlob(t, object.SHA1, "blob-A")
	bB := mustBlob(t, object.SHA1, "blob-B")
	bC := mustBlob(t, object.SHA1, "blob-C")
	bD := mustBlob(t, object.SHA1, "blob-D")
	bE := mustBlob(t, object.SHA1, "blob-E-depth-4")
	bF := mustBlob(t, object.SHA1, "blob-F-depth-5")
	base := newFakeSource(object.SHA1, bA, bB, bC, bD, bE, bF)

	// 4-edge chain A->B->C->D->E succeeds and returns E under requested ID A.
	map4, err := replace.NewMap(object.SHA1,
		replace.Entry{OriginalID: bA.ID(), TargetID: bB.ID()},
		replace.Entry{OriginalID: bB.ID(), TargetID: bC.ID()},
		replace.Entry{OriginalID: bC.ID(), TargetID: bD.ID()},
		replace.Entry{OriginalID: bD.ID(), TargetID: bE.ID()},
	)
	if err != nil {
		t.Fatalf("NewMap(4): %v", err)
	}
	r4 := replace.MustNewReader(base, map4)

	for idx, start := range []object.Blob{bA, bB, bC, bD, bE} {
		present, err := r4.Has(ctx, start.ID())
		if err != nil || !present {
			t.Fatalf("r4.Has(%d) = (%v, %v), want (true, nil)", idx, present, err)
		}
		obj, err := r4.Object(ctx, start.ID())
		if err != nil {
			t.Fatalf("r4.Object(%d): %v", idx, err)
		}
		if obj.ID() != start.ID() {
			t.Fatalf("obj.ID() = %s, want requested %s", obj.ID(), start.ID())
		}
		data, err := object.ReadAll(ctx, obj)
		if err != nil || string(data) != "blob-E-depth-4" {
			t.Fatalf("ReadAll(%d) = (%q, %v), want blob-E-depth-4", idx, data, err)
		}
		reqID, selID, replaced := replace.Provenance(obj)
		wantReplaced := start.ID() != bE.ID()
		if reqID != start.ID() || selID != bE.ID() || replaced != wantReplaced {
			t.Fatalf("ReplacementProvenance(%d) = (%s, %s, %v), want (%s, %s, %v)",
				idx, reqID, selID, replaced, start.ID(), bE.ID(), wantReplaced)
		}
		po, ok := obj.(replace.ProvenanceObject)
		if !ok {
			t.Fatalf("expected ProvenanceObject implementation")
		}
		if wantReplaced && len(po.ReplacementChain()) != 5-idx {
			t.Fatalf("ReplacementChain len = %d, want %d", len(po.ReplacementChain()), 5-idx)
		}
	}

	// Adding 5th edge E->F causes A->...->F to fail with ErrChainRefused before base I/O,
	// while B->C->D->E->F (4 edges) succeeds returning F!
	base5 := newFakeSource(object.SHA1, bA, bB, bC, bD, bE, bF)
	map5, err := replace.NewMap(object.SHA1,
		replace.Entry{OriginalID: bA.ID(), TargetID: bB.ID()},
		replace.Entry{OriginalID: bB.ID(), TargetID: bC.ID()},
		replace.Entry{OriginalID: bC.ID(), TargetID: bD.ID()},
		replace.Entry{OriginalID: bD.ID(), TargetID: bE.ID()},
		replace.Entry{OriginalID: bE.ID(), TargetID: bF.ID()},
	)
	if err != nil {
		t.Fatalf("NewMap(5): %v", err)
	}
	r5 := replace.MustNewReader(base5, map5)

	wantChain5 := []object.ID{bA.ID(), bB.ID(), bC.ID(), bD.ID(), bE.ID(), bF.ID()}
	if _, err := r5.Object(ctx, bA.ID()); !errors.Is(err, replace.ErrChainRefused) {
		t.Fatalf("r5.Object(bA) = %v, want ErrChainRefused", err)
	} else {
		var cr *replace.ChainRefusedError
		if !errors.As(err, &cr) || cr.RequestedID != bA.ID() || !slices.Equal(cr.Chain, wantChain5) {
			t.Fatalf("ChainRefusedError = %#v, want Chain=%v", cr, wantChain5)
		}
	}
	if _, err := r5.Has(ctx, bA.ID()); !errors.Is(err, replace.ErrChainRefused) {
		t.Fatalf("r5.Has(bA) = %v, want ErrChainRefused", err)
	}
	if base5.objectCallCount(bA.ID()) != 0 {
		t.Fatalf("expected 0 base.Object calls on refused 5th-edge chain, got %d", base5.objectCallCount(bA.ID()))
	}

	objFromB, err := r5.Object(ctx, bB.ID())
	if err != nil {
		t.Fatalf("r5.Object(bB) over 4 edges: %v", err)
	}
	if got, err := object.ReadAll(ctx, objFromB); err != nil || string(got) != "blob-F-depth-5" {
		t.Fatalf("ReadAll(bB) = (%q, %v), want blob-F-depth-5", got, err)
	}

	// Self-edge A->A, 2-cycle B->C->B, and 4-cycle fail with ErrChainRefused.
	cycleCases := []struct {
		name      string
		entries   []replace.Entry
		query     object.ID
		wantChain []object.ID
	}{
		{
			name:      "self replacement A->A",
			entries:   []replace.Entry{{OriginalID: bA.ID(), TargetID: bA.ID()}},
			query:     bA.ID(),
			wantChain: []object.ID{bA.ID(), bA.ID()},
		},
		{
			name: "2-cycle A->B->A",
			entries: []replace.Entry{
				{OriginalID: bA.ID(), TargetID: bB.ID()},
				{OriginalID: bB.ID(), TargetID: bA.ID()},
			},
			query:     bA.ID(),
			wantChain: []object.ID{bA.ID(), bB.ID(), bA.ID()},
		},
		{
			name: "lasso A->B->C->B",
			entries: []replace.Entry{
				{OriginalID: bA.ID(), TargetID: bB.ID()},
				{OriginalID: bB.ID(), TargetID: bC.ID()},
				{OriginalID: bC.ID(), TargetID: bB.ID()},
			},
			query:     bA.ID(),
			wantChain: []object.ID{bA.ID(), bB.ID(), bC.ID(), bB.ID()},
		},
		{
			name: "4-cycle A->B->C->D->A",
			entries: []replace.Entry{
				{OriginalID: bA.ID(), TargetID: bB.ID()},
				{OriginalID: bB.ID(), TargetID: bC.ID()},
				{OriginalID: bC.ID(), TargetID: bD.ID()},
				{OriginalID: bD.ID(), TargetID: bA.ID()},
			},
			query:     bA.ID(),
			wantChain: []object.ID{bA.ID(), bB.ID(), bC.ID(), bD.ID(), bA.ID()},
		},
	}
	for _, tc := range cycleCases {
		t.Run(tc.name, func(t *testing.T) {
			m, err := replace.NewMap(object.SHA1, tc.entries...)
			if err != nil {
				t.Fatalf("NewMap: %v", err)
			}
			rc := replace.MustNewReader(base, m)
			for _, opErr := range []error{
				func() error { _, e := rc.Object(ctx, tc.query); return e }(),
				func() error { _, e := rc.Has(ctx, tc.query); return e }(),
			} {
				if !errors.Is(opErr, replace.ErrChainRefused) {
					t.Fatalf("err = %v, want ErrChainRefused", opErr)
				}
				var cr *replace.ChainRefusedError
				if !errors.As(opErr, &cr) || cr.RequestedID != tc.query || !slices.Equal(cr.Chain, tc.wantChain) {
					t.Fatalf("ChainRefusedError = %#v, want Chain=%v", cr, tc.wantChain)
				}
			}
		})
	}
}

func TestReaderTypeVerificationAndMissingObjects(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-replace-type-read", "REQ-replace-read")

	ctx := context.Background()
	c1 := mustCommit(t, object.SHA1, "commit-1")
	c2 := mustCommit(t, object.SHA1, "commit-2")
	c3 := mustCommit(t, object.SHA1, "commit-3")
	blob := mustBlob(t, object.SHA1, "not a commit")
	tree := mustTree(t, object.SHA1, "f", blob)
	tag := mustTag(t, object.SHA1, "v1", c1, "annotated")

	// Missing original fails Object with ErrNotFound (and Has returns false, nil) even when target is held!
	baseMissingOrig := newFakeSource(object.SHA1, c2)
	mapOrigToC2, _ := replace.NewMap(object.SHA1, replace.Entry{OriginalID: c1.ID(), TargetID: c2.ID()})
	rMissingOrig := replace.MustNewReader(baseMissingOrig, mapOrigToC2)
	if _, err := rMissingOrig.Object(ctx, c1.ID()); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("Object(missing original) = %v, want ErrNotFound", err)
	} else {
		var me *object.MissingObjectError
		if !errors.As(err, &me) || me.ID != c1.ID() {
			t.Fatalf("MissingObjectError = %#v, want ID=%s", me, c1.ID())
		}
	}
	if present, err := rMissingOrig.Has(ctx, c1.ID()); err != nil || present {
		t.Fatalf("Has(missing original) = (%v, %v), want (false, nil)", present, err)
	}

	// Missing intermediate or final target fails Object with ErrNotFound carrying requested ID and missing BaseID.
	baseMissingTarget := newFakeSource(object.SHA1, c1, c2)
	mapChain3, _ := replace.NewMap(object.SHA1,
		replace.Entry{OriginalID: c1.ID(), TargetID: c2.ID()},
		replace.Entry{OriginalID: c2.ID(), TargetID: c3.ID()},
	)
	rMissingTarget := replace.MustNewReader(baseMissingTarget, mapChain3)
	if _, err := rMissingTarget.Object(ctx, c1.ID()); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("Object(missing target) = %v, want ErrNotFound", err)
	} else {
		var me *object.MissingObjectError
		if !errors.As(err, &me) || me.ID != c1.ID() || me.BaseID != c3.ID() {
			t.Fatalf("MissingObjectError = %#v, want ID=%s BaseID=%s", me, c1.ID(), c3.ID())
		}
		if info, ok := replace.ExtractErrorInfo(err); !ok || info.RequestedID != c1.ID() || info.OriginalID != c2.ID() || info.TargetID != c3.ID() || info.SelectedID != c3.ID() {
			t.Fatalf("ExtractErrorInfo = (%+v, %v)", info, ok)
		}
	}
	if present, err := rMissingTarget.Has(ctx, c1.ID()); err != nil || present {
		t.Fatalf("Has(missing target) = (%v, %v), want (false, nil)", present, err)
	}

	// Direct kind mismatch (commit -> blob, tree -> tag) and deep edge-3 kind mismatch (c1 -> c2 -> c3 -> blob).
	baseAll := newFakeSource(object.SHA1, c1, c2, c3, blob, tree, tag)
	mismatchCases := []struct {
		name     string
		entries  []replace.Entry
		query    object.ID
		wantOrig object.ID
		wantTgt  object.ID
		wantOK   object.Kind
		wantTK   object.Kind
	}{
		{
			name:     "edge 1 commit -> blob",
			entries:  []replace.Entry{{OriginalID: c1.ID(), TargetID: blob.ID()}},
			query:    c1.ID(),
			wantOrig: c1.ID(),
			wantTgt:  blob.ID(),
			wantOK:   object.KindCommit,
			wantTK:   object.KindBlob,
		},
		{
			name:     "edge 1 tree -> tag",
			entries:  []replace.Entry{{OriginalID: tree.ID(), TargetID: tag.ID()}},
			query:    tree.ID(),
			wantOrig: tree.ID(),
			wantTgt:  tag.ID(),
			wantOK:   object.KindTree,
			wantTK:   object.KindTag,
		},
		{
			name: "edge 3 commit -> commit -> commit -> blob",
			entries: []replace.Entry{
				{OriginalID: c1.ID(), TargetID: c2.ID()},
				{OriginalID: c2.ID(), TargetID: c3.ID()},
				{OriginalID: c3.ID(), TargetID: blob.ID()},
			},
			query:    c1.ID(),
			wantOrig: c3.ID(),
			wantTgt:  blob.ID(),
			wantOK:   object.KindCommit,
			wantTK:   object.KindBlob,
		},
	}
	for _, tc := range mismatchCases {
		t.Run(tc.name, func(t *testing.T) {
			m, err := replace.NewMap(object.SHA1, tc.entries...)
			if err != nil {
				t.Fatalf("NewMap: %v", err)
			}
			rm := replace.MustNewReader(baseAll, m)
			for _, opErr := range []error{
				func() error { _, e := rm.Object(ctx, tc.query); return e }(),
				func() error { _, e := rm.Has(ctx, tc.query); return e }(),
			} {
				if !errors.Is(opErr, replace.ErrTypeMismatch) {
					t.Fatalf("err = %v, want ErrTypeMismatch", opErr)
				}
				var tm *replace.TypeMismatchError
				if !errors.As(opErr, &tm) ||
					tm.RequestedID != tc.query ||
					tm.OriginalID != tc.wantOrig ||
					tm.TargetID != tc.wantTgt ||
					tm.OriginalKind != tc.wantOK ||
					tm.TargetKind != tc.wantTK {
					t.Fatalf("TypeMismatchError = %+v", tm)
				}
			}
		})
	}
}

func TestReaderStreamLifetimeAndNavigation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-replace-stream",
		"REQ-replace-read",
		"REQ-replace-no-write",
	)

	ctx := context.Background()
	idOrig := mustID(t, object.SHA1, 0x71)
	idSel := mustID(t, object.SHA1, 0x72)
	origTracked := &trackedObject{id: idOrig, kind: object.KindBlob, payload: []byte("orig")}
	selTracked := &trackedObject{id: idSel, kind: object.KindBlob, payload: []byte("streamed-directly-from-selected")}
	base := newFakeSource(object.SHA1, origTracked, selTracked)
	mapping, _ := replace.NewMap(object.SHA1, replace.Entry{OriginalID: idOrig, TargetID: idSel})
	r := replace.MustNewReader(base, mapping)

	// REQ-replace-stream: Object(ctx, idOrig) resolves replacement ONCE; Size and Open stream directly from selTracked.
	handle, err := r.Object(ctx, idOrig)
	if err != nil {
		t.Fatalf("r.Object: %v", err)
	}
	if base.objectCallCount(idOrig) != 1 || base.objectCallCount(idSel) != 1 {
		t.Fatalf("objectCalls after lookup = (%d, %d), want (1, 1)", base.objectCallCount(idOrig), base.objectCallCount(idSel))
	}
	if origTracked.openCalls != 0 || selTracked.openCalls != 0 {
		t.Fatalf("expected lazy payload open, got openCalls=(%d, %d)", origTracked.openCalls, selTracked.openCalls)
	}

	sz, err := handle.Size(ctx)
	if err != nil || sz != uint64(len(selTracked.payload)) {
		t.Fatalf("handle.Size = (%d, %v), want %d", sz, err, len(selTracked.payload))
	}
	rc, err := handle.Open(ctx)
	if err != nil {
		t.Fatalf("handle.Open: %v", err)
	}
	gotBytes, err := io.ReadAll(rc)
	if err != nil || string(gotBytes) != "streamed-directly-from-selected" {
		t.Fatalf("io.ReadAll = (%q, %v)", gotBytes, err)
	}
	if err := rc.Close(); err != nil {
		t.Fatalf("rc.Close: %v", err)
	}
	// Zero second replacement lookups occurred!
	if base.objectCallCount(idOrig) != 1 || base.objectCallCount(idSel) != 1 {
		t.Fatalf("expected zero additional base.Object lookups during Size/Open/Read, got (%d, %d)",
			base.objectCallCount(idOrig), base.objectCallCount(idSel))
	}
	if selTracked.closed != 1 {
		t.Fatalf("expected underlying stream closed once, got %d", selTracked.closed)
	}

	// Stream mid-read cancellation, read error, and close error retain underlying stream behavior & ID attribution.
	streamCtx, cancelStream := context.WithCancel(ctx)
	rcCancel, err := handle.Open(streamCtx)
	if err != nil {
		t.Fatalf("handle.Open(streamCtx): %v", err)
	}
	cancelStream()
	var buf [8]byte
	if _, err := rcCancel.Read(buf[:]); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled stream Read = %v, want context.Canceled", err)
	}
	_ = rcCancel.Close()

	idFail := mustID(t, object.SHA1, 0x73)
	failTarget := &trackedObject{
		id:       idFail,
		kind:     object.KindBlob,
		payload:  []byte("data"),
		readErr:  &object.StorageFailureError{ID: idFail, Cause: errors.New("disk read error")},
		closeErr: &object.StorageFailureError{ID: idFail, Cause: errors.New("close error")},
	}
	baseFail := newFakeSource(object.SHA1, origTracked, failTarget)
	mapFail, _ := replace.NewMap(object.SHA1, replace.Entry{OriginalID: idOrig, TargetID: idFail})
	rFail := replace.MustNewReader(baseFail, mapFail)
	failObj, err := rFail.Object(ctx, idOrig)
	if err != nil {
		t.Fatalf("rFail.Object: %v", err)
	}
	rcFail, err := failObj.Open(ctx)
	if err != nil {
		t.Fatalf("failObj.Open: %v", err)
	}
	if _, err := rcFail.Read(buf[:]); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("rcFail.Read = %v, want ErrStorageFailure", err)
	} else {
		var sfe *object.StorageFailureError
		if !errors.As(err, &sfe) || sfe.ID != idOrig || sfe.BaseID != idFail {
			t.Fatalf("StorageFailureError = %#v, want ID=%s BaseID=%s", sfe, idOrig, idFail)
		}
	}
	if err := rcFail.Close(); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("rcFail.Close = %v, want ErrStorageFailure", err)
	}

	// Graph navigation: Commit.Parents, Commit.Tree -> Tree.Entries -> Blob, and Tag -> PeelTag consult r!
	c0 := mustCommit(t, object.SHA1, "c0-ancient")
	c1 := mustCommit(t, object.SHA1, "c1-original", c0)
	c2 := mustCommit(t, object.SHA1, "c2-child", c1)

	bReplacedFile := mustBlob(t, object.SHA1, "grafted-file-content")
	trReplaced := mustTree(t, object.SHA1, "file.txt", bReplacedFile)
	c1Graft := mustCommitWithTree(t, object.SHA1, trReplaced, "c1-graft-root") // 0 parents!

	bBlobAlt := mustBlob(t, object.SHA1, "further-replaced-blob-content")
	tgOrig := mustTag(t, object.SHA1, "v1", c0, "points to c0")
	tgRep := mustTag(t, object.SHA1, "v1", c2, "points to c2")

	navBase := newFakeSource(object.SHA1, c0, c1, c2, bReplacedFile, trReplaced, c1Graft, bBlobAlt, tgOrig, tgRep)
	navMap, err := replace.NewMap(object.SHA1,
		replace.Entry{OriginalID: c1.ID(), TargetID: c1Graft.ID()},
		replace.Entry{OriginalID: bReplacedFile.ID(), TargetID: bBlobAlt.ID()},
		replace.Entry{OriginalID: tgOrig.ID(), TargetID: tgRep.ID()},
	)
	if err != nil {
		t.Fatalf("NewMap(nav): %v", err)
	}
	navReader := replace.MustNewReader(navBase, navMap)

	// Walking from c2 visits [c2, c1] and stops at c1 (retaining vertex ID c1 while using c1Graft's 0-parent graph!).
	walked, err := walkCommitIDs(ctx, navReader, c2.ID())
	if err != nil {
		t.Fatalf("walkCommitIDs: %v", err)
	}
	if !slices.Equal(walked, []object.ID{c2.ID(), c1.ID()}) {
		t.Fatalf("walked = %v, want [%s, %s]", walked, c2.ID(), c1.ID())
	}

	// Navigating Commit(c1) -> Tree -> Entry("file.txt") -> Object reads bBlobAlt through navReader!
	c1Obj, err := navReader.Object(ctx, c1.ID())
	if err != nil {
		t.Fatalf("navReader.Object(c1): %v", err)
	}
	c1Tree, err := c1Obj.(object.Commit).Tree(ctx)
	if err != nil {
		t.Fatalf("c1.Tree: %v", err)
	}
	ent, err := c1Tree.Entry(ctx, "file.txt")
	if err != nil {
		t.Fatalf("c1Tree.Entry: %v", err)
	}
	childObj, ok := ent.Object()
	if !ok {
		t.Fatalf("expected non-gitlink Entry.Object()")
	}
	childBytes, err := object.ReadAll(ctx, childObj)
	if err != nil || string(childBytes) != "further-replaced-blob-content" {
		t.Fatalf("child ReadAll = (%q, %v), want further-replaced-blob-content", childBytes, err)
	}

	// Peeling replaced tag tgOrig -> tgRep -> c2!
	tgObj, err := navReader.Object(ctx, tgOrig.ID())
	if err != nil {
		t.Fatalf("navReader.Object(tgOrig): %v", err)
	}
	peeled, err := object.PeelTag(ctx, tgObj)
	if err != nil || peeled.ID() != c2.ID() || peeled.Kind() != object.KindCommit {
		t.Fatalf("PeelTag(tgObj) = (%v, %v), want commit %s", peeled, err, c2.ID())
	}

	// BindReader preserves ReplacementProvenance across all four object kinds, and ReplacementProvenance handles nil/plain objects.
	rebound := object.BindReader(c1Obj, base)
	if reqID, selID, rep := replace.Provenance(rebound); !rep || reqID != c1.ID() || selID != c1Graft.ID() {
		t.Fatalf("ReplacementProvenance after BindReader = (%s, %s, %v)", reqID, selID, rep)
	}
	reboundTree := object.BindReader(c1Tree, base)
	if reboundTree.Kind() != object.KindTree {
		t.Fatalf("reboundTree.Kind() = %s", reboundTree.Kind())
	}
	reboundTag := object.BindReader(tgObj, base)
	if reqID, selID, rep := replace.Provenance(reboundTag); !rep || reqID != tgOrig.ID() || selID != tgRep.ID() {
		t.Fatalf("ReplacementProvenance(reboundTag) = (%s, %s, %v)", reqID, selID, rep)
	}
	if reqID, selID, rep := replace.Provenance(nil); rep || reqID.IsSet() || selID.IsSet() {
		t.Fatalf("ReplacementProvenance(nil) = (%s, %s, %v)", reqID, selID, rep)
	}
	if reqID, selID, rep := replace.Provenance(c0); rep || reqID != c0.ID() || selID != c0.ID() {
		t.Fatalf("ReplacementProvenance(plain) = (%s, %s, %v)", reqID, selID, rep)
	}
	var nilReader *replace.Reader
	if nilReader.Format() != object.FormatUnset || nilReader.Mapping() != nil || nilReader.UnwrapStore() != nil {
		t.Fatalf("nil *Reader accessors returned non-zero values")
	}
}

func TestReaderEnumerationAndErrorPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-replace-enumeration", "REQ-replace-no-write")

	ctx := context.Background()
	idPhantomOrig := mustID(t, object.SHA1, 0x11) // NOT held in base!
	bHeldTarget := mustBlob(t, object.SHA1, "held-target")
	bHeldOther := mustBlob(t, object.SHA1, "held-other")
	id256 := mustID(t, object.SHA256, 0x22)
	nullSHA1, _ := object.SHA1.NullID()

	// Base holds bHeldTarget and bHeldOther, NOT idPhantomOrig.
	base := newFakeSource(object.SHA1, bHeldTarget, bHeldOther)
	mapping, _ := replace.NewMap(object.SHA1, replace.Entry{
		OriginalID: idPhantomOrig,
		TargetID:   bHeldTarget.ID(),
	})
	r := replace.MustNewReader(base, mapping)

	// REQ-replace-enumeration: Each visits exact held objects without inventing idPhantomOrig or hiding bHeldTarget.
	var scanned []object.ID
	if err := r.Each(ctx, func(id object.ID) error {
		scanned = append(scanned, id)
		return nil
	}); err != nil {
		t.Fatalf("r.Each: %v", err)
	}
	wantScanned := []object.ID{bHeldTarget.ID(), bHeldOther.ID()}
	object.SortIDs(wantScanned)
	if !slices.Equal(scanned, wantScanned) {
		t.Fatalf("r.Each = %v, want %v", scanned, wantScanned)
	}

	// ResolvePrefix resolves bHeldTarget directly and does NOT invent idPhantomOrig.
	gotPrefixID, err := r.ResolvePrefix(ctx, bHeldTarget.ID().String()[:12])
	if err != nil || gotPrefixID != bHeldTarget.ID() {
		t.Fatalf("r.ResolvePrefix(target) = (%s, %v), want %s", gotPrefixID, err, bHeldTarget.ID())
	}
	if _, err := r.ResolvePrefix(ctx, idPhantomOrig.String()[:12]); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("r.ResolvePrefix(phantom orig) = %v, want ErrNotFound", err)
	}

	// Minimal reader without Checker, PrefixResolver, or Scanner: Has falls back to Object, while ResolvePrefix/Each return ErrCapabilityUnavailable.
	fmtStub := &formattedReaderStub{
		format:  object.SHA1,
		objects: map[object.ID]object.Object{bHeldOther.ID(): bHeldOther},
	}
	rStub := replace.MustNewReader(fmtStub, nil)
	if ok, err := rStub.Has(ctx, bHeldOther.ID()); err != nil || !ok {
		t.Fatalf("rStub.Has(present) = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, err := rStub.Has(ctx, idPhantomOrig); err != nil || ok {
		t.Fatalf("rStub.Has(missing) = (%v, %v), want (false, nil)", ok, err)
	}
	if _, err := rStub.ResolvePrefix(ctx, "abcd"); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("rStub.ResolvePrefix = %v, want ErrCapabilityUnavailable", err)
	}
	if err := rStub.Each(ctx, func(object.ID) error { return nil }); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("rStub.Each = %v, want ErrCapabilityUnavailable", err)
	}

	// Error precedence (REQ-replace-precedence) with already-canceled context!
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	// 1. Format mismatch ahead of cancellation.
	if _, err := r.Object(canceledCtx, id256); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("Object(canceled, wrong format) = %v, want ErrFormatMismatch", err)
	}
	if _, err := r.Has(canceledCtx, id256); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("Has(canceled, wrong format) = %v, want ErrFormatMismatch", err)
	}

	// 2. Unset / null ID ahead of cancellation.
	for _, absent := range []object.ID{{}, nullSHA1} {
		if _, err := r.Object(canceledCtx, absent); !errors.Is(err, object.ErrInvalidLookupArgument) {
			t.Fatalf("Object(canceled, absent=%v) = %v, want ErrInvalidLookupArgument", absent, err)
		}
		if _, err := r.Has(canceledCtx, absent); !errors.Is(err, object.ErrInvalidLookupArgument) {
			t.Fatalf("Has(canceled, absent=%v) = %v, want ErrInvalidLookupArgument", absent, err)
		}
	}

	// 3. Invalid prefix ahead of cancellation.
	if _, err := r.ResolvePrefix(canceledCtx, "not-hex!"); !errors.Is(err, object.ErrInvalidPrefix) {
		t.Fatalf("ResolvePrefix(canceled, invalid) = %v, want ErrInvalidPrefix", err)
	}

	// 4. Cancellation ahead of chain/store I/O.
	if _, err := r.Object(canceledCtx, bHeldTarget.ID()); !errors.Is(err, context.Canceled) {
		t.Fatalf("Object(canceled, valid) = %v, want context.Canceled", err)
	}
	if _, err := r.Has(canceledCtx, bHeldTarget.ID()); !errors.Is(err, context.Canceled) {
		t.Fatalf("Has(canceled, valid) = %v, want context.Canceled", err)
	}
	if _, err := r.ResolvePrefix(canceledCtx, "abcd"); !errors.Is(err, context.Canceled) {
		t.Fatalf("ResolvePrefix(canceled, valid) = %v, want context.Canceled", err)
	}
	if err := r.Each(canceledCtx, func(object.ID) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("Each(canceled) = %v, want context.Canceled", err)
	}
}

func TestReaderConcurrentAndRapidDifferential(t *testing.T) {
	t.Parallel()

	// Concurrent reads/listings across goroutines under -race.
	ctx := context.Background()
	b1 := mustBlob(t, object.SHA1, "concurrent-1")
	b2 := mustBlob(t, object.SHA1, "concurrent-2")
	b3 := mustBlob(t, object.SHA1, "concurrent-3")
	base := newFakeSource(object.SHA1, b1, b2, b3)
	m, _ := replace.NewMap(object.SHA1,
		replace.Entry{OriginalID: b1.ID(), TargetID: b2.ID()},
		replace.Entry{OriginalID: b2.ID(), TargetID: b3.ID()},
	)
	r := replace.MustNewReader(base, m)

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 25 {
				obj, err := r.Object(ctx, b1.ID())
				if err != nil {
					t.Errorf("concurrent Object: %v", err)
					return
				}
				data, err := object.ReadAll(ctx, obj)
				if err != nil || string(data) != "concurrent-3" {
					t.Errorf("concurrent ReadAll = (%q, %v)", data, err)
					return
				}
				if ok, err := r.Has(ctx, b1.ID()); err != nil || !ok {
					t.Errorf("concurrent Has = (%v, %v)", ok, err)
					return
				}
				_ = r.Each(ctx, func(object.ID) error { return nil })
			}
		}()
	}
	wg.Wait()

	// Differential rapid.Check over random stores & replacement graphs!
	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")
		n := rapid.IntRange(2, 7).Draw(rt, "n")

		ids := make([]object.ID, n)
		held := make(map[object.ID]object.Object, n)
		src := newFakeSource(format)
		for i := range n {
			var obj object.Object
			if rapid.Bool().Draw(rt, "isCommit") {
				obj = mustCommit(t, format, string(rune('a'+i)))
			} else {
				obj = mustBlob(t, format, "payload-"+string(rune('a'+i)))
			}
			ids[i] = obj.ID()
			if rapid.IntRange(0, 4).Draw(rt, "present") > 0 { // 80% present, 20% missing
				held[obj.ID()] = obj
				src.objects[obj.ID()] = obj
			}
		}

		var entries []replace.Entry
		edges := make(map[object.ID]object.ID)
		for _, u := range ids {
			if rapid.Bool().Draw(rt, "replace") {
				v := rapid.SampledFrom(ids).Draw(rt, "target")
				entries = append(entries, replace.Entry{OriginalID: u, TargetID: v})
				edges[u] = v
			}
		}
		mp, err := replace.NewMap(format, entries...)
		if err != nil {
			rt.Fatalf("NewMap: %v", err)
		}
		rd := replace.MustNewReader(src, mp)

		for _, q := range ids {
			// Compute oracle expectation for q.
			var chain []object.ID
			cur := q
			refused := false
			for d := 0; ; d++ {
				nxt, ok := edges[cur]
				if !ok {
					break
				}
				if d == 0 {
					chain = []object.ID{q}
				}
				if d >= replace.MaxDepth || slices.Contains(chain, nxt) {
					chain = append(chain, nxt)
					refused = true
					break
				}
				chain = append(chain, nxt)
				cur = nxt
			}

			gotObj, objErr := rd.Object(ctx, q)
			gotHas, hasErr := rd.Has(ctx, q)

			if refused {
				if !errors.Is(objErr, replace.ErrChainRefused) || !errors.Is(hasErr, replace.ErrChainRefused) {
					rt.Fatalf("q=%s expected ErrChainRefused, got objErr=%v hasErr=%v", q, objErr, hasErr)
				}
				continue
			}

			if len(chain) == 0 {
				wantObj, ok := held[q]
				if !ok {
					if !errors.Is(objErr, object.ErrNotFound) || hasErr != nil || gotHas {
						rt.Fatalf("unreplaced missing q=%s: objErr=%v has=(%v, %v)", q, objErr, gotHas, hasErr)
					}
				} else {
					if objErr != nil || hasErr != nil || !gotHas || gotObj.ID() != q || gotObj.Kind() != wantObj.Kind() {
						rt.Fatalf("unreplaced present q=%s failed: objErr=%v has=(%v, %v)", q, objErr, gotHas, hasErr)
					}
				}
				continue
			}

			// Walk chain in oracle checking presence and kind agreement.
			var wantMissing, wantMismatch bool
			curHeld, ok := held[chain[0]]
			if !ok {
				wantMissing = true
			} else {
				for i := 0; i < len(chain)-1; i++ {
					nxtHeld, ok := held[chain[i+1]]
					if !ok {
						wantMissing = true
						break
					}
					if curHeld.Kind() != nxtHeld.Kind() {
						wantMismatch = true
						break
					}
					curHeld = nxtHeld
				}
			}

			switch {
			case wantMissing:
				if !errors.Is(objErr, object.ErrNotFound) || hasErr != nil || gotHas {
					rt.Fatalf("replaced missing q=%s: objErr=%v has=(%v, %v)", q, objErr, gotHas, hasErr)
				}
			case wantMismatch:
				if !errors.Is(objErr, replace.ErrTypeMismatch) || !errors.Is(hasErr, replace.ErrTypeMismatch) {
					rt.Fatalf("replaced mismatch q=%s: objErr=%v hasErr=%v", q, objErr, hasErr)
				}
			default:
				if objErr != nil || hasErr != nil || !gotHas {
					rt.Fatalf("replaced valid q=%s: objErr=%v has=(%v, %v)", q, objErr, gotHas, hasErr)
				}
				reqID, selID, rep := replace.Provenance(gotObj)
				if gotObj.ID() != q || reqID != q || selID != cur || !rep {
					rt.Fatalf("provenance mismatch: got (%s, %s, %v), want (%s, %s, true)", reqID, selID, rep, q, cur)
				}
				gotPayload, rErr := object.ReadAll(ctx, gotObj)
				wantPayload, _ := object.ReadAll(ctx, curHeld)
				if rErr != nil || !slices.Equal(gotPayload, wantPayload) {
					rt.Fatalf("payload mismatch for q=%s -> %s", q, cur)
				}
			}
		}
	})
}

func TestReaderResolveStoredEntrySource(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	bUnrep := mustBlob(t, object.SHA1, "unreplaced-payload")
	bOrig := mustBlob(t, object.SHA1, "original-payload")
	bRep := mustBlob(t, object.SHA1, "replaced-payload")
	c1 := mustCommit(t, object.SHA1, "commit-1")
	idMissingTarget := mustID(t, object.SHA1, 0x91)
	idCorruptTarget := mustID(t, object.SHA1, 0x92)
	corruptTarget := &trackedObject{
		id:      idCorruptTarget,
		kind:    object.KindBlob,
		payload: []byte("bad"),
		sizeErr: &object.CorruptError{ID: idCorruptTarget, Detail: "corrupt size header"},
	}

	base := newFakeSource(object.SHA1, bUnrep, bOrig, bRep, c1, corruptTarget)

	// Unreplaced ID delegates directly to base; replaced ID suppresses raw pack reuse while validating chain + Size.
	mpValid, err := replace.NewMap(object.SHA1, replace.Entry{OriginalID: bOrig.ID(), TargetID: bRep.ID()})
	if err != nil {
		t.Fatal(err)
	}
	rValid := replace.MustNewReader(base, mpValid)

	if del, ok, err := rValid.ResolveStoredEntrySource(ctx, bUnrep.ID()); err != nil || !ok || del != base {
		t.Fatalf("ResolveStoredEntrySource(unreplaced) = (%v, %v, %v), want (base, true, nil)", del, ok, err)
	}
	if del, ok, err := rValid.ResolveStoredEntrySource(ctx, bOrig.ID()); err != nil || ok || del != nil {
		t.Fatalf("ResolveStoredEntrySource(replaced) = (%v, %v, %v), want (nil, false, nil)", del, ok, err)
	}

	// Cycle -> ErrChainRefused.
	mpCycle, _ := replace.NewMap(object.SHA1, replace.Entry{OriginalID: bOrig.ID(), TargetID: bOrig.ID()})
	rCycle := replace.MustNewReader(base, mpCycle)
	if _, ok, err := rCycle.ResolveStoredEntrySource(ctx, bOrig.ID()); ok || !errors.Is(err, replace.ErrChainRefused) {
		t.Fatalf("ResolveStoredEntrySource(cycle) = (ok=%v, err=%v), want ErrChainRefused", ok, err)
	}

	// Kind mismatch -> ErrTypeMismatch.
	mpMismatch, _ := replace.NewMap(object.SHA1, replace.Entry{OriginalID: c1.ID(), TargetID: bRep.ID()})
	rMismatch := replace.MustNewReader(base, mpMismatch)
	if _, ok, err := rMismatch.ResolveStoredEntrySource(ctx, c1.ID()); ok || !errors.Is(err, replace.ErrTypeMismatch) {
		t.Fatalf("ResolveStoredEntrySource(mismatch) = (ok=%v, err=%v), want ErrTypeMismatch", ok, err)
	}

	// Missing target -> ErrNotFound.
	mpMissing, _ := replace.NewMap(object.SHA1, replace.Entry{OriginalID: bOrig.ID(), TargetID: idMissingTarget})
	rMissing := replace.MustNewReader(base, mpMissing)
	if _, ok, err := rMissing.ResolveStoredEntrySource(ctx, bOrig.ID()); ok || !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("ResolveStoredEntrySource(missing target) = (ok=%v, err=%v), want ErrNotFound", ok, err)
	}

	// Corrupt target Size -> ErrCorrupt.
	mpCorrupt, _ := replace.NewMap(object.SHA1, replace.Entry{OriginalID: bOrig.ID(), TargetID: idCorruptTarget})
	rCorrupt := replace.MustNewReader(base, mpCorrupt)
	if _, ok, err := rCorrupt.ResolveStoredEntrySource(ctx, bOrig.ID()); ok || !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("ResolveStoredEntrySource(corrupt size) = (ok=%v, err=%v), want ErrCorrupt", ok, err)
	}

	// Admission precedence on canceled context + nil receiver.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	id256 := mustID(t, object.SHA256, 0x33)
	nullSHA1, _ := object.SHA1.NullID()
	if _, _, err := rValid.ResolveStoredEntrySource(canceledCtx, id256); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("ResolveStoredEntrySource(canceled, wrong format) = %v, want ErrFormatMismatch", err)
	}
	for _, absent := range []object.ID{{}, nullSHA1} {
		if _, _, err := rValid.ResolveStoredEntrySource(canceledCtx, absent); !errors.Is(err, object.ErrInvalidLookupArgument) {
			t.Fatalf("ResolveStoredEntrySource(canceled, absent=%v) = %v, want ErrInvalidLookupArgument", absent, err)
		}
	}
	if _, _, err := rValid.ResolveStoredEntrySource(canceledCtx, bUnrep.ID()); !errors.Is(err, context.Canceled) {
		t.Fatalf("ResolveStoredEntrySource(canceled, valid) = %v, want context.Canceled", err)
	}
	var nilReader *replace.Reader
	if _, _, err := nilReader.ResolveStoredEntrySource(ctx, bOrig.ID()); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("nilReader.ResolveStoredEntrySource = %v, want ErrInvalidID", err)
	}
}

type unwrapObjectWrapper struct {
	object.Object
	inner object.Object
}

func (w unwrapObjectWrapper) UnwrapObject() object.Object { return w.inner }

type stubShallowAndOverrideDecorator struct {
	object.ReaderDecorator
	shallowIDs []object.ID
	overrides  map[object.ID][]object.ID
}

func (d *stubShallowAndOverrideDecorator) LookupActiveShallowBoundary(ctx context.Context) ([]object.ID, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return slices.Clone(d.shallowIDs), nil
}

type passiveShallowSourceStub struct {
	object.ReaderDecorator
	shallowIDs []object.ID
}

func (p *passiveShallowSourceStub) ShallowBoundary(ctx context.Context) ([]object.ID, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return slices.Clone(p.shallowIDs), nil
}

func (p *passiveShallowSourceStub) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return p.Base.Object(ctx, id)
}

func (d *stubShallowAndOverrideDecorator) LookupParentOverride(id object.ID) ([]object.ID, bool) {
	p, ok := d.overrides[id]
	return slices.Clone(p), ok
}

func (d *stubShallowAndOverrideDecorator) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return d.Base.Object(ctx, id)
}

func TestReplacementProvenanceUnwrapsDecoratorsAndShallowBoundaryOnRequestedID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cAncient := mustCommit(t, object.SHA1, "c-ancient")
	cParent := mustCommit(t, object.SHA1, "c-parent", cAncient)
	cAltParent := mustCommit(t, object.SHA1, "c-alt-parent")
	cOrig := mustCommit(t, object.SHA1, "c-orig", cAncient)
	cRep := mustCommit(t, object.SHA1, "c-rep-with-parent", cParent)

	base := newFakeSource(object.SHA1, cAncient, cParent, cAltParent, cOrig, cRep)
	mp, err := replace.NewMap(object.SHA1, replace.Entry{OriginalID: cOrig.ID(), TargetID: cRep.ID()})
	if err != nil {
		t.Fatal(err)
	}

	// 1. ReplacementProvenance unwraps outer object decorators exposing UnwrapObject().
	rPlain := replace.MustNewReader(base, mp)
	replacedObj, err := rPlain.Object(ctx, cOrig.ID())
	if err != nil {
		t.Fatal(err)
	}
	wrapped1 := unwrapObjectWrapper{Object: replacedObj, inner: replacedObj}
	wrapped2 := unwrapObjectWrapper{Object: wrapped1, inner: wrapped1}
	if reqID, selID, rep := replace.Provenance(wrapped2); !rep || reqID != cOrig.ID() || selID != cRep.ID() {
		t.Fatalf("ReplacementProvenance(wrapped2) = (%s, %s, %v), want (%s, %s, true)", reqID, selID, rep, cOrig.ID(), cRep.ID())
	}

	// Cyclic UnwrapObject terminates cleanly after bounded hops without infinite recursion.
	cyc := &unwrapObjectWrapper{Object: cAncient}
	cyc.inner = cyc
	if reqID, selID, rep := replace.Provenance(cyc); rep || reqID != cAncient.ID() || selID != cAncient.ID() {
		t.Fatalf("ReplacementProvenance(cyclic wrapper) = (%s, %s, %v), want (%s, %s, false)", reqID, selID, rep, cAncient.ID(), cAncient.ID())
	}

	// 2. Shallow boundary keyed by requestedID (cOrig) truncates replaced commit cRep's parents to empty!
	shallowDec := &stubShallowAndOverrideDecorator{
		ReaderDecorator: object.ReaderDecorator{Base: base},
		shallowIDs:      []object.ID{cOrig.ID()},
	}
	rOverShallow := replace.MustNewReader(shallowDec, mp)
	shallowCommitObj, err := rOverShallow.Object(ctx, cOrig.ID())
	if err != nil {
		t.Fatal(err)
	}
	parentsShallow, err := shallowCommitObj.(object.Commit).Parents(ctx)
	if err != nil || len(parentsShallow) != 0 {
		t.Fatalf("replaced shallow boundary commit Parents = (%v, %v), want empty", parentsShallow, err)
	}

	// 3. Parent override keyed by requestedID (cOrig) overrides replaced commit cRep's parents to [cAltParent] bound to rOverOverride!
	overrideDec := &stubShallowAndOverrideDecorator{
		ReaderDecorator: object.ReaderDecorator{Base: base},
		overrides:       map[object.ID][]object.ID{cOrig.ID(): {cAltParent.ID()}},
	}
	rOverOverride := replace.MustNewReader(overrideDec, mp)
	overrideCommitObj, err := rOverOverride.Object(ctx, cOrig.ID())
	if err != nil {
		t.Fatal(err)
	}
	parentsOverride, err := overrideCommitObj.(object.Commit).Parents(ctx)
	if err != nil || len(parentsOverride) != 1 || parentsOverride[0].ID() != cAltParent.ID() {
		t.Fatalf("replaced parent-override commit Parents = (%v, %v), want [%s]", parentsOverride, err, cAltParent.ID())
	}

	// 4. Passive ShallowSource (e.g. a store exposing ShallowBoundary without WithSource) MUST NOT falsely truncate replaced commits!
	passiveDec := &passiveShallowSourceStub{
		ReaderDecorator: object.ReaderDecorator{Base: base},
		shallowIDs:      []object.ID{cOrig.ID()},
	}
	rOverPassive := replace.MustNewReader(passiveDec, mp)
	passiveCommitObj, err := rOverPassive.Object(ctx, cOrig.ID())
	if err != nil {
		t.Fatal(err)
	}
	parentsPassive, err := passiveCommitObj.(object.Commit).Parents(ctx)
	if err != nil || len(parentsPassive) != 1 || parentsPassive[0].ID() != cParent.ID() {
		t.Fatalf("passive ShallowSource falsely truncated replaced commit Parents = (%v, %v), want [%s]", parentsPassive, err, cParent.ID())
	}
	if gotR := object.BoundReader(passiveCommitObj); gotR != rOverPassive {
		t.Fatalf("BoundReader(passiveCommitObj) = %v, want rOverPassive", gotR)
	}
	if gotPR := object.BoundReader(parentsPassive[0]); gotPR != rOverPassive {
		t.Fatalf("BoundReader(parentsPassive[0]) = %v, want rOverPassive", gotPR)
	}
	outerRebound := object.BindReader(passiveCommitObj, overrideDec)
	if gotRebound := object.BoundReader(outerRebound); gotRebound != overrideDec {
		t.Fatalf("BoundReader(rebound provenanceCommit) = %v, want overrideDec", gotRebound)
	}

	// 5. replace.Source reports active vs empty replacement mappings, and
	// ReplacementProvenance never panics on uncomparable value-struct Object wrappers.
	if !rOverPassive.HasActiveReplacements() {
		t.Fatal("expected HasActiveReplacements() == true on non-empty replace.Reader")
	}
	emptyR := replace.MustNewReader(base, nil)
	if emptyR.HasActiveReplacements() {
		t.Fatal("expected HasActiveReplacements() == false on empty replace.Reader")
	}

	uncompWrapped := uncomparableObjWrapper{
		Object: passiveCommitObj,
		inner:  passiveCommitObj,
		extra:  map[string]int{"x": 1},
	}
	uncompOuter := uncomparableObjWrapper{
		Object: uncompWrapped,
		inner:  uncompWrapped,
		extra:  map[string]int{"z": 3},
	}
	reqID, selID, wasRep := replace.Provenance(uncompOuter)
	if !wasRep || reqID != cOrig.ID() || selID != cRep.ID() {
		t.Fatalf("ReplacementProvenance(uncompOuter) = (%s, %s, %v), want (%s, %s, true)", reqID, selID, wasRep, cOrig.ID(), cRep.ID())
	}
	uncompPlain := uncomparableObjWrapper{
		Object: cParent,
		inner:  cParent,
		extra:  map[string]int{"y": 2},
	}
	pReq, pSel, pRep := replace.Provenance(uncompPlain)
	if pRep || pReq != cParent.ID() || pSel != cParent.ID() {
		t.Fatalf("ReplacementProvenance(uncompPlain) = (%s, %s, %v), want (%s, %s, false)", pReq, pSel, pRep, cParent.ID(), cParent.ID())
	}
}

type uncomparableObjWrapper struct {
	object.Object
	inner object.Object
	extra map[string]int
}

func (w uncomparableObjWrapper) UnwrapObject() object.Object { return w.inner }

type storedSizeMemReader struct {
	*fakeSource
	sizes map[object.ID]uint64
}

func (r *storedSizeMemReader) StoredSize(_ context.Context, id object.ID) (uint64, error) {
	sz, ok := r.sizes[id]
	if !ok {
		return 0, &object.MissingObjectError{ID: id}
	}
	return sz, nil
}

func TestReaderStoredSizeReplacementAndCapabilityInterception(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	bOrig := mustBlob(t, object.SHA1, "short")
	bRep := mustBlob(t, object.SHA1, "replacement payload much larger")
	tr := mustTree(t, object.SHA1, "f.txt", bOrig)
	plainBase := newFakeSource(object.SHA1, bOrig, bRep, tr)

	mp, err := replace.NewMap(object.SHA1,
		replace.Entry{OriginalID: bOrig.ID(), TargetID: bRep.ID()},
	)
	if err != nil {
		t.Fatal(err)
	}

	// Base without StoredSizeReader withholds UnwrapAs[StoredSizeReader] and returns ErrCapabilityUnavailable.
	rPlain := replace.MustNewReader(plainBase, mp)
	if _, ok := object.UnwrapAs[object.StoredSizeReader](rPlain); ok {
		t.Fatal("UnwrapAs[StoredSizeReader](rPlain) = true, want false when base lacks StoredSizeReader")
	}
	if _, err := object.StoredSize(ctx, rPlain, bOrig.ID()); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("StoredSize(rPlain) = %v, want ErrCapabilityUnavailable", err)
	}

	// Base with StoredSizeReader exposes intercepted StoredSizeReader returning replacement target size.
	szBase := &storedSizeMemReader{
		fakeSource: plainBase,
		sizes: map[object.ID]uint64{
			bOrig.ID(): 17,
			bRep.ID():  93,
			tr.ID():    42,
		},
	}
	rSized := replace.MustNewReader(szBase, mp)
	sr, ok := object.UnwrapAs[object.StoredSizeReader](rSized)
	if !ok {
		t.Fatal("expected UnwrapAs[StoredSizeReader](rSized) == true")
	}
	if got, err := object.StoredSize(ctx, rSized, bOrig.ID()); err != nil || got != 93 {
		t.Fatalf("StoredSize(replaced bOrig) = (%d, %v), want (93, nil)", got, err)
	}
	if got, err := sr.StoredSize(ctx, tr.ID()); err != nil || got != 42 {
		t.Fatalf("StoredSize(unreplaced tr) = (%d, %v), want (42, nil)", got, err)
	}

	// Type-mismatched replacement fails StoredSize with ErrTypeMismatch rather than leaking raw size.
	badMap, err := replace.NewMap(object.SHA1,
		replace.Entry{OriginalID: bOrig.ID(), TargetID: tr.ID()},
	)
	if err != nil {
		t.Fatal(err)
	}
	rBad := replace.MustNewReader(szBase, badMap)
	if _, err := object.StoredSize(ctx, rBad, bOrig.ID()); !errors.Is(err, replace.ErrTypeMismatch) {
		t.Fatalf("StoredSize(type-mismatched replacement) = %v, want ErrTypeMismatch", err)
	}
}

type (
	replaceTestGraphAccelIface interface {
		CommitterTime(ctx context.Context, id object.ID) (int64, bool, error)
		CommitGeneration(ctx context.Context, id object.ID) (uint64, bool, error)
	}
	replaceTestBitmapAccelIface interface {
		AccelerateObjectWalk() bool
	}
	replaceTestRawEntryIface interface {
		ReadStoredEntry(ctx context.Context, id object.ID) ([]byte, error)
	}
	replaceTestShallowReadIface interface {
		ShallowBoundary(ctx context.Context) ([]object.ID, error)
	}
	replaceTestShallowWriteIface interface {
		ShallowBoundary(ctx context.Context) ([]object.ID, error)
		ChangeShallow(ctx context.Context) error
	}
)

type fullCapBaseStore struct {
	*fakeSource
}

func (s *fullCapBaseStore) Persist(_ context.Context, _ ...object.Object) error { return nil }
func (s *fullCapBaseStore) Delete(_ context.Context, _ ...object.ID) error      { return nil }
func (s *fullCapBaseStore) CommitterTime(_ context.Context, _ object.ID) (int64, bool, error) {
	return 1234, true, nil
}
func (s *fullCapBaseStore) CommitGeneration(_ context.Context, _ object.ID) (uint64, bool, error) {
	return 7, true, nil
}
func (s *fullCapBaseStore) AccelerateObjectWalk() bool { return true }
func (s *fullCapBaseStore) ReadStoredEntry(_ context.Context, _ object.ID) ([]byte, error) {
	return nil, nil
}
func (s *fullCapBaseStore) ShallowBoundary(_ context.Context) ([]object.ID, error) { return nil, nil }
func (s *fullCapBaseStore) ChangeShallow(_ context.Context) error                  { return nil }

func TestReaderCapabilityRestrictionsGuardMutatingAndUnreplacedAccelerators(t *testing.T) {
	t.Parallel()

	bOrig := mustBlob(t, object.SHA1, "orig")
	bRep := mustBlob(t, object.SHA1, "rep")
	base := &fullCapBaseStore{fakeSource: newFakeSource(object.SHA1, bOrig, bRep)}

	emptyMap, err := replace.NewMap(object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	activeMap, err := replace.NewMap(object.SHA1, replace.Entry{OriginalID: bOrig.ID(), TargetID: bRep.ID()})
	if err != nil {
		t.Fatal(err)
	}

	rEmpty := replace.MustNewReader(base, emptyMap)
	rActive := replace.MustNewReader(base, activeMap)

	// Both empty and active replace.Reader instances must block concrete types and all mutating capabilities!
	for name, r := range map[string]*replace.Reader{"empty": rEmpty, "active": rActive} {
		if _, ok := object.UnwrapAs[*fullCapBaseStore](r); ok {
			t.Fatalf("%s: UnwrapAs[*fullCapBaseStore] must be blocked", name)
		}
		if _, ok := object.UnwrapAs[object.Store](r); ok {
			t.Fatalf("%s: UnwrapAs[object.Store] must be blocked on read-only replace.Reader", name)
		}
		if _, ok := object.UnwrapAs[object.Persister](r); ok {
			t.Fatalf("%s: UnwrapAs[object.Persister] must be blocked on read-only replace.Reader", name)
		}
		if _, ok := object.UnwrapAs[object.Deleter](r); ok {
			t.Fatalf("%s: UnwrapAs[object.Deleter] must be blocked on read-only replace.Reader", name)
		}
		if _, ok := object.UnwrapAs[replaceTestShallowWriteIface](r); ok {
			t.Fatalf("%s: UnwrapAs[ChangeShallow] must be blocked on read-only replace.Reader", name)
		}
		if _, ok := object.UnwrapAs[replaceTestShallowReadIface](r); !ok {
			t.Fatalf("%s: expected read-only ShallowBoundary capability to unwrap", name)
		}
	}

	// Empty replacement map allows read topology/raw-entry accelerators; active replacement map withholds them!
	if _, ok := object.UnwrapAs[replaceTestGraphAccelIface](rEmpty); !ok {
		t.Fatal("expected GraphAccelerator unwrap when replacement map is empty")
	}
	if _, ok := object.UnwrapAs[replaceTestBitmapAccelIface](rEmpty); !ok {
		t.Fatal("expected ObjectReachabilityAccelerator unwrap when replacement map is empty")
	}
	if _, ok := object.UnwrapAs[replaceTestRawEntryIface](rEmpty); !ok {
		t.Fatal("expected StoredEntrySource unwrap when replacement map is empty")
	}

	if _, ok := object.UnwrapAs[replaceTestGraphAccelIface](rActive); ok {
		t.Fatal("active replacements must withhold unreplaced GraphAccelerator")
	}
	if _, ok := object.UnwrapAs[replaceTestBitmapAccelIface](rActive); ok {
		t.Fatal("active replacements must withhold unreplaced ObjectReachabilityAccelerator")
	}
	if _, ok := object.UnwrapAs[replaceTestRawEntryIface](rActive); ok {
		t.Fatal("active replacements must withhold unreplaced StoredEntrySource")
	}
}
