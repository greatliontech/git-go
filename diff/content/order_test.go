package content_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestOrderfileAndPatternRanker(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-order-stage",
		"REQ-tree-compare-order-values",
	)

	id := computeObjectID(object.SHA1, object.KindBlob, []byte("1"))
	diffs := []diff.TreeDifference{
		{
			Path:   "c.txt",
			Old:    diff.Side{Present: true, Path: "c.txt", Mode: object.ModeRegular, ID: id},
			Status: diff.StatusDeleted,
		},
		{
			Path:   "docs/sub/guide.md",
			New:    diff.Side{Present: true, Path: "docs/sub/guide.md", Mode: object.ModeRegular, ID: id},
			Status: diff.StatusAdded,
		},
		{
			Path:   "pkg/a.go",
			Old:    diff.Side{Present: true, Path: "old_c.txt", Mode: object.ModeRegular, ID: id},
			New:    diff.Side{Present: true, Path: "pkg/a.go", Mode: object.ModeRegular, ID: id},
			Status: diff.StatusRenamed,
		},
		{
			Path:   "b.go",
			New:    diff.Side{Present: true, Path: "b.go", Mode: object.ModeRegular, ID: id},
			Status: diff.StatusAdded,
		},
	}

	orderfile := []byte("# comment\n\ndocs\n*.go\n")
	if _, err := content.OrderByOrderfile(diffs, orderfile, nil); !errors.Is(err, diff.ErrCapabilityUnavailable) {
		t.Fatalf("expected ErrCapabilityUnavailable for active orderfile without GlobCompiler, got %v", err)
	}
	nilMatcherCompiler := pattern.GlobCompilerFunc(func(string, pattern.GlobOptions) (pattern.Matcher, error) {
		return nil, nil
	})
	if _, err := content.OrderfileRanker(orderfile, nilMatcherCompiler); !errors.Is(err, diff.ErrCapabilityUnavailable) {
		t.Fatalf("expected ErrCapabilityUnavailable when GlobCompiler returns nil matcher, got %v", err)
	}
	if commentOnlyRanker, err := content.OrderfileRanker([]byte("# comment only\n\n"), nil); err != nil || commentOnlyRanker == nil {
		t.Fatalf("expected comment-only orderfile to succeed with nil GlobCompiler, got (%v, %v)", commentOnlyRanker, err)
	}

	// Wildmatch without Pathname matches '*.go' across '/' ("pkg/a.go") and 'docs' against ancestor "docs".
	ordered, err := content.OrderByOrderfile(diffs, orderfile, wildmatch.Compiler())
	if err != nil {
		t.Fatalf("OrderByOrderfile: %v", err)
	}
	want := []string{"docs/sub/guide.md", "pkg/a.go", "b.go", "c.txt"}
	for i, w := range want {
		if ordered[i].Path != w {
			t.Fatalf("ordered[%d].Path = %q, want %q", i, ordered[i].Path, w)
		}
	}

	rawPatterns := []pattern.Matcher{
		nil,
		pattern.Func(func(p string) bool { return p == "docs" }),
		pattern.Func(func(p string) bool { return strings.HasSuffix(p, ".go") }),
	}
	patRanker := content.PatternRanker(rawPatterns)
	rawPatterns[1] = nil
	patOrdered := content.OrderByRanker(diffs, patRanker)
	for i, w := range want {
		if patOrdered[i].Path != w {
			t.Fatalf("patOrdered[%d].Path = %q, want %q", i, patOrdered[i].Path, w)
		}
	}
}

func TestRapidOrderByRankerStability(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-tree-compare-order-values")

	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.IntRange(0, 12).Draw(rt, "n")
		id := computeObjectID(object.SHA1, object.KindBlob, []byte("x"))
		diffs := make([]diff.TreeDifference, n)
		ranks := make(map[string]int, n)
		for i := 0; i < n; i++ {
			p := rapid.StringMatching(`p[0-9]{1,3}`).Draw(rt, "path") + "_" + string(rune('a'+i))
			r := rapid.IntRange(-2, 4).Draw(rt, "rank")
			ranks[p] = r
			diffs[i] = diff.TreeDifference{
				Path:   p,
				New:    diff.Side{Present: true, Path: p, Mode: object.ModeRegular, ID: id},
				Status: diff.StatusAdded,
			}
		}

		ordered := content.OrderByRanker(diffs, content.RankerFunc(func(d diff.TreeDifference) int {
			return ranks[d.Path]
		}))
		if len(ordered) != n {
			rt.Fatalf("len(ordered) = %d, want %d", len(ordered), n)
		}
		origPos := make(map[string]int, n)
		for i, d := range diffs {
			origPos[d.Path] = i
		}
		for i := 1; i < len(ordered); i++ {
			rPrev := ranks[ordered[i-1].Path]
			rCur := ranks[ordered[i].Path]
			if rPrev > rCur {
				rt.Fatalf("out-of-order ranks: %d > %d", rPrev, rCur)
			}
			if rPrev == rCur && origPos[ordered[i-1].Path] >= origPos[ordered[i].Path] {
				rt.Fatalf("equal ranks did not preserve input order: %s before %s", ordered[i-1].Path, ordered[i].Path)
			}
		}
	})
}
