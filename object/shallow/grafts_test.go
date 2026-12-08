package shallow_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/shallow"
)

func TestShallowAndGraftsCodecs(t *testing.T) {
	ctx := context.Background()
	c1 := mustCommit(t, ctx, object.SHA1, "c1")
	c2 := mustCommit(t, ctx, object.SHA1, "c2", c1)

	encoded, err := shallow.FormatFile(object.SHA1, []object.ID{c2.ID(), c1.ID(), c2.ID()})
	if err != nil {
		t.Fatalf("FormatShallowFile: %v", err)
	}
	parsed, err := shallow.ParseFile(object.SHA1, encoded, "shallow")
	if err != nil {
		t.Fatalf("ParseShallowFile: %v", err)
	}
	if len(parsed) != 2 {
		t.Fatalf("got %d shallow IDs, want 2", len(parsed))
	}

	if _, err := shallow.ParseFile(object.SHA1, []byte("invalid\n"), "shallow"); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt on invalid shallow file, got %v", err)
	}

	graftBytes, err := shallow.FormatGraftsFile(object.SHA1, map[object.ID][]object.ID{
		c2.ID(): {c1.ID()},
		c1.ID(): nil,
	})
	if err != nil {
		t.Fatalf("FormatGraftsFile: %v", err)
	}
	graftInput := append([]byte("# comment\n\nmalformed-line\n"), graftBytes...)
	graftInput = append(graftInput, []byte(c2.ID().String()+"\n")...)
	overrides, err := shallow.ParseGraftsFile(object.SHA1, graftInput)
	if err != nil {
		t.Fatalf("ParseGraftsFile: %v", err)
	}
	if got := overrides[c2.ID()]; !slices.Equal(got, []object.ID{c1.ID()}) {
		t.Fatalf("c2 override = %v, want [%s]", got, c1.ID())
	}
	if got, ok := overrides[c1.ID()]; !ok || len(got) != 0 {
		t.Fatalf("c1 override = %v (ok=%v), want empty slice", got, ok)
	}
}

