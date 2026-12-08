package repack_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/repack"
	"pgregory.net/rapid"
)

func TestDeleteObjectsPrecedenceRefusalsRollbackAndPackRewrite(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 3, 11, 12, 0, 0, 0, time.UTC)

	// 1. Nil context or nil host panics as misuse.
	host := newMemPackHost(object.SHA1, now)
	assertPanics := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Fatalf("%s: expected panic", name)
			}
		}()
		fn()
	}
	var nilCtx context.Context
	assertPanics("nil-ctx", func() {
		_ = repack.DeleteObjects(nilCtx, host)
	})
	assertPanics("nil-host", func() {
		_ = repack.DeleteObjects(ctx, nil)
	})

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	// 2. Opening precedence: FormatMismatch -> InvalidLookupArgument -> Precious -> Cancelled -> empty no-op.
	sha256Blob, err := object.NewBlob(ctx, object.SHA256, object.NewBytesContent([]byte("wrong-format")))
	if err != nil {
		t.Fatal(err)
	}
	precHost := newMemPackHost(object.SHA1, now)
	precHost.precious = true
	if err := repack.DeleteObjects(cancelledCtx, precHost, sha256Blob.ID(), object.ID{}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("wrong-format ID precedence err = %v, want ErrFormatMismatch", err)
	}
	if err := repack.DeleteObjects(cancelledCtx, precHost, object.ID{}); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("unset ID precedence err = %v, want ErrInvalidLookupArgument", err)
	}
	validBlob := mustBlob("valid-target")
	if err := repack.DeleteObjects(cancelledCtx, precHost, validBlob.ID()); !errors.Is(err, gc.ErrRemovalRefused) {
		t.Fatalf("precious store precedence err = %v, want ErrRemovalRefused", err)
	}
	if err := repack.DeleteObjects(cancelledCtx, host, validBlob.ID()); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled context err = %v, want context.Canceled", err)
	}
	if err := repack.DeleteObjects(ctx, host); err != nil {
		t.Fatalf("empty ids DeleteObjects = %v, want nil", err)
	}
	// Deleting an absent ID is a clean no-op without bumping RoundGen.
	if err := repack.DeleteObjects(ctx, host, validBlob.ID()); err != nil || host.RoundGen() != 0 {
		t.Fatalf("absent id DeleteObjects = %v (gen=%d), want nil (gen=0)", err, host.RoundGen())
	}

	// 3. Refusal when target is in an alternate store leaves local loose copy intact.
	altHost := newMemPackHost(object.SHA1, now)
	altBlob := mustBlob("alt-held")
	altHost.putLoose(altBlob, now.Add(-time.Hour))
	localWithAlt := newMemPackHost(object.SHA1, now)
	localWithAlt.alternates = []object.Reader{altHost.Reader()}
	localWithAlt.putLoose(altBlob, now.Add(-time.Hour))
	if err := repack.DeleteObjects(ctx, localWithAlt, altBlob.ID()); !errors.Is(err, gc.ErrRemovalRefused) {
		t.Fatalf("alternate-held DeleteObjects = %v, want ErrRemovalRefused", err)
	}
	if _, ok := localWithAlt.looseObjs[altBlob.ID()]; !ok {
		t.Fatal("local loose copy must remain intact when refused by alternate")
	}

	// 4. Refusal when target is in a .keep pack or actively pinned pack leaves loose copy intact.
	keepHost := newMemPackHost(object.SHA1, now)
	keepBlob := mustBlob("keep-protected")
	keepHost.putLoose(keepBlob, now.Add(-time.Hour))
	keepHost.addPack([]object.Object{keepBlob}, now.Add(-time.Hour), repack.PackPublishSpec{Keep: true})
	if err := repack.DeleteObjects(ctx, keepHost, keepBlob.ID()); !errors.Is(err, gc.ErrRemovalRefused) {
		t.Fatalf(".keep pack DeleteObjects = %v, want ErrRemovalRefused", err)
	}
	if _, ok := keepHost.looseObjs[keepBlob.ID()]; !ok {
		t.Fatal("loose copy must remain intact when refused by .keep pack")
	}

	pinHost := newMemPackHost(object.SHA1, now)
	pinBlob := mustBlob("pin-protected")
	pinHost.putLoose(pinBlob, now.Add(-time.Hour))
	hpPin := pinHost.addPack([]object.Object{pinBlob}, now.Add(-time.Hour), repack.PackPublishSpec{})
	pinHost.pinnedStems[hpPin.Name] = true
	if err := repack.DeleteObjects(ctx, pinHost, pinBlob.ID()); !errors.Is(err, gc.ErrRemovalRefused) {
		t.Fatalf("pinned pack DeleteObjects = %v, want ErrRemovalRefused", err)
	}
	if _, ok := pinHost.looseObjs[pinBlob.ID()]; !ok {
		t.Fatal("loose copy must remain intact when refused by active pin")
	}

	// 5. Pre-switch rollback: if retiring pack becomes pinned while replacement pack is published
	// before switched=true, newlyPublished pack is rolled back via RetirePack and loose/pack state is preserved.
	rbHost := newMemPackHost(object.SHA1, now)
	bDrop := mustBlob("rb-drop")
	bSurvive := mustBlob("rb-survive")
	rbHost.putLoose(bDrop, now.Add(-time.Hour))
	hpOrig := rbHost.addPack([]object.Object{bDrop, bSurvive}, now.Add(-time.Hour), repack.PackPublishSpec{})
	rbHost.onWritePublish = func(_ repack.HostPack) {
		rbHost.pinnedStems[hpOrig.Name] = true
	}
	if err := repack.DeleteObjects(ctx, rbHost, bDrop.ID()); !errors.Is(err, gc.ErrRemovalRefused) {
		t.Fatalf("late-pin DeleteObjects = %v, want ErrRemovalRefused", err)
	}
	if len(rbHost.Packs()) != 1 || rbHost.Packs()[0].Name != hpOrig.Name {
		t.Fatalf("expected newlyPublished pack rolled back leaving only %s, got %+v", hpOrig.Name, rbHost.Packs())
	}
	if _, ok := rbHost.looseObjs[bDrop.ID()]; !ok || rbHost.RoundGen() != 0 {
		t.Fatalf("expected loose copy and RoundGen=0 preserved on rollback, got loose=%v gen=%d", ok, rbHost.RoundGen())
	}

	// 6. Full deletion across cruft ordinary pack + promisor pack + loose copy + active MIDX + InfoPacksSyncer.
	fullHost := newMemPackHost(object.SHA1, now)
	bOrdDrop := mustBlob("full-ord-drop")
	bOrdKeep := mustBlob("full-ord-keep")
	bPromDrop := mustBlob("full-prom-drop")
	bPromKeep := mustBlob("full-prom-keep")
	ordAge := time.Unix(1700050000, 0).UTC()
	promAge := time.Unix(1700060000, 0).UTC()
	fullHost.putLoose(bOrdDrop, ordAge)
	fullHost.addPack([]object.Object{bOrdDrop, bOrdKeep}, ordAge, repack.PackPublishSpec{
		CruftMtimes: map[object.ID]uint32{
			bOrdDrop.ID(): uint32(ordAge.Unix()),
			bOrdKeep.ID(): uint32(ordAge.Unix()),
		},
	})
	refDrop := promisor.Ref{ID: bPromDrop.ID(), RefName: "refs/heads/dropped"}
	refKeep := promisor.Ref{ID: bPromKeep.ID(), RefName: "refs/heads/kept"}
	fullHost.addPack([]object.Object{bPromDrop, bPromKeep}, promAge, repack.PackPublishSpec{
		Promisor:     true,
		PromisorRefs: []promisor.Ref{refDrop, refKeep},
	})
	if _, err := fullHost.midx.WriteLocked(ctx, repack.MIDXWriteSpec{}); err != nil {
		t.Fatalf("WriteLocked setup: %v", err)
	}

	if err := repack.DeleteObjects(ctx, fullHost, bOrdDrop.ID(), bPromDrop.ID(), bOrdDrop.ID()); err != nil {
		t.Fatalf("DeleteObjects full: %v", err)
	}
	for _, dropped := range []object.ID{bOrdDrop.ID(), bPromDrop.ID()} {
		if _, err := fullHost.Reader().Object(ctx, dropped); !errors.Is(err, object.ErrNotFound) {
			t.Fatalf("dropped object %s lookup = %v, want ErrNotFound", dropped, err)
		}
	}
	for _, kept := range []object.ID{bOrdKeep.ID(), bPromKeep.ID()} {
		if _, err := fullHost.Reader().Object(ctx, kept); err != nil {
			t.Fatalf("kept object %s missing after DeleteObjects: %v", kept, err)
		}
	}
	if fullHost.midx.retireCalls != 1 || fullHost.midx.single != nil {
		t.Fatalf("expected active MIDX retired once, got retireCalls=%d single=%+v", fullHost.midx.retireCalls, fullHost.midx.single)
	}
	if fullHost.syncPriorDurableCalls != 1 || fullHost.syncInfoPacksCalls != 1 {
		t.Fatalf("expected SyncPriorDurable=1 and SyncInfoPacks=1, got %d and %d", fullHost.syncPriorDurableCalls, fullHost.syncInfoPacksCalls)
	}
	for _, pf := range fullHost.Packs() {
		if pf.Promisor {
			if !slices.Equal(pf.PromisorRefs, []promisor.Ref{refKeep}) {
				t.Fatalf("surviving promisor pack refs = %v, want [%v]", pf.PromisorRefs, refKeep)
			}
		} else {
			if !pf.Cruft || len(pf.Mtimes) != 1 || pf.Mtimes[0] != uint32(ordAge.Unix()) {
				t.Fatalf("surviving ordinary pack cruft=%v mtimes=%v, want [1700050000]", pf.Cruft, pf.Mtimes)
			}
		}
	}
}

