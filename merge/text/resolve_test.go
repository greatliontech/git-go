package text_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestReadyMadeResolversInnerBehaviorAndUnionNewline(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-content-favor",
		"REQ-merge-content-inner-favor",
		"REQ-merge-content-resolver",
		"REQ-merge-content-resolver-scope",
		"REQ-merge-content-ready-resolvers",
		"REQ-merge-content-union-newline",
		"REQ-merge-content-inner-resolvers",
	)

	ctx := context.Background()

	var nilRes text.ResolverFunc
	if _, err := nilRes.ResolveRegion(ctx, text.ResolveRequest{Path: "a.txt"}); !errors.Is(err, text.ErrInvalidMergeOptions) {
		t.Fatalf("nil ResolverFunc err = %v, want ErrInvalidMergeOptions", err)
	}
	if _, err := text.FavorResolver(text.Favor(99)).ResolveRegion(ctx, text.ResolveRequest{Path: "a.txt"}); !errors.Is(err, text.ErrInvalidMergeOptions) {
		t.Fatalf("invalid FavorResolver err = %v, want ErrInvalidMergeOptions", err)
	}

	reqBase := text.ResolveRequest{
		Path:        "conflict.txt",
		RegionIndex: 0,
		Region: text.Region{
			Kind:   text.RegionConflict,
			Base:   lines.Range{Start: 0, Count: 1},
			Ours:   lines.Range{Start: 0, Count: 1},
			Theirs: lines.Range{Start: 0, Count: 1},
		},
		BaseLines:   rawLines("base\n"),
		OursLines:   rawLines("ours\n"),
		TheirsLines: rawLines("theirs\n"),
	}

	// FavorNone declines.
	rNone, err := text.FavorResolver(text.FavorNone).ResolveRegion(ctx, reqBase)
	if err != nil || rNone.Settled {
		t.Fatalf("FavorNone = (%+v, %v), want declined", rNone, err)
	}

	// OursResolver / TheirsResolver settle in outer merges...
	rOurs, err := text.OursResolver().ResolveRegion(ctx, reqBase)
	if err != nil || !rOurs.Settled || joinLines(rOurs.Lines) != "ours\n" || rOurs.Favor != text.FavorOurs {
		t.Fatalf("OursResolver outer = (%+v, %v)", rOurs, err)
	}
	rTheirs, err := text.TheirsResolver().ResolveRegion(ctx, reqBase)
	if err != nil || !rTheirs.Settled || joinLines(rTheirs.Lines) != "theirs\n" || rTheirs.Favor != text.FavorTheirs {
		t.Fatalf("TheirsResolver outer = (%+v, %v)", rTheirs, err)
	}

	// ...and decline in inner merges!
	innerReq := reqBase
	innerReq.Inner = true
	innerReq.Depth = 1
	if r, err := text.OursResolver().ResolveRegion(ctx, innerReq); err != nil || r.Settled {
		t.Fatalf("OursResolver inner = (%+v, %v), want declined", r, err)
	}
	if r, err := text.TheirsResolver().ResolveRegion(ctx, innerReq); err != nil || r.Settled {
		t.Fatalf("TheirsResolver inner = (%+v, %v), want declined", r, err)
	}

	// UnionResolver settles in BOTH outer and inner merges.
	rUnionInner, err := text.UnionResolver().ResolveRegion(ctx, innerReq)
	if err != nil || !rUnionInner.Settled || joinLines(rUnionInner.Lines) != "ours\ntheirs\n" {
		t.Fatalf("UnionResolver inner = (%+v, %v)", rUnionInner, err)
	}

	// Union newline rules:
	// 1. Incomplete ours last line terminated with CRLF when all 3 files establish CRLF, while theirs keeps missing final LF.
	crlfUnionReq := text.ResolveRequest{
		Path:        "crlf.txt",
		RegionIndex: 0,
		Region: text.Region{
			Kind:   text.RegionConflict,
			Base:   lines.Range{Start: 1, Count: 1},
			Ours:   lines.Range{Start: 1, Count: 1},
			Theirs: lines.Range{Start: 1, Count: 1},
		},
		BaseLines:   rawLines("hdr\r\n", "base"),
		OursLines:   rawLines("hdr\r\n", "ours_no_lf"),
		TheirsLines: rawLines("hdr\r\n", "theirs_no_lf"),
	}
	rCRLF, err := text.UnionResolver().ResolveRegion(ctx, crlfUnionReq)
	if err != nil || !rCRLF.Settled || joinLines(rCRLF.Lines) != "ours_no_lf\r\ntheirs_no_lf" {
		t.Fatalf("Union CRLF incomplete = (%q, %v)", joinLines(rCRLF.Lines), err)
	}

	// 2. Empty ours portion adds no separator newline before theirs!
	emptyOursReq := text.ResolveRequest{
		Path:        "empty_ours.txt",
		RegionIndex: 0,
		Region: text.Region{
			Kind:   text.RegionConflict,
			Base:   lines.Range{Start: 0, Count: 1},
			Ours:   lines.Range{Start: 0, Count: 0},
			Theirs: lines.Range{Start: 0, Count: 1},
		},
		BaseLines:   rawLines("base\n"),
		OursLines:   nil,
		TheirsLines: rawLines("theirs_no_lf"),
	}
	rEmptyOurs, err := text.UnionResolver().ResolveRegion(ctx, emptyOursReq)
	if err != nil || !rEmptyOurs.Settled || joinLines(rEmptyOurs.Lines) != "theirs_no_lf" {
		t.Fatalf("Union empty ours = (%q, %v)", joinLines(rEmptyOurs.Lines), err)
	}

	// 3. Caller-supplied resolver replaces FavorResolver (no extra favor settlement before or after).
	customOpts := text.DefaultOptions()
	customOpts.Favor = text.FavorOurs // Must NOT override custom resolver when custom resolver declines!
	customOpts.Resolver = text.ResolverFunc(func(_ context.Context, _ text.ResolveRequest) (text.Resolution, error) {
		return text.Resolution{Settled: false}, nil
	})
	mRes, err := text.Merge(ctx, customOpts, text.Request{
		Base:   []byte("base\n"),
		Ours:   []byte("ours\n"),
		Theirs: []byte("theirs\n"),
		Path:   "custom_decline.txt",
	})
	if err != nil {
		t.Fatalf("Merge with custom declining resolver failed: %v", err)
	}
	if mRes.Clean || mRes.ConflictCount != 1 {
		t.Fatalf("expected conflict when custom resolver declines despite FavorOurs, got clean=%v count=%d", mRes.Clean, mRes.ConflictCount)
	}

	// 4. Direct toolbox calls with out-of-bounds Region fail with ErrInvalidSeamAnswer instead of panicking.
	oobReq := text.ResolveRequest{
		Path:   "oob.txt",
		Region: text.Region{Kind: text.RegionConflict, Ours: lines.Range{Start: 0, Count: 5}},
	}
	if _, err := text.OursResolver().ResolveRegion(ctx, oobReq); !errors.Is(err, text.ErrInvalidSeamAnswer) {
		t.Fatalf("OursResolver OOB err = %v, want ErrInvalidSeamAnswer", err)
	}
	if _, err := text.UnionResolver().ResolveRegion(ctx, oobReq); !errors.Is(err, text.ErrInvalidSeamAnswer) {
		t.Fatalf("UnionResolver OOB err = %v, want ErrInvalidSeamAnswer", err)
	}
}
