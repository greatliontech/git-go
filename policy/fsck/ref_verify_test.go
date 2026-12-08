package fsck_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/policy/fsck"
	"github.com/greatliontech/git-go/policy/refpolicy"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/namespace"
	"github.com/greatliontech/git-go/reference/partition"
	"github.com/greatliontech/git-go/stores/reference/files"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestVerifyCommonChecksAndPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-reference-verify", "REQ-reference-verify-common", "REQ-reference-verify-ending")

	defOpts := fsck.DefaultRefVerifyOptions()
	assertPanics(t, "Verify nil ctx", func() {
		_, _ = fsck.VerifyRefs(nil, &minimalStore{format: object.SHA1}, check.Policy{}, defOpts) //nolint:staticcheck // intentional misuse test
	})
	assertPanics(t, "Verify nil store", func() {
		_, _ = fsck.VerifyRefs(context.Background(), nil, check.Policy{}, defOpts)
	})
	assertPanics(t, "VerifyResolved nil ctx", func() {
		rp, _ := fsck.ResolveRefPolicy(check.Policy{})
		_, _ = fsck.VerifyRefsResolved(nil, &minimalStore{format: object.SHA1}, rp, defOpts) //nolint:staticcheck // intentional misuse test
	})
	assertPanics(t, "VerifyResolved nil store", func() {
		rp, _ := fsck.ResolveRefPolicy(check.Policy{})
		_, _ = fsck.VerifyRefsResolved(context.Background(), nil, rp, defOpts)
	})
	assertPanics(t, "VerifyRefStoreValues nil ctx", func() {
		rp, _ := fsck.ResolveRefPolicy(check.Policy{})
		_, _ = fsck.VerifyRefStoreValues(nil, &minimalStore{format: object.SHA1}, rp, defOpts) //nolint:staticcheck // intentional misuse test
	})
	assertPanics(t, "VerifyRefStoreValues nil store", func() {
		rp, _ := fsck.ResolveRefPolicy(check.Policy{})
		_, _ = fsck.VerifyRefStoreValues(context.Background(), nil, rp, defOpts)
	})

	nullID := reference.NullID(object.SHA1)
	defPolicy, err := fsck.ResolveRefPolicy(check.Policy{})
	if err != nil {
		t.Fatalf("ResolvePolicy: %v", err)
	}

	// Direct null ID -> badRefOid.
	fs := fsck.CheckRefTarget(defPolicy, "refs/heads/main", false, nullID, "", "refs/heads/main", defOpts)
	if len(fs) != 1 || fs[0].Check != fsck.CheckBadRefOid {
		t.Fatalf("null direct findings = %+v, want [badRefOid]", fs)
	}

	// Symbolic target "@" -> badReferentName.
	fs = fsck.CheckRefTarget(defPolicy, "refs/heads/alias", true, object.ID{}, "@", "refs/heads/alias", defOpts)
	if len(fs) != 1 || fs[0].Check != fsck.CheckBadReferentName {
		t.Fatalf("symbolic '@' findings = %+v, want [badReferentName]", fs)
	}

	// Root symbolic target (e.g. ORIG_HEAD) is admitted without symrefTargetIsNotARef.
	if fsRoot := fsck.CheckRefTarget(defPolicy, "refs/heads/alias", true, object.ID{}, "ORIG_HEAD", "refs/heads/alias", defOpts); len(fsRoot) != 0 {
		t.Fatalf("symbolic root target findings = %+v, want empty", fsRoot)
	}

	// Symbolic HEAD -> heads/not-under-refs: badHeadTarget (error) suppresses later checks by default.
	fs = fsck.CheckRefTarget(defPolicy, "worktrees/wt1/HEAD", true, object.ID{}, "heads/not-under-refs", "worktrees/wt1/HEAD", defOpts)
	if len(fs) != 1 || fs[0].Check != fsck.CheckBadHeadTarget {
		t.Fatalf("HEAD bad target default findings = %+v, want only [badHeadTarget]", fs)
	}

	// Demoting badHeadTarget to warning allows symrefTargetIsNotARef to run.
	demotedPolicy, err := fsck.ResolveRefPolicy(check.Policy{
		Overrides: map[check.ID]check.Severity{
			fsck.CheckBadHeadTarget: check.SeverityWarning,
		},
	})
	if err != nil {
		t.Fatalf("ResolvePolicy: %v", err)
	}
	fs = fsck.CheckRefTarget(demotedPolicy, "HEAD", true, object.ID{}, "heads/not-under-refs", "HEAD", defOpts)
	if len(fs) != 2 || fs[0].Check != fsck.CheckBadHeadTarget || fs[1].Check != fsck.CheckSymrefTargetIsNotARef {
		t.Fatalf("demoted badHeadTarget findings = %+v, want [badHeadTarget, symrefTargetIsNotARef]", fs)
	}

	// Verify checks policy options BEFORE initial context cancellation (REQ-reference-verify-ending).
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	ms := &minimalStore{format: object.SHA1}
	if _, err := fsck.VerifyRefs(cancelledCtx, ms, check.Policy{
		Overrides: map[check.ID]check.Severity{"unknownCheck": check.SeverityIgnore},
	}, defOpts); !errors.Is(err, check.ErrInvalidOptions) {
		t.Fatalf("Verify invalid policy with cancelled ctx = %v, want ErrInvalidOptions", err)
	}
	if rep, err := fsck.VerifyRefs(cancelledCtx, ms, check.Policy{}, defOpts); !errors.Is(err, context.Canceled) || len(rep.Unexamined) == 0 {
		t.Fatalf("Verify valid policy with cancelled ctx = (%+v, %v), want context.Canceled with non-empty Unexamined", rep, err)
	}

	// Verify over minimalStore exercises VerifyRefStoreValues, VerifyRef, HasErrors, FindingsFor, and Each error propagation.
	ctx := context.Background()
	msVerify := &minimalStore{
		format: object.SHA1,
		refs: map[string]reference.Ref{
			"HEAD":            {Name: "HEAD", ValidName: reference.MustNewName("HEAD"), Value: reference.MustSymbolic(reference.RawName("heads/bad"))},
			"refs/heads/b..d": {Name: "refs/heads/b..d", Broken: true, BrokenDetail: "corrupt loose"},
		},
	}
	vRep, vErr := fsck.VerifyRefs(ctx, msVerify, check.Policy{}, defOpts)
	if vErr != nil || !vRep.HasErrors() || len(vRep.Examined) != 2 {
		t.Fatalf("Verify(msVerify) = (%+v, %v), want HasErrors && 2 Examined", vRep, vErr)
	}
	if len(vRep.FindingsFor(fsck.CheckBadHeadTarget)) != 1 || len(vRep.FindingsFor(fsck.CheckBadRefName)) != 1 || len(vRep.FindingsFor(fsck.CheckBadRefContent)) != 1 {
		t.Fatalf("unexpected FindingsFor counts in %+v", vRep.Findings)
	}
	warnOnlyRep, wErr := fsck.VerifyRefs(ctx, &minimalStore{
		format: object.SHA1,
		refs: map[string]reference.Ref{
			"HEAD": {Name: "HEAD", ValidName: reference.MustNewName("HEAD"), Value: reference.MustSymbolic(reference.RawName("heads/bad"))},
		},
	}, check.Policy{
		Overrides: map[check.ID]check.Severity{
			fsck.CheckBadHeadTarget:         check.SeverityWarning,
			fsck.CheckSymrefTargetIsNotARef: check.SeverityWarning,
		},
	}, defOpts)
	if wErr != nil || warnOnlyRep.HasErrors() {
		t.Fatalf("warn-only VerifyReport.HasErrors = (%+v, %v), want false", warnOnlyRep, wErr)
	}
	msEachErr := &minimalStore{format: object.SHA1, eachErr: errors.New("io scan err")}
	if errRep, eErr := fsck.VerifyRefs(ctx, msEachErr, check.Policy{}, defOpts); eErr == nil || len(errRep.Unexamined) != 1 || errRep.Unexamined[0] != "<remaining>" {
		t.Fatalf("Verify on Each error = (%+v, %v), want Unexamined=[<remaining>]", errRep, eErr)
	}
}

