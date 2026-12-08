package diff_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestComputeSpectrumChunkBoundariesAndCRLF(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-score-chunks",
		"REQ-tree-compare-score-window",
		"REQ-tree-compare-chunk-hash",
		"REQ-tree-compare-spectrum-count",
	)

	// 1. CRLF vs LF on text produces identical chunk spectrums because '\r'
	// immediately before '\n' is skipped without advancing the 64-byte counter
	// or hash state (REQ-tree-compare-score-chunks, REQ-tree-compare-chunk-hash).
	lfData := []byte("first line\nsecond line with more text\nthird line\n")
	crlfData := bytes.ReplaceAll(lfData, []byte("\n"), []byte("\r\n"))

	specLF := diff.ComputeSpectrum(lfData, false)
	specCRLF := diff.ComputeSpectrum(crlfData, false)
	if !equalSpectrums(specLF, specCRLF) {
		t.Fatalf("text CRLF spectrum %+v != LF spectrum %+v", specCRLF, specLF)
	}

	// On binary content, '\r' before '\n' IS hashed and counted (REQ-tree-compare-score-chunks).
	specCRLFBin := diff.ComputeSpectrum(crlfData, true)
	if equalSpectrums(specLF, specCRLFBin) {
		t.Fatal("expected binary CRLF spectrum to include CR bytes and differ from text LF spectrum")
	}

	// 2. Verify 64-byte chunk boundary and '\r' skipping interaction:
	// 63 'a' bytes followed by "\r\n" in text mode is a single 64-counted-byte
	// chunk ('a'*63 + '\n'), whereas in binary mode it is a 64-byte chunk
	// ('a'*63 + '\r') followed by a 1-byte chunk ('\n').
	line63CRLF := append(bytes.Repeat([]byte("a"), 63), '\r', '\n')
	specText64 := diff.ComputeSpectrum(line63CRLF, false)
	if totalSpectrumBytes(specText64) != 64 || len(specText64.Entries) != 1 {
		t.Fatalf("expected 1 chunk of 64 counted bytes in text mode, got %+v", specText64.Entries)
	}
	specBin65 := diff.ComputeSpectrum(line63CRLF, true)
	if totalSpectrumBytes(specBin65) != 65 {
		t.Fatalf("expected 65 counted bytes in binary mode, got %+v", specBin65.Entries)
	}

	// 3. Duplicate buckets sum their byte counts (REQ-tree-compare-spectrum-count).
	repeated := bytes.Repeat([]byte("identical line\n"), 5)
	specRep := diff.ComputeSpectrum(repeated, false)
	if len(specRep.Entries) != 1 || specRep.Entries[0].Count != uint64(len(repeated)) {
		t.Fatalf("expected 1 summed bucket of %d bytes, got %+v", len(repeated), specRep.Entries)
	}
}

func TestCompareSpectrumsScoreValueAndSizeAdmissible(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-shared-count",
		"REQ-tree-compare-added-count",
		"REQ-tree-compare-score-value",
		"REQ-tree-compare-content-scope",
	)

	src := []byte("line 1\nline 2\nline 3\nline 4\n")
	dst := []byte("line 1\nline 2\nline 3\nline 5\nline 6\n")

	sSpec := diff.ComputeSpectrum(src, false)
	dSpec := diff.ComputeSpectrum(dst, false)
	copied, added := diff.CompareSpectrums(sSpec, dSpec)

	if copied != 21 { // 3 shared "line X\n" chunks * 7 bytes
		t.Fatalf("copied = %d, want 21", copied)
	}
	if added != 14 { // 2 new "line X\n" chunks * 7 bytes
		t.Fatalf("added = %d, want 14", added)
	}

	score := diff.ScoreValue(copied, uint64(len(src)), uint64(len(dst)))
	wantScore := (21 * 60000) / 35
	if score != wantScore {
		t.Fatalf("ScoreValue = %d, want %d", score, wantScore)
	}

	// Destination size 0 always yields score 0 (REQ-tree-compare-score-value).
	if got := diff.ScoreValue(10, 10, 0); got != 0 {
		t.Fatalf("ScoreValue with newSize=0 = %d, want 0", got)
	}

	// SizeAdmissible: max_size * (60000 - minScore) >= abs(oldSize - newSize) * 60000
	if !diff.SizeAdmissible(100, 50, 30000) {
		t.Fatal("expected (100, 50) to be admissible at 30000")
	}
	if diff.SizeAdmissible(100, 49, 30000) {
		t.Fatal("expected (100, 49) to be inadmissible at 30000")
	}
	// Overflow-free 128-bit arithmetic on large sizes.
	const huge uint64 = 1 << 60
	if !diff.SizeAdmissible(huge, huge/2, 30000) {
		t.Fatal("expected (2^60, 2^59) to be admissible at 30000 without uint64 overflow")
	}
	if diff.SizeAdmissible(huge, huge/2-1, 30000) {
		t.Fatal("expected (2^60, 2^59-1) to be inadmissible at 30000 without uint64 overflow")
	}
	if got := diff.ScoreValue(huge/2, huge, huge); got != 30000 {
		t.Fatalf("ScoreValue(2^59, 2^60, 2^60) = %d, want 30000", got)
	}
}

