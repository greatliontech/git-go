package objpolicy_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/objpolicy"
)

func TestAll48BuiltInObjectChecksAndProfiles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	ids := objpolicy.BuiltInCheckIDs()
	if len(ids) != 48 {
		t.Fatalf("len(BuiltInCheckIDs()) = %d, want 48", len(ids))
	}
	catIds := objpolicy.Catalog().IDs()
	if len(catIds) != 48 {
		t.Fatalf("len(Catalog().IDs()) = %d, want 48", len(catIds))
	}

	hex := strings.Repeat("1", 40)
	nonZeroRaw := string(bytes.Repeat([]byte{1}, 20))
	zeroRaw := string(bytes.Repeat([]byte{0}, 20))

	cases := []struct {
		id      check.ID
		wantSev check.Severity
		decl    string
		payload string
	}{
		{objpolicy.CheckUnknownType, check.SeverityError, "bogus", "x"},
		{objpolicy.CheckExtraHeaderEntry, check.SeverityIgnore, "tag", "object " + hex + "\ntype commit\ntag v1\ntagger A <a@b> 0 +0000\nextra val\n\nmsg\n"},
		{objpolicy.CheckBadTree, check.SeverityError, "tree", "100644 no_nul"},
		{objpolicy.CheckEmptyName, check.SeverityWarning, "tree", "100644 \x00" + nonZeroRaw},
		{objpolicy.CheckFullPathname, check.SeverityWarning, "tree", "100644 a/b\x00" + nonZeroRaw},
		{objpolicy.CheckHasDot, check.SeverityWarning, "tree", "100644 .\x00" + nonZeroRaw},
		{objpolicy.CheckHasDotdot, check.SeverityWarning, "tree", "100644 ..\x00" + nonZeroRaw},
		{objpolicy.CheckHasDotgit, check.SeverityWarning, "tree", "100644 .git\x00" + nonZeroRaw},
		{objpolicy.CheckLargePathname, check.SeverityWarning, "tree", "100644 " + strings.Repeat("a", 4097) + "\x00" + nonZeroRaw},
		{objpolicy.CheckNullSha1, check.SeverityWarning, "tree", "100644 file\x00" + zeroRaw},
		{objpolicy.CheckZeroPaddedFilemode, check.SeverityWarning, "tree", "040000 dir\x00" + nonZeroRaw},
		{objpolicy.CheckBadFilemode, check.SeverityInfo, "tree", "100664 file\x00" + nonZeroRaw},
		{objpolicy.CheckDuplicateEntries, check.SeverityError, "tree", "100644 a\x00" + nonZeroRaw + "100644 a\x00" + nonZeroRaw},
		{objpolicy.CheckTreeNotSorted, check.SeverityError, "tree", "100644 b\x00" + nonZeroRaw + "100644 a\x00" + nonZeroRaw},
		{objpolicy.CheckGitmodulesSymlink, check.SeverityError, "tree", "120000 .gitmodules\x00" + nonZeroRaw},
		{objpolicy.CheckGitattributesSymlink, check.SeverityInfo, "tree", "120000 .gitattributes\x00" + nonZeroRaw},
		{objpolicy.CheckGitignoreSymlink, check.SeverityInfo, "tree", "120000 .gitignore\x00" + nonZeroRaw},
		{objpolicy.CheckMailmapSymlink, check.SeverityInfo, "tree", "120000 .mailmap\x00" + nonZeroRaw},
		{objpolicy.CheckNulInHeader, check.SeverityFatal, "commit", "tree " + hex + "\x00\n\n"},
		{objpolicy.CheckUnterminatedHeader, check.SeverityFatal, "commit", "tree " + hex},
		{objpolicy.CheckMissingTree, check.SeverityError, "commit", "author A <a@b> 0 +0000\n\n"},
		{objpolicy.CheckBadTreeSha1, check.SeverityError, "commit", "tree badhex\n\n"},
		{objpolicy.CheckBadParentSha1, check.SeverityError, "commit", "tree " + hex + "\nparent badhex\n\n"},
		{objpolicy.CheckMissingAuthor, check.SeverityError, "commit", "tree " + hex + "\ncommitter A <a@b> 0 +0000\n\n"},
		{objpolicy.CheckMultipleAuthors, check.SeverityError, "commit", "tree " + hex + "\nauthor A <a@b> 0 +0000\nauthor B <b@c> 0 +0000\ncommitter A <a@b> 0 +0000\n\n"},
		{objpolicy.CheckMissingCommitter, check.SeverityError, "commit", "tree " + hex + "\nauthor A <a@b> 0 +0000\n\n"},
		{objpolicy.CheckMissingNameBeforeEmail, check.SeverityError, "commit", "tree " + hex + "\nauthor <a@b> 0 +0000\ncommitter A <a@b> 0 +0000\n\n"},
		{objpolicy.CheckMissingSpaceBeforeEmail, check.SeverityError, "commit", "tree " + hex + "\nauthor A<a@b> 0 +0000\ncommitter A <a@b> 0 +0000\n\n"},
		{objpolicy.CheckBadName, check.SeverityError, "commit", "tree " + hex + "\nauthor A > B <a@b> 0 +0000\ncommitter A <a@b> 0 +0000\n\n"},
		{objpolicy.CheckMissingEmail, check.SeverityError, "commit", "tree " + hex + "\nauthor A 0 +0000\ncommitter A <a@b> 0 +0000\n\n"},
		{objpolicy.CheckBadEmail, check.SeverityError, "commit", "tree " + hex + "\nauthor A <a<b@c> 0 +0000\ncommitter A <a@b> 0 +0000\n\n"},
		{objpolicy.CheckMissingSpaceBeforeDate, check.SeverityError, "commit", "tree " + hex + "\nauthor A <a@b>0 +0000\ncommitter A <a@b> 0 +0000\n\n"},
		{objpolicy.CheckBadDate, check.SeverityError, "commit", "tree " + hex + "\nauthor A <a@b> -1 +0000\ncommitter A <a@b> 0 +0000\n\n"},
		{objpolicy.CheckZeroPaddedDate, check.SeverityError, "commit", "tree " + hex + "\nauthor A <a@b> 01 +0000\ncommitter A <a@b> 0 +0000\n\n"},
		{objpolicy.CheckBadDateOverflow, check.SeverityError, "commit", "tree " + hex + "\nauthor A <a@b> 9223372036854775808 +0000\ncommitter A <a@b> 0 +0000\n\n"},
		{objpolicy.CheckBadTimezone, check.SeverityError, "commit", "tree " + hex + "\nauthor A <a@b> 0 +000\ncommitter A <a@b> 0 +0000\n\n"},
		{objpolicy.CheckNulInCommit, check.SeverityWarning, "commit", "tree " + hex + "\nauthor A <a@b> 0 +0000\ncommitter A <a@b> 0 +0000\n\nmsg\x00"},
		{objpolicy.CheckMissingObject, check.SeverityError, "tag", "type commit\ntag v1\n\n"},
		{objpolicy.CheckBadObjectSha1, check.SeverityError, "tag", "object badhex\ntype commit\ntag v1\n\n"},
		{objpolicy.CheckMissingTypeEntry, check.SeverityError, "tag", "object " + hex + "\ntag v1\n\n"},
		{objpolicy.CheckMissingType, check.SeverityError, "tag", "object " + hex + "\ntype "},
		{objpolicy.CheckBadType, check.SeverityError, "tag", "object " + hex + "\ntype bogus\ntag v1\ntagger A <a@b> 0 +0000\n\n"},
		{objpolicy.CheckMissingTagEntry, check.SeverityError, "tag", "object " + hex + "\ntype commit\ntagger A <a@b> 0 +0000\n\n"},
		{objpolicy.CheckMissingTag, check.SeverityError, "tag", "object " + hex + "\ntype commit\ntag "},
		{objpolicy.CheckBadTagName, check.SeverityInfo, "tag", "object " + hex + "\ntype commit\ntag ..bad\ntagger A <a@b> 0 +0000\n\n"},
		{objpolicy.CheckMissingTaggerEntry, check.SeverityInfo, "tag", "object " + hex + "\ntype commit\ntag v1\n\n"},
		{objpolicy.CheckBadGpgsig, check.SeverityError, "tag", "object " + hex + "\ntype commit\ntag v1\ntagger A <a@b> 0 +0000\ngpgsig -----BEGIN PGP"},
		{objpolicy.CheckBadHeaderContinuation, check.SeverityError, "commit", "tree " + hex + "\nauthor A <a@b> 0 +0000\ncommitter A <a@b> 0 +0000\n continued\n\n"},
	}

	seen := make(map[check.ID]bool, len(cases))
	for _, tc := range cases {
		seen[tc.id] = true
		gotSev, ok := objpolicy.DefaultCheckSeverity(tc.id)
		if !ok || gotSev != tc.wantSev {
			t.Fatalf("%s: DefaultCheckSeverity = (%v, %v), want (%v, true)", tc.id, gotSev, ok, tc.wantSev)
		}

		// Promote every non-fatal check to error so even Default=ignore emits and refuses.
		pol := objpolicy.DefaultOptions()
		if tc.wantSev != check.SeverityFatal {
			pol.Overrides = map[check.ID]check.Severity{tc.id: check.SeverityError}
		} else {
			badPol := objpolicy.DefaultOptions()
			badPol.Overrides = map[check.ID]check.Severity{tc.id: check.SeverityWarning}
			if err := objpolicy.ValidateSeverityPolicy(badPol); !errors.Is(err, check.ErrInvalidOptions) {
				t.Fatalf("%s: expected demoting fatal check to fail ValidateSeverityPolicy, got %v", tc.id, err)
			}
		}
		rep, err := objpolicy.CheckRawObject(ctx, object.SHA1, []byte(tc.decl), object.NewStringContent(tc.payload), pol)
		if err != nil {
			t.Fatalf("%s: CheckRawObject: %v", tc.id, err)
		}
		findings := rep.FindingsFor(tc.id)
		if len(findings) == 0 {
			t.Fatalf("%s: expected finding in %+v", tc.id, rep.Findings)
		}
		if findings[0].DefaultSeverity != tc.wantSev {
			t.Fatalf("%s: DefaultSeverity = %v, want %v", tc.id, findings[0].DefaultSeverity, tc.wantSev)
		}
		var fInv *object.InvalidObjectError
		if fErr := objpolicy.FirstRefusingFindingError(rep); !errors.As(fErr, &fInv) {
			t.Fatalf("%s: FirstRefusingFindingError = (%+v, %v), want InvalidObjectError", tc.id, fInv, fErr)
		}
		if tc.decl != "bogus" {
			kind, err := object.ParseKind(tc.decl)
			if err != nil {
				t.Fatalf("ParseKind(%q): %v", tc.decl, err)
			}
			id, err := object.ComputeID(ctx, object.SHA1, kind, object.NewStringContent(tc.payload))
			if err != nil {
				t.Fatalf("ComputeID(%s): %v", tc.id, err)
			}
			lazyObj, err := object.NewLazyObject(id, kind, object.NewStringContent(tc.payload), nil)
			if err != nil {
				t.Fatalf("NewLazyObject(%s): %v", tc.id, err)
			}
			valErr := objpolicy.Validate(ctx, lazyObj, pol)
			var inv *object.InvalidObjectError
			if errors.As(valErr, &inv) {
				if inv.ID != id {
					t.Fatalf("%s: Validate InvalidObjectError ID = %v, want %v", tc.id, inv.ID, id)
				}
			} else if !errors.Is(valErr, object.ErrMalformedObject) {
				t.Fatalf("%s: Validate = %v, want ErrInvalidObject or ErrMalformedObject", tc.id, valErr)
			}
		}
	}
	for _, id := range ids {
		if !seen[id] {
			t.Fatalf("built-in check ID %q missing from exhaustive table", id)
		}
	}

	var typedNilInv *objpolicy.InvalidObjectError
	var dstObjInv *object.InvalidObjectError
	if typedNilInv.Error() != object.ErrInvalidObject.Error() {
		t.Fatalf("typed-nil *objpolicy.InvalidObjectError.Error() = %q, want %q", typedNilInv.Error(), object.ErrInvalidObject.Error())
	}
	if errors.Is(typedNilInv, object.ErrInvalidObject) || errors.As(typedNilInv, &dstObjInv) || dstObjInv != nil {
		t.Fatalf("typed-nil *objpolicy.InvalidObjectError matched errors.Is/As: dst=%#v", dstObjInv)
	}
	if typedNilInv.As((**object.InvalidObjectError)(nil)) {
		t.Fatalf("typed-nil *objpolicy.InvalidObjectError.As(nil target) = true")
	}
	nonNilInv := &objpolicy.InvalidObjectError{Check: "badTimezone", Detail: "bad"}
	if nonNilInv.As((**object.InvalidObjectError)(nil)) {
		t.Fatalf("non-nil *objpolicy.InvalidObjectError.As(nil target) = true")
	}
	if typedNilInv.Kind() != "" || nonNilInv.Kind() != object.ErrInvalidObject {
		t.Fatalf("InvalidObjectError.Kind() = (%q, %q), want (\"\", %q)", typedNilInv.Kind(), nonNilInv.Kind(), object.ErrInvalidObject)
	}
}
