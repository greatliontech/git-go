package reffiles_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/files"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/stores/reference/files"
)

func TestReadUnderLockExcludeNamesTransferCleanupAndErrorKinds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c0 := oid(t, object.SHA1, 'a')
	c1 := oid(t, object.SHA1, '1')
	c2 := oid(t, object.SHA1, '2')
	headRef := reference.MustNewName("HEAD")
	mainRef := reference.MustNewName("refs/heads/main")
	secretRef := reference.MustNewName("refs/heads/secret")
	stolenRef := reference.MustNewName("refs/heads/stolen")
	wtPrivRef := reference.MustNewName("refs/worktree/private")

	t.Run("LooseLookupDeniedScrubbedAndRejectedUnderLock", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		baseStore, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := baseStore.UpdateWithLog(ctx, reflog.Batch{
			Updates: []reflog.BatchUpdate{
				{
					Name: mainRef,
					New:  reference.SetDirect(c1),
					Log:  opt.Of(reflog.Input{Committer: testIdent(100), Message: "init main"}),
				},
				{
					Name: secretRef,
					New:  reference.SetDirect(c1),
					Log:  opt.Of(reflog.Input{Committer: testIdent(100), Message: "init secret"}),
				},
			},
		}); err != nil {
			t.Fatalf("seed loose refs: %v", err)
		}

		// Validator denies ValidateOpLookup on secretRef while permitting ValidateOpHistory and ValidateOpUpdateOperand.
		denySecretLookup := reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
			if !testIsValidRefName(req.OriginalName.String()) {
				return &reference.InvalidNameError{Name: req.OriginalName.String(), Reason: "invalid"}
			}
			if req.Op == reference.ValidateOpLookup && req.OriginalName == secretRef {
				return &reference.InvalidNameError{Name: secretRef.String(), Reason: "secret lookup denied"}
			}
			return nil
		})
		filtered := baseStore.BindValidator(denySecretLookup)

		// Regular loose secretRef must fail TransferHistory with ErrCorrupt (matching packed-refs).
		if _, err := filtered.TransferHistory(ctx, reflog.TransferRequest{
			Source:      secretRef,
			Destination: stolenRef,
			Committer:   testIdent(200),
		}); !errors.Is(err, reference.ErrCorrupt) || errors.Is(err, reference.ErrStorageFailure) {
			t.Fatalf("TransferHistory(loose denied secretRef) = %v, want ErrCorrupt (not ErrStorageFailure)", err)
		}
		if _, err := baseStore.Lookup(ctx, stolenRef); !errors.Is(err, reference.ErrNotExist) {
			t.Fatalf("Lookup(stolenRef) = %v, want ErrNotExist", err)
		}

		// DeleteHistory on regular loose secretRef scrubs OldSourceRef/NewSourceRef/HadSourceRef/HasSourceRef
		// and scrubs AlreadyExistsError.Found on ExpectNoRef.
		delRes, err := filtered.DeleteHistory(ctx, reflog.DeleteRequest{
			Name:      secretRef,
			Predicate: func(int, reflog.Entry) bool { return false },
		})
		if err != nil {
			t.Fatalf("DeleteHistory(no-op predicate on secretRef): %v", err)
		}
		if delRes.HadSourceRef || delRes.HasSourceRef || !delRes.OldSourceRef.IsZero() || !delRes.NewSourceRef.IsZero() {
			t.Fatalf("DeleteHistory result leaked denied value: %+v", delRes)
		}
		expAbsent := reference.ExpectNoRef()
		_, aeErr := filtered.DeleteHistory(ctx, reflog.DeleteRequest{
			Name:        secretRef,
			ExpectedRef: expAbsent,
			RemoveAll:   true,
		})
		var ae *reference.AlreadyExistsError
		if !errors.As(aeErr, &ae) || !ae.Found.IsZero() {
			t.Fatalf("DeleteHistory(ExpectNoRef) error = (%T, %+v), want AlreadyExistsError with zero Found", aeErr, ae)
		}

		// Update without NoDeref fails dereference of broken secretRef with ErrCorrupt;
		// Update with NoDeref + ExpectNoRef scrubs AlreadyExistsError.Found to zero.
		if _, derefErr := filtered.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: secretRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(c2)}},
		}); !errors.Is(derefErr, reference.ErrCorrupt) {
			t.Fatalf("Update(deref denied secretRef) = %v, want ErrCorrupt", derefErr)
		}
		_, upErr := filtered.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: secretRef, NoDeref: true, Old: reference.ExpectNoRef(), New: reference.SetDirect(c2)}},
		})
		var upAE *reference.AlreadyExistsError
		if !errors.As(upErr, &upAE) || !upAE.Found.IsZero() {
			t.Fatalf("Update(NoDeref ExpectNoRef on denied secretRef) = (%T, %+v), want AlreadyExistsError with zero Found", upErr, upAE)
		}

		// Operational validator error propagates without being wrapped in ErrStorageFailure.
		valFault := errors.New("validator backend unavailable")
		faultStore := baseStore.BindValidator(reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
			if req.Op == reference.ValidateOpLookup && req.OriginalName == secretRef {
				return valFault
			}
			return nil
		}))
		if _, err := faultStore.DeleteHistory(ctx, reflog.DeleteRequest{
			Name:      secretRef,
			RemoveAll: true,
		}); !errors.Is(err, valFault) || errors.Is(err, reference.ErrStorageFailure) {
			t.Fatalf("faultStore.DeleteHistory = %v, want %v without ErrStorageFailure", err, valFault)
		}
		if _, err := faultStore.TransferHistory(ctx, reflog.TransferRequest{
			Source:      secretRef,
			Destination: stolenRef,
			Committer:   testIdent(200),
		}); !errors.Is(err, valFault) || errors.Is(err, reference.ErrStorageFailure) {
			t.Fatalf("faultStore.TransferHistory = %v, want %v without ErrStorageFailure", err, valFault)
		}
	})

	t.Run("TransferCleanupRetainsNonMemberRootsAndRejectsInvalidRollForward", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		natV := testNativeUpdateRefValidator{}
		natStore, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{Validator: natV})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		srcRef := reference.MustNewName("refs/heads/src")
		fooName := reference.RawName("FOO")
		if _, err := natStore.Update(ctx, reference.Batch{
			Updates: []reference.Update{
				{Name: mainRef, New: reference.SetDirect(c2)},
				{Name: srcRef, New: reference.SetDirect(c1)},
			},
		}); err != nil {
			t.Fatalf("seed refs: %v", err)
		}
		if err := natStore.ImportHistory(ctx, srcRef, []reflog.Entry{{
			OldID:     c0,
			NewID:     c1,
			Committer: testIdent(100),
			Message:   "initial history",
		}}); err != nil {
			t.Fatalf("ImportHistory: %v", err)
		}

		// Transferring refs/heads/src -> FOO under ProfileNativeUpdateRef moves the ref outside
		// Each/HistoryNames membership, so the transfer temporary must be retained across both
		// Transfer completion and subsequent Expire cleanup to keep c0 and c1 exposed as GC roots.
		if _, err := natStore.Transfer(ctx, reffiles.TransferOptions{
			TransferRequest: reflog.TransferRequest{
				Source:      srcRef,
				Destination: fooName,
				Committer:   testIdent(200),
			},
		}); err != nil {
			t.Fatalf("Transfer(src -> FOO): %v", err)
		}
		rs := reflog.NewRootSource(natStore)
		rootsAfterTransfer, err := rs.Roots(ctx)
		if err != nil {
			t.Fatalf("Roots after Transfer: %v", err)
		}
		if !slices.Contains(rootsAfterTransfer, c0) || !slices.Contains(rootsAfterTransfer, c1) {
			t.Fatalf("Roots after Transfer(src -> FOO) = %v, want both %s and %s retained", rootsAfterTransfer, c0, c1)
		}

		expRes, err := natStore.Expire(ctx, reffiles.ExpireOptions{
			Name:          mainRef,
			CutoffSeconds: 0,
			GracePeriod:   opt.Of(time.Duration(0)),
			Now:           time.Unix(10_000, 0),
		})
		if err != nil {
			t.Fatalf("Expire after Transfer(src -> FOO): %v", err)
		}
		if len(expRes.Cleanup.RetainedTemporaries) != 1 || len(expRes.Cleanup.RemovedTemporaries) != 0 {
			t.Fatalf("Cleanup after Transfer(src -> FOO) = %+v, want 1 retained and 0 removed", expRes.Cleanup)
		}
		rootsAfterExpire, err := rs.Roots(ctx)
		if err != nil {
			t.Fatalf("Roots after Expire: %v", err)
		}
		if !slices.Contains(rootsAfterExpire, c0) || !slices.Contains(rootsAfterExpire, c1) {
			t.Fatalf("Roots after Expire = %v, want both %s and %s still retained", rootsAfterExpire, c0, c1)
		}

		// A logless reference transferred to a non-member ("BAR") must also adopt and retain
		// its transfer temporary within the grace period so its tip remains a GC root.
		loglessRoot := t.TempDir()
		loglessStore, err := reffiles.Open(ctx, loglessRoot, object.SHA1, reffiles.Options{Validator: natV})
		if err != nil {
			t.Fatalf("Open loglessStore: %v", err)
		}
		loglessSrc := reference.MustNewName("refs/heads/logless")
		barName := reference.RawName("BAR")
		if _, err := loglessStore.Update(ctx, reference.Batch{
			Updates: []reference.Update{
				{Name: mainRef, New: reference.SetDirect(c2)},
				{Name: loglessSrc, New: reference.SetDirect(c0)},
			},
		}); err != nil {
			t.Fatalf("seed loglessStore: %v", err)
		}
		if _, err := loglessStore.Transfer(ctx, reffiles.TransferOptions{
			GracePeriod: opt.Of(time.Hour),
			TransferRequest: reflog.TransferRequest{
				Source:      loglessSrc,
				Destination: barName,
				Committer:   testIdent(250),
			},
		}); err != nil {
			t.Fatalf("Transfer(logless -> BAR): %v", err)
		}
		loglessRoots, err := reflog.NewRootSource(loglessStore).Roots(ctx)
		if err != nil {
			t.Fatalf("loglessStore Roots: %v", err)
		}
		if !slices.Contains(loglessRoots, c0) {
			t.Fatalf("Roots after logless Transfer(refs/heads/logless -> BAR) = %v, want %s retained during grace", loglessRoots, c0)
		}

		// Prefix-conflicting roll-forward on a default store must reject invalid destination names
		// ("refs/heads/a~bad" and "FOO"), retain the temporary, and never create invalid refs on disk.
		defRoot := t.TempDir()
		defStore, err := reffiles.Open(ctx, defRoot, object.SHA1, reffiles.Options{
			Validator: testDefaultValidator{},
		})
		if err != nil {
			t.Fatalf("Open defStore: %v", err)
		}
		logsRefsDir := filepath.Join(defRoot, "logs", "refs")
		if err := os.MkdirAll(logsRefsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		for i, badDst := range []string{"refs/heads/a~bad", "FOO"} {
			tmpName := fmt.Sprintf(".tmp-renamed-log-000000000000000%d", i+1)
			tmpPath := filepath.Join(logsRefsDir, tmpName)
			tmpPayload := fmt.Sprintf(
				"# git-go-transfer v1\nformat sha1\nmode rename\nprefix_conflict true\nsource refs/heads/a/b\ndestination %s\ntip %s\nhad_source_log false\n---\n",
				badDst, c1,
			)
			if err := os.WriteFile(tmpPath, []byte(tmpPayload), 0o644); err != nil {
				t.Fatal(err)
			}
			res, expErr := defStore.Expire(ctx, reffiles.ExpireOptions{
				Name:          mainRef,
				CutoffSeconds: 0,
			})
			if !errors.Is(expErr, reference.ErrInvalidName) {
				t.Fatalf("Expire with invalid roll-forward destination %q = %v, want ErrInvalidName", badDst, expErr)
			}
			if !slices.Contains(res.Cleanup.RetainedTemporaries, tmpName) {
				t.Fatalf("Cleanup.RetainedTemporaries = %v, want %q", res.Cleanup.RetainedTemporaries, tmpName)
			}
			if _, stErr := os.Stat(filepath.Join(defRoot, filepath.FromSlash(badDst))); !errors.Is(stErr, os.ErrNotExist) {
				t.Fatalf("invalid destination %q created on disk: %v", badDst, stErr)
			}
			if err := os.Remove(tmpPath); err != nil {
				t.Fatal(err)
			}
		}
	})

	t.Run("ExcludeNamesIsolatesMutationsAndObstructions", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		natV := testNativeUpdateRefValidator{}
		rawStore, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{
			EnablePackedRefs: true,
			Validator:        natV,
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		symToHead := reference.MustNewName("refs/heads/sym-head")
		bisectBad := reference.MustNewName("refs/bisect/bad")
		if _, err := rawStore.UpdateWithLog(ctx, reflog.Batch{
			Updates: []reflog.BatchUpdate{
				{
					Name:    headRef,
					NoDeref: true,
					New:     reference.SetDirect(c1),
					Log:     opt.Of(reflog.Input{Committer: testIdent(100), Message: "head init"}),
				},
				{
					Name: mainRef,
					New:  reference.SetDirect(c1),
				},
				{
					Name: symToHead,
					New:  reference.SetSymbolic(headRef),
				},
				{
					Name: wtPrivRef,
					New:  reference.SetDirect(c1),
					Log:  opt.Of(reflog.Input{Committer: testIdent(100), Message: "wt priv init"}),
				},
				{
					Name: bisectBad,
					New:  reference.SetDirect(c1),
					Log:  opt.Of(reflog.Input{Committer: testIdent(100), Message: "bisect bad init"}),
				},
			},
		}); err != nil {
			t.Fatalf("seed rawStore: %v", err)
		}
		// Pack refs/worktree/private into packed-refs while keeping its reflog and leaving refs/bisect/bad loose.
		packedBytes, err := files.FormatPackedRefs(object.SHA1, []files.PackedRecord{{
			Name: wtPrivRef,
			ID:   c1,
		}}, true, true)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "packed-refs"), packedBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(root, "refs", "worktree", "private")); err != nil {
			t.Fatal(err)
		}

		sharedView := rawStore.WithExcludeNames(isWorktreePrivateName)
		if _, err := sharedView.DeleteHistory(ctx, reflog.DeleteRequest{
			Name:      headRef,
			RemoveAll: true,
			DeleteRef: true,
		}); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("sharedView.DeleteHistory(HEAD) = %v, want ErrInvalidName", err)
		}
		if _, err := sharedView.Expire(ctx, reffiles.ExpireOptions{
			Name:             headRef,
			CutoffSeconds:    999_999,
			DeleteRefIfEmpty: true,
		}); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("sharedView.Expire(HEAD) = %v, want ErrInvalidName", err)
		}
		if err := sharedView.AppendHistory(ctx, reflog.AppendRequest{
			Name:      headRef,
			OldID:     c1,
			NewID:     c2,
			Committer: testIdent(110),
			Message:   "denied append",
		}); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("sharedView.AppendHistory(HEAD) = %v, want ErrInvalidName", err)
		}
		if err := sharedView.ImportHistory(ctx, wtPrivRef, []reflog.Entry{{
			OldID:     c1,
			NewID:     c2,
			Committer: testIdent(120),
			Message:   "denied import",
		}}); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("sharedView.ImportHistory(wtPrivRef) = %v, want ErrInvalidName", err)
		}
		for _, badBatch := range []reference.Batch{
			{Updates: []reference.Update{{Name: headRef, NoDeref: true, Old: reference.ExpectAny(), New: reference.Delete()}}},
			{Updates: []reference.Update{{Name: wtPrivRef, NoDeref: true, New: reference.SetDirect(c2)}}},
			{Updates: []reference.Update{{Name: symToHead, New: reference.SetDirect(c2)}}},
		} {
			if _, err := sharedView.Update(ctx, badBatch); !errors.Is(err, reference.ErrInvalidName) {
				t.Fatalf("sharedView.Update(%+v) = %v, want ErrInvalidName", badBatch.Updates, err)
			}
		}
		if _, err := sharedView.Transfer(ctx, reffiles.TransferOptions{
			TransferRequest: reflog.TransferRequest{
				Source:      mainRef,
				Destination: wtPrivRef,
				Committer:   testIdent(130),
			},
		}); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("sharedView.Transfer(main -> wtPrivRef) = %v, want ErrInvalidName", err)
		}

		// Creating shared "refs/worktree" must treat the live excluded reflog logs/refs/worktree/private
		// as an outside-membership obstruction (StorageFailureError) rather than unlinking it.
		wtTopShared := reference.MustNewName("refs/worktree")
		if _, err := sharedView.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: wtTopShared, New: reference.SetDirect(c2)}},
		}); !errors.Is(err, reference.ErrStorageFailure) {
			t.Fatalf("sharedView.Update(create refs/worktree over excluded log) = %v, want ErrStorageFailure", err)
		}
		// Creating shared "refs/bisect" must treat loose excluded refs/bisect/bad as outside-membership
		// obstruction (StorageFailureError), never leaking bisect/bad in NameConflictError.
		bisectTopShared := reference.MustNewName("refs/bisect")
		if _, err := sharedView.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: bisectTopShared, New: reference.SetDirect(c2)}},
		}); !errors.Is(err, reference.ErrStorageFailure) || errors.Is(err, reference.ErrNameConflict) {
			t.Fatalf("sharedView.Update(create refs/bisect over loose excluded ref) = %v, want ErrStorageFailure without ErrNameConflict", err)
		}

		// Excluded references and their reflogs must remain intact in rawStore!
		if val, err := rawStore.Lookup(ctx, headRef); err != nil || val.TargetID() != c1 {
			t.Fatalf("rawStore.Lookup(HEAD) = (%v, %v), want %s", val, err, c1)
		}
		if has, err := rawStore.HasHistory(ctx, headRef); err != nil || !has {
			t.Fatalf("rawStore.HasHistory(HEAD) = (%v, %v), want (true, nil)", has, err)
		}
		if val, err := rawStore.Lookup(ctx, wtPrivRef); err != nil || val.TargetID() != c1 {
			t.Fatalf("rawStore.Lookup(wtPrivRef) = (%v, %v), want %s", val, err, c1)
		}
		if has, err := rawStore.HasHistory(ctx, wtPrivRef); err != nil || !has {
			t.Fatalf("rawStore.HasHistory(wtPrivRef) = (%v, %v), want (true, nil)", has, err)
		}

		// Excluded ancestor log file must not be unlinked when creating a descendant reflog.
		ancRoot := t.TempDir()
		ancRaw, err := reffiles.Open(ctx, ancRoot, object.SHA1, reffiles.DefaultOptions())
		if err != nil {
			t.Fatal(err)
		}
		ancRef := reference.MustNewName("refs/heads/anc")
		descRef := reference.MustNewName("refs/heads/anc/child")
		if _, err := ancRaw.UpdateWithLog(ctx, reflog.Batch{
			Updates: []reflog.BatchUpdate{{
				Name: ancRef,
				New:  reference.SetDirect(c1),
				Log:  opt.Of(reflog.Input{Committer: testIdent(100), Message: "anc log"}),
			}},
		}); err != nil {
			t.Fatal(err)
		}
		packedAnc, err := files.FormatPackedRefs(object.SHA1, []files.PackedRecord{{Name: ancRef, ID: c1}}, true, true)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ancRoot, "packed-refs"), packedAnc, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(ancRoot, "refs", "heads", "anc")); err != nil {
			t.Fatal(err)
		}
		ancExclView := ancRaw.WithExcludeNames(func(n reference.Name) bool { return n == ancRef })
		if _, err := ancExclView.UpdateWithLog(ctx, reflog.Batch{
			Updates: []reflog.BatchUpdate{{
				Name: descRef,
				New:  reference.SetDirect(c2),
				Log:  opt.Of(reflog.Input{Committer: testIdent(110), Message: "child log"}),
			}},
		}); !errors.Is(err, reference.ErrStorageFailure) {
			t.Fatalf("ancExclView.Update(descendant with excluded ancestor log) = %v, want ErrStorageFailure", err)
		}
		if has, err := ancRaw.HasHistory(ctx, ancRef); err != nil || !has {
			t.Fatalf("ancRaw.HasHistory(ancRef) = (%v, %v), want (true, nil)", has, err)
		}

		// Worktree-like view (excluding shared refs) allows NoDeref HEAD -> Symbolic(refs/heads/main)
		// while rejecting dereferenced HEAD updates.
		privView := rawStore.WithExcludeNames(func(n reference.Name) bool { return !isWorktreePrivateName(n) })
		if _, err := privView.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: headRef, NoDeref: true, New: reference.SetSymbolic(mainRef)}},
		}); err != nil {
			t.Fatalf("privView.Update(NoDeref HEAD -> Symbolic(main)) = %v, want nil", err)
		}
		if _, err := privView.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: headRef, New: reference.SetDirect(c2)}},
		}); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("privView.Update(deref HEAD -> excluded main) = %v, want ErrInvalidName", err)
		}
	})

	t.Run("CorruptPackedRefsRemainsDistinguishableFromStorageFailure", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		s, err := reffiles.Open(ctx, root, object.SHA1, reffiles.DefaultOptions())
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := s.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: mainRef, New: reference.SetDirect(c1)}},
		}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "packed-refs"), []byte("not-a-valid-hex refs/heads/corrupt\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		absentRef := reference.MustNewName("refs/heads/absent")
		if _, err := s.DeleteHistory(ctx, reflog.DeleteRequest{
			Name:      absentRef,
			RemoveAll: true,
		}); !errors.Is(err, reference.ErrCorrupt) || errors.Is(err, reference.ErrStorageFailure) {
			t.Fatalf("DeleteHistory with corrupt packed-refs = %v, want ErrCorrupt without ErrStorageFailure", err)
		}
		if _, err := s.Transfer(ctx, reffiles.TransferOptions{
			TransferRequest: reflog.TransferRequest{
				Source:      absentRef,
				Destination: stolenRef,
				Committer:   testIdent(100),
			},
		}); !errors.Is(err, reference.ErrCorrupt) || errors.Is(err, reference.ErrStorageFailure) {
			t.Fatalf("Transfer with corrupt packed-refs = %v, want ErrCorrupt without ErrStorageFailure", err)
		}
		if _, err := s.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: stolenRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)}},
		}); !errors.Is(err, reference.ErrCorrupt) || errors.Is(err, reference.ErrStorageFailure) {
			t.Fatalf("Update with corrupt packed-refs = %v, want ErrCorrupt without ErrStorageFailure", err)
		}

		// Corruption appearing after PhasePrepared (hit during step execution via
		// attachStepBatchErr) must also remain ErrCorrupt without ErrStorageFailure.
		stepRoot := t.TempDir()
		stepStore, err := reffiles.Open(ctx, stepRoot, object.SHA1, reffiles.DefaultOptions())
		if err != nil {
			t.Fatalf("Open stepStore: %v", err)
		}
		_, stepErr := stepStore.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: stolenRef, Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)}},
			Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
				if ev.Phase == reference.PhasePrepared {
					return os.WriteFile(filepath.Join(stepRoot, "packed-refs"), []byte("corrupt-during-apply refs/heads/bad\n"), 0o644)
				}
				return nil
			}),
		})
		if !errors.Is(stepErr, reference.ErrCorrupt) || errors.Is(stepErr, reference.ErrStorageFailure) {
			t.Fatalf("Update with step-time corrupt packed-refs = %v, want ErrCorrupt without ErrStorageFailure", stepErr)
		}
	})

	t.Run("StepExecutionCancellationAndOperationalErrorsPreserveKind", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		skipPackRef := reference.MustNewName("refs/heads/skip-pack")
		s, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{
			EnablePackedRefs:   true,
			ExcludePackedNames: func(n reference.Name) bool { return n == skipPackRef },
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := s.UpdateWithLog(ctx, reflog.Batch{
			Updates: []reflog.BatchUpdate{
				{Name: mainRef, New: reference.SetDirect(c1), Log: opt.Of(reflog.Input{Committer: testIdent(10), Message: "m1"})},
				{Name: skipPackRef, New: reference.SetDirect(c1)},
			},
		}); err != nil {
			t.Fatal(err)
		}

		// Cancelling ctx in PhasePrepared before step execution must return context.Canceled without ErrStorageFailure.
		stepCtx, cancelStep := context.WithCancel(ctx)
		_, cancelErr := s.UpdateWithLog(stepCtx, reflog.Batch{
			Updates: []reflog.BatchUpdate{{
				Name: mainRef,
				Old:  reference.ExpectID(c1),
				New:  reference.SetDirect(c2),
				Log:  opt.Of(reflog.Input{Committer: testIdent(20), Message: "m2"}),
			}},
			Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
				if ev.Phase == reference.PhasePrepared {
					cancelStep()
				}
				return nil
			}),
		})
		if !errors.Is(cancelErr, context.Canceled) || errors.Is(cancelErr, reference.ErrStorageFailure) {
			t.Fatalf("step-cancelled Update = %v, want context.Canceled without ErrStorageFailure", cancelErr)
		}

		// Cancelling ctx inside executeSetStep (after PhasePrepared) must also return context.Canceled without ErrStorageFailure.
		symRef := reference.MustNewName("refs/heads/sym")
		if _, err := s.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: symRef, NoDeref: true, New: reference.SetSymbolic(mainRef)}},
		}); err != nil {
			t.Fatal(err)
		}
		midCtx, cancelMid := context.WithCancel(ctx)
		afterPrepared := false
		sMid := s.BindValidator(reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
			if afterPrepared && req.Op == reference.ValidateOpStoredTarget {
				cancelMid()
			}
			return nil
		}))
		_, midCancelErr := sMid.Update(midCtx, reference.Batch{
			Updates: []reference.Update{{
				Name:    symRef,
				NoDeref: true,
				Old:     reference.ExpectAny(),
				New:     reference.SetDirect(c2),
			}},
			Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
				if ev.Phase == reference.PhasePrepared {
					afterPrepared = true
				}
				return nil
			}),
		})
		if !errors.Is(midCancelErr, context.Canceled) || errors.Is(midCancelErr, reference.ErrStorageFailure) {
			t.Fatalf("mid-step cancelled Update = %v, want context.Canceled without ErrStorageFailure", midCancelErr)
		}

		// Self-transfer propagates operational validator errors instead of swallowing them.
		opBoom := errors.New("lookup validator backend failure")
		sBoom := s.BindValidator(reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
			if req.Op == reference.ValidateOpLookup {
				return opBoom
			}
			return nil
		}))
		if _, err := sBoom.TransferHistory(ctx, reflog.TransferRequest{
			Source:      mainRef,
			Destination: mainRef,
			Committer:   testIdent(30),
		}); !errors.Is(err, opBoom) {
			t.Fatalf("self-transfer with operational validator err = %v, want %v", err, opBoom)
		}

		// PackRefs and MeasurePackRefs honor Options.ExcludePackedNames.
		meas, err := s.MeasurePackRefs(ctx, reffiles.MeasurePackOptions{
			Objects: objectCheckerFunc(func(context.Context, object.ID) (bool, error) { return true, nil }),
		})
		if err != nil || meas.EligibleLoose != 1 {
			t.Fatalf("MeasurePackRefs = (%+v, %v), want EligibleLoose=1", meas, err)
		}
		pRes, err := s.PackRefs(ctx, reffiles.PackOptions{Prune: true})
		if err != nil || pRes.PackedRecords != 1 || slices.Contains(pRes.RemovedLoose, skipPackRef) {
			t.Fatalf("PackRefs = (%+v, %v), want PackedRecords=1 and skipPackRef retained loose", pRes, err)
		}
		if _, stErr := os.Stat(filepath.Join(root, "refs", "heads", "skip-pack")); stErr != nil {
			t.Fatalf("skip-pack loose file pruned despite ExcludePackedNames: %v", stErr)
		}
	})
}