func TestVerifyRawViewProviderAndValidatorBindable(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-reference-verify-values")

	ctx := context.Background()
	c1 := hexID(t, object.SHA1, '1')

	rawRefs := map[string]reference.Ref{
		"HEAD": {
			Name:      "HEAD",
			ValidName: reference.MustNewName("HEAD"),
			Value:     reference.MustSymbolic(reference.MustNewName("refs/tags/v1")),
		},
		"refs/heads/badsym": {
			Name:      "refs/heads/badsym",
			ValidName: reference.MustNewName("refs/heads/badsym"),
			Value:     reference.MustSymbolic(reference.RawName("bad..target")),
		},
		"refs/heads/nonref": {
			Name:      "refs/heads/nonref",
			ValidName: reference.MustNewName("refs/heads/nonref"),
			Value:     reference.MustSymbolic(reference.RawName("other/branch")),
		},
		"refs/heads/bad..name": {
			Name:         "refs/heads/bad..name",
			Broken:       true,
			BrokenDetail: "corrupt loose bytes",
			RawBytes:     []byte("garbage"),
		},
		"refs/heads/ok": {
			Name:      "refs/heads/ok",
			ValidName: reference.MustNewName("refs/heads/ok"),
			Value:     reference.MustDirect(c1),
		},
	}
	coercedFiltered := &minimalStore{
		format: object.SHA1,
		refs: map[string]reference.Ref{
			"HEAD": {Name: "HEAD", Broken: true, BrokenDetail: "coerced"},
		},
	}
	rawView := &minimalStore{format: object.SHA1, refs: rawRefs}
	noopValidator := reference.ValidatorFunc(func(context.Context, reference.ValidationRequest) error { return nil })

	defOpts := fsck.DefaultRefVerifyOptions()
	// 1. Verify uses RawViewProvider when physical capabilities are absent, including through StoreDecorator wrappers.
	rps := &rawProviderStore{filtered: coercedFiltered, raw: rawView}
	wrappedRPS := wrapStoreForTest(&reference.StoreDecorator{Base: rps}, noopValidator)
	if gotRV, ok := reference.UnwrapAs[reference.RawViewProvider](wrappedRPS); !ok || gotRV.RawStore() != rawView {
		t.Fatalf("UnwrapAs[RawViewProvider](wrappedRPS) = (%v, %v), want (rps, true)", gotRV, ok)
	}
	rep, err := fsck.VerifyRefs(ctx, wrappedRPS, check.Policy{}, defOpts)
	if err != nil {
		t.Fatalf("Verify(wrappedRPS): %v", err)
	}
	if len(rep.FindingsFor(fsck.CheckBadHeadTarget)) != 1 {
		t.Fatalf("expected badHeadTarget from RawStore, got %+v", rep.Findings)
	}
	if len(rep.FindingsFor(fsck.CheckBadReferentName)) != 1 {
		t.Fatalf("expected badReferentName from RawStore, got %+v", rep.Findings)
	}
	if len(rep.FindingsFor(fsck.CheckSymrefTargetIsNotARef)) != 1 {
		t.Fatalf("expected symrefTargetIsNotARef from RawStore, got %+v", rep.Findings)
	}
	if len(rep.FindingsFor(fsck.CheckBadRefName)) != 1 {
		t.Fatalf("expected badRefName on refs/heads/bad..name, got %+v", rep.Findings)
	}
	badContent := rep.FindingsFor(fsck.CheckBadRefContent)
	if len(badContent) != 1 || string(badContent[0].Evidence) != "garbage" {
		t.Fatalf("expected 1 badRefContent with Evidence=\"garbage\", got %+v", badContent)
	}

	// 2. Verify falls back to ValidatorBindable.WithValidator(nil) when RawViewProvider is absent.
	var directUnbinds int
	bos := &bindableOnlyStore{filtered: coercedFiltered, raw: rawView, unbindHits: &directUnbinds}
	repDirectBOS, err := fsck.VerifyRefs(ctx, bos, check.Policy{}, defOpts)
	if err != nil || len(repDirectBOS.FindingsFor(fsck.CheckBadHeadTarget)) != 1 || len(repDirectBOS.FindingsFor(fsck.CheckBadReferentName)) != 1 {
		t.Fatalf("Verify(bos) = (%+v, %v), want raw symbolic findings", repDirectBOS, err)
	}
	if directUnbinds != 1 {
		t.Fatalf("direct Verify(bos) WithValidator(nil) hits = %d, want 1", directUnbinds)
	}

	var wrappedUnbinds int
	bosWrappedBase := &bindableOnlyStore{filtered: coercedFiltered, raw: rawView, unbindHits: &wrappedUnbinds}
	wrappedBOS := wrapStoreForTest(&reference.StoreDecorator{Base: bosWrappedBase}, noopValidator)
	if _, ok := reference.UnwrapAs[reference.RawViewProvider](wrappedBOS); ok {
		t.Fatalf("UnwrapAs[RawViewProvider](wrappedBOS) = true, want false when base does not implement RawViewProvider")
	}
	repBOS, err := fsck.VerifyRefs(ctx, wrappedBOS, check.Policy{}, defOpts)
	if err != nil || len(repBOS.FindingsFor(fsck.CheckBadHeadTarget)) != 1 || len(repBOS.FindingsFor(fsck.CheckBadReferentName)) != 1 {
		t.Fatalf("Verify(wrappedBOS) = (%+v, %v), want raw symbolic findings", repBOS, err)
	}
	if wrappedUnbinds != 1 {
		t.Fatalf("Verify(wrappedBOS) WithValidator(nil) hits = %d, want 1", wrappedUnbinds)
	}

	// 3. VerifyRefStoreValues appends "<remaining>" when s.Each aborts after mid-scan cancellation already recorded an entry.
	midCtx, midCancel := context.WithCancel(ctx)
	defer midCancel()
	abortStore := &midCancelAbortStore{
		entries: []reference.Ref{
			{Name: "HEAD", ValidName: reference.MustNewName("HEAD"), Value: reference.MustDirect(c1)},
			{Name: "refs/heads/a", ValidName: reference.MustNewName("refs/heads/a"), Value: reference.MustDirect(c1)},
			{Name: "refs/heads/b", ValidName: reference.MustNewName("refs/heads/b"), Value: reference.MustDirect(c1)},
		},
		cancelAt:   1,
		cancelFunc: midCancel,
		abortErr:   context.Canceled,
	}
	abortRep, abortErr := fsck.VerifyRefs(midCtx, abortStore, check.Policy{}, defOpts)
	if !errors.Is(abortErr, context.Canceled) {
		t.Fatalf("Verify(abortStore) err = %v, want context.Canceled", abortErr)
	}
	if !slices.Equal(abortRep.Examined, []string{"HEAD"}) {
		t.Fatalf("Verify(abortStore) Examined = %v, want [HEAD]", abortRep.Examined)
	}
	if !slices.Equal(abortRep.Unexamined, []string{"refs/heads/a", "<remaining>"}) {
		t.Fatalf("Verify(abortStore) Unexamined = %v, want [refs/heads/a <remaining>]", abortRep.Unexamined)
	}
}

