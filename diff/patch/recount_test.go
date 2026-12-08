package patch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestRecountWireAndApplyWirePathTranslation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-apply-recount",
		"REQ-patch-apply-paths",
		"REQ-patch-apply-shape",
	)

	ctx := context.Background()

	// 1. Hand-edited hunk with inaccurate header counts fails strict apply without Recount,
	// and succeeds with Recount while retaining exact original wire bytes in PreservedWireBytes!
	inaccurateWire := []byte(
		"diff --git a/hello.txt b/hello.txt\n" +
			"--- a/hello.txt\n" +
			"+++ b/hello.txt\n" +
			"@@ -1,9 +1,9 @@ fn main\n" +
			" keep\n" +
			"-old\n" +
			"+new1\n" +
			"+new2\n",
	)

	target := FileState{Path: "hello.txt", Present: true, Mode: object.ModeRegular, Content: []byte("keep\nold\n")}
	if _, err := ApplyWireBytes(ctx, target, inaccurateWire, DefaultApplyOptions()); !errors.Is(err, ErrMalformedPatch) {
		t.Fatalf("ApplyWireBytes without Recount err = %v, want ErrMalformedPatch", err)
	}

	recountOpts := DefaultApplyOptions()
	recountOpts.Recount = true
	var capturedPreserved []byte
	recountOpts.HunkSelector = HunkSelectorFunc(func(_ context.Context, req HunkSelectionRequest) (HunkSelection, error) {
		return HunkSelection{Selected: true, Replacement: req.File}, nil
	})
	parsedRecount, err := parseWireForApply(ctx, inaccurateWire, recountOpts)
	if err != nil {
		t.Fatalf("parseWireForApply(Recount): %v", err)
	}
	capturedPreserved = parsedRecount.PreservedWireBytes
	if !bytes.Equal(capturedPreserved, inaccurateWire) {
		t.Fatalf("PreservedWireBytes = %q, want exact original %q", capturedPreserved, inaccurateWire)
	}
	outcome, err := ApplyWireBytes(ctx, target, inaccurateWire, recountOpts)
	if err != nil || string(outcome.ResultContent) != "keep\nnew1\nnew2\n" {
		t.Fatalf("ApplyWireBytes with Recount = (%q, %v)", outcome.ResultContent, err)
	}
	recounted := string(RecountWire(inaccurateWire))
	if !strings.Contains(recounted, "@@ -1,2 +1,3 @@ fn main\n") {
		t.Fatalf("RecountWire output = %q", recounted)
	}

	// 2. Shape refusals (`REQ-patch-apply-shape`):
	// - Combined patch (`diff --cc` / `diff --combined`) -> ConditionUnsupportedPatchShape
	// - Irreversible rewrite hunk (`@@ -?,? +1,2 @@`) -> ConditionUnsupportedPatchShape
	// - `Files ... differ` notice -> ConditionBinaryMissingPayload
	for _, tc := range []struct {
		name string
		wire string
		want ApplyFailureCondition
	}{
		{
			name: "combined_cc",
			wire: "diff --cc a.txt\nindex 1111111,2222222..3333333\n--- a/a.txt\n+++ b/a.txt\n@@@ -1,1 -1,1 +1,1 @@@\n--ours\n -theirs\n++merged\n",
			want: ConditionUnsupportedPatchShape,
		},
		{
			name: "irreversible_rewrite",
			wire: "diff --git a/a.txt b/a.txt\ndissimilarity index 99%\n--- a/a.txt\n+++ b/a.txt\n@@ -?,? +1,2 @@\n+line1\n+line2\n",
			want: ConditionUnsupportedPatchShape,
		},
		{
			name: "files_differ_notice",
			wire: "diff --git a/a.txt b/a.txt\nFiles a/a.txt and b/a.txt differ\n",
			want: ConditionBinaryMissingPayload,
		},
	} {
		_, sErr := ApplyWireBytes(ctx, FileState{Path: "a.txt", Present: true, Content: []byte("x\n")}, []byte(tc.wire), DefaultApplyOptions())
		var notApp *NotApplicableError
		if !errors.As(sErr, &notApp) || notApp.Condition != tc.want {
			t.Fatalf("%s: err = %v, want ErrPatchNotApplicable(%s)", tc.name, sErr, tc.want)
		}
	}

	// 3. Traditional unified tab-delimited epoch creation & deletion + occupied refusal!
	tradEpochCreate := []byte(
		"--- a/sub/created.txt\t1970-01-01 00:00:00.000000000 +0000\n" +
			"+++ b/sub/created.txt\t2024-05-01 12:30:00.123456789 +0200\n" +
			"@@ -0,0 +1,2 @@\n" +
			"+first\n" +
			"+second\n",
	)
	p2Opts := DefaultApplyOptions()
	p2Opts.StripComponents = 2
	p2Opts.Directory = "dest/dir/"
	rep, err := ApplyWire(ctx, MemoryTargetSource(nil), nil, tradEpochCreate, p2Opts)
	if err != nil || len(rep.Paths) != 1 || rep.Paths[0].NewPath != "dest/dir/created.txt" || rep.Paths[0].OldPresent || !rep.Paths[0].NewPresent {
		t.Fatalf("traditional epoch create = (%+v, %v)", rep.Paths, err)
	}
	// Occupied empty file MUST fail with ConditionTargetExists because `\t1970-01-01` marks true creation!
	_, occErr := ApplyWire(ctx, MemoryTargetSource(map[string]FileState{
		"dest/dir/created.txt": {Present: true, Content: nil},
	}), nil, tradEpochCreate, p2Opts)
	var occNA *NotApplicableError
	if !errors.As(occErr, &occNA) || occNA.Condition != ConditionTargetExists {
		t.Fatalf("expected ConditionTargetExists on occupied target for epoch creation, got %v", occErr)
	}

	// Space-separated `1970-01-01` (no `\t`) is NOT treated as an epoch creation, so it modifies an existing empty file!
	spaceEpoch := []byte(
		"--- a/existing.txt 1970-01-01 00:00:00 +0000\n" +
			"+++ b/existing.txt 2024-05-01 12:30:00 +0000\n" +
			"@@ -0,0 +1,1 @@\n" +
			"+added\n",
	)
	spRep, err := ApplyWire(ctx, MemoryTargetSource(map[string]FileState{
		"existing.txt": {Present: true, Content: nil},
	}), nil, spaceEpoch, DefaultApplyOptions())
	if err != nil || !spRep.Paths[0].OldPresent || !spRep.Paths[0].NewPresent || string(spRep.Paths[0].ResultContent) != "added\n" {
		t.Fatalf("space-separated 1970 timestamp should modify existing empty file, got (%+v, %v)", spRep, err)
	}

	// Tab-delimited epoch on `+++` side marks true file deletion (`NewPresent == false`)!
	tradEpochDelete := []byte(
		"--- a/del.txt\t2024-05-01 12:30:00 +0000\n" +
			"+++ b/del.txt\t1970-01-01 00:00:00 +0000\n" +
			"@@ -1,1 +0,0 @@\n" +
			"-bye\n",
	)
	delRep, err := ApplyWire(ctx, MemoryTargetSource(map[string]FileState{
		"del.txt": {Present: true, Content: []byte("bye\n")},
	}), nil, tradEpochDelete, DefaultApplyOptions())
	if err != nil || !delRep.Paths[0].OldPresent || delRep.Paths[0].NewPresent {
		t.Fatalf("traditional epoch delete = (%+v, %v), want NewPresent=false", delRep, err)
	}

	// Traditional `diff -u a/file.orig b/file` unifies both sides to `"file"`!
	origDiffWire := []byte(
		"--- a/file.orig\t2024-05-01 12:00:00 +0000\n" +
			"+++ b/file\t2024-05-01 12:01:00 +0000\n" +
			"@@ -1,1 +1,1 @@\n" +
			"-old\n" +
			"+new\n",
	)
	origRep, err := ApplyWire(ctx, MemoryTargetSource(map[string]FileState{
		"file": {Present: true, Content: []byte("old\n")},
	}), nil, origDiffWire, DefaultApplyOptions())
	if err != nil || origRep.Paths[0].OldPath != "file" || origRep.Paths[0].NewPath != "file" || string(origRep.Paths[0].ResultContent) != "new\n" {
		t.Fatalf("traditional diff -u a/file.orig b/file = (%+v, %v)", origRep, err)
	}

	// 4. `diff --git` rename with spaces in paths under `-p1` & `-p2`, plus inconsistent `---`/`+++` refusal!
	spaceRenameWire := []byte(
		"diff --git a/my dir/old file.txt b/my dir/new file.txt\n" +
			"similarity index 100%\n" +
			"rename from my dir/old file.txt\n" +
			"rename to my dir/new file.txt\n",
	)
	spRenRep, err := ApplyWire(ctx, MemoryTargetSource(map[string]FileState{
		"my dir/old file.txt": {Present: true, Content: []byte("content\n")},
	}), nil, spaceRenameWire, DefaultApplyOptions())
	if err != nil || spRenRep.Paths[0].OldPath != "my dir/old file.txt" || spRenRep.Paths[0].NewPath != "my dir/new file.txt" {
		t.Fatalf("space-path rename under -p1 failed: (%+v, %v)", spRenRep, err)
	}

	inconsistentRenameWire := []byte(
		"diff --git a/old.txt b/new.txt\n" +
			"similarity index 80%\n" +
			"rename from old.txt\n" +
			"rename to new.txt\n" +
			"--- a/old.txt\n" +
			"+++ b/wrong_name.txt\n" +
			"@@ -1,1 +1,1 @@\n" +
			"-a\n" +
			"+b\n",
	)
	if _, err := ApplyWire(ctx, MemoryTargetSource(map[string]FileState{
		"old.txt": {Present: true, Content: []byte("a\n")},
	}), nil, inconsistentRenameWire, DefaultApplyOptions()); !errors.Is(err, ErrMalformedPatch) {
		t.Fatalf("expected ErrMalformedPatch for inconsistent rename ---/+++ label, got %v", err)
	}

	// 5. Space-containing filenames in `diff --git` (with hunks & multi-hunk `---`/`+++` body lines),
	//    traditional unified diffs, `-p0` creation with spaces, and inconsistent `new file` / `deleted file` labels!
	spaceModMultiHunkWire := []byte(
		"diff --git a/my dir/my file.txt b/my dir/my file.txt\n" +
			"index 1111111..2222222 100644\n" +
			"--- a/my dir/my file.txt\n" +
			"+++ b/my dir/my file.txt\n" +
			"@@ -1,2 +1,2 @@\n" +
			" hdr\n" +
			"--- foo bar\n" +
			"+++ baz qux\n" +
			"@@ -5,1 +5,1 @@\n" +
			"-tail\n" +
			"+TAIL\n",
	)
	u0Opts := DefaultApplyOptions()
	u0Opts.AllowZeroContext = true
	spModRep, err := ApplyWire(ctx, MemoryTargetSource(map[string]FileState{
		"my dir/my file.txt": {Present: true, Content: []byte("hdr\n-- foo bar\nmid1\nmid2\ntail\n")},
	}), nil, spaceModMultiHunkWire, u0Opts)
	if err != nil || spModRep.Paths[0].NewPath != "my dir/my file.txt" ||
		string(spModRep.Paths[0].ResultContent) != "hdr\n++ baz qux\nmid1\nmid2\nTAIL\n" {
		t.Fatalf("space-path multi-hunk mod failed: (%+v, %v)", spModRep, err)
	}

	tradSpaceWire := []byte(
		"--- a/my dir/trad file.txt 2024-05-01 12:30:00 +0000\n" +
			"+++ b/my dir/trad file.txt\trevision comment\n" +
			"@@ -1,1 +1,1 @@\n" +
			"-before\n" +
			"+after\n",
	)
	tradSpaceRep, err := ApplyWire(ctx, MemoryTargetSource(map[string]FileState{
		"my dir/trad file.txt": {Present: true, Content: []byte("before\n")},
	}), nil, tradSpaceWire, DefaultApplyOptions())
	if err != nil || tradSpaceRep.Paths[0].NewPath != "my dir/trad file.txt" || string(tradSpaceRep.Paths[0].ResultContent) != "after\n" {
		t.Fatalf("traditional space-path apply failed: (%+v, %v)", tradSpaceRep, err)
	}

	p0AddSpaceWire := []byte(
		"diff --git src/my file.txt dst/my file.txt\n" +
			"new file mode 100644\n" +
			"--- /dev/null\n" +
			"+++ dst/my file.txt\n" +
			"@@ -0,0 +1,1 @@\n" +
			"+created\n",
	)
	p0Opts := DefaultApplyOptions()
	p0Opts.StripComponents = 0
	p0AddRep, err := ApplyWire(ctx, MemoryTargetSource(nil), nil, p0AddSpaceWire, p0Opts)
	if err != nil || p0AddRep.Paths[0].NewPath != "dst/my file.txt" || string(p0AddRep.Paths[0].ResultContent) != "created\n" {
		t.Fatalf("-p0 creation with space path failed: (%+v, %v)", p0AddRep, err)
	}

	badNewFileWire := []byte(
		"diff --git a/foo.txt b/foo.txt\n" +
			"new file mode 100644\n" +
			"--- /dev/null\n" +
			"+++ b/bar.txt\n" +
			"@@ -0,0 +1,1 @@\n" +
			"+x\n",
	)
	if _, err := ApplyWire(ctx, MemoryTargetSource(nil), nil, badNewFileWire, DefaultApplyOptions()); !errors.Is(err, ErrMalformedPatch) {
		t.Fatalf("expected ErrMalformedPatch for inconsistent new file +++ label, got %v", err)
	}
}