func TestWithParentOverridesAndWalkCommits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c1 := mustCommit(t, ctx, object.SHA1, "c1")
	c2 := mustCommit(t, ctx, object.SHA1, "c2", c1)
	c3 := mustCommit(t, ctx, object.SHA1, "c3", c2)

	plainBase := &mapReader{
		format: object.SHA1,
		objects: map[object.ID]object.Object{
			c1.ID(): c1,
			c2.ID(): c2,
			c3.ID(): c3,
		},
	}

	// Regression: WithParentOverrides over a plain Reader must NOT implement or unwrap ShallowSource!
	graftedOnly := shallow.WithParentOverrides(plainBase, map[object.ID][]object.ID{
		c3.ID(): {c1.ID()},
	})
	if _, ok := graftedOnly.(shallow.Source); ok {
		t.Fatal("WithParentOverrides(plainBase) directly implements ShallowSource, want false")
	}
	if _, ok := object.UnwrapAs[shallow.Source](graftedOnly); ok {
		t.Fatal("UnwrapAs[ShallowSource](WithParentOverrides(plainBase)) = true, want false")
	}

	var visited []object.ID
	if err := walkCommitsFrom(ctx, graftedOnly, c3.ID(), func(c object.Commit) error {
		visited = append(visited, c.ID())
		return nil
	}); err != nil {
		t.Fatalf("walkCommitsFrom(graftedOnly): %v", err)
	}
	if !slices.Equal(visited, []object.ID{c3.ID(), c1.ID()}) {
		t.Fatalf("visited = %v, want [%s %s]", visited, c3.ID(), c1.ID())
	}

	// Verify ParentOverrideSource, HasParentOverrides, LookupParentOverride, and BoundReader()!
	poSource, ok := graftedOnly.(shallow.ParentOverrideSource)
	if !ok {
		t.Fatal("expected WithParentOverrides to implement shallow.ParentOverrideSource")
	}
	if !poSource.HasParentOverrides() {
		t.Fatal("HasParentOverrides() = false on non-empty overrides, want true")
	}
	emptyOverrides := shallow.WithParentOverrides(plainBase, nil)
	if emptySrc, ok := emptyOverrides.(shallow.ParentOverrideSource); !ok || emptySrc.HasParentOverrides() {
		t.Fatalf("empty WithParentOverrides HasParentOverrides = (%v, %v), want (true, false)", ok, emptySrc != nil && emptySrc.HasParentOverrides())
	}
	shallowOnly := shallow.WithBoundaries(plainBase, []object.ID{c2.ID()})
	if shOv, ok := shallowOnly.(shallow.ParentOverrideSource); ok && shOv.HasParentOverrides() {
		t.Fatal("WithBoundaries reported HasParentOverrides() = true, want false")
	}
	if gotOv, found := poSource.LookupParentOverride(c3.ID()); !found || !slices.Equal(gotOv, []object.ID{c1.ID()}) {
		t.Fatalf("LookupParentOverride(c3) = (%v, %v), want ([%s], true)", gotOv, found, c1.ID())
	}
	if _, found := poSource.LookupParentOverride(c2.ID()); found {
		t.Fatal("LookupParentOverride(c2) = true, want false")
	}
	c3Obj, err := graftedOnly.Object(ctx, c3.ID())
	if err != nil {
		t.Fatal(err)
	}
	if gotR := object.BoundReader(c3Obj); gotR != graftedOnly {
		t.Fatalf("BoundReader(c3Obj) = %v, want graftedOnly", gotR)
	}
	c3Parents, err := c3Obj.(object.Commit).Parents(ctx)
	if err != nil || len(c3Parents) != 1 {
		t.Fatalf("c3Obj.Parents = (%v, %v), want 1 parent", c3Parents, err)
	}
	if gotPR := object.BoundReader(c3Parents[0]); gotPR != graftedOnly {
		t.Fatalf("BoundReader(c3Parents[0]) = %v, want graftedOnly", gotPR)
	}
	if unw, ok := c3Obj.(interface{ UnwrapObject() object.Object }); !ok || unw.UnwrapObject() == nil || unw.UnwrapObject().ID() != c3.ID() {
		t.Fatalf("overriddenCommit %T did not expose UnwrapObject()", c3Obj)
	}

	// HasParentOverride honors outer WithParentOverrides vs outer WithBoundaries stacking.
	outerGraft := shallow.WithParentOverrides(
		shallow.WithBoundaries(plainBase, []object.ID{c3.ID()}),
		map[object.ID][]object.ID{c3.ID(): {c1.ID()}},
	)
	if got, err := shallow.HasParentOverride(ctx, outerGraft, c3.ID()); err != nil || !got {
		t.Fatalf("HasParentOverride(outerGraft, c3) = (%v, %v), want (true, nil)", got, err)
	}
	outerShallow := shallow.WithBoundaries(
		shallow.WithParentOverrides(plainBase, map[object.ID][]object.ID{c3.ID(): {c1.ID()}}),
		[]object.ID{c3.ID()},
	)
	if got, err := shallow.HasParentOverride(ctx, outerShallow, c3.ID()); err != nil || got {
		t.Fatalf("HasParentOverride(outerShallow, c3) = (%v, %v), want (false, nil)", got, err)
	}
}

func FuzzShallowAndGraftsParse(f *testing.F) {
	f.Add([]byte("1111111111111111111111111111111111111111\n"), false)
	f.Add([]byte("# comment\n1111111111111111111111111111111111111111 2222222222222222222222222222222222222222\n"), false)
	f.Add([]byte("1111111111111111111111111111111111111111111111111111111111111111\n"), true)

	f.Fuzz(func(_ *testing.T, data []byte, sha256 bool) {
		if len(data) > 1<<16 {
			return
		}
		format := object.SHA1
		if sha256 {
			format = object.SHA256
		}
		if ids, err := shallow.ParseFile(format, data, "shallow"); err == nil && len(ids) > 0 {
			_, _ = shallow.FormatFile(format, ids)
		}
		_, _ = shallow.ParseGraftsFile(format, data)
	})
}
