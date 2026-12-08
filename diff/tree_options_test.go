package diff_test

import (
	"errors"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestDefaultAndValidateOptions(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-options-first",
		"REQ-tree-compare-depth",
	)

	def := diff.DefaultTreeWalkOptions()
	if def.Shape != diff.ShapeFilesOnly || def.MaxDepth.IsSet() {
		t.Fatalf("DefaultTreeWalkOptions() = %+v, want Shape=ShapeFilesOnly MaxDepth unset", def)
	}
	if err := diff.ValidateTreeWalkOptions(def); err != nil {
		t.Fatalf("ValidateOptions(DefaultOptions()) = %v, want nil", err)
	}

	// Plain zero-value TreeWalkOptions{} has unset (unbounded) MaxDepth and succeeds even with a wildcard selector.
	wildSel := &anchorSelector{prefixes: []string{"*.go"}, hasWildcard: true}
	wrappedWild := wrappingSelector{inner: wildSel}
	if err := diff.ValidateTreeWalkOptions(diff.TreeWalkOptions{}); err != nil {
		t.Fatalf("ValidateOptions(zero) = %v, want nil", err)
	}
	if err := diff.ValidateTreeWalkOptions(diff.TreeWalkOptions{Selector: wrappedWild}); err != nil {
		t.Fatalf("ValidateOptions(zero MaxDepth + wildcard) = %v, want nil", err)
	}

	// Invalid Shape fails with ErrInvalidComparisonOptions.
	badShape := diff.DefaultTreeWalkOptions()
	badShape.Shape = diff.Shape(77)
	err := diff.ValidateTreeWalkOptions(badShape)
	if !errors.Is(err, diff.ErrInvalidComparisonOptions) {
		t.Fatalf("ValidateOptions(badShape) = %v, want ErrInvalidComparisonOptions", err)
	}
	var invErr *diff.InvalidComparisonOptionsError
	if !errors.As(err, &invErr) || invErr.Option != "Shape" {
		t.Fatalf("expected InvalidComparisonOptionsError(Option=Shape), got %+v", invErr)
	}

	// Negative explicit MaxDepth fails with ErrInvalidComparisonOptions.
	if err := diff.ValidateTreeWalkOptions(diff.TreeWalkOptions{
		Shape:    diff.ShapeFilesOnly,
		MaxDepth: opt.Of(-1),
	}); !errors.Is(err, diff.ErrInvalidComparisonOptions) {
		t.Fatalf("ValidateOptions(MaxDepth=-1) = %v, want ErrInvalidComparisonOptions", err)
	}

	// Wildcard DepthAnchorProvider (direct or wrapped via SelectorUnwrapper) fails
	// when MaxDepth >= 0, and succeeds when MaxDepth is unset.
	if err := diff.ValidateTreeWalkOptions(diff.TreeWalkOptions{
		Shape:    diff.ShapeFilesOnly,
		Selector: wrappedWild,
		MaxDepth: opt.Of(0),
	}); !errors.Is(err, diff.ErrInvalidComparisonOptions) {
		t.Fatalf("ValidateOptions(MaxDepth=0 + wildcard) = %v, want ErrInvalidComparisonOptions", err)
	}

	literalSel := &anchorSelector{prefixes: []string{"pkg/sub"}, hasWildcard: false}
	if err := diff.ValidateTreeWalkOptions(diff.TreeWalkOptions{
		Shape:    diff.ShapeFilesOnly,
		Selector: wrappingSelector{inner: literalSel},
		MaxDepth: opt.Of(2),
	}); err != nil {
		t.Fatalf("ValidateOptions(MaxDepth=2 + literal) = %v, want nil", err)
	}
}

func TestValidateOptionsProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-options-first",
		"REQ-tree-compare-depth",
	)

	rapid.Check(t, func(rt *rapid.T) {
		shapeRaw := rapid.Uint8Range(0, 6).Draw(rt, "shape")
		hasMaxDepth := rapid.Bool().Draw(rt, "hasMaxDepth")
		maxDepthRaw := rapid.IntRange(-5, 5).Draw(rt, "maxDepth")
		hasWild := rapid.Bool().Draw(rt, "hasWild")
		wrap := rapid.Bool().Draw(rt, "wrap")

		var sel diff.Selector = &anchorSelector{hasWildcard: hasWild}
		if wrap {
			sel = wrappingSelector{inner: sel}
		}
		var maxDepth opt.Val[int]
		if hasMaxDepth {
			maxDepth = opt.Of(maxDepthRaw)
		}
		opts := diff.TreeWalkOptions{
			Shape:    diff.Shape(shapeRaw),
			Selector: sel,
			MaxDepth: maxDepth,
		}
		err := diff.ValidateTreeWalkOptions(opts)
		wantInvalid := !opts.Shape.Valid() || (hasMaxDepth && (maxDepthRaw < 0 || hasWild))
		if wantInvalid {
			if !errors.Is(err, diff.ErrInvalidComparisonOptions) {
				rt.Fatalf("ValidateOptions(%+v) = %v, want ErrInvalidComparisonOptions", opts, err)
			}
		} else if err != nil {
			rt.Fatalf("ValidateOptions(%+v) = %v, want nil", opts, err)
		}
	})
}
