package patch

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestThreeWayResolutionOrderMarkerlessAndMaterialized(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-apply-threeway-seam",
		"REQ-patch-apply-threeway-input",
		"REQ-patch-apply-threeway-artifacts",
		"REQ-patch-apply-threeway-materialization",
		"REQ-patch-apply-threeway-resolution",
		"REQ-patch-apply-threeway-order",
		"REQ-patch-apply-threeway-conflicts",
		"REQ-patch-apply-whitespace-action",
		"REQ-patch-apply-whitespace-count",
		"REQ-patch-apply-endings",
	)

	ctx := context.Background()

	// Base file has 3 lines; patch changes line 3; current target (`ours`) changed line 1
	// so direct hunk context at line 1..3 diverges while `sep\n` separates the edits!
	baseContent := []byte("line1\nsep\nline3\n")
	oursContent := []byte("OURS_HEADER_1\nOURS_HEADER_2\nsep\nline3\n")
	baseBlob := mustMemBlob(object.SHA1, baseContent)
	store := newTestObjectReader(object.SHA1, baseBlob)
	initialStoreCount := len(store.objects)

	patchWire := []byte(
		"diff --git a/doc.txt b/doc.txt\n" +
			"index " + baseBlob.ID().String()[:7] + "..1234567 100644\n" +
			"--- a/doc.txt\n" +
			"+++ b/doc.txt\n" +
			"@@ -1,3 +1,3 @@\n" +
			" line1\n" +
			" sep\n" +
			"-line3\n" +
			"+THEIRS_LINE3\n",
	)

	src := MemoryTargetSource(map[string]FileState{
		"doc.txt": {Present: true, Mode: object.ModeRegular, Content: oursContent},
	})

	// 1. Direct apply fails because context `line1\nsep\nline3\n` doesn't match `oursContent`.
	if _, err := ApplyWire(ctx, src, store, patchWire, DefaultApplyOptions()); !errors.Is(err, ErrPatchNotApplicable) {
		t.Fatalf("expected direct apply to fail, got %v", err)
	}

	// 2. ThreeWayFallbackAfterFailure (`am -3`) resolves abbreviated base prefix, merges cleanly,
	// and writes ZERO objects to `store` (`REQ-patch-apply-threeway-artifacts`)!
	fbOpts := DefaultApplyOptions()
	fbOpts.ThreeWay.Policy = ThreeWayFallbackAfterFailure
	fbOpts.ThreeWay.Merger = newTestThreeWayMerger()
	fbRep, err := ApplyWire(ctx, src, store, patchWire, fbOpts)
	if err != nil {
		t.Fatalf("ThreeWayFallbackAfterFailure failed: %v", err)
	}
	if !fbRep.Clean() || !fbRep.Paths[0].ThreeWay.Used || !fbRep.Paths[0].ThreeWay.Clean {
		t.Fatalf("expected clean 3-way fallback, got %+v", fbRep.Paths[0])
	}
	wantClean := "OURS_HEADER_1\nOURS_HEADER_2\nsep\nTHEIRS_LINE3\n"
	if string(fbRep.Paths[0].ResultContent) != wantClean {
		t.Fatalf("3-way clean content = %q, want %q", fbRep.Paths[0].ResultContent, wantClean)
	}
	if len(store.objects) != initialStoreCount {
		t.Fatalf("3-way computation mutated object store (%d -> %d)", initialStoreCount, len(store.objects))
	}

	// 3. Conflicted 3-way merge WITHOUT Presenter (`Presenter == nil`):
	// records Base/Ours/Theirs stage blobs & conflicts WITHOUT fabricating `<<<<<<<` markers!
	conflictOurs := []byte("line1\nsep\nOURS_CONFLICT_LINE3\n")
	conflictSrc := MemoryTargetSource(map[string]FileState{
		"doc.txt": {Present: true, Mode: object.ModeRegular, Content: conflictOurs},
	})
	firstOpts := DefaultApplyOptions()
	firstOpts.ThreeWay.Policy = ThreeWayFirst
	firstOpts.ThreeWay.Merger = newTestThreeWayMerger()
	confRep, err := ApplyWire(ctx, conflictSrc, store, patchWire, firstOpts)
	if err != nil {
		t.Fatalf("ThreeWayFirst conflicted apply returned error: %v", err)
	}
	if confRep.Clean() || !confRep.HasConflicts() || !confRep.Paths[0].ConflictedThreeWay() {
		t.Fatalf("expected conflicted 3-way report, got %+v", confRep)
	}
	po := confRep.Paths[0]
	if po.HasResultContent || po.ResultContent != nil {
		t.Fatalf("expected HasResultContent=false and nil ResultContent without Presenter, got (%v, %q)", po.HasResultContent, po.ResultContent)
	}
	if po.ThreeWay.BaseBlob == nil || po.ThreeWay.BaseBlob.ID() != baseBlob.ID() || po.ThreeWay.OursBlob == nil || po.ThreeWay.TheirsBlob == nil || len(po.ThreeWay.Conflicts) != 1 {
		t.Fatalf("unexpected ThreeWayStages: %+v", po.ThreeWay)
	}

	// 4. Conflicted 3-way merge WITH ThreeWayPresenter opted into (including buffer isolation):
	// mutating `req.Ours` inside Merger does NOT corrupt `req.Ours` received by Presenter!
	matOpts := firstOpts
	innerMerger := newTestThreeWayMerger()
	matOpts.ThreeWay.Merger = ThreeWayMergerFunc(func(ctx context.Context, req ThreeWayMergeRequest) (ThreeWayMergeResult, error) {
		res, mErr := innerMerger.MergePatchThreeWay(ctx, req)
		if len(req.Ours) > 0 {
			req.Ours[0] = 'Z'
		}
		return res, mErr
	})
	matOpts.ThreeWay.Presenter = newTestThreeWayPresenter()
	matRep, err := ApplyWire(ctx, conflictSrc, store, patchWire, matOpts)
	if err != nil {
		t.Fatalf("ThreeWayFirst materialized apply failed: %v", err)
	}
	matPO := matRep.Paths[0]
	if !matPO.ConflictedThreeWay() || !matPO.HasResultContent || !bytes.Contains(matPO.ResultContent, []byte("<<<<<<< ours\n")) || bytes.Contains(matPO.ResultContent, []byte("Zine1")) {
		t.Fatalf("expected uncorrupted materialized conflict markers, got (%v, %q)", matPO.HasResultContent, matPO.ResultContent)
	}

	// 5. Direct-to-three-way creation (`ThreeWayFirst` on already-existing target path):
	// uses empty blob as base, leaves `BaseBlob == nil` for the absent stage-1 slot, and does NOT fall back to direct!
	createWire := []byte(
		"diff --git a/occupied.txt b/occupied.txt\n" +
			"new file mode 100644\n" +
			"index 0000000..1111111\n" +
			"--- /dev/null\n" +
			"+++ b/occupied.txt\n" +
			"@@ -0,0 +1,1 @@\n" +
			"+THEIRS_NEW\n",
	)
	occSrc := MemoryTargetSource(map[string]FileState{
		"occupied.txt": {Present: true, Mode: object.ModeRegular, Content: []byte("OURS_EXISTING\n")},
	})
	occRep, err := ApplyWire(ctx, occSrc, store, createWire, firstOpts)
	if err != nil {
		t.Fatalf("direct-to-threeway creation failed: %v", err)
	}
	occPO := occRep.Paths[0]
	if !occPO.ConflictedThreeWay() || !occPO.ThreeWay.DirectToThree || occPO.ThreeWay.BaseBlob != nil {
		t.Fatalf("unexpected direct-to-threeway stage data: %+v", occPO.ThreeWay)
	}

	// 6. Merge error cause retention when no direct fallback applies (`ThreeWayFallbackAfterFailure`),
	// vs fallback to direct application under non-occupied `ThreeWayFirst`!
	sentinelMergeErr := errors.New("custom merge engine limit exceeded")
	errMergerOpts := fbOpts
	errMergerOpts.ThreeWay.Merger = ThreeWayMergerFunc(func(context.Context, ThreeWayMergeRequest) (ThreeWayMergeResult, error) {
		return ThreeWayMergeResult{}, sentinelMergeErr
	})
	if _, mErr := ApplyWire(ctx, src, store, patchWire, errMergerOpts); !errors.Is(mErr, sentinelMergeErr) {
		t.Fatalf("expected merge error cause %v to be retained under ThreeWayFallbackAfterFailure, got %v", sentinelMergeErr, mErr)
	}

	// 7. Missing base blob & corrupt base blob read!
	emptyStore := newTestObjectReader(object.SHA1)
	_, fbMissErr := ApplyWire(ctx, src, emptyStore, patchWire, fbOpts)
	var na *NotApplicableError
	if !errors.As(fbMissErr, &na) || na.Condition != ConditionThreeWayUnavailable {
		t.Fatalf("expected ConditionThreeWayUnavailable on missing base in fallback mode, got %v", fbMissErr)
	}
	exactBaseSrc := MemoryTargetSource(map[string]FileState{
		"doc.txt": {Present: true, Mode: object.ModeRegular, Content: baseContent},
	})
	directFallbackRep, err := ApplyWire(ctx, exactBaseSrc, emptyStore, patchWire, firstOpts)
	if err != nil || string(directFallbackRep.Paths[0].ResultContent) != "line1\nsep\nTHEIRS_LINE3\n" {
		t.Fatalf("expected ThreeWayFirst to fall back to direct application when base blob is missing, got (%+v, %v)", directFallbackRep, err)
	}

	corruptStore := newTestObjectReader(object.SHA1, baseBlob)
	corruptStore.errByID[baseBlob.ID()] = &object.CorruptError{ID: baseBlob.ID(), Detail: "bad zlib"}
	_, corruptErr := ApplyWire(ctx, src, corruptStore, patchWire, fbOpts)
	if !errors.Is(corruptErr, object.ErrCorrupt) || !strings.Contains(corruptErr.Error(), "bad zlib") {
		t.Fatalf("expected object.ErrCorrupt to be retained on corrupt base read, got %v", corruptErr)
	}

	// 8. Three-way `BlankAtEOF` & `FixedWhitespace` accounting + `WhitespaceError` refusal!
	eof3Wire := []byte(
		"diff --git a/doc.txt b/doc.txt\n" +
			"index " + baseBlob.ID().String()[:7] + "..1234567 100644\n" +
			"--- a/doc.txt\n" +
			"+++ b/doc.txt\n" +
			"@@ -1,3 +1,4 @@\n" +
			" line1\n" +
			" sep\n" +
			"-line3\n" +
			"+THEIRS_EOF   \n" +
			"+\n",
	)
	ws3WarnRep, err := ApplyWire(ctx, src, store, eof3Wire, fbOpts)
	if err != nil || ws3WarnRep.WhitespaceCount() != 2 {
		t.Fatalf("3-way BlankAtEOF + trailing warn = (%+v, %v), want WhitespaceCount=2", ws3WarnRep, err)
	}
	ws3FixOpts := fbOpts
	ws3FixOpts.WhitespaceAction = WhitespaceFix
	ws3FixRep, err := ApplyWire(ctx, src, store, eof3Wire, ws3FixOpts)
	if err != nil || ws3FixRep.Paths[0].FixedWhitespace == 0 || string(ws3FixRep.Paths[0].ResultContent) != "OURS_HEADER_1\nOURS_HEADER_2\nsep\nTHEIRS_EOF\n" {
		t.Fatalf("3-way WhitespaceFix = (%+v, %v)", ws3FixRep, err)
	}
	ws3ErrOpts := fbOpts
	ws3ErrOpts.WhitespaceAction = WhitespaceError
	_, ws3Err := ApplyWire(ctx, src, store, eof3Wire, ws3ErrOpts)
	if !errors.As(ws3Err, &na) || na.Condition != ConditionWhitespaceError || len(na.WhitespaceFindings) != 2 {
		t.Fatalf("3-way WhitespaceError = %v (na=%+v), want ConditionWhitespaceError with 2 findings", ws3Err, na)
	}
}
