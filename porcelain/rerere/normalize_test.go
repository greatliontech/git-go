package rerere_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/rerere"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestNormalizeProbesNestedMarkersContextNULAndMalformed(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-rerere-inputs",
		"REQ-rerere-explicit",
		"REQ-rerere-marker",
		"REQ-rerere-structure",
		"REQ-rerere-nested",
		"REQ-rerere-side-order",
		"REQ-rerere-preimage",
		"REQ-rerere-hash",
		"REQ-rerere-no-conflict",
		"REQ-rerere-context-nul",
		"REQ-rerere-read-only",
		"REQ-rerere-success",
		"REQ-rerere-outcomes",
		"REQ-rerere-precedence",
		"REQ-rerere-live",
		"REQ-rerere-cancel",
		"REQ-rerere-finite",
	)
	ctx := context.Background()

	// 1. Canonical spec probes for SHA-1 and SHA-256 (`ours\n` + `theirs\n`),
	// plus verification that swapping sides, adding diff3 ancestor, changing
	// labels, or changing surrounding context yields the EXACT same identity!
	conflictDiff3Reversed := strings.Join([]string{
		"header\x00discarded-after-nul",
		"<<<<<<< HEAD\r",
		"theirs",
		"||||||| base",
		"ancestor line 1",
		"=======",
		"ours",
		">>>>>>> branch-name",
		"footer",
		"",
	}, "\n")

	resSHA1, err := rerere.Normalize(ctx, []byte(conflictDiff3Reversed), rerere.DefaultNormalizeOptions(object.SHA1))
	if err != nil || !resSHA1.HasConflict || resSHA1.ConflictCount != 1 {
		t.Fatalf("Normalize(SHA1) = (%+v, %v)", resSHA1, err)
	}
	const wantSHA1 = "29e0bdfa17c1bdf250537eab0e572c39700dbd54"
	if resSHA1.Identity.Hex() != wantSHA1 {
		t.Fatalf("SHA1 conflict identity = %q, want %q", resSHA1.Identity.Hex(), wantSHA1)
	}
	// Context line is truncated at its first NUL byte (`REQ-rerere-context-nul`),
	// ancestor discarded, sides sorted (`ours\n` before `theirs\n`), unlabeled 7-char markers!
	wantPreimage := "header<<<<<<<\nours\n=======\ntheirs\n>>>>>>>\nfooter\n"
	if string(resSHA1.Normalized) != wantPreimage {
		t.Fatalf("Normalized preimage = %q, want %q", string(resSHA1.Normalized), wantPreimage)
	}

	resSHA256, err := rerere.Normalize(ctx, []byte(conflictDiff3Reversed), rerere.DefaultNormalizeOptions(object.SHA256))
	if err != nil || !resSHA256.HasConflict {
		t.Fatalf("Normalize(SHA256) = (%+v, %v)", resSHA256, err)
	}
	const wantSHA256 = "235411d827a6f03e52a655700937942a55b789a138700c2b498c98a14d443908"
	if resSHA256.Identity.Hex() != wantSHA256 {
		t.Fatalf("SHA256 conflict identity = %q, want %q", resSHA256.Identity.Hex(), wantSHA256)
	}

	// 2. Normalized preimage has unlabeled `<<<<<<<\n` (no trailing space), so
	// re-normalizing a normalized preimage reports `HasConflict: false` (`REQ-rerere-marker`, `REQ-rerere-no-conflict`)!
	reNorm, err := rerere.Normalize(ctx, resSHA1.Normalized, rerere.DefaultNormalizeOptions(object.SHA1))
	if err != nil || reNorm.HasConflict || !reNorm.Identity.IsZero() {
		t.Fatalf("re-normalizing unlabeled preimage = (%+v, %v), want HasConflict=false", reNorm, err)
	}

	// 3. Conflict-side buffers retain embedded NUL bytes in full (`REQ-rerere-context-nul`)!
	withSideNUL := []byte("<<<<<<< a\nx\x00y\n=======\nz\n>>>>>>> b\n")
	resNUL, err := rerere.Normalize(ctx, withSideNUL, rerere.DefaultNormalizeOptions(object.SHA1))
	if err != nil || !resNUL.HasConflict {
		t.Fatalf("Normalize with side NUL = (%+v, %v)", resNUL, err)
	}
	if !bytes.Contains(resNUL.Normalized, []byte("x\x00y\n")) {
		t.Fatalf("expected conflict side NUL bytes preserved in %q", resNUL.Normalized)
	}

	// 4. Nested conflict markers (`REQ-rerere-nested`):
	//    - nested in side 1 appends normalized nested block to outer side 1
	//    - nested in outer ancestor appends normalized nested block to outer side 2!
	nestedInAncestor := strings.Join([]string{
		"<<<<<<< outer-a",
		"alpha",
		"||||||| outer-base",
		"<<<<<<< inner-1",
		"z-inner",
		"||||||| inner-base",
		"discarded-inner-base",
		"=======",
		"a-inner",
		">>>>>>> inner-2",
		"discarded-outer-base-line",
		"=======",
		"beta",
		">>>>>>> outer-b",
		"",
	}, "\n")
	nestedRes, err := rerere.Normalize(ctx, []byte(nestedInAncestor), rerere.DefaultNormalizeOptions(object.SHA1))
	if err != nil || !nestedRes.HasConflict || nestedRes.ConflictCount != 1 {
		t.Fatalf("nested Normalize = (%+v, %v)", nestedRes, err)
	}
	// Outer side 2 receives normalized inner block (`<<<<<<<\na-inner\n=======\nz-inner\n>>>>>>>\n`) + `beta\n`,
	// which sorts BEFORE `alpha\n` because `'<'` (0x3c) < `'a'` (0x61)!
	wantNestedPreimage := strings.Join([]string{
		"<<<<<<<",
		"<<<<<<<",
		"a-inner",
		"=======",
		"z-inner",
		">>>>>>>",
		"beta",
		"=======",
		"alpha",
		">>>>>>>",
		"",
	}, "\n")
	if string(nestedRes.Normalized) != wantNestedPreimage {
		t.Fatalf("nested preimage =\n%q\nwant:\n%q", string(nestedRes.Normalized), wantNestedPreimage)
	}

	// 5. Non-opening markers outside a conflict are ordinary content; 8-char markers (`<<<<<<<< `) are ordinary content when MarkerSize=7 (`REQ-rerere-marker`, `REQ-rerere-structure`).
	outsideMarkers := "=======\n|||||||\n>>>>>>> label\n<<<<<<<< too-long\n<<<<<<<\tno-space-tab\n"
	outRes, err := rerere.Normalize(ctx, []byte(outsideMarkers), rerere.DefaultNormalizeOptions(object.SHA1))
	if err != nil || outRes.HasConflict || string(outRes.Normalized) != outsideMarkers {
		t.Fatalf("outside markers Normalize = (%+v, %v)", outRes, err)
	}

	// 6. Malformed marker sequences fail with `ErrMalformedData` (`REQ-rerere-structure`)!
	for _, bad := range []string{
		"<<<<<<< a\nunterminated\n",
		"<<<<<<< a\ns1\n>>>>>>> b\n",                // '>' before '='
		"<<<<<<< a\ns1\n=======\ns2\n|||||||\nb\n",  // '|' after '='
		"<<<<<<< a\ns1\n=======\ns2\n=======\ns3\n", // duplicate '='
		"<<<<<<< a\n<<<<<<< nested-unterminated\n",  // nested EOF
	} {
		_, bErr := rerere.Normalize(ctx, []byte(bad), rerere.NormalizeOptions{
			Format:     object.SHA1,
			MarkerSize: 7,
			Path:       "bad.txt",
		})
		if !errors.Is(bErr, rerere.ErrMalformedData) {
			t.Fatalf("Normalize(%q) err = %v, want ErrMalformedData", bad, bErr)
		}
	}

	// 7. Invalid options precede cancellation (`REQ-rerere-precedence`).
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := rerere.Normalize(canceledCtx, nil, rerere.NormalizeOptions{Format: object.SHA1, MarkerSize: 0}); !errors.Is(err, rerere.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidOptions before ctx.Err(), got %v", err)
	}
	if _, err := rerere.Normalize(canceledCtx, nil, rerere.DefaultNormalizeOptions(object.SHA1)); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled for valid options on cancelled ctx, got %v", err)
	}
}

func TestNormalizeSymmetryAndInvariantsRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-rerere-side-order",
		"REQ-rerere-preimage",
		"REQ-rerere-hash",
		"REQ-rerere-marker",
	)
	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		markerSize := rapid.IntRange(4, 12).Draw(rt, "markerSize")
		format := object.SHA1
		if rapid.Bool().Draw(rt, "sha256") {
			format = object.SHA256
		}
		// Generate two side line sequences that do not accidentally forge a valid marker line.
		genSafeLines := func(label string) []byte {
			lines := rapid.SliceOfN(rapid.StringMatching(`[a-zA-Z0-9 _.-]{0,16}`), 0, 5).Draw(rt, label)
			var b bytes.Buffer
			for _, l := range lines {
				b.WriteString(l)
				b.WriteByte('\n')
			}
			return b.Bytes()
		}
		sideA := genSafeLines("sideA")
		sideB := genSafeLines("sideB")
		anc := genSafeLines("ancestor")
		ctxBefore := genSafeLines("ctxBefore")
		ctxAfter := genSafeLines("ctxAfter")

		open := bytes.Repeat([]byte{'<'}, markerSize)
		pipe := bytes.Repeat([]byte{'|'}, markerSize)
		sep := bytes.Repeat([]byte{'='}, markerSize)
		closeM := bytes.Repeat([]byte{'>'}, markerSize)

		var doc1 bytes.Buffer
		doc1.Write(ctxBefore)
		doc1.Write(open)
		doc1.WriteString(" label-one\n")
		doc1.Write(sideA)
		doc1.Write(pipe)
		doc1.WriteString(" base-label\n")
		doc1.Write(anc)
		doc1.Write(sep)
		doc1.WriteByte('\n')
		doc1.Write(sideB)
		doc1.Write(closeM)
		doc1.WriteString(" label-two\n")
		doc1.Write(ctxAfter)

		// Swapped sides, no ancestor, different context & labels -> MUST produce identical ConflictIdentity!
		var doc2 bytes.Buffer
		doc2.WriteString("completely different header\n")
		doc2.Write(open)
		doc2.WriteString(" other-left\r\n")
		doc2.Write(sideB)
		doc2.Write(sep)
		doc2.WriteString("\t\r\n")
		doc2.Write(sideA)
		doc2.Write(closeM)
		doc2.WriteString(" other-right\n")

		r1, err1 := rerere.Normalize(ctx, doc1.Bytes(), rerere.NormalizeOptions{Format: format, MarkerSize: markerSize})
		r2, err2 := rerere.Normalize(ctx, doc2.Bytes(), rerere.NormalizeOptions{Format: format, MarkerSize: markerSize})
		if err1 != nil || err2 != nil {
			rt.Fatalf("Normalize errors: %v, %v", err1, err2)
		}
		if !r1.HasConflict || !r2.HasConflict || r1.Identity != r2.Identity {
			rt.Fatalf("Identity symmetry broken: r1=%+v r2=%+v", r1, r2)
		}
		// Normalized output must never be recognized as a conflict on a second pass!
		rAgain, err3 := rerere.Normalize(ctx, r1.Normalized, rerere.NormalizeOptions{Format: format, MarkerSize: markerSize})
		if err3 != nil || rAgain.HasConflict {
			rt.Fatalf("Normalized preimage re-parsed as conflict: (%+v, %v)", rAgain, err3)
		}
	})
}
