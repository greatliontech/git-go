package shallow_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/shallow"
	"pgregory.net/rapid"
)

func TestAdmitShallowBoundaryInputsAndDecorators(t *testing.T) {
	ctx := context.Background()
	c1 := mustCommit(t, ctx, object.SHA1, "c1")
	c2 := mustCommit(t, ctx, object.SHA1, "c2", c1)
	c3 := mustCommit(t, ctx, object.SHA1, "c3", c2)
	c256 := mustCommit(t, ctx, object.SHA256, "c256")

	// Format mismatch takes precedence over absent ID and cancellation.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := shallow.AdmitBoundaryInputs(canceledCtx, object.SHA1, []object.ID{c256.ID()}, []object.ID{{}}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("AdmitShallowBoundaryInputs format mismatch = %v, want ErrFormatMismatch", err)
	}
	if err := shallow.AdmitBoundaryInputs(canceledCtx, object.SHA1, []object.ID{{}}, nil); !errors.Is(err, shallow.ErrInvalidChange) {
		t.Fatalf("AdmitShallowBoundaryInputs absent ID = %v, want ErrInvalidShallowChange", err)
	}
	if err := shallow.AdmitBoundaryInputs(canceledCtx, object.SHA1, []object.ID{c1.ID()}, []object.ID{c2.ID()}); !errors.Is(err, context.Canceled) {
		t.Fatalf("AdmitShallowBoundaryInputs cancel = %v, want context.Canceled", err)
	}

	base := &mapReader{
		format: object.SHA1,
		objects: map[object.ID]object.Object{
			c2.ID(): c2,
			c3.ID(): c3,
		},
	}

	// Without shallow boundary, walking from c3 fails on missing c1.
	if err := walkCommitsFrom(ctx, base, c3.ID(), nil); !errors.Is(err, object.ErrNotFound) {
		t.Fatalf("expected ErrNotFound without shallow boundary, got %v", err)
	}

	// WithSource truncates c2's parents dynamically and implements ShallowSource.
	src := &sliceShallowSource{boundary: []object.ID{c2.ID()}}
	wrapped := shallow.WithSource(base, src)
	if ss, ok := object.UnwrapAs[shallow.Source](wrapped); !ok {
		t.Fatalf("expected WithSource reader to implement ShallowSource")
	} else if gotBoundary, bErr := ss.ShallowBoundary(ctx); bErr != nil || !slices.Equal(gotBoundary, []object.ID{c2.ID()}) {
		t.Fatalf("wrapped.ShallowBoundary = (%v, %v), want [%s]", gotBoundary, bErr, c2.ID())
	}
	withBounds := shallow.WithBoundaries(base, []object.ID{c3.ID(), c2.ID()})
	if ss, ok := object.UnwrapAs[shallow.Source](withBounds); !ok {
		t.Fatalf("expected WithBoundaries reader to implement ShallowSource")
	} else if gotBoundary, bErr := ss.ShallowBoundary(ctx); bErr != nil || len(gotBoundary) != 2 {
		t.Fatalf("withBounds.ShallowBoundary = (%v, %v), want 2 sorted IDs", gotBoundary, bErr)
	}
	// WithParentOverrides over WithSource delegates ShallowSource discovery via object.UnwrapAs[ShallowSource].
	nestedOverrides := shallow.WithParentOverrides(wrapped, map[object.ID][]object.ID{c3.ID(): {c1.ID()}})
	if ss, ok := object.UnwrapAs[shallow.Source](nestedOverrides); !ok {
		t.Fatalf("expected WithParentOverrides over ShallowSource to unwrap ShallowSource")
	} else if gotBoundary, bErr := ss.ShallowBoundary(ctx); bErr != nil || !slices.Equal(gotBoundary, []object.ID{c2.ID()}) {
		t.Fatalf("nestedOverrides.ShallowBoundary = (%v, %v), want [%s]", gotBoundary, bErr, c2.ID())
	}
	var visited []object.ID
	if err := walkCommitsFrom(ctx, wrapped, c3.ID(), func(c object.Commit) error {
		visited = append(visited, c.ID())
		return nil
	}); err != nil {
		t.Fatalf("walkCommitsFrom with WithSource: %v", err)
	}
	if !slices.Equal(visited, []object.ID{c3.ID(), c2.ID()}) {
		t.Fatalf("visited = %v, want [%s %s]", visited, c3.ID(), c2.ID())
	}

	// Unshallow c2 and populate c1 in base; dynamic source sees new boundary without re-wrapping.
	base.objects[c1.ID()] = c1
	src.boundary = nil
	visited = nil
	if err := walkCommitsFrom(ctx, wrapped, c3.ID(), func(c object.Commit) error {
		visited = append(visited, c.ID())
		return nil
	}); err != nil {
		t.Fatalf("walkCommitsFrom after unshallow: %v", err)
	}
	if !slices.Equal(visited, []object.ID{c3.ID(), c2.ID(), c1.ID()}) {
		t.Fatalf("visited after unshallow = %v, want [%s %s %s]", visited, c3.ID(), c2.ID(), c1.ID())
	}

	// Verify ShallowBoundary(ctx) is evaluated lazily in Commit.Parents(ctx), not in Object(ctx, id),
	// and multi-hop Commit.Parents(ctx) / walk.WalkObjectGraph respects shallow boundaries.
	c2HandleObj, err := wrapped.Object(ctx, c2.ID())
	if err != nil {
		t.Fatalf("wrapped.Object(c2): %v", err)
	}
	c2Handle := c2HandleObj.(object.Commit)
	src.boundary = []object.ID{c2.ID()}
	if parents, err := c2Handle.Parents(ctx); err != nil || len(parents) != 0 {
		t.Fatalf("already-resolved c2Handle.Parents after boundary update = (%v, %v), want empty", parents, err)
	}
	src.boundary = nil
	if parents, err := c2Handle.Parents(ctx); err != nil || len(parents) != 1 || parents[0].ID() != c1.ID() {
		t.Fatalf("already-resolved c2Handle.Parents after unshallow = (%v, %v), want [%s]", parents, err, c1.ID())
	}

	// Non-parent Object(ctx, id) and Author(ctx) succeed even when ShallowBoundary returns an error.
	sentinelErr := errors.New("shallow source read failed")
	src.err = sentinelErr
	c3HandleObj, err := wrapped.Object(ctx, c3.ID())
	if err != nil {
		t.Fatalf("wrapped.Object(c3) failed when ShallowBoundary errors: %v", err)
	}
	c3Handle := c3HandleObj.(object.Commit)
	if _, err := c3Handle.Author(ctx); err != nil {
		t.Fatalf("c3Handle.Author failed when ShallowBoundary errors: %v", err)
	}
	if _, err := c3Handle.Parents(ctx); !errors.Is(err, sentinelErr) {
		t.Fatalf("c3Handle.Parents with failing ShallowBoundary = %v, want sentinelErr", err)
	}
	src.err = nil

	// Multi-hop Commit.Parents(ctx) and walk.WalkObjectGraph from c3 must stop at shallow c2.
	src.boundary = []object.ID{c2.ID()}
	p3, err := c3Handle.Parents(ctx)
	if err != nil || len(p3) != 1 || p3[0].ID() != c2.ID() {
		t.Fatalf("c3Handle.Parents = (%v, %v), want [%s]", p3, err, c2.ID())
	}
	p2FromC3, err := p3[0].Parents(ctx)
	if err != nil || len(p2FromC3) != 0 {
		t.Fatalf("multi-hop p3[0].Parents at shallow boundary c2 = (%v, %v), want empty", p2FromC3, err)
	}
	var graphCommits []object.ID
	if err := object.WalkUnpersisted(ctx, base, func(o object.Object) error {
		if o.Kind() == object.KindCommit {
			graphCommits = append(graphCommits, o.ID())
		}
		return nil
	}, c3Handle); err != nil {
		t.Fatalf("WalkUnpersisted(c3Handle): %v", err)
	}
	if !slices.Equal(graphCommits, []object.ID{c2.ID(), c3.ID()}) {
		t.Fatalf("WalkObjectGraph commits = %v, want [%s %s]", graphCommits, c2.ID(), c3.ID())
	}

	var nilFunc shallow.SourceFunc
	if ids, err := nilFunc.ShallowBoundary(ctx); err != nil || len(ids) != 0 {
		t.Fatalf("nil ShallowSourceFunc.ShallowBoundary = (%v, %v), want (nil, nil)", ids, err)
	}
	if _, err := nilFunc.ShallowBoundary(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("nil ShallowSourceFunc.ShallowBoundary(canceled) = %v, want context.Canceled", err)
	}
	fnSrc := shallow.SourceFunc(func(context.Context) ([]object.ID, error) {
		return []object.ID{c2.ID()}, nil
	})
	if ids, err := fnSrc.ShallowBoundary(ctx); err != nil || !slices.Equal(ids, []object.ID{c2.ID()}) {
		t.Fatalf("fnSrc.ShallowBoundary = (%v, %v), want [%s]", ids, err, c2.ID())
	}
	if _, err := fnSrc.ShallowBoundary(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("fnSrc.ShallowBoundary(canceled) = %v, want context.Canceled", err)
	}

	staticSrc := shallow.StaticSource(c3.ID(), c2.ID(), c3.ID())
	gotStatic, err := staticSrc.ShallowBoundary(ctx)
	if err != nil || !slices.Equal(gotStatic, object.NormalizeIDSet([]object.ID{c2.ID(), c3.ID()})) {
		t.Fatalf("StaticShallowSource = (%v, %v)", gotStatic, err)
	}
	gotStatic[0] = c1.ID()
	gotStaticAgain, err := staticSrc.ShallowBoundary(ctx)
	if err != nil || slices.Contains(gotStaticAgain, c1.ID()) {
		t.Fatalf("StaticShallowSource failed to return a defensive copy: (%v, %v)", gotStaticAgain, err)
	}

	// ActiveShallowSource distinguishes active reader-level parent truncation from passive ShallowSource.
	if ass, ok := wrapped.(shallow.ActiveSource); !ok {
		t.Fatal("WithSource must implement ActiveShallowSource")
	} else if activeBounds, err := ass.LookupActiveShallowBoundary(ctx); err != nil || !slices.Equal(activeBounds, []object.ID{c2.ID()}) {
		t.Fatalf("LookupActiveShallowBoundary = (%v, %v), want [%s]", activeBounds, err, c2.ID())
	}
	if _, ok := any(staticSrc).(shallow.ActiveSource); ok {
		t.Fatal("StaticShallowSource is passive and must not implement ActiveShallowSource")
	}
	if _, ok := shallow.WithParentOverrides(base, map[object.ID][]object.ID{c2.ID(): nil}).(shallow.ActiveSource); ok {
		t.Fatal("WithParentOverrides must not implement ActiveShallowSource")
	}

	// ResolveBoundary preflight: nil ctx panics, pre-cancelled ctx returns ctx.Err(),
	// invalid format returns InvalidIDError, typed-nil ShallowSourceFunc is ignored,
	// wrong-format IDs beat unset/null IDs, and explicit + multi-tier UnwrapStore + CapabilityInterceptor union cleanly.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("ResolveBoundary(nil ctx) must panic")
			}
		}()
		_, _ = shallow.ResolveBoundary(nil, object.SHA1, nil, nil)
	}()
	if _, err := shallow.ResolveBoundary(canceledCtx, object.SHA1, nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("ResolveBoundary(canceledCtx, nil, nil) = %v, want context.Canceled", err)
	}
	if _, err := shallow.ResolveBoundary(ctx, object.Format(99), nil, nil); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("ResolveBoundary(invalid format) = %v, want ErrInvalidID", err)
	}
	if empty, err := shallow.ResolveBoundary(ctx, object.SHA1, nilFunc, nil); err != nil || len(empty) != 0 {
		t.Fatalf("ResolveBoundary(nil ShallowSourceFunc) = (%v, %v), want (nil, nil)", empty, err)
	}
	badFmtAndNull := shallow.SourceFunc(func(context.Context) ([]object.ID, error) {
		return []object.ID{{}, c256.ID()}, nil
	})
	if _, err := shallow.ResolveBoundary(ctx, object.SHA1, badFmtAndNull, nil); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("ResolveBoundary(unset + wrong-format) = %v, want ErrFormatMismatch ahead of unset", err)
	}
	onlyUnset := shallow.SourceFunc(func(context.Context) ([]object.ID, error) {
		return []object.ID{{}}, nil
	})
	if _, err := shallow.ResolveBoundary(ctx, object.SHA1, onlyUnset, nil); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("ResolveBoundary(unset) = %v, want ErrInvalidLookupArgument", err)
	}

	primaryShallow := shallow.WithBoundaries(base, []object.ID{c2.ID()})
	compReader := &compositeUnwrapReader{
		primary: primaryShallow,
		members: []object.Reader{primaryShallow, base},
	}
	interceptedComp := &interceptShallowReader{
		ReaderDecorator: object.ReaderDecorator{Base: compReader},
		caps:            []any{shallow.StaticSource(c1.ID()), nilFunc},
	}
	unioned, err := shallow.ResolveBoundary(ctx, object.SHA1, shallow.StaticSource(c3.ID()), interceptedComp)
	wantUnion := object.NormalizeIDSet([]object.ID{c1.ID(), c2.ID(), c3.ID()})
	if err != nil || !slices.Equal(unioned, wantUnion) {
		t.Fatalf("ResolveBoundary(explicit + interceptor + composite) = (%v, %v), want %v", unioned, err, wantUnion)
	}
}

