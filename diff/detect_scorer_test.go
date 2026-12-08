package diff_test

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestBasenameMinimumAndEmptyBlobID(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-empty-sources",
		"REQ-tree-compare-basename-minimum",
	)

	// Verify exact integer arithmetic: F=29, T=6000 -> 6000 + (29*54000)/100 = 21660
	// (REQ-tree-compare-basename-minimum).
	if got := diff.BasenameMinimum(6000, 29); got != 21660 {
		t.Fatalf("BasenameMinimum(6000, 29) = %d, want 21660", got)
	}
	if got := diff.BasenameMinimum(30000, 50); got != 45000 {
		t.Fatalf("BasenameMinimum(30000, 50) = %d, want 45000", got)
	}
	// Plain scalar 0 means literal 0 (-M0%), whereas negative values clamp to DefaultSimilarityMinimum.
	if got := diff.BasenameMinimum(0, 50); got != 30000 {
		t.Fatalf("BasenameMinimum(0, 50) = %d, want 30000", got)
	}
	if got := diff.BasenameMinimum(0, 0); got != 0 {
		t.Fatalf("BasenameMinimum(0, 0) = %d, want 0", got)
	}
	if got := diff.BasenameMinimum(30000, 0); got != 30000 {
		t.Fatalf("BasenameMinimum(30000, 0) = %d, want 30000", got)
	}
	if got := diff.BasenameMinimum(-1, 50); got != 45000 {
		t.Fatalf("BasenameMinimum(-1, 50) = %d, want 45000", got)
	}

	emptySHA1 := computeObjectID(object.SHA1, object.KindBlob, nil)
	nonEmptySHA1 := computeObjectID(object.SHA1, object.KindBlob, []byte("x"))
	if !diff.IsEmptyBlobID(emptySHA1) {
		t.Fatalf("expected IsEmptyBlobID(%s) = true", emptySHA1)
	}
	if diff.IsEmptyBlobID(nonEmptySHA1) {
		t.Fatalf("expected IsEmptyBlobID(%s) = false", nonEmptySHA1)
	}
}