func TestDeleteObjectsProperty(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 3, 11, 15, 0, 0, 0, time.UTC)

	rapid.Check(t, func(rt *rapid.T) {
		host := newMemPackHost(object.SHA1, now)
		nObjs := rapid.IntRange(2, 6).Draw(rt, "nObjs")
		blobs := make([]object.Blob, nObjs)
		inLoose := make([]bool, nObjs)
		inPack := make([]bool, nObjs)
		dropMask := make([]bool, nObjs)

		var pack1Objs, pack2Objs []object.Object
		var dropIDs []object.ID
		for i := range nObjs {
			b := mustBlob(fmt.Sprintf("del-prop-%d", i))
			blobs[i] = b
			inLoose[i] = rapid.Bool().Draw(rt, fmt.Sprintf("loose-%d", i))
			inPack[i] = rapid.Bool().Draw(rt, fmt.Sprintf("pack-%d", i))
			if !inLoose[i] && !inPack[i] {
				inPack[i] = true
			}
			dropMask[i] = rapid.Bool().Draw(rt, fmt.Sprintf("drop-%d", i))
			if dropMask[i] {
				dropIDs = append(dropIDs, b.ID())
			}
			if inLoose[i] {
				host.putLoose(b, now.Add(-time.Duration(i+1)*time.Minute))
			}
			if inPack[i] {
				if i%2 == 0 {
					pack1Objs = append(pack1Objs, b)
				} else {
					pack2Objs = append(pack2Objs, b)
				}
			}
		}
		keep1 := rapid.Bool().Draw(rt, "keep1")
		pin2 := rapid.Bool().Draw(rt, "pin2")
		var expectRefuse bool
		if len(pack1Objs) > 0 {
			host.addPack(pack1Objs, now.Add(-2*time.Hour), repack.PackPublishSpec{Keep: keep1})
			if keep1 {
				for _, o := range pack1Objs {
					if slices.Contains(dropIDs, o.ID()) {
						expectRefuse = true
					}
				}
			}
		}
		if len(pack2Objs) > 0 {
			hp2 := host.addPack(pack2Objs, now.Add(-time.Hour), repack.PackPublishSpec{Promisor: true})
			if pin2 {
				host.pinnedStems[hp2.Name] = true
				for _, o := range pack2Objs {
					if slices.Contains(dropIDs, o.ID()) {
						expectRefuse = true
					}
				}
			}
		}

		err := repack.DeleteObjects(ctx, host, dropIDs...)
		if expectRefuse {
			if !errors.Is(err, gc.ErrRemovalRefused) {
				rt.Fatalf("expected ErrRemovalRefused, got %v", err)
			}
			for _, b := range blobs {
				if _, rErr := host.Reader().Object(ctx, b.ID()); rErr != nil {
					rt.Fatalf("object %s lost after refused DeleteObjects: %v", b.ID(), rErr)
				}
			}
			return
		}
		if err != nil {
			rt.Fatalf("DeleteObjects failed: %v", err)
		}
		for i, b := range blobs {
			_, rErr := host.Reader().Object(ctx, b.ID())
			if dropMask[i] && !errors.Is(rErr, object.ErrNotFound) {
				rt.Fatalf("dropped blob %d lookup = %v, want ErrNotFound", i, rErr)
			}
			if !dropMask[i] && rErr != nil {
				rt.Fatalf("surviving blob %d lookup = %v, want nil", i, rErr)
			}
		}
	})
}