func TestShallowAndGraftsRapidProperties(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")
		count := rapid.IntRange(0, 8).Draw(rt, "count")
		ids := make([]object.ID, 0, count)
		for range count {
			raw := make([]byte, format.RawSize())
			raw[0] = rapid.ByteRange(1, 4).Draw(rt, "b0")
			raw[len(raw)-1] = rapid.ByteRange(0, 3).Draw(rt, "bLast")
			id, err := object.IDFromRawBytes(format, raw)
			if err != nil {
				rt.Fatalf("IDFromRawBytes: %v", err)
			}
			ids = append(ids, id)
		}

		encoded, err := shallow.FormatFile(format, ids)
		if err != nil {
			rt.Fatalf("FormatShallowFile: %v", err)
		}
		parsed, err := shallow.ParseFile(format, encoded, "shallow")
		if err != nil {
			rt.Fatalf("ParseShallowFile: %v", err)
		}
		want := object.NormalizeIDSet(ids)
		if !slices.Equal(parsed, want) {
			rt.Fatalf("ParseShallowFile = %v, want %v", parsed, want)
		}
		reencoded, err := shallow.FormatFile(format, parsed)
		if err != nil || !bytes.Equal(encoded, reencoded) {
			rt.Fatalf("FormatShallowFile idempotence failed: %v", err)
		}

		// Also verify FormatGraftsFile <-> ParseGraftsFile round-trip.
		if len(want) > 0 {
			overrides := make(map[object.ID][]object.ID, len(want))
			for idx, cid := range want {
				if idx == 0 {
					overrides[cid] = nil
				} else {
					overrides[cid] = want[:idx]
				}
			}
			graftBytes, err := shallow.FormatGraftsFile(format, overrides)
			if err != nil {
				rt.Fatalf("FormatGraftsFile: %v", err)
			}
			gotOverrides, err := shallow.ParseGraftsFile(format, graftBytes)
			if err != nil {
				rt.Fatalf("ParseGraftsFile: err=%v", err)
			}
			for cid, wantParents := range overrides {
				gotParents, ok := gotOverrides[cid]
				if !ok || !slices.Equal(gotParents, wantParents) {
					rt.Fatalf("graft override[%s] = (%v, %v), want %v", cid, gotParents, ok, wantParents)
				}
			}
		}
	})
}

