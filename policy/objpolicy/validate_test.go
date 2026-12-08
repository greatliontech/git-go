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

func TestValidateConfigNonCanonicalModesAndCustomRules(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	b1 := mustBlob(t, object.SHA1, "hello\n")
	eGood, _ := object.NewEntry("README.md", object.ModeRegular, b1)
	goodTree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{eGood})

	plainDefCfg := objpolicy.DefaultOptions()
	defaultCfg := objpolicy.GitDefaultOptions()
	strictCfg := objpolicy.StrictFsckOptions()
	if plainDefCfg.Strict || len(plainDefCfg.Overrides) != 0 || plainDefCfg.LargePathnameLimit != objpolicy.DefaultLargePathnameLimit || plainDefCfg.Registry != nil {
		t.Fatalf("unexpected DefaultOptions: %+v", plainDefCfg)
	}
	if defaultCfg.Strict || defaultCfg.LargePathnameLimit != objpolicy.DefaultLargePathnameLimit ||
		defaultCfg.Overrides[objpolicy.CheckHasDotgit] != check.SeverityError ||
		defaultCfg.Overrides[objpolicy.CheckLargePathname] != check.SeverityError {
		t.Fatalf("unexpected GitDefaultOptions: %+v", defaultCfg)
	}
	if !strictCfg.Strict || strictCfg.LargePathnameLimit != objpolicy.DefaultLargePathnameLimit ||
		strictCfg.Overrides[objpolicy.CheckBadTagName] != check.SeverityError ||
		strictCfg.Overrides[objpolicy.CheckMissingTaggerEntry] != check.SeverityError {
		t.Fatalf("unexpected StrictFsckOptions: %+v", strictCfg)
	}

	cfgZeroOnDefault := objpolicy.GitDefaultOptions()
	cfgZeroOnDefault.LargePathnameLimit = 0
	if err := objpolicy.Validate(ctx, goodTree, cfgZeroOnDefault); !errors.Is(err, object.ErrInvalidObject) {
		t.Fatalf("Validate with GitDefaultOptions and LargePathnameLimit=0 = %v, want ErrInvalidObject", err)
	}
	if err := objpolicy.Validate(ctx, goodTree, objpolicy.Options{LargePathnameLimit: 0}); err != nil {
		t.Fatalf("Validate with policy-only LargePathnameLimit=0 (warning severity) = %v, want nil", err)
	}
	if err := objpolicy.Validate(ctx, goodTree, objpolicy.Options{LargePathnameLimit: -1}); !errors.Is(err, check.ErrInvalidOptions) {
		t.Fatalf("Validate with LargePathnameLimit=-1 = %v, want check.ErrInvalidOptions", err)
	}
	if err := objpolicy.Validate(ctx, goodTree, objpolicy.Options{
		LargePathnameLimit: 0,
		Overrides:          map[check.ID]check.Severity{objpolicy.CheckLargePathname: check.SeverityError},
	}); !errors.Is(err, object.ErrInvalidObject) {
		t.Fatalf("Validate with LargePathnameLimit=0 and error override = %v, want ErrInvalidObject", err)
	}
	if err := objpolicy.Validate(ctx, goodTree, objpolicy.Options{
		LargePathnameLimit: 0,
		Strict:             true,
	}); !errors.Is(err, object.ErrInvalidObject) {
		t.Fatalf("Validate with LargePathnameLimit=0 and Strict=true = %v, want ErrInvalidObject", err)
	}

	dotGitEntryForOv, _ := object.NewEntry(".git", object.ModeRegular, b1)
	dotGitTreeForOv, _ := object.NewTree(ctx, object.SHA1, []object.Entry{dotGitEntryForOv})
	symModEntryForOv, _ := object.NewEntry(".gitmodules", object.ModeSymlink, b1)
	symModTreeForOv, _ := object.NewTree(ctx, object.SHA1, []object.Entry{symModEntryForOv})
	nulCommitForOv, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      goodTree,
		Author:    object.Identity{Name: "A", Email: "a@b", When: object.RecordedTime{Seconds: -5}},
		Committer: object.Identity{Name: "A", Email: "a@b", When: object.RecordedTime{Seconds: 0}},
		Message:   object.NewStringContent("body\x00nul\n"),
	})
	if err != nil {
		t.Fatalf("NewCommit(nulCommitForOv): %v", err)
	}
	badTagForOv, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  b1,
		Name:    "..invalid",
		Message: object.NewStringContent("tag\n"),
	})
	if err != nil {
		t.Fatalf("NewTag(badTagForOv): %v", err)
	}
	for _, rejectedObj := range []object.Object{dotGitTreeForOv, symModTreeForOv, nulCommitForOv, badTagForOv} {
		if err := objpolicy.Validate(ctx, rejectedObj, strictCfg); !errors.Is(err, object.ErrInvalidObject) {
			t.Fatalf("Validate(%v) under strictCfg = %v, want ErrInvalidObject", rejectedObj.Kind(), err)
		}
	}
	ovCfg := objpolicy.StrictFsckOptions()
	ovCfg.Overrides = map[check.ID]check.Severity{
		objpolicy.CheckHasDotgit:          check.SeverityIgnore,
		objpolicy.CheckGitmodulesSymlink:  check.SeverityWarning,
		objpolicy.CheckLargePathname:      check.SeverityIgnore,
		objpolicy.CheckBadDate:            check.SeverityIgnore,
		objpolicy.CheckNulInCommit:        check.SeverityWarning,
		objpolicy.CheckBadTagName:         check.SeverityIgnore,
		objpolicy.CheckMissingTaggerEntry: check.SeverityIgnore,
	}
	ovCfg.LargePathnameLimit = 1
	for _, allowedObj := range []object.Object{dotGitTreeForOv, symModTreeForOv, nulCommitForOv, badTagForOv} {
		if err := objpolicy.Validate(ctx, allowedObj, ovCfg); err != nil {
			t.Fatalf("Validate(%v) with demoting Overrides = %v, want nil", allowedObj.Kind(), err)
		}
	}

	rawID := b1.ID().RawBytes()
	buildRawTree := func(entries ...struct {
		mode string
		name string
	}) object.Object {
		var buf bytes.Buffer
		for _, e := range entries {
			buf.WriteString(e.mode)
			buf.WriteByte(' ')
			buf.WriteString(e.name)
			buf.WriteByte(0)
			buf.Write(rawID)
		}
		id, err := object.ComputeID(ctx, object.SHA1, object.KindTree, object.NewBytesContent(buf.Bytes()))
		if err != nil {
			t.Fatalf("ComputeID rawTree: %v", err)
		}
		obj, err := object.NewLazyObject(id, object.KindTree, object.NewBytesContent(buf.Bytes()), nil)
		if err != nil {
			t.Fatalf("NewLazyObject rawTree: %v", err)
		}
		return obj
	}

	for _, tc := range []struct {
		name      string
		earlyMode string
		badMode   string
		badName   string
		wantCheck check.ID
	}{
		{"dotgit_after_100664", "100664", "100644", ".git", objpolicy.CheckHasDotgit},
		{"ntfs_dotgit_after_0100644", "0100644", "100644", "git~1", objpolicy.CheckHasDotgit},
		{"symlink_gitmodules_after_100664", "100664", "120000", ".gitmodules", objpolicy.CheckGitmodulesSymlink},
		{"large_pathname_after_100664", "100664", "100644", strings.Repeat("z", 4097), objpolicy.CheckLargePathname},
	} {
		rawTree := buildRawTree(
			struct{ mode, name string }{tc.earlyMode, "a_noncanonical"},
			struct{ mode, name string }{tc.badMode, tc.badName},
		)
		var inv *object.InvalidObjectError
		err := objpolicy.Validate(ctx, rawTree, defaultCfg)
		wantSecondOffset := uint64(len(tc.earlyMode) + 1 + len("a_noncanonical") + 1 + object.SHA1.RawSize())
		if !errors.As(err, &inv) || inv.ID != rawTree.ID() || inv.Check != string(tc.wantCheck) || inv.Field != tc.badName || inv.Offset != wantSecondOffset {
			t.Fatalf("%s: Validate = (%+v, %v), want id=%v check=%v field=%q offset=%d", tc.name, inv, err, rawTree.ID(), tc.wantCheck, tc.badName, wantSecondOffset)
		}
		strictTreePol := objpolicy.DefaultOptions()
		strictTreePol.Strict = true
		rawTreeRep, err := objpolicy.CheckRawObject(ctx, object.SHA1, []byte("tree"), rawTree, strictTreePol)
		if err != nil {
			t.Fatalf("%s: CheckRawObject: %v", tc.name, err)
		}
		var invTreeRaw *object.InvalidObjectError
		if err := objpolicy.FirstRefusingFindingError(rawTreeRep); !errors.As(err, &invTreeRaw) || invTreeRaw.Offset == 0 && len(rawTreeRep.Findings) > 0 && rawTreeRep.Findings[0].Offset != 0 {
			t.Fatalf("%s: FirstRefusingFindingError = (%+v, %v)", tc.name, invTreeRaw, err)
		}
	}

	reg := objpolicy.DefaultRegistry().Clone()
	const checkNoSecret check.ID = "customNoSecretToken"
	if err := reg.Register(objpolicy.RuleSpec{
		CheckID:  checkNoSecret,
		Severity: check.SeverityError,
		Kinds:    []object.Kind{object.KindBlob},
		CheckRaw: func(_ context.Context, _ object.Format, _ object.Kind, raw []byte) []objpolicy.RuleFinding {
			idx := bytes.Index(raw, []byte("SECRET_TOKEN"))
			if idx < 0 {
				return nil
			}
			return []objpolicy.RuleFinding{{
				Field:  "blob",
				Offset: uint64(idx),
				Detail: "blob contains forbidden secret token",
			}}
		},
	}); err != nil {
		t.Fatalf("reg.Register: %v", err)
	}
	if !reg.HasCustomRulesFor(object.KindBlob) || len(reg.CustomRules()) != 1 {
		t.Fatalf("unexpected custom rule registry state")
	}
	if _, ok := reg.LookupCustomRule(checkNoSecret); !ok {
		t.Fatalf("LookupCustomRule(%q) = false, want true", checkNoSecret)
	}
	if err := reg.Register(objpolicy.RuleSpec{CheckID: checkNoSecret, Severity: check.SeverityError}); !errors.Is(err, check.ErrInvalidOptions) {
		t.Fatalf("duplicate Register = %v, want check.ErrInvalidOptions", err)
	}
	if err := reg.Register(objpolicy.RuleSpec{CheckID: objpolicy.CheckBadTree, Severity: check.SeverityError}); !errors.Is(err, check.ErrInvalidOptions) {
		t.Fatalf("built-in collision Register = %v, want check.ErrInvalidOptions", err)
	}

	secretBlob := mustBlob(t, object.SHA1, "hello SECRET_TOKEN world\n")
	customCfg := objpolicy.GitDefaultOptions()
	customCfg.Registry = reg

	var invCustom *object.InvalidObjectError
	if err := objpolicy.Validate(ctx, secretBlob, customCfg); !errors.As(err, &invCustom) ||
		invCustom.ID != secretBlob.ID() ||
		invCustom.Check != string(checkNoSecret) ||
		invCustom.Field != "blob" ||
		invCustom.Offset != 6 ||
		invCustom.Detail != "blob contains forbidden secret token" {
		t.Fatalf("Validate(secretBlob) = (%+v, %v), want check=%v field=blob offset=6 detail", invCustom, err, checkNoSecret)
	}
	rawRep, err := objpolicy.CheckRawObject(ctx, object.SHA1, []byte("blob"), object.NewStringContent("hello SECRET_TOKEN world\n"), customCfg)
	if err != nil {
		t.Fatalf("CheckRawObject(secretBlob): %v", err)
	}
	var invRawCustom *object.InvalidObjectError
	if err := objpolicy.FirstRefusingFindingError(rawRep); !errors.As(err, &invRawCustom) ||
		invRawCustom.Check != string(checkNoSecret) ||
		invRawCustom.Offset != 6 ||
		invRawCustom.Detail != "blob contains forbidden secret token" {
		t.Fatalf("FirstRefusingFindingError(rawRep) = (%+v, %v)", invRawCustom, err)
	}
	if err := objpolicy.Validate(ctx, b1, customCfg); err != nil {
		t.Fatalf("Validate(clean blob) = %v, want nil", err)
	}

	warnCustomPol := objpolicy.DefaultOptions()
	warnCustomPol.Registry = reg
	warnCustomPol.Overrides = map[check.ID]check.Severity{checkNoSecret: check.SeverityWarning}
	chkRep, err := objpolicy.CheckRawObject(ctx, object.SHA1, []byte("blob"), secretBlob, warnCustomPol)
	if err != nil || chkRep.Passed() || len(chkRep.Findings) != 1 || chkRep.Findings[0].EffectiveSeverity != check.SeverityWarning {
		t.Fatalf("CheckRawObject(warnCustomPol) = (%+v, %v)", chkRep, err)
	}
	if err := objpolicy.Validate(ctx, secretBlob, warnCustomPol); err != nil {
		t.Fatalf("Validate(warnCustomPol) = %v, want nil", err)
	}

	wrapped := objpolicy.WrapStore(newStubStore(object.SHA1), customCfg)
	if err := wrapped.Persist(ctx, secretBlob); !errors.Is(err, object.ErrInvalidObject) {
		t.Fatalf("WrapStore.Persist(secretBlob) = %v, want ErrInvalidObject", err)
	}
	if err := wrapped.Persist(ctx, b1); err != nil {
		t.Fatalf("WrapStore.Persist(clean blob) = %v, want nil", err)
	}
}