func TestClassifyScoringBinary(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-score-binary",
		"REQ-tree-compare-attribute-failure",
	)
	ctx := context.Background()

	// Nil resolver uses 8000-byte NUL scan (REQ-tree-compare-score-binary).
	isBin, err := diff.ClassifyScoringBinary(ctx, "a.txt", []byte("plain"), nil)
	if err != nil || isBin {
		t.Fatalf("expected plain content to be text, got %v %v", isBin, err)
	}
	isBin, err = diff.ClassifyScoringBinary(ctx, "a.bin", []byte("a\x00b"), nil)
	if err != nil || !isBin {
		t.Fatalf("expected NUL content to be binary, got %v %v", isBin, err)
	}

	// Boundary of 8000-byte prefix scan: index 7999 is scanned, index 8000 is not.
	nulAt7999 := append(bytes.Repeat([]byte("a"), diff.BinaryPrefixScanLen-1), 0)
	isBin, err = diff.ClassifyScoringBinary(ctx, "edge7999.bin", nulAt7999, nil)
	if err != nil || !isBin {
		t.Fatalf("expected NUL at byte 7999 to be binary, got %v %v", isBin, err)
	}
	nulAt8000 := append(bytes.Repeat([]byte("a"), diff.BinaryPrefixScanLen), 0)
	isBin, err = diff.ClassifyScoringBinary(ctx, "edge8000.txt", nulAt8000, nil)
	if err != nil || isBin {
		t.Fatalf("expected NUL at byte 8000 (outside 8000-byte prefix) to be text, got %v %v", isBin, err)
	}

	// BinaryResolverFunc overrides automatic NUL scanning when BinaryText or
	// BinaryBinary is returned, and defers to NUL scan when BinaryAuto is returned.
	resolver := diff.BinaryResolverFunc(func(_ context.Context, path string) (diff.BinaryMode, error) {
		switch path {
		case "force.txt":
			return diff.BinaryText, nil
		case "force.bin":
			return diff.BinaryBinary, nil
		default:
			return diff.BinaryAuto, nil
		}
	})
	isBin, err = diff.ClassifyScoringBinary(ctx, "force.txt", []byte("a\x00b"), resolver)
	if err != nil || isBin {
		t.Fatalf("expected BinaryText to classify as text even with NUL, got %v %v", isBin, err)
	}
	isBin, err = diff.ClassifyScoringBinary(ctx, "force.bin", []byte("plain"), resolver)
	if err != nil || !isBin {
		t.Fatalf("expected BinaryBinary to classify as binary even without NUL, got %v %v", isBin, err)
	}
	isBin, err = diff.ClassifyScoringBinary(ctx, "auto.bin", []byte("a\x00b"), resolver)
	if err != nil || !isBin {
		t.Fatalf("expected BinaryAuto with NUL to classify as binary, got %v %v", isBin, err)
	}

	// Failing BinaryResolver propagates error immediately without falling back
	// to built-in NUL scan (REQ-tree-compare-attribute-failure).
	boom := errors.New("attribute rules unavailable for broken.c")
	failResolver := diff.BinaryResolverFunc(func(_ context.Context, _ string) (diff.BinaryMode, error) {
		return diff.BinaryAuto, boom
	})
	if _, err = diff.ClassifyScoringBinary(ctx, "broken.c", []byte("int x;\n"), failResolver); !errors.Is(err, boom) {
		t.Fatalf("ClassifyScoringBinary(failResolver) = %v, want %v", err, boom)
	}

	// Canceled context returns context.Canceled before invoking resolver.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	called := false
	trackingResolver := diff.BinaryResolverFunc(func(_ context.Context, _ string) (diff.BinaryMode, error) {
		called = true
		return diff.BinaryAuto, nil
	})
	if _, err = diff.ClassifyScoringBinary(cctx, "main.go", []byte("package main\n"), trackingResolver); !errors.Is(err, context.Canceled) {
		t.Fatalf("ClassifyScoringBinary(canceled) = %v, want context.Canceled", err)
	}
	if called {
		t.Fatal("expected canceled context not to invoke BinaryResolver")
	}

	// Nil context panics in both ClassifyScoringBinary and ClassifyScoringBinaryWithClassifier.
	for _, fn := range []func(){
		func() { _, _ = diff.ClassifyScoringBinary(nil, "a.txt", []byte("x"), nil) },                    //nolint:staticcheck
		func() { _, _ = diff.ClassifyScoringBinaryWithClassifier(nil, "a.txt", []byte("x"), nil, nil) }, //nolint:staticcheck
	} {
		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			fn()
		}()
		if !panicked {
			t.Fatal("expected nil context to panic")
		}
	}
}