type guardedShallowReader struct {
	object.Reader
	guarded []object.GuardedCapability
	mask    object.CapabilityRestriction
}

func (r guardedShallowReader) UnwrapStore() object.Reader { return r.Reader }
func (r guardedShallowReader) GuardedInterceptedCapabilities() []object.GuardedCapability {
	return r.guarded
}
func (r guardedShallowReader) CapabilityRestrictions() object.CapabilityRestriction {
	return r.mask
}

func TestResolveBoundaryHonorsGuardedInterceptorAndRestrictAll(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	c1 := mustCommit(t, ctx, object.SHA1, "c1")
	bID := c1.ID()
	plain := &mapReader{format: object.SHA1, objects: map[object.ID]object.Object{bID: c1}}
	withB := shallow.WithBoundaries(plain, []object.ID{bID})

	// GuardedCapabilityInterceptor exposes shallow.Source when not RestrictAll.
	gVisible := guardedShallowReader{
		Reader: plain,
		guarded: []object.GuardedCapability{
			{Value: withB, Restrictions: object.RestrictConcrete | object.RestrictAccelerators},
		},
	}
	got, err := shallow.ResolveBoundary(ctx, object.SHA1, nil, gVisible)
	if err != nil || !slices.Equal(got, []object.ID{bID}) {
		t.Fatalf("ResolveBoundary(GuardedCapabilityInterceptor) = (%v, %v), want [%s]", got, err, bID)
	}

	// RestrictAll stops both guarded candidate and underlying UnwrapStore traversal.
	gBlocked := guardedShallowReader{
		Reader: withB,
		guarded: []object.GuardedCapability{
			{Value: withB, Restrictions: object.RestrictAll},
		},
		mask: object.RestrictAll,
	}
	gotBlocked, err := shallow.ResolveBoundary(ctx, object.SHA1, nil, gBlocked)
	if err != nil || len(gotBlocked) != 0 {
		t.Fatalf("ResolveBoundary(RestrictAll) = (%v, %v), want empty nil", gotBlocked, err)
	}
}
