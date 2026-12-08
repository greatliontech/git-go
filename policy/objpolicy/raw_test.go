package objpolicy_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/objpolicy"
)

func TestRawChecks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	if err := objpolicy.ValidateSeverityPolicy(objpolicy.Options{
		Overrides: map[check.ID]check.Severity{"bogusCheck": check.SeverityError},
	}); !errors.Is(err, check.ErrInvalidOptions) {
		t.Fatalf("ValidateSeverityPolicy unknown check err = %v, want check.ErrInvalidOptions", err)
	}
	if err := objpolicy.ValidateSeverityPolicy(objpolicy.Options{
		Overrides: map[check.ID]check.Severity{objpolicy.CheckNulInHeader: check.SeverityIgnore},
	}); !errors.Is(err, check.ErrInvalidOptions) {
		t.Fatalf("ValidateSeverityPolicy demote fatal err = %v, want check.ErrInvalidOptions", err)
	}

	basePol := objpolicy.DefaultOptions()

	unknownRep, err := objpolicy.CheckRawObject(ctx, object.SHA1, []byte("bogustype"), object.NewStringContent("abc"), basePol)
	if err != nil {
		t.Fatalf("CheckRawObject unknownType: %v", err)
	}
	if findings := unknownRep.FindingsFor(objpolicy.CheckUnknownType); len(findings) != 1 {
		t.Fatalf("unexpected unknownType findings: %+v", findings)
	}
	if findings := unknownRep.FindingsFor(objpolicy.CheckBadTree); len(findings) != 0 {
		t.Fatalf("expected no badTree finding on unknownType, got %+v", findings)
	}

	sha1ZeroRaw := bytes.Repeat([]byte{0}, 20)
	var rawTreeBuf bytes.Buffer
	rawTreeBuf.WriteString("040000 dir\x00")
	rawTreeBuf.Write(sha1ZeroRaw)
	rawTreeBuf.WriteString("100644 .git\x00")
	rawTreeBuf.Write(sha1ZeroRaw)

	treeRep, err := objpolicy.CheckRawObject(ctx, object.SHA1, []byte("tree"), object.NewBytesContent(rawTreeBuf.Bytes()), basePol)
	if err != nil {
		t.Fatalf("CheckRawObject tree: %v", err)
	}
	if treeRep.Passed() {
		t.Fatalf("expected raw tree with zero-padded mode, null sha1, and .git to fail Passed()")
	}
	foundChecks := make(map[check.ID]bool)
	for _, f := range treeRep.Findings {
		foundChecks[f.Check] = true
	}
	for _, expected := range []check.ID{objpolicy.CheckZeroPaddedFilemode, objpolicy.CheckNullSha1, objpolicy.CheckHasDotgit} {
		if !foundChecks[expected] {
			t.Fatalf("expected finding %v in %+v", expected, treeRep.Findings)
		}
	}
	if foundChecks[objpolicy.CheckLargePathname] {
		t.Fatalf("unexpected CheckLargePathname under DefaultOptions: %+v", treeRep.Findings)
	}

	// Zero-value Options has LargePathnameLimit == 0, flagging non-empty tree entry names.
	zeroLimitTreeRep, err := objpolicy.CheckRawObject(ctx, object.SHA1, []byte("tree"), object.NewBytesContent(rawTreeBuf.Bytes()), objpolicy.Options{})
	if err != nil {
		t.Fatalf("CheckRawObject zero-limit tree: %v", err)
	}
	if len(zeroLimitTreeRep.FindingsFor(objpolicy.CheckLargePathname)) == 0 {
		t.Fatalf("expected CheckLargePathname on non-empty tree entries when LargePathnameLimit == 0, got %+v", zeroLimitTreeRep.Findings)
	}

	badCommitPayload := "tree 0000000000000000000000000000000000000000\n" +
		"author Alice <alice@example.com> 0100 +0000\n" +
		"author Second <second@example.com> 100 +99a\n" +
		"committer Alice <alice@example.com> 100 +99a\n\nBody\x00\n"
	strictCommitPol := objpolicy.DefaultOptions()
	strictCommitPol.Strict = true
	commitRep, err := objpolicy.CheckRawObject(ctx, object.SHA1, []byte("commit"), object.NewStringContent(badCommitPayload), strictCommitPol)
	if err != nil {
		t.Fatalf("CheckRawObject commit: %v", err)
	}
	commitChecks := make(map[check.ID]objpolicy.CheckFinding)
	for _, f := range commitRep.Findings {
		commitChecks[f.Check] = f
	}
	for _, expected := range []check.ID{objpolicy.CheckZeroPaddedDate, objpolicy.CheckMultipleAuthors, objpolicy.CheckBadTimezone, objpolicy.CheckNulInCommit} {
		if _, ok := commitChecks[expected]; !ok {
			t.Fatalf("expected commit finding %v in %+v", expected, commitRep.Findings)
		}
	}
	if f := commitChecks[objpolicy.CheckNulInCommit]; f.DefaultSeverity != check.SeverityWarning || f.EffectiveSeverity != check.SeverityError {
		t.Fatalf("strict CheckNulInCommit = %+v, want default=warning effective=error", f)
	}
	nonStrictCommitRep, err := objpolicy.CheckRawObject(ctx, object.SHA1, []byte("commit"), object.NewStringContent(badCommitPayload), basePol)
	if err != nil {
		t.Fatalf("CheckRawObject non-strict commit: %v", err)
	}
	for _, f := range nonStrictCommitRep.Findings {
		if f.Check == objpolicy.CheckNulInCommit && (f.DefaultSeverity != check.SeverityWarning || f.EffectiveSeverity != check.SeverityWarning) {
			t.Fatalf("non-strict CheckNulInCommit = %+v, want default=warning effective=warning", f)
		}
	}

	badTagPayload := "object 1111111111111111111111111111111111111111\n" +
		"type commit\n" +
		"tag invalid..tagname\n" +
		"extra value\n\nBody\n"
	tagPol := objpolicy.DefaultOptions()
	tagPol.Overrides = map[check.ID]check.Severity{
		objpolicy.CheckExtraHeaderEntry: check.SeverityWarning,
	}
	tagRep, err := objpolicy.CheckRawObject(
		ctx,
		object.SHA1,
		[]byte("tag"),
		object.NewStringContent(badTagPayload),
		tagPol,
	)
	if err != nil {
		t.Fatalf("CheckRawObject tag: %v", err)
	}
	tagChecks := make(map[check.ID]objpolicy.CheckFinding)
	for _, f := range tagRep.Findings {
		tagChecks[f.Check] = f
	}
	for _, expected := range []check.ID{objpolicy.CheckBadTagName, objpolicy.CheckMissingTaggerEntry, objpolicy.CheckExtraHeaderEntry} {
		if _, ok := tagChecks[expected]; !ok {
			t.Fatalf("expected tag finding %v in %+v", expected, tagRep.Findings)
		}
	}
	if f := tagChecks[objpolicy.CheckExtraHeaderEntry]; f.DefaultSeverity != check.SeverityIgnore || f.EffectiveSeverity != check.SeverityWarning {
		t.Fatalf("override CheckExtraHeaderEntry = %+v, want default=ignore effective=warning", f)
	}

	validHex := strings.Repeat("1", 40)
	for _, identCase := range []struct {
		line      string
		wantCheck check.ID
	}{
		{"A > B <a@b> 0 +0000", objpolicy.CheckBadName},
		{"<a@b> 0 +0000", objpolicy.CheckMissingNameBeforeEmail},
		{"A<a@b> 0 +0000", objpolicy.CheckMissingSpaceBeforeEmail},
		{"A <a<b@c> 0 +0000", objpolicy.CheckBadEmail},
		{"A <a@b>0 +0000", objpolicy.CheckMissingSpaceBeforeDate},
		{"A <a@b> 00 +0000", objpolicy.CheckZeroPaddedDate},
		{"A <a@b> 9223372036854775808 +0000", objpolicy.CheckBadDateOverflow},
		{"A <a@b> 0 +000", objpolicy.CheckBadTimezone},
		{"A <a@b> 0 *0000", objpolicy.CheckBadTimezone},
		{"A <a@b> 0 +000a", objpolicy.CheckBadTimezone},
	} {
		rawC := "tree " + validHex + "\nauthor " + identCase.line + "\ncommitter A <a@b> 0 +0000\n\nmsg\n"
		rep, err := objpolicy.CheckRawObject(ctx, object.SHA1, []byte("commit"), object.NewStringContent(rawC), basePol)
		if err != nil {
			t.Fatalf("CheckRawObject(%q): %v", identCase.line, err)
		}
		if len(rep.FindingsFor(identCase.wantCheck)) == 0 {
			t.Fatalf("CheckRawObject(%q) missing expected finding %v (findings=%+v)", identCase.line, identCase.wantCheck, rep.Findings)
		}
	}

	negPadCommitContent := object.NewStringContent("tree " + validHex + "\nauthor A <a@b> -01 +0000\ncommitter A <a@b> -9223372036854775808 +0000\n\nmsg\n")
	if rep, err := objpolicy.CheckRawObject(ctx, object.SHA1, []byte("commit"), negPadCommitContent, basePol); err != nil || len(rep.Findings) != 2 || rep.Findings[0].Check != objpolicy.CheckBadDate {
		t.Fatalf("CheckRawObject(negPadCommitContent) = (%+v, %v)", rep.Findings, err)
	}

	eofContent := &errContent{openErr: io.ErrUnexpectedEOF}
	if _, err := objpolicy.CheckRawObject(ctx, object.SHA1, []byte("blob"), eofContent, basePol); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("CheckRawObject(eofContent) = %v, want io.ErrUnexpectedEOF", err)
	}
	cancelReadContent := &errContent{openErr: context.Canceled}
	if _, err := objpolicy.CheckRawObject(ctx, object.SHA1, []byte("commit"), cancelReadContent, basePol); !errors.Is(err, context.Canceled) {
		t.Fatalf("CheckRawObject(cancelReadContent) = %v, want context.Canceled", err)
	}

	for _, tc := range []struct {
		text     string
		wantNorm object.Mode
		wantOK   bool
	}{
		{"100644", object.ModeRegular, true},
		{"100755", object.ModeExecutable, true},
		{"120000", object.ModeSymlink, true},
		{"120755", object.ModeSymlink, true},
		{"40000", object.ModeDir, true},
		{"040755", object.ModeDir, true},
		{"160000", object.ModeGitlink, true},
		{"0", 0, true},
		{"", 0, false},
		{"100648", 0, false},
		{"999999", 0, false},
	} {
		_, gotNorm, gotOK := objpolicy.ParseRawTreeMode(tc.text)
		if gotOK != tc.wantOK || gotNorm != tc.wantNorm {
			t.Fatalf("ParseRawTreeMode(%q) = (norm=%v, ok=%v), want (norm=%v, ok=%v)", tc.text, gotNorm, gotOK, tc.wantNorm, tc.wantOK)
		}
	}
}

func FuzzCheckRawObject(f *testing.F) {
	f.Add([]byte("tree 0000000000000000000000000000000000000000\n\nmsg\n"))
	f.Add([]byte("object 1111111111111111111111111111111111111111\ntype commit\ntag v1\n\n"))

	f.Fuzz(func(t *testing.T, rawPayload []byte) {
		pol := objpolicy.DefaultOptions()
		for _, decl := range [][]byte{[]byte("blob"), []byte("tree"), []byte("commit"), []byte("tag")} {
			rep, err := objpolicy.CheckRawObject(context.Background(), object.SHA1, decl, object.NewBytesContent(rawPayload), pol)
			if err != nil {
				t.Fatalf("CheckRawObject unexpected operational error: %v", err)
			}
			_ = rep.Passed()
		}
	})
}