func TestClassifyScoringBinaryWithClassifier(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Custom classifier overrides NUL heuristic when resolver is nil or returns BinaryAuto,
	// receives full size uint64(len(content)) and prefix capped at 8000 bytes, and is
	// bypassed when resolver returns explicit BinaryText or BinaryBinary.
	largeNoNUL := bytes.Repeat([]byte("plain-line\n"), 900) // 9,900 bytes, > BinaryPrefixScanLen
	var gotSize uint64
	var gotPrefixLen int
	classifierCalls := 0
	customClassifier := diff.BinaryClassifierFunc(func(_ context.Context, size uint64, prefix []byte) (bool, error) {
		classifierCalls++
		gotSize = size
		gotPrefixLen = len(prefix)
		return bytes.HasPrefix(prefix, []byte("BIN:")), nil
	})

	isBin, err := diff.ClassifyScoringBinaryWithClassifier(ctx, "large.txt", largeNoNUL, nil, customClassifier)
	if err != nil || isBin {
		t.Fatalf("expected custom classifier false on large.txt, got (%v, %v)", isBin, err)
	}
	if classifierCalls != 1 || gotSize != uint64(len(largeNoNUL)) || gotPrefixLen != diff.BinaryPrefixScanLen {
		t.Fatalf("classifier call = (calls=%d, size=%d, prefixLen=%d), want (1, %d, %d)",
			classifierCalls, gotSize, gotPrefixLen, len(largeNoNUL), diff.BinaryPrefixScanLen)
	}

	// Custom classifier classifies plain ASCII with "BIN:" header as binary, and NUL without "BIN:" as text.
	isBin, err = diff.ClassifyScoringBinaryWithClassifier(ctx, "hdr.dat", []byte("BIN:ascii-only"), nil, customClassifier)
	if err != nil || !isBin {
		t.Fatalf("expected custom classifier true on BIN: header, got (%v, %v)", isBin, err)
	}
	isBin, err = diff.ClassifyScoringBinaryWithClassifier(ctx, "nul.txt", []byte("TXT:\x00payload"), nil, customClassifier)
	if err != nil || isBin {
		t.Fatalf("expected custom classifier false despite NUL byte, got (%v, %v)", isBin, err)
	}

	// Explicit BinaryText / BinaryBinary from resolver take precedence without calling classifier;
	// BinaryAuto delegates to custom classifier.
	classifierCalls = 0
	resolver := diff.BinaryResolverFunc(func(_ context.Context, path string) (diff.BinaryMode, error) {
		switch path {
		case "force.txt":
			return diff.BinaryText, nil
		case "force.bin":
			return diff.BinaryBinary, nil
		default:
			return diff.BinaryAuto, nil
		}
	})
	isBin, err = diff.ClassifyScoringBinaryWithClassifier(ctx, "force.txt", []byte("BIN:forced-text"), resolver, customClassifier)
	if err != nil || isBin || classifierCalls != 0 {
		t.Fatalf("BinaryText should bypass classifier and return false, got (bin=%v, err=%v, calls=%d)", isBin, err, classifierCalls)
	}
	isBin, err = diff.ClassifyScoringBinaryWithClassifier(ctx, "force.bin", []byte("TXT:forced-bin"), resolver, customClassifier)
	if err != nil || !isBin || classifierCalls != 0 {
		t.Fatalf("BinaryBinary should bypass classifier and return true, got (bin=%v, err=%v, calls=%d)", isBin, err, classifierCalls)
	}
	isBin, err = diff.ClassifyScoringBinaryWithClassifier(ctx, "auto.dat", []byte("BIN:auto"), resolver, customClassifier)
	if err != nil || !isBin || classifierCalls != 1 {
		t.Fatalf("BinaryAuto should consult classifier and return true, got (bin=%v, err=%v, calls=%d)", isBin, err, classifierCalls)
	}

	// Classifier error propagates when consulted (nil resolver or BinaryAuto).
	classBoom := errors.New("custom classifier failed")
	failClassifier := diff.BinaryClassifierFunc(func(_ context.Context, _ uint64, _ []byte) (bool, error) {
		return false, classBoom
	})
	if _, err = diff.ClassifyScoringBinaryWithClassifier(ctx, "auto.dat", []byte("x"), resolver, failClassifier); !errors.Is(err, classBoom) {
		t.Fatalf("expected classifier error %v, got %v", classBoom, err)
	}

	// Canceled context short-circuits before calling resolver or classifier.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	classifierCalls = 0
	if _, err = diff.ClassifyScoringBinaryWithClassifier(cctx, "auto.dat", []byte("BIN:x"), nil, customClassifier); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if classifierCalls != 0 {
		t.Fatalf("expected 0 classifier calls on canceled context, got %d", classifierCalls)
	}

	// Typed-nil BinaryClassifierFunc falls back to automatic NUL-byte prefix scan.
	var nilClassifier diff.BinaryClassifierFunc
	isBin, err = diff.ClassifyScoringBinaryWithClassifier(ctx, "nul.bin", []byte("a\x00b"), nil, nilClassifier)
	if err != nil || !isBin {
		t.Fatalf("typed-nil BinaryClassifierFunc on NUL content = (%v, %v), want (true, nil)", isBin, err)
	}
}

