package rerere_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/rerere"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestTrackingEncodeDecodeRejectionAndStateProjection(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-rerere-tracking",
		"REQ-rerere-tracking-read",
		"REQ-rerere-tracking-project",
	)
	ctx := context.Background()

	id0 := makeConflictID(t, object.SHA1, 0xab)
	id2 := makeConflictID(t, object.SHA1, 0x22)

	// Unsorted input is canonicalized into bytewise path order; variant 0 omits `.0` and variant > 0 writes `.N`!
	raw, err := rerere.EncodeTracking([]rerere.TrackedConflict{
		{Path: "z/file.go", Identity: id2, Variant: 3},
		{Path: "a/file.go", Identity: id0, Variant: 0},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	wantRaw := id0.Hex() + "\ta/file.go\x00" + id2.Hex() + ".3\tz/file.go\x00"
	if string(raw) != wantRaw || bytes.IndexByte(raw, '\n') >= 0 {
		t.Fatalf("EncodeTracking = %q, want %q", raw, wantRaw)
	}

	decoded, err := rerere.DecodeTracking(object.SHA1, raw, nil)
	if err != nil || len(decoded) != 2 || decoded[0].Path != "a/file.go" || decoded[0].Variant != 0 || decoded[1].Path != "z/file.go" || decoded[1].Variant != 3 {
		t.Fatalf("DecodeTracking = (%+v, %v)", decoded, err)
	}

	// Malformed MERGE_RR inputs rejected as `ErrMalformedData` (`REQ-rerere-tracking-read`)!
	for name, bad := range map[string][]byte{
		"missing-nul":       []byte(id0.Hex() + "\ta.txt"),
		"missing-tab":       []byte(id0.Hex() + "a.txt\x00"),
		"short-hex":         []byte("abcd\ta.txt\x00"),
		"uppercase-hex":     []byte(strings.ToUpper(id0.Hex()) + "\ta.txt\x00"),
		"variant-zero-dot":  []byte(id0.Hex() + ".0\ta.txt\x00"),
		"variant-lead-zero": []byte(id0.Hex() + ".01\ta.txt\x00"),
		"variant-negative":  []byte(id0.Hex() + ".-1\ta.txt\x00"),
		"variant-alpha":     []byte(id0.Hex() + ".abc\ta.txt\x00"),
		"duplicate-path":    []byte(id0.Hex() + "\ta.txt\x00" + id2.Hex() + "\ta.txt\x00"),
		"dotdot-path":       []byte(id0.Hex() + "\t../escape.txt\x00"),
		"leading-slash":     []byte(id0.Hex() + "\t/abs.txt\x00"),
	} {
		if _, err := rerere.DecodeTracking(object.SHA1, bad, nil); !errors.Is(err, rerere.ErrMalformedData) {
			t.Fatalf("case %s: DecodeTracking(%q) err = %v, want ErrMalformedData", name, bad, err)
		}
	}

	// Absent MERGE_RR in StateTree -> `(nil, false, nil)`; WriteStateTracking replaces under MERGE_RR.lock and removes when empty!
	st := newMemWritableStateSource(object.SHA1, nil)
	recs, present, err := rerere.ReadStateTracking(ctx, st, object.SHA1, nil)
	if err != nil || present || len(recs) != 0 {
		t.Fatalf("absent ReadStateTracking = (%+v, %v, %v)", recs, present, err)
	}

	steps, err := rerere.WriteStateTracking(ctx, st, decoded, 50*time.Millisecond, nil)
	if err != nil || len(steps) != 1 || steps[0].Kind != rerere.StepPublishTracking {
		t.Fatalf("WriteStateTracking(non-empty) = (%+v, %v)", steps, err)
	}
	recs2, present2, err := rerere.ReadStateTracking(ctx, st, object.SHA1, nil)
	if err != nil || !present2 || !slices.Equal(recs2, decoded) {
		t.Fatalf("ReadStateTracking after write = (%+v, %v, %v)", recs2, present2, err)
	}

	stepsRm, err := rerere.WriteStateTracking(ctx, st, nil, 50*time.Millisecond, nil)
	if err != nil || len(stepsRm) != 1 || stepsRm[0].Kind != rerere.StepRemoveTracking {
		t.Fatalf("WriteStateTracking(empty) = (%+v, %v)", stepsRm, err)
	}
	_, present3, err := rerere.ReadStateTracking(ctx, st, object.SHA1, nil)
	if err != nil || present3 {
		t.Fatalf("expected MERGE_RR removed, got present=%v err=%v", present3, err)
	}
}

func TestTrackingRoundTripRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-rerere-tracking", "REQ-rerere-tracking-read")
	rapid.Check(t, func(rt *rapid.T) {
		format := object.SHA1
		if rapid.Bool().Draw(rt, "sha256") {
			format = object.SHA256
		}
		count := rapid.IntRange(0, 8).Draw(rt, "count")
		seen := make(map[string]bool)
		var input []rerere.TrackedConflict
		for i := 0; i < count; i++ {
			p := rapid.StringMatching(`[a-z]{1,6}(/[a-z0-9_.-]{1,6}){0,2}`).Draw(rt, "path")
			if seen[p] || worktree.CheckWorktreePath(p, object.ModeRegular, nil) != nil {
				continue
			}
			seen[p] = true
			rawDigest := rapid.SliceOfN(rapid.Byte(), format.RawSize(), format.RawSize()).Draw(rt, "digest")
			id, err := rerere.ConflictIdentityFromRaw(format, rawDigest)
			if err != nil {
				rt.Fatal(err)
			}
			v := rapid.IntRange(0, 20).Draw(rt, "variant")
			input = append(input, rerere.TrackedConflict{
				Path:     p,
				Identity: id,
				Variant:  v,
			})
		}
		enc, err := rerere.EncodeTracking(input, nil)
		if err != nil {
			rt.Fatalf("EncodeTracking: %v", err)
		}
		dec, err := rerere.DecodeTracking(format, enc, nil)
		if err != nil {
			rt.Fatalf("DecodeTracking: %v", err)
		}
		slices.SortFunc(input, func(a, b rerere.TrackedConflict) int {
			return strings.Compare(a.Path, b.Path)
		})
		if !slices.Equal(dec, input) {
			rt.Fatalf("round-trip mismatch: got %+v, want %+v", dec, input)
		}
	})
}