func TestGitScorerSizeFirstCachingBinaryAndErrors(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-rename-detect-content",
		"REQ-tree-compare-similarity-types",
		"REQ-tree-compare-score-binary",
		"REQ-tree-compare-attribute-failure",
		"REQ-tree-compare-size-first",
		"REQ-tree-compare-content-scope",
	)
	ctx := context.Background()

	scorer := diff.NewGitScorer(diff.GitScorerOptions{})
	sr, ok := scorer.(diff.SchemeReporter)
	if !ok || sr.Scheme() != diff.SchemeGit60000 {
		t.Fatalf("expected SchemeReporter reporting %q, got ok=%v", diff.SchemeGit60000, ok)
	}

	// Non-regular/executable modes return 0 without requiring Content.
	eSym, bSym := makeBlobEntry("sym", object.ModeSymlink, []byte("target"))
	eReg, bReg := makeBlobEntry("reg", object.ModeRegular, []byte("target"))
	scSym, err := scorer.Score(ctx, diff.ScoreRequest{
		Source:       diff.Side{Present: true, Path: "sym", Mode: object.ModeSymlink, ID: eSym.TargetID(), Entry: eSym},
		Destination:  diff.Side{Present: true, Path: "reg", Mode: object.ModeRegular, ID: eReg.TargetID(), Entry: eReg},
		MinimumScore: 0,
	})
	if err != nil || scSym.Value != 0 || bSym.sizeCalls.Load() != 0 || bReg.sizeCalls.Load() != 0 {
		t.Fatalf("expected symlink score 0 without reads, got sc=%+v err=%v", scSym, err)
	}

	// Missing Content capability on regular files fails with ErrCapabilityUnavailable.
	_, err = scorer.Score(ctx, diff.ScoreRequest{
		Source:       diff.Side{Present: true, Path: "a.txt", Mode: object.ModeRegular, ID: eReg.TargetID(), Entry: eReg},
		Destination:  diff.Side{Present: true, Path: "b.txt", Mode: object.ModeRegular, ID: eReg.TargetID(), Entry: eReg},
		MinimumScore: 30000,
	})
	if !errors.Is(err, diff.ErrCapabilityUnavailable) {
		t.Fatalf("expected ErrCapabilityUnavailable when Content is nil, got %v", err)
	}

	// Size-first check and inadmissible short-circuit without opening streams.
	var order []string
	var mu sync.Mutex
	eBig, bBig := makeBlobEntry("big.txt", object.ModeRegular, bytes.Repeat([]byte("line\n"), 40))   // 200 bytes
	eTiny, bTiny := makeBlobEntry("tiny.txt", object.ModeRegular, bytes.Repeat([]byte("line\n"), 5)) // 25 bytes
	bBig.label = "big"
	bBig.sizeOrder = &order
	bBig.orderMu = &mu
	bTiny.label = "tiny"
	bTiny.sizeOrder = &order
	bTiny.orderMu = &mu

	srcSide := diff.Side{Present: true, Path: "big.txt", Mode: object.ModeRegular, ID: eBig.TargetID(), Entry: eBig}
	tinySide := diff.Side{Present: true, Path: "tiny.txt", Mode: object.ModeRegular, ID: eTiny.TargetID(), Entry: eTiny}
	scInadm, err := scorer.Score(ctx, diff.ScoreRequest{
		Source:       srcSide,
		Destination:  tinySide,
		MinimumScore: 30000,
		Content:      diff.EntryContentSource(),
	})
	if err != nil || scInadm.Value != 0 || bBig.openCalls.Load() != 0 || bTiny.openCalls.Load() != 0 {
		t.Fatalf("expected inadmissible pair to return 0 without opening streams, got sc=%+v err=%v open=(%d,%d)",
			scInadm, err, bBig.openCalls.Load(), bTiny.openCalls.Load())
	}
	if len(order) != 2 || order[0] != "size:big" || order[1] != "size:tiny" {
		t.Fatalf("expected size calls before any open, got %v", order)
	}

	// Admissible pair opens each blob once and caches spectrum across subsequent calls.
	eBig2, bBig2 := makeBlobEntry("big2.txt", object.ModeRegular, append(bytes.Repeat([]byte("line\n"), 38), []byte("tail!\n\n\n\n\n")...))
	dstSide := diff.Side{Present: true, Path: "big2.txt", Mode: object.ModeRegular, ID: eBig2.TargetID(), Entry: eBig2}
	sc1, err := scorer.Score(ctx, diff.ScoreRequest{
		Source:       srcSide,
		Destination:  dstSide,
		MinimumScore: 30000,
		Content:      diff.EntryContentSource(),
	})
	if err != nil || sc1.Value <= 30000 {
		t.Fatalf("expected admissible pair score > 30000, got sc=%+v err=%v", sc1, err)
	}
	sc2, err := scorer.Score(ctx, diff.ScoreRequest{
		Source:       srcSide,
		Destination:  dstSide,
		MinimumScore: 30000,
		Content:      diff.EntryContentSource(),
	})
	if err != nil || sc2 != sc1 || bBig.openCalls.Load() != 1 || bBig2.openCalls.Load() != 1 {
		t.Fatalf("expected cached spectrum with 1 open per side, got sc2=%+v open=(%d,%d)",
			sc2, bBig.openCalls.Load(), bBig2.openCalls.Load())
	}

	// BinaryResolver error propagates without fallback.
	boom := errors.New("resolver failed")
	errScorer := diff.NewGitScorer(diff.GitScorerOptions{
		Binary: diff.BinaryResolverFunc(func(_ context.Context, _ string) (diff.BinaryMode, error) {
			return diff.BinaryAuto, boom
		}),
	})
	_, err = errScorer.Score(ctx, diff.ScoreRequest{
		Source:       srcSide,
		Destination:  dstSide,
		MinimumScore: 0,
		Content:      diff.EntryContentSource(),
	})
	if !errors.Is(err, boom) {
		t.Fatalf("expected BinaryResolver error %v, got %v", boom, err)
	}

	// Custom BinaryClassifier overrides automatic NUL scanning when Binary is nil or BinaryAuto,
	// while explicit BinaryText / BinaryBinary from Binary takes precedence.
	var lfBuf, crlfBuf bytes.Buffer
	for i := range 20 {
		lfBuf.WriteString("unique line ")
		lfBuf.WriteByte(byte('A' + i))
		lfBuf.WriteByte('\n')
		crlfBuf.WriteString("unique line ")
		crlfBuf.WriteByte(byte('A' + i))
		crlfBuf.WriteString("\r\n")
	}
	eLF, _ := makeBlobEntry("lf.txt", object.ModeRegular, lfBuf.Bytes())
	eCRLF, _ := makeBlobEntry("crlf.txt", object.ModeRegular, crlfBuf.Bytes())
	sLF := diff.Side{Present: true, Path: "lf.txt", Mode: object.ModeRegular, ID: eLF.TargetID(), Entry: eLF}
	sCRLF := diff.Side{Present: true, Path: "crlf.txt", Mode: object.ModeRegular, ID: eCRLF.TargetID(), Entry: eCRLF}

	// Default automatic text classification strips '\r' before '\n', yielding high similarity.
	defTextScorer := diff.NewGitScorer(diff.GitScorerOptions{})
	scText, err := defTextScorer.Score(ctx, diff.ScoreRequest{
		Source:       sLF,
		Destination:  sCRLF,
		MinimumScore: 0,
		Content:      diff.EntryContentSource(),
	})
	if err != nil || scText.Value <= 50000 {
		t.Fatalf("expected high LF/CRLF score under default text classification, got (%+v, %v)", scText, err)
	}

	// Custom BinaryClassifier returning true treats ASCII CRLF as binary on both Source and Destination so '\r' is hashed and similarity drops to 0.
	for _, pair := range [][2]diff.Side{{sLF, sCRLF}, {sCRLF, sLF}} {
		customBinScorer := diff.NewGitScorer(diff.GitScorerOptions{
			BinaryClassifier: diff.BinaryClassifierFunc(func(_ context.Context, _ uint64, _ []byte) (bool, error) {
				return true, nil
			}),
		})
		scCustomBin, err := customBinScorer.Score(ctx, diff.ScoreRequest{
			Source:       pair[0],
			Destination:  pair[1],
			MinimumScore: 0,
			Content:      diff.EntryContentSource(),
		})
		if err != nil || scCustomBin.Value != 0 {
			t.Fatalf("expected score 0 when BinaryClassifier forces binary on %s vs %s, got (%+v, %v)",
				pair[0].Path, pair[1].Path, scCustomBin, err)
		}
	}

	// Explicit BinaryText from BinaryResolver overrides BinaryClassifier returning true.
	overrideTextScorer := diff.NewGitScorer(diff.GitScorerOptions{
		Binary: diff.BinaryResolverFunc(func(_ context.Context, _ string) (diff.BinaryMode, error) {
			return diff.BinaryText, nil
		}),
		BinaryClassifier: diff.BinaryClassifierFunc(func(_ context.Context, _ uint64, _ []byte) (bool, error) {
			return true, errors.New("classifier must not be called when BinaryResolver returns BinaryText")
		}),
	})
	scOverride, err := overrideTextScorer.Score(ctx, diff.ScoreRequest{
		Source:       sLF,
		Destination:  sCRLF,
		MinimumScore: 0,
		Content:      diff.EntryContentSource(),
	})
	if err != nil || scOverride != scText {
		t.Fatalf("expected BinaryText to override BinaryClassifier, got (%+v, %v), want %+v", scOverride, err, scText)
	}
}

func TestGitScorerProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-score-value",
		"REQ-tree-compare-content-scope",
	)
	rapid.Check(t, func(rt *rapid.T) {
		a := rapid.SliceOfN(rapid.Byte(), 1, 256).Draw(rt, "a")
		b := rapid.SliceOfN(rapid.Byte(), 1, 256).Draw(rt, "b")
		eA, _ := makeBlobEntry("a.bin", object.ModeRegular, a)
		eB, _ := makeBlobEntry("b.bin", object.ModeRegular, b)

		scorer := diff.NewGitScorer(diff.GitScorerOptions{
			Binary: diff.BinaryResolverFunc(func(_ context.Context, _ string) (diff.BinaryMode, error) {
				return diff.BinaryBinary, nil
			}),
		})
		sA := diff.Side{Present: true, Path: "a.bin", Mode: object.ModeRegular, ID: eA.TargetID(), Entry: eA}
		sB := diff.Side{Present: true, Path: "b.bin", Mode: object.ModeRegular, ID: eB.TargetID(), Entry: eB}

		scAB, err := scorer.Score(context.Background(), diff.ScoreRequest{
			Source:       sA,
			Destination:  sB,
			MinimumScore: 0,
			Content:      diff.EntryContentSource(),
		})
		if err != nil {
			rt.Fatalf("Score(A, B) failed: %v", err)
		}
		if scAB.Value < 0 || scAB.Value > diff.MaxGitScore || scAB.Scheme != diff.SchemeGit60000 {
			rt.Fatalf("out-of-range score: %+v", scAB)
		}
		scAA, err := scorer.Score(context.Background(), diff.ScoreRequest{
			Source:       sA,
			Destination:  sA,
			MinimumScore: 0,
			Content:      diff.EntryContentSource(),
		})
		if err != nil || scAA.Value != diff.MaxGitScore {
			rt.Fatalf("Score(A, A) = %+v (err=%v), want %d", scAA, err, diff.MaxGitScore)
		}

		// Verify BinaryResolver vs BinaryClassifier precedence matches ComputeSpectrum(data, effectiveBin).
		resKind := rapid.IntRange(0, 3).Draw(rt, "resKind") // 0:nil, 1:Auto, 2:Text, 3:Binary
		var resolver diff.BinaryResolver
		if resKind > 0 {
			m := []diff.BinaryMode{diff.BinaryAuto, diff.BinaryText, diff.BinaryBinary}[resKind-1]
			resolver = diff.BinaryResolverFunc(func(_ context.Context, _ string) (diff.BinaryMode, error) {
				return m, nil
			})
		}
		customBin := rapid.Bool().Draw(rt, "customBin")
		customScorer := diff.NewGitScorer(diff.GitScorerOptions{
			Binary: resolver,
			BinaryClassifier: diff.BinaryClassifierFunc(func(_ context.Context, _ uint64, _ []byte) (bool, error) {
				return customBin, nil
			}),
		})
		gotCustom, err := customScorer.Score(context.Background(), diff.ScoreRequest{
			Source:       sA,
			Destination:  sB,
			MinimumScore: 0,
			Content:      diff.EntryContentSource(),
		})
		if err != nil {
			rt.Fatalf("customScorer.Score failed: %v", err)
		}
		effBin := customBin
		if resKind == 2 {
			effBin = false
		} else if resKind == 3 {
			effBin = true
		}
		copied, _ := diff.CompareSpectrums(diff.ComputeSpectrum(a, effBin), diff.ComputeSpectrum(b, effBin))
		wantVal := diff.ScoreValue(copied, uint64(len(a)), uint64(len(b)))
		if gotCustom.Value != wantVal {
			rt.Fatalf("customScorer.Score = %d, want %d (resKind=%d customBin=%v)", gotCustom.Value, wantVal, resKind, customBin)
		}
	})
}