func TestRapidClassifyScoringBinaryWithClassifierPrecedence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	rapid.Check(t, func(rt *rapid.T) {
		contentLen := rapid.SampledFrom([]int{
			0, 1, 16, diff.BinaryPrefixScanLen - 1, diff.BinaryPrefixScanLen, diff.BinaryPrefixScanLen + 17,
		}).Draw(rt, "contentLen")
		hasNULInPrefix := rapid.Bool().Draw(rt, "hasNULInPrefix")
		hasNULAfterPrefix := rapid.Bool().Draw(rt, "hasNULAfterPrefix")
		data := bytes.Repeat([]byte("x"), contentLen)
		if hasNULInPrefix && contentLen > 0 {
			idx := rapid.IntRange(0, min(contentLen, diff.BinaryPrefixScanLen)-1).Draw(rt, "nulIdx")
			data[idx] = 0
		}
		if hasNULAfterPrefix && contentLen > diff.BinaryPrefixScanLen {
			data[diff.BinaryPrefixScanLen] = 0
		}

		resolverKind := rapid.IntRange(0, 3).Draw(rt, "resolverKind") // 0:nil, 1:Auto, 2:Text, 3:Binary
		var resolver diff.BinaryResolver
		if resolverKind > 0 {
			mode := []diff.BinaryMode{diff.BinaryAuto, diff.BinaryText, diff.BinaryBinary}[resolverKind-1]
			resolver = diff.BinaryResolverFunc(func(_ context.Context, _ string) (diff.BinaryMode, error) {
				return mode, nil
			})
		}

		useCustomClassifier := rapid.Bool().Draw(rt, "useCustomClassifier")
		customDecision := rapid.Bool().Draw(rt, "customDecision")
		classifierCalled := false
		var classifier diff.BinaryClassifier
		if useCustomClassifier {
			classifier = diff.BinaryClassifierFunc(func(_ context.Context, sz uint64, pfx []byte) (bool, error) {
				classifierCalled = true
				wantPfx := data[:min(len(data), diff.BinaryPrefixScanLen)]
				if sz != uint64(len(data)) || !bytes.Equal(pfx, wantPfx) {
					rt.Fatalf("classifier args = (sz=%d, len(pfx)=%d), want (%d, %d)", sz, len(pfx), len(data), len(wantPfx))
				}
				return customDecision, nil
			})
		}

		got, err := diff.ClassifyScoringBinaryWithClassifier(ctx, "f.dat", data, resolver, classifier)
		if err != nil {
			rt.Fatalf("ClassifyScoringBinaryWithClassifier failed: %v", err)
		}

		var want bool
		wantClassifierCalled := false
		switch resolverKind {
		case 2: // BinaryText
			want = false
		case 3: // BinaryBinary
			want = true
		default: // nil or BinaryAuto
			if useCustomClassifier {
				want = customDecision
				wantClassifierCalled = true
			} else {
				want = hasNULInPrefix && contentLen > 0
			}
		}
		if got != want {
			rt.Fatalf("got %v, want %v (resolverKind=%d useCustom=%v customDecision=%v hasNULInPrefix=%v len=%d)",
				got, want, resolverKind, useCustomClassifier, customDecision, hasNULInPrefix, contentLen)
		}
		if classifierCalled != wantClassifierCalled {
			rt.Fatalf("classifierCalled = %v, want %v", classifierCalled, wantClassifierCalled)
		}
	})
}

func TestSpectrumProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-tree-compare-score-chunks",
		"REQ-tree-compare-chunk-hash",
		"REQ-tree-compare-spectrum-count",
		"REQ-tree-compare-shared-count",
		"REQ-tree-compare-added-count",
	)
	rapid.Check(t, func(rt *rapid.T) {
		data := rapid.SliceOfN(rapid.Byte(), 0, 512).Draw(rt, "data")
		spec := diff.ComputeSpectrum(data, true)

		// Entries must be strictly ascending by Hash and sum to len(data) in binary mode.
		var sum uint64
		for i, e := range spec.Entries {
			if e.Count == 0 {
				rt.Fatalf("entry %d has zero Count", i)
			}
			if i > 0 && spec.Entries[i-1].Hash >= e.Hash {
				rt.Fatalf("hashes not strictly sorted: %d >= %d", spec.Entries[i-1].Hash, e.Hash)
			}
			sum += e.Count
		}
		if sum != uint64(len(data)) {
			rt.Fatalf("binary spectrum byte sum %d != len(data) %d", sum, len(data))
		}

		// Comparing a spectrum with itself yields srcCopied == sum and literalAdded == 0.
		copied, added := diff.CompareSpectrums(spec, spec)
		if copied != sum || added != 0 {
			rt.Fatalf("self CompareSpectrums = (copied=%d, added=%d), want (%d, 0)", copied, added, sum)
		}
	})
}

func equalSpectrums(a, b diff.Spectrum) bool {
	if len(a.Entries) != len(b.Entries) {
		return false
	}
	for i := range a.Entries {
		if a.Entries[i] != b.Entries[i] {
			return false
		}
	}
	return true
}

func totalSpectrumBytes(s diff.Spectrum) uint64 {
	var sum uint64
	for _, e := range s.Entries {
		sum += e.Count
	}
	return sum
}