func FuzzVerifyRefStoreValuesAndCommonTarget(f *testing.F) {
	stipulate.Covers(f, "REQ-reference-verify-readonly", "REQ-reference-verify-observation")

	f.Add("HEAD", "refs/heads/main", true)
	f.Add("FOO", "@", false)
	f.Add("objects/info/alternates", "refs/tags/v1", false)
	f.Add("refs/heads/bad..name", "HEAD", true)

	f.Fuzz(func(t *testing.T, rawSrc, rawTarget string, strict bool) {
		ctx := context.Background()
		blobObj, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("x"))
		if err != nil {
			t.Fatalf("NewBlob: %v", err)
		}

		rp, rErr := fsck.ResolveRefPolicy(check.Policy{Strict: strict})
		if rErr != nil {
			t.Fatalf("ResolvePolicy: %v", rErr)
		}
		defOpts := fsck.DefaultRefVerifyOptions()
		_ = fsck.CheckRefTarget(rp, rawSrc, true, object.ID{}, rawTarget, rawSrc, defOpts)

		// Verify over minimalStore never mutates store state and records every scanned subject in Examined.
		ms := &minimalStore{
			format: object.SHA1,
			refs: map[string]reference.Ref{
				"HEAD": {Name: "HEAD", Value: reference.MustDirect(blobObj.ID())},
			},
		}
		if rawSrc != "" && rawSrc != "HEAD" {
			if symVal, symErr := reference.NewSymbolic(reference.RawName(rawTarget)); symErr == nil {
				ms.refs[rawSrc] = reference.Ref{
					Name:  rawSrc,
					Value: symVal,
				}
			} else {
				ms.refs[rawSrc] = reference.Ref{
					Name:         rawSrc,
					Broken:       true,
					BrokenDetail: symErr.Error(),
				}
			}
		}
		rep, verr := fsck.VerifyRefs(ctx, ms, check.Policy{Strict: strict}, defOpts)
		if verr != nil {
			t.Fatalf("Verify failed: %v", verr)
		}
		if len(rep.Examined) != len(ms.refs) || len(rep.Unexamined) != 0 {
			t.Fatalf("Verify observation mismatch: Examined=%v Unexamined=%v len(refs)=%d", rep.Examined, rep.Unexamined, len(ms.refs))
		}
		if ms.refs["HEAD"].Value.TargetID() != blobObj.ID() {
			t.Fatalf("Verify mutated store state: %+v", ms.refs)
		}
	})
}