func TestGitScorerConcurrentSharedUse(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	sharedScorer := diff.NewGitScorer(diff.GitScorerOptions{})
	var sides []diff.Side
	for i := range 6 {
		payload := bytes.Repeat([]byte{byte('a' + i), '\n'}, 64)
		ent, _ := makeBlobEntry("f.txt", object.ModeRegular, payload)
		sides = append(sides, diff.Side{
			Present: true,
			Path:    "f.txt",
			Mode:    object.ModeRegular,
			ID:      ent.TargetID(),
			Entry:   ent,
		})
	}

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for step := range 24 {
				src := sides[(worker+step)%len(sides)]
				dst := sides[(worker+step+1)%len(sides)]
				sc, err := sharedScorer.Score(ctx, diff.ScoreRequest{
					Source:       src,
					Destination:  dst,
					MinimumScore: 0,
					Content:      diff.EntryContentSource(),
				})
				if err != nil {
					t.Errorf("concurrent Score failed: %v", err)
					return
				}
				if sc.Value < 0 || sc.Value > diff.MaxGitScore {
					t.Errorf("out-of-range concurrent Score: %+v", sc)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestGitScorerDoesNotCacheAbsentIDs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	scorer := diff.NewGitScorer(diff.GitScorerOptions{})

	// 1. Same-path Source and Destination with unset IDs and completely
	// different content must NOT collide on (path, zeroID, mode).
	eSrc, _ := makeBlobEntry("a.txt", object.ModeRegular, []byte("alpha\nbeta\ngamma\n"))
	eDst, _ := makeBlobEntry("a.txt", object.ModeRegular, []byte("xxxx\nyyyy\nzzzz\n"))
	srcNoID := diff.Side{Present: true, Path: "a.txt", Mode: object.ModeRegular, Entry: eSrc}
	dstNoID := diff.Side{Present: true, Path: "a.txt", Mode: object.ModeRegular, Entry: eDst}

	sc, err := scorer.Score(ctx, diff.ScoreRequest{
		Source:       srcNoID,
		Destination:  dstNoID,
		MinimumScore: 0,
		Content:      diff.EntryContentSource(),
	})
	if err != nil {
		t.Fatalf("Score same-path unset IDs failed: %v", err)
	}
	if sc.Value != 0 {
		t.Fatalf("expected 0 similarity for disjoint same-path unset-ID sides, got %+v", sc)
	}

	// 2. Reusing the same scorer across calls with changing FuncContentSource
	// payloads on null/unset IDs must re-read rather than serving stale cache.
	currentDst := []byte("alpha\nbeta\ngamma\n")
	dynSource := diff.FuncContentSource{
		SizeFunc: func(_ context.Context, s diff.Side) (uint64, error) {
			if s.Path == "src.txt" {
				return uint64(len("alpha\nbeta\ngamma\n")), nil
			}
			return uint64(len(currentDst)), nil
		},
		ReadFunc: func(_ context.Context, s diff.Side) ([]byte, error) {
			if s.Path == "src.txt" {
				return []byte("alpha\nbeta\ngamma\n"), nil
			}
			return bytes.Clone(currentDst), nil
		},
	}
	nullID, _ := object.SHA1.NullID()
	sDynSrc := diff.Side{Present: true, Path: "src.txt", Mode: object.ModeRegular, ID: nullID}
	sDynDst := diff.Side{Present: true, Path: "dst.txt", Mode: object.ModeRegular, ID: nullID}

	scFirst, err := scorer.Score(ctx, diff.ScoreRequest{
		Source:       sDynSrc,
		Destination:  sDynDst,
		MinimumScore: 0,
		Content:      dynSource,
	})
	if err != nil || scFirst.Value != diff.MaxGitScore {
		t.Fatalf("first dynamic Score = %+v, %v; want %d", scFirst, err, diff.MaxGitScore)
	}

	currentDst = []byte("completely\nunrelated\ntext\n")
	scSecond, err := scorer.Score(ctx, diff.ScoreRequest{
		Source:       sDynSrc,
		Destination:  sDynDst,
		MinimumScore: 0,
		Content:      dynSource,
	})
	if err != nil || scSecond.Value != 0 {
		t.Fatalf("second dynamic Score = %+v, %v; want 0 (stale cache hit?)", scSecond, err)
	}

	// DefaultGitScorerOptions and SideDirection(ctx) disambiguation on same-path NullID sides.
	if defSO := diff.DefaultGitScorerOptions(); defSO.Binary != nil || defSO.BinaryClassifier != nil {
		t.Fatalf("DefaultGitScorerOptions() = %+v", defSO)
	}
	sameNull := diff.Side{Present: true, Path: "same.txt", Mode: object.ModeRegular, ID: nullID}
	scDir, err := scorer.Score(ctx, diff.ScoreRequest{
		Source:       sameNull,
		Destination:  sameNull,
		MinimumScore: 0,
		Content: diff.FuncContentSource{
			SizeFunc: func(sCtx context.Context, _ diff.Side) (uint64, error) {
				if isNew, ok := diff.SideDirection(sCtx); ok && isNew {
					return 26, nil
				}
				return 18, nil
			},
			ReadFunc: func(sCtx context.Context, _ diff.Side) ([]byte, error) {
				if isNew, ok := diff.SideDirection(sCtx); ok && isNew {
					return []byte("completely\nunrelated\ntext\n"), nil
				}
				return []byte("alpha\nbeta\ngamma\n"), nil
			},
		},
	})
	if err != nil || scDir.Value != 0 {
		t.Fatalf("same-path NullID Score via SideDirection = (%+v, %v), want 0", scDir, err)
	}
}