func TestUnifiedTimestampSuffixAndEpochParsing(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-patch-apply-paths")

	for _, tc := range []struct {
		in   string
		want string
		ok   bool
	}{
		{"a/sub/created.txt\t1970-01-01 00:00:00.000000000 +0000", "a/sub/created.txt", true},
		{"a/my dir/trad file.txt 2024-05-01 12:30:00 +0000", "a/my dir/trad file.txt", true},
		{"a/file.txt 2024-05-01 12:30:00.5 +02:00", "a/file.txt", true},
		{"a/file.txt 2024-02-29 23:59:59 +0000", "a/file.txt", true},
		{"a/file.txt 2024-05-01 12:30:00.123456789012 +0000", "a/file.txt", true},
		{"a/file.txt 24-05-01 12:30:00", "a/file.txt", true},
		{"a/file.txt   2024-05-01 12:30:00", "a/file.txt", true},
		{"a/file \t2024-05-01 12:30:00 +0000", "a/file ", true},
		{"a/f.txt 1234 2024-05-01 12:30:00 +0000", "a/f.txt 1234", true},
		{"2024-05-01 12:30:00 +0000", "", false},
		{"   2024-05-01 12:30:00 +0000", "", false},
		{"a/2024-05-01 12:30:00", "", false},
		{"a/file.txt\trevision comment", "", false},
		{"a/file.txt 2024-02-30 12:30:00 +0000", "", false},
		{"a/file.txt 2024-05-01 24:00:00 +0000", "", false},
		{"a/file.txt 2024-05-01 12:30:00. +0000", "", false},
		{"a/file.txt 2024-05-01 12:30:00 +2500", "", false},
	} {
		got, ok := trimUnifiedTimestampSuffix(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Errorf("trimUnifiedTimestampSuffix(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}

	for _, tc := range []struct {
		in   string
		want bool
	}{
		{"a/f\t1970-01-01 00:00:00 +0000", true},
		{"a/f\t1970-01-01 00:00:00 -0000", true},
		{"a/f\t1970-01-01 00:00:00 -00:00", true},
		{"a/f\t1970-01-01 00:00:00.000000000 +0000", true},
		{"a/f\t1970-01-01 00:00:00.000000000000 +0000\r", true},
		{"a/f\t1969-12-31 19:00:00 -0500", true},
		{"a/f\t1969-12-31 18:30:00 -05:30", true},
		{"a/f\t1970-01-01 05:30:00.000 +05:30", true},
		{"a/f\t1970-01-01 00:00:00.000000001 +0000", false},
		{"a/f\t1970-01-01 00:00:00.0000000000001 +0000", false},
		{"a/f\t1970-01-01 00:00:00. +0000", false},
		{"a/f 1970-01-01 00:00:00 +0000", false},
		{"a/f\t1970-01-01 00:00:00", false},
		{"a/f\t1970-01-01 00:00:00 +0000 extra", false},
		{"a/f\t70-01-01 00:00:00 +0000", false},
		{"a/f\t2024-05-01 12:30:00 +0000", false},
	} {
		if got := isUnixEpochLabel(tc.in); got != tc.want {
			t.Errorf("isUnixEpochLabel(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestPropertyRecountWireIdempotentAndExactRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-patch-apply-recount")

	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		nCtxBefore := rapid.IntRange(0, 3).Draw(rt, "nCtxBefore")
		nDel := rapid.IntRange(0, 4).Draw(rt, "nDel")
		nAdd := rapid.IntRange(0, 4).Draw(rt, "nAdd")
		if nDel == 0 && nAdd == 0 {
			nAdd = 1
		}
		nCtxAfter := rapid.IntRange(0, 3).Draw(rt, "nCtxAfter")
		bogusOld := rapid.IntRange(0, 99).Draw(rt, "bogusOld")
		bogusNew := rapid.IntRange(0, 99).Draw(rt, "bogusNew")

		var sb strings.Builder
		sb.WriteString("diff --git a/p.txt b/p.txt\n--- a/p.txt\n+++ b/p.txt\n")
		sb.WriteString(fmt.Sprintf("@@ -1,%d +1,%d @@ heading\n", bogusOld, bogusNew))
		for i := range nCtxBefore {
			sb.WriteString(fmt.Sprintf(" pre_%d\n", i))
		}
		for i := range nDel {
			sb.WriteString(fmt.Sprintf("-del_%d\n", i))
		}
		for i := range nAdd {
			sb.WriteString(fmt.Sprintf("+add_%d\n", i))
		}
		for i := range nCtxAfter {
			sb.WriteString(fmt.Sprintf(" post_%d\n", i))
		}

		once := RecountWire([]byte(sb.String()))
		twice := RecountWire(once)
		if !bytes.Equal(once, twice) {
			rt.Fatalf("RecountWire not idempotent:\nonce:\n%s\ntwice:\n%s", once, twice)
		}
		parsed, err := Parse(ctx, once, DefaultParseOptions())
		if err != nil || len(parsed.Files) != 1 || len(parsed.Files[0].Hunks) != 1 {
			rt.Fatalf("strict Parse after RecountWire failed: %v\n%s", err, once)
		}
		h := parsed.Files[0].Hunks[0]
		if h.OldCount != nCtxBefore+nDel+nCtxAfter || h.NewCount != nCtxBefore+nAdd+nCtxAfter {
			rt.Fatalf("recounted counts = (%d, %d), want (%d, %d)", h.OldCount, h.NewCount, nCtxBefore+nDel+nCtxAfter, nCtxBefore+nAdd+nCtxAfter)
		}
	})
}