func TestVerifyGitdirAndPartitionViews(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-reference-files-verify-scope")
	ctx := context.Background()
	id1 := sampleID(object.SHA1, 0x81)

	t.Run("custom store fallback vs files brick physical dispatch", func(t *testing.T) {
		t.Parallel()
		pureMem, storeErr := refmem.NewPure(object.SHA1, refmem.DefaultOptions())
		if storeErr != nil {
			t.Fatalf("refmem.NewPure: %v", storeErr)
		}
		if err := reference.Apply(ctx, pureMem,
			reference.Update{
				Name:    reference.MustNewName("HEAD"),
				NoDeref: true,
				New:     reference.SetSymbolic(reference.MustNewName("refs/tags/not-a-branch")),
			},
		); err != nil {
			t.Fatal(err)
		}
		purePart := partition.New(pureMem, partition.Options{
			Validator: refpolicy.NewValidator(refpolicy.DefaultOptions()),
		})
		rep, err := fsck.VerifyRefs(ctx, purePart, check.Policy{}, fsck.DefaultRefVerifyOptions())
		if err != nil {
			t.Fatalf("Verify(purePart): %v", err)
		}
		if !slices.Equal(rep.Examined, []string{"HEAD"}) || len(rep.FindingsFor(fsck.CheckBadHeadTarget)) != 1 {
			t.Fatalf("Verify(purePart) = %+v, want Examined=[HEAD] with badHeadTarget", rep)
		}

		filesRoot := t.TempDir()
		if err := os.WriteFile(filepath.Join(filesRoot, "HEAD"), []byte("ref: refs/heads/main"), 0o644); err != nil {
			t.Fatal(err)
		}
		filesBrick, err := reffiles.Open(ctx, filesRoot, object.SHA1, reffiles.DefaultOptions())
		if err != nil {
			t.Fatal(err)
		}
		customFilesPart := partition.New(filesBrick, partition.Options{})
		physRep, err := fsck.VerifyRefs(ctx, customFilesPart, check.Policy{}, fsck.DefaultRefVerifyOptions())
		if err != nil {
			t.Fatalf("Verify(customFilesPart): %v", err)
		}
		if len(physRep.FindingsFor(fsck.CheckRefMissingNewline)) != 1 {
			t.Fatalf("Verify(customFilesPart) missed physical refMissingNewline: %+v", physRep.Findings)
		}
	})

	t.Run("zero-option BackendFiles ignores structural metadata and examines custom namespaces", func(t *testing.T) {
		t.Parallel()
		commonDir, wt1Dir, _ := initWorktreeRefLayout(t, false)

		structuralPaths := []string{
			"config",
			"config.worktree",
			"index",
			"sharedindex.0123456789abcdef0123456789abcdef01234567",
			"locked",
			"gc.pid",
			"gc.log",
			"common",
			"FETCH_HEAD",
			"MERGE_HEAD",
			"COMMIT_EDITMSG",
			"BISECT_LOG",
			"BISECT_START",
			"BISECT_NAMES",
			"BISECT_TERMS",
			"BISECT_ANCESTORS_OK",
			"BISECT_RUN",
			"BISECT_FIRST_PARENT",
			"BISECT_RESET_WHEN_FOUND",
			"description",
			"objects/info/packs",
			"hooks/pre-commit",
			"info/exclude",
			"rr-cache/entry",
			"sequencer/todo",
			"lost-found/commit/deadbeef",
			"remotes/origin",
			"NOTES_MERGE_WORKTREE/file.txt",
			"fsmonitor--daemon/cookies/1",
			"fsmonitor--daemon.ipc",
		}
		for _, root := range []string{commonDir, wt1Dir} {
			for _, rel := range structuralPaths {
				full := filepath.Join(root, filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, []byte("not-a-valid-ref-payload\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}

		zeroMain, err := reffiles.OpenPartition(ctx, reffiles.PartitionOptions{
			SharedDir:        commonDir,
			Format:           object.SHA1,
			Files:            reffiles.Options{IgnorePath: isGitDirMetadata, RepoDir: commonDir},
			PrivateNames:     isWorktreePrivateName,
			SharedUnexamined: "<common>",
		})
		if err != nil {
			t.Fatal(err)
		}
		zeroWT, err := reffiles.OpenPeer(ctx, zeroMain, reffiles.PeerOptions{
			PrivateDir:       wt1Dir,
			AccessBoundary:   commonDir,
			QualifyPrivate:   func(raw string) string { return "worktrees/wt1/" + raw },
			SharedUnexamined: "<common>",
		})
		if err != nil {
			t.Fatal(err)
		}

		metaX := reference.MustNewName("meta/x")
		metaBad := reference.MustNewName("meta/bad..name")
		mainBranch := reference.MustNewName("refs/heads/main")
		head := reference.MustNewName("HEAD")
		bisectRev := reference.MustNewName("BISECT_EXPECTED_REV")
		if err := reference.Apply(ctx, zeroMain,
			reference.Update{Name: bisectRev, New: reference.SetDirect(id1)},
		); err != nil {
			t.Fatal(err)
		}
		if err := reference.Apply(ctx, zeroWT,
			reference.Update{Name: metaX, New: reference.SetDirect(id1)},
			reference.Update{Name: metaBad, New: reference.SetDirect(id1)},
			reference.Update{Name: mainBranch, New: reference.SetDirect(id1)},
			reference.Update{Name: head, NoDeref: true, New: reference.SetSymbolic(mainBranch)},
			reference.Update{Name: bisectRev, New: reference.SetDirect(id1)},
		); err != nil {
			t.Fatal(err)
		}

		for _, tc := range []struct {
			name string
			view *partition.Store
			want []string
		}{
			{"main", zeroMain, []string{"BISECT_EXPECTED_REV", "meta/bad..name", "meta/x", "refs/heads/main"}},
			{"wt1", zeroWT, []string{"worktrees/wt1/BISECT_EXPECTED_REV", "worktrees/wt1/HEAD", "meta/bad..name", "meta/x", "refs/heads/main"}},
		} {
			rep, err := fsck.VerifyRefs(ctx, tc.view, check.Policy{}, fsck.DefaultRefVerifyOptions())
			if err != nil {
				t.Fatalf("%s Verify: %v", tc.name, err)
			}
			if len(rep.Findings) != 0 {
				t.Fatalf("%s zero-option Verify findings = %+v, want empty", tc.name, rep.Findings)
			}
			for _, w := range tc.want {
				if !slices.Contains(rep.Examined, w) {
					t.Fatalf("%s Verify Examined = %v, missing %q", tc.name, rep.Examined, w)
				}
			}
			for _, ex := range rep.Examined {
				for _, meta := range []string{"config", "index", "sharedindex.", "locked", "gc.pid", "gc.log", "BISECT_LOG", "BISECT_START", "FETCH_HEAD", "MERGE_HEAD", "objects/", "hooks/", "info/", "lost-found/", "remotes/", "fsmonitor--daemon"} {
					if strings.Contains(ex, meta) {
						t.Fatalf("%s Verify unexpectedly examined structural metadata %q in %v", tc.name, ex, rep.Examined)
					}
				}
			}
		}

		// Opting into VerifyRefName flags meta/bad..name with CheckBadRefName while still ignoring .git metadata.
		strictNameMain, err := reffiles.OpenPartition(ctx, reffiles.PartitionOptions{
			SharedDir: commonDir,
			Format:    object.SHA1,
			Files:     reffiles.Options{IgnorePath: isGitDirMetadata, VerifyRefName: nativeVerifyRefName},
		})
		if err != nil {
			t.Fatal(err)
		}
		strictRep, err := fsck.VerifyRefs(ctx, strictNameMain, check.Policy{}, fsck.DefaultRefVerifyOptions())
		if err != nil {
			t.Fatalf("Verify(strictNameMain): %v", err)
		}
		badNames := strictRep.FindingsFor(fsck.CheckBadRefName)
		if len(badNames) != 1 || badNames[0].RefName != "meta/bad..name" {
			t.Fatalf("strictNameMain CheckBadRefName = %+v, want [meta/bad..name]", badNames)
		}

		// Cancelled Verify during linked-worktree root-name scanning qualifies "worktrees/wt1/refs/",
		// appends "<common>", and omits disabled packed-refs.
		cCtx := &cancelAfterNContext{Context: ctx}
		cCtx.allowLeft.Store(1) // passes entry check, cancels at first root name in wt1
		vRep, vErr := fsck.VerifyRefs(cCtx, zeroWT, check.Policy{}, fsck.DefaultRefVerifyOptions())
		if !errors.Is(vErr, context.Canceled) {
			t.Fatalf("Verify(cancelled wt1) err = %v, want context.Canceled", vErr)
		}
		if !slices.Contains(vRep.Unexamined, "worktrees/wt1/refs/") || !slices.Contains(vRep.Unexamined, "<common>") {
			t.Fatalf("Verify(cancelled wt1) Unexamined = %v, want worktrees/wt1/refs/ and <common>", vRep.Unexamined)
		}
		for _, item := range vRep.Unexamined {
			if strings.Contains(item, "packed-refs") {
				t.Fatalf("linked worktree Verify unexpectedly listed packed-refs in Unexamined: %v", vRep.Unexamined)
			}
		}
	})

	t.Run("partition.Provider and namespace.Wrap verification", func(t *testing.T) {
		t.Parallel()
		privDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(privDir, "HEAD"), []byte("ref: refs/heads/main"), 0o644); err != nil {
			t.Fatal(err)
		}
		privFiles, err := reffiles.Open(ctx, privDir, object.SHA1, reffiles.Options{})
		if err != nil {
			t.Fatal(err)
		}
		sharedMem, storeErr2 := refmem.NewPure(object.SHA1, refmem.DefaultOptions())
		if storeErr2 != nil {
			t.Fatalf("refmem.NewPure: %v", storeErr2)
		}
		if err := reference.Apply(ctx, sharedMem,
			reference.Update{Name: reference.MustNewName("refs/heads/main"), New: reference.SetDirect(id1)},
			// Shadowed private HEAD in sharedMem pointing to non-branch tag must NOT leak into partStore!
			reference.Update{Name: reference.MustNewName("HEAD"), NoDeref: true, New: reference.SetSymbolic(reference.MustNewName("refs/tags/shadowed-bad"))},
		); err != nil {
			t.Fatal(err)
		}
		partStore := partition.New(sharedMem, partition.Options{
			Private:      privFiles,
			PrivateNames: pattern.Func(refpolicy.IsPrivateRaw),
		})
		partRep, err := fsck.VerifyRefs(ctx, partStore, check.Policy{}, fsck.DefaultRefVerifyOptions())
		if err != nil {
			t.Fatalf("Verify(partStore): %v", err)
		}
		if len(partRep.FindingsFor(fsck.CheckRefMissingNewline)) != 1 {
			t.Fatalf("Verify(partStore) missed physical finding on private partition: %+v", partRep.Findings)
		}
		if len(partRep.FindingsFor(fsck.CheckBadHeadTarget)) != 0 {
			t.Fatalf("Verify(partStore) leaked shadowed sharedMem HEAD finding: %+v", partRep.Findings)
		}

		// Qualified mem+mem partition excludes shadowed private refs in sharedMem and stray non-private refs in privMem.
		privMem, storeErr3 := refmem.NewPure(object.SHA1, refmem.DefaultOptions())
		if storeErr3 != nil {
			t.Fatalf("refmem.NewPure: %v", storeErr3)
		}
		if err := reference.Apply(ctx, privMem,
			reference.Update{Name: reference.MustNewName("HEAD"), NoDeref: true, New: reference.SetSymbolic(reference.MustNewName("refs/heads/main"))},
			reference.Update{Name: reference.MustNewName("refs/heads/stray-shared"), New: reference.SetDirect(id1)},
		); err != nil {
			t.Fatal(err)
		}
		qualMemPart := partition.New(sharedMem, partition.Options{
			Private:        privMem,
			PrivateNames:   pattern.Func(refpolicy.IsPrivateRaw),
			QualifyPrivate: func(raw string) string { return "worktrees/wt1/" + raw },
		})
		qualRep, err := fsck.VerifyRefs(ctx, qualMemPart, check.Policy{}, fsck.DefaultRefVerifyOptions())
		if err != nil {
			t.Fatalf("Verify(qualMemPart): %v", err)
		}
		if len(qualRep.Findings) != 0 {
			t.Fatalf("Verify(qualMemPart) unexpected findings: %+v", qualRep.Findings)
		}
		if !slices.Equal(qualRep.Examined, []string{"refs/heads/main", "worktrees/wt1/HEAD"}) &&
			!slices.Equal(qualRep.Examined, []string{"worktrees/wt1/HEAD", "refs/heads/main"}) {
			t.Fatalf("Verify(qualMemPart) Examined = %v, want only worktrees/wt1/HEAD and refs/heads/main", qualRep.Examined)
		}
		wrappedQualMem := partition.New(qualMemPart, partition.Options{})
		wrappedQualRep, err := fsck.VerifyRefs(ctx, wrappedQualMem, check.Policy{}, fsck.DefaultRefVerifyOptions())
		if err != nil {
			t.Fatalf("Verify(wrappedQualMem): %v", err)
		}
		if !slices.Equal(wrappedQualRep.Examined, []string{"refs/heads/main", "worktrees/wt1/HEAD"}) &&
			!slices.Equal(wrappedQualRep.Examined, []string{"worktrees/wt1/HEAD", "refs/heads/main"}) {
			t.Fatalf("Verify(wrappedQualMem) Examined = %v, want only worktrees/wt1/HEAD and refs/heads/main", wrappedQualRep.Examined)
		}

		// Tenant-scoped namespace.Wrap verifies only the tenant's projected namespace.
		nsAcme := namespace.Wrap(sharedMem, namespace.MustNewPrefix("refs/namespaces/acme"))
		if err := reference.Apply(ctx, nsAcme,
			reference.Update{
				Name:    reference.MustNewName("HEAD"),
				NoDeref: true,
				New:     reference.SetSymbolic(reference.MustNewName("refs/tags/not-branch")),
			},
		); err != nil {
			t.Fatal(err)
		}
		nsRep, err := fsck.VerifyRefs(ctx, nsAcme, check.Policy{}, fsck.DefaultRefVerifyOptions())
		if err != nil {
			t.Fatalf("Verify(nsAcme): %v", err)
		}
		if !slices.Equal(nsRep.Examined, []string{"HEAD"}) || len(nsRep.FindingsFor(fsck.CheckBadHeadTarget)) != 1 {
			t.Fatalf("Verify(nsAcme) = %+v, want Examined=[HEAD] with badHeadTarget", nsRep)
		}
	})
}

type nonComparablePartitionStore struct {
	tags              []string
	backing           reference.Store
	selfShared        bool
	selfPrivate       bool
	shared            reference.Store
	private           reference.Store
	privateStackLabel string
}

func (s nonComparablePartitionStore) Format() object.Format {
	return s.backing.Format()
}

func (s nonComparablePartitionStore) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return s.backing.Lookup(ctx, name)
}

func (s nonComparablePartitionStore) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return s.backing.Each(ctx, prefix, fn)
}

func (s nonComparablePartitionStore) Update(ctx context.Context, b reference.Batch) (reference.BatchResult, error) {
	return s.backing.Update(ctx, b)
}

func (s nonComparablePartitionStore) Partitions() (private, shared reference.Store) {
	priv := s.private
	if s.selfPrivate {
		priv = s
	}
	sh := s.shared
	if s.selfShared {
		sh = s
	}
	return priv, sh
}

func (s nonComparablePartitionStore) PhysicalViewSpec() partition.PhysicalViewSpec {
	priv, sh := s.Partitions()
	return partition.PhysicalViewSpec{
		Private:           priv,
		Shared:            sh,
		PrivateStackLabel: s.privateStackLabel,
	}
}

type providerOnlyPartitionStore struct {
	tags        []string
	backing     reference.Store
	selfShared  bool
	selfPrivate bool
	shared      reference.Store
	private     reference.Store
}

func (s providerOnlyPartitionStore) Format() object.Format { return s.backing.Format() }
func (s providerOnlyPartitionStore) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return s.backing.Lookup(ctx, name)
}
func (s providerOnlyPartitionStore) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return s.backing.Each(ctx, prefix, fn)
}
func (s providerOnlyPartitionStore) Update(ctx context.Context, b reference.Batch) (reference.BatchResult, error) {
	return s.backing.Update(ctx, b)
}
func (s providerOnlyPartitionStore) Partitions() (private, shared reference.Store) {
	priv := s.private
	if s.selfPrivate {
		priv = s
	}
	sh := s.shared
	if s.selfShared {
		sh = s
	}
	return priv, sh
}

type closurePartitionStore struct {
	format     func() object.Format
	lookup     func(context.Context, reference.Name) (reference.Value, error)
	each       func(context.Context, string, func(reference.Ref) error) error
	update     func(context.Context, reference.Batch) (reference.BatchResult, error)
	partitions func() (reference.Store, reference.Store)
}

func (s closurePartitionStore) Format() object.Format { return s.format() }
func (s closurePartitionStore) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return s.lookup(ctx, name)
}
func (s closurePartitionStore) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return s.each(ctx, prefix, fn)
}
func (s closurePartitionStore) Update(ctx context.Context, b reference.Batch) (reference.BatchResult, error) {
	return s.update(ctx, b)
}
func (s closurePartitionStore) Partitions() (reference.Store, reference.Store) {
	return s.partitions()
}
func (s closurePartitionStore) PhysicalViewSpec() partition.PhysicalViewSpec {
	priv, sh := s.partitions()
	return partition.PhysicalViewSpec{Private: priv, Shared: sh}
}

func TestVerifyNonComparablePartitionStore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id1 := sampleID(object.SHA1, 0x91)

	resolved, err := fsck.ResolveRefPolicy(check.Policy{})
	if err != nil {
		t.Fatalf("ResolvePolicy: %v", err)
	}

	memBacking, storeErr4 := refmem.NewPure(object.SHA1, refmem.DefaultOptions())
	if storeErr4 != nil {
		t.Fatalf("refmem.NewPure: %v", storeErr4)
	}
	if err := reference.Apply(ctx, memBacking,
		reference.Update{
			Name:    reference.MustNewName("HEAD"),
			NoDeref: true,
			New:     reference.SetSymbolic(reference.MustNewName("refs/tags/not-a-branch")),
		},
	); err != nil {
		t.Fatal(err)
	}

	// 1. Returning itself on Shared (Private == nil) and on both Shared / Private (with PrivateStackLabel: "wt")
	//    never panics, recurses unboundedly, or duplicates findings.
	selfSharedOnly := nonComparablePartitionStore{
		tags:       []string{"uncomparable", "shared-self"},
		backing:    memBacking,
		selfShared: true,
	}
	repSelfShared, err := fsck.VerifyRefsResolved(ctx, selfSharedOnly, resolved, fsck.DefaultRefVerifyOptions())
	if err != nil {
		t.Fatalf("VerifyRefsResolved(selfSharedOnly): %v", err)
	}
	if !slices.Equal(repSelfShared.Examined, []string{"HEAD"}) || len(repSelfShared.Findings) != 1 || len(repSelfShared.FindingsFor(fsck.CheckBadHeadTarget)) != 1 {
		t.Fatalf("VerifyRefsResolved(selfSharedOnly) = %+v, want 1 Examined=[HEAD] and 1 badHeadTarget finding", repSelfShared)
	}

	selfBoth := nonComparablePartitionStore{
		tags:              []string{"uncomparable", "both-self"},
		backing:           memBacking,
		selfShared:        true,
		selfPrivate:       true,
		privateStackLabel: "wt",
	}
	repSelfBoth, err := fsck.VerifyRefs(ctx, selfBoth, check.Policy{}, fsck.DefaultRefVerifyOptions())
	if err != nil {
		t.Fatalf("Verify(selfBoth): %v", err)
	}
	if !slices.Equal(repSelfBoth.Examined, []string{"HEAD"}) || len(repSelfBoth.Findings) != 1 || len(repSelfBoth.FindingsFor(fsck.CheckBadHeadTarget)) != 1 {
		t.Fatalf("Verify(selfBoth) = %+v, want 1 Examined=[HEAD] and 1 badHeadTarget finding (no duplicate expansion)", repSelfBoth)
	}

	// 2. Partitioned store with Private: privFiles (containing a loose ref finding) and Shared: self
	//    verifies privFiles once and raw Shared once, emitting the loose ref finding once (not 7 times).
	privDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(privDir, "HEAD"), []byte("ref: refs/heads/main"), 0o644); err != nil {
		t.Fatal(err)
	}
	privFiles, err := reffiles.Open(ctx, privDir, object.SHA1, reffiles.Options{})
	if err != nil {
		t.Fatal(err)
	}
	sharedMem, storeErr5 := refmem.NewPure(object.SHA1, refmem.DefaultOptions())
	if storeErr5 != nil {
		t.Fatalf("refmem.NewPure: %v", storeErr5)
	}
	if err := reference.Apply(ctx, sharedMem,
		reference.Update{Name: reference.MustNewName("refs/heads/main"), New: reference.SetDirect(id1)},
	); err != nil {
		t.Fatal(err)
	}

	privPlusSelfShared := nonComparablePartitionStore{
		tags:       []string{"uncomparable", "priv-plus-self-shared"},
		backing:    sharedMem,
		private:    privFiles,
		selfShared: true,
	}
	repPrivSelf, err := fsck.VerifyRefs(ctx, privPlusSelfShared, check.Policy{}, fsck.DefaultRefVerifyOptions())
	if err != nil {
		t.Fatalf("Verify(privPlusSelfShared): %v", err)
	}
	if len(repPrivSelf.Findings) != 1 || len(repPrivSelf.FindingsFor(fsck.CheckRefMissingNewline)) != 1 {
		t.Fatalf("Verify(privPlusSelfShared) findings = %+v, want 1 refMissingNewline finding", repPrivSelf.Findings)
	}
	if !slices.Contains(repPrivSelf.Examined, "HEAD") || !slices.Contains(repPrivSelf.Examined, "refs/heads/main") {
		t.Fatalf("Verify(privPlusSelfShared) Examined = %v, want HEAD and refs/heads/main", repPrivSelf.Examined)
	}

	// Also verify Provider-only non-comparable store with Private: privFiles and Shared: self,
	// and symmetric Private: self + Shared: privFiles.
	provOnlyPrivSelf := providerOnlyPartitionStore{
		tags:       []string{"uncomparable", "provider-only"},
		backing:    sharedMem,
		private:    privFiles,
		selfShared: true,
	}
	repProvOnly, err := fsck.VerifyRefs(ctx, provOnlyPrivSelf, check.Policy{}, fsck.DefaultRefVerifyOptions())
	if err != nil {
		t.Fatalf("Verify(provOnlyPrivSelf): %v", err)
	}
	if len(repProvOnly.Findings) != 1 || len(repProvOnly.FindingsFor(fsck.CheckRefMissingNewline)) != 1 {
		t.Fatalf("Verify(provOnlyPrivSelf) findings = %+v, want 1 refMissingNewline finding", repProvOnly.Findings)
	}

	provOnlySelfPriv := providerOnlyPartitionStore{
		tags:        []string{"uncomparable", "provider-only-self-priv"},
		backing:     sharedMem,
		selfPrivate: true,
		shared:      privFiles,
	}
	repProvSelfPriv, err := fsck.VerifyRefs(ctx, provOnlySelfPriv, check.Policy{}, fsck.DefaultRefVerifyOptions())
	if err != nil {
		t.Fatalf("Verify(provOnlySelfPriv): %v", err)
	}
	if len(repProvSelfPriv.Findings) != 1 || len(repProvSelfPriv.FindingsFor(fsck.CheckRefMissingNewline)) != 1 {
		t.Fatalf("Verify(provOnlySelfPriv) findings = %+v, want 1 refMissingNewline finding", repProvSelfPriv.Findings)
	}

	// 3. Returning valid distinct stores on Shared and Private verifies both partitions cleanly without panicking.
	validPartitioned := nonComparablePartitionStore{
		tags:    []string{"uncomparable", "valid-children"},
		backing: sharedMem,
		shared:  sharedMem,
		private: privFiles,
	}
	repValid, err := fsck.VerifyRefsResolved(ctx, validPartitioned, resolved, fsck.DefaultRefVerifyOptions())
	if err != nil {
		t.Fatalf("VerifyRefsResolved(validPartitioned): %v", err)
	}
	if len(repValid.FindingsFor(fsck.CheckRefMissingNewline)) != 1 {
		t.Fatalf("VerifyRefsResolved(validPartitioned) findings = %+v, want refMissingNewline", repValid.Findings)
	}
	if !slices.Contains(repValid.Examined, "HEAD") || !slices.Contains(repValid.Examined, "refs/heads/main") {
		t.Fatalf("VerifyRefsResolved(validPartitioned) Examined = %v, want HEAD and refs/heads/main", repValid.Examined)
	}

	// 4. Distinct closure-backed stores built from the same factory (sharing identical
	//    closure code pointers) are never falsely aliased when nested or paired as siblings.
	privDir2 := t.TempDir()
	if err := os.WriteFile(filepath.Join(privDir2, "HEAD"), []byte("ref: refs/heads/second"), 0o644); err != nil {
		t.Fatal(err)
	}
	privFiles2, err := reffiles.Open(ctx, privDir2, object.SHA1, reffiles.Options{})
	if err != nil {
		t.Fatal(err)
	}
	makeClosurePartition := func(backing, priv, shared reference.Store) closurePartitionStore {
		return closurePartitionStore{
			format: func() object.Format { return backing.Format() },
			lookup: func(ctx context.Context, name reference.Name) (reference.Value, error) {
				return backing.Lookup(ctx, name)
			},
			each: func(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
				return backing.Each(ctx, prefix, fn)
			},
			update: func(ctx context.Context, b reference.Batch) (reference.BatchResult, error) {
				return backing.Update(ctx, b)
			},
			partitions: func() (reference.Store, reference.Store) { return priv, shared },
		}
	}
	innerClosure := makeClosurePartition(sharedMem, privFiles, sharedMem)
	outerClosure := makeClosurePartition(sharedMem, privFiles2, innerClosure)
	repNestedClosure, err := fsck.VerifyRefs(ctx, outerClosure, check.Policy{}, fsck.DefaultRefVerifyOptions())
	if err != nil {
		t.Fatalf("Verify(outerClosure): %v", err)
	}
	if got := len(repNestedClosure.FindingsFor(fsck.CheckRefMissingNewline)); got != 2 {
		t.Fatalf("Verify(outerClosure) refMissingNewline count = %d, want 2 (findings=%+v)", got, repNestedClosure.Findings)
	}

	siblingClosure := makeClosurePartition(
		sharedMem,
		makeClosurePartition(privFiles, nil, privFiles),
		makeClosurePartition(privFiles2, nil, privFiles2),
	)
	repSiblingClosure, err := fsck.VerifyRefs(ctx, siblingClosure, check.Policy{}, fsck.DefaultRefVerifyOptions())
	if err != nil {
		t.Fatalf("Verify(siblingClosure): %v", err)
	}
	if got := len(repSiblingClosure.FindingsFor(fsck.CheckRefMissingNewline)); got != 2 {
		t.Fatalf("Verify(siblingClosure) refMissingNewline count = %d, want 2 (findings=%+v)", got, repSiblingClosure.Findings)
	}

	// 5. A 4-level complete binary tree of 15 *partition.Store interior nodes over 16
	//    distinct *reffiles.Store leaves verifies all 16 leaves without probe budget starvation.
	leaves := make([]reference.Store, 16)
	for i := range leaves {
		leafDir := t.TempDir()
		refRel := fmt.Sprintf("refs/leaf-%02d", i)
		refFullPath := filepath.Join(leafDir, filepath.FromSlash(refRel))
		if err := os.MkdirAll(filepath.Dir(refFullPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(refFullPath, []byte("ref: refs/heads/target"), 0o644); err != nil {
			t.Fatal(err)
		}
		lf, err := reffiles.Open(ctx, leafDir, object.SHA1, reffiles.Options{})
		if err != nil {
			t.Fatal(err)
		}
		leaves[i] = lf
	}
	span := 1
	level := leaves
	for len(level) > 1 {
		next := make([]reference.Store, len(level)/2)
		curSpan := span
		for i := range next {
			lo := (2 * i) * curSpan
			hi := lo + curSpan
			next[i] = partition.New(level[2*i+1], partition.Options{
				Private: level[2*i],
				PrivateNames: pattern.Func(func(raw string) bool {
					for k := lo; k < hi; k++ {
						if raw == fmt.Sprintf("refs/leaf-%02d", k) {
							return true
						}
					}
					return false
				}),
			})
		}
		span *= 2
		level = next
	}
	repTree16, err := fsck.VerifyRefs(ctx, level[0], check.Policy{}, fsck.DefaultRefVerifyOptions())
	if err != nil {
		t.Fatalf("Verify(16-leaf partition tree): %v", err)
	}
	if got := len(repTree16.FindingsFor(fsck.CheckRefMissingNewline)); got != 16 {
		t.Fatalf("Verify(16-leaf partition tree) refMissingNewline count = %d, want 16", got)
	}
}

type readOnlyVerifySource struct {
	refs []reference.Ref
}

func (s *readOnlyVerifySource) Format() object.Format { return object.SHA1 }
func (s *readOnlyVerifySource) Lookup(_ context.Context, name reference.Name) (reference.Value, error) {
	for _, r := range s.refs {
		if r.Name == name.String() {
			return r.Value, nil
		}
	}
	return reference.Value{}, reference.ErrNotExist
}
func (s *readOnlyVerifySource) Each(_ context.Context, prefix string, visit func(reference.Ref) error) error {
	for _, r := range s.refs {
		if strings.HasPrefix(r.Name, prefix) {
			if err := visit(r); err != nil {
				return err
			}
		}
	}
	return nil
}

type privateOnlySpecView struct {
	reference.Source
	spec partition.PhysicalViewSpec
}

func (v privateOnlySpecView) PhysicalViewSpec() partition.PhysicalViewSpec { return v.spec }

func TestVerifyReadOnlySourceWithoutUpdater(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-reference-verify")
	ctx := context.Background()
	id1 := sampleID(object.SHA1, 0x42)

	ro := &readOnlyVerifySource{
		refs: []reference.Ref{
			{
				Name:      "HEAD",
				ValidName: reference.MustNewName("HEAD"),
				Value:     reference.MustSymbolic(reference.MustNewName("refs/tags/not-a-branch")),
			},
			{
				Name:      "refs/heads/main",
				ValidName: reference.MustNewName("refs/heads/main"),
				Value:     reference.MustDirect(id1),
			},
		},
	}
	rep, err := fsck.VerifyRefs(ctx, ro, check.Policy{}, fsck.DefaultRefVerifyOptions())
	if err != nil {
		t.Fatalf("Verify(read-only Source): %v", err)
	}
	if len(rep.FindingsFor(fsck.CheckBadHeadTarget)) != 1 {
		t.Fatalf("expected CheckBadHeadTarget from read-only Source, got %+v", rep.Findings)
	}

	// PhysicalViewSpec with Shared == nil and QualifyPrivate == nil still enforces IsPrivateRaw on Private!
	privMem, storeErr6 := refmem.NewPure(object.SHA1, refmem.DefaultOptions())
	if storeErr6 != nil {
		t.Fatalf("refmem.NewPure: %v", storeErr6)
	}
	if err := reference.Apply(ctx, privMem,
		reference.Update{Name: reference.MustNewName("HEAD"), NoDeref: true, New: reference.SetSymbolic(reference.MustNewName("refs/heads/main"))},
		reference.Update{Name: reference.MustNewName("refs/heads/stray-shared"), New: reference.SetSymbolic(reference.MustNewName("MERGE_HEAD"))},
	); err != nil {
		t.Fatal(err)
	}
	privOnly := privateOnlySpecView{
		Source: privMem,
		spec: partition.PhysicalViewSpec{
			Private:      privMem,
			Shared:       nil,
			IsPrivateRaw: refpolicy.IsPrivateRaw,
		},
	}
	privOnlyRep, err := fsck.VerifyRefs(ctx, privOnly, check.Policy{}, fsck.DefaultRefVerifyOptions())
	if err != nil {
		t.Fatalf("Verify(privOnly): %v", err)
	}
	if !slices.Equal(privOnlyRep.Examined, []string{"HEAD"}) || len(privOnlyRep.Findings) != 0 {
		t.Fatalf("Verify(privOnly) = %+v, want Examined=[HEAD] with 0 findings", privOnlyRep)
	}
}
