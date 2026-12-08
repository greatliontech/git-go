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

	"github.com/greatliontech/git-go/lib/filetree"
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

func TestCaseConflictingRenameOnCaseInsensitiveFS(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c1 := oid(t, object.SHA1, '1')
	c2 := oid(t, object.SHA1, '2')

	type storeHarness struct {
		name     string
		open     func(t *testing.T, opts reffiles.Options) (*reffiles.Store, func(rel string, data []byte), func(rel string) bool)
		realFold bool
	}
	harnesses := []storeHarness{
		{
			name:     "case_fold_tree",
			realFold: true,
			open: func(t *testing.T, opts reffiles.Options) (*reffiles.Store, func(string, []byte), func(string) bool) {
				t.Helper()
				tr := newCaseFoldTree()
				// Seed a directory entry so probeTreeCaseInsensitive can auto-detect
				// case-insensitivity when CaseSensitivity == CaseSensitivityAuto.
				if opts.CaseSensitivity == reffiles.CaseSensitivityAuto {
					if err := tr.PublishFile(ctx, "HEAD", []byte("ref: refs/heads/main\n"), filetree.WriteOptions{}); err != nil {
						t.Fatal(err)
					}
				}
				s, err := reffiles.OpenTree(ctx, tr, object.SHA1, opts)
				if err != nil {
					t.Fatalf("OpenTree: %v", err)
				}
				writeRaw := func(rel string, data []byte) {
					t.Helper()
					if err := tr.PublishFile(ctx, rel, data, filetree.WriteOptions{CreateParents: true}); err != nil {
						t.Fatal(err)
					}
				}
				existsRaw := func(rel string) bool {
					_, err := tr.Lstat(ctx, rel)
					return err == nil
				}
				return s, writeRaw, existsRaw
			},
		},
		{
			name: "os_case_insensitive",
			open: func(t *testing.T, opts reffiles.Options) (*reffiles.Store, func(string, []byte), func(string) bool) {
				t.Helper()
				root := t.TempDir()
				opts.CaseSensitivity = reffiles.CaseInsensitive
				s, err := reffiles.Open(ctx, root, object.SHA1, opts)
				if err != nil {
					t.Fatalf("Open: %v", err)
				}
				writeRaw := func(rel string, data []byte) {
					t.Helper()
					full := filepath.Join(root, filepath.FromSlash(rel))
					if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(full, data, 0o644); err != nil {
						t.Fatal(err)
					}
				}
				existsRaw := func(rel string) bool {
					_, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
					return err == nil
				}
				return s, writeRaw, existsRaw
			},
		},
	}

	collectNames := func(t *testing.T, s *reffiles.Store, prefix string) []string {
		t.Helper()
		var got []string
		if err := s.Each(ctx, prefix, func(r reference.Ref) error {
			got = append(got, r.Name)
			return nil
		}); err != nil {
			t.Fatalf("Each(%q): %v", prefix, err)
		}
		return got
	}

	for _, h := range harnesses {
		t.Run(h.name, func(t *testing.T) {
			t.Parallel()

			t.Run("leaf_case_only_rename_both_directions_with_history_and_head", func(t *testing.T) {
				t.Parallel()
				head := reference.MustNewName("HEAD")
				lower := reference.MustNewName("refs/heads/casebranch")
				upper := reference.MustNewName("refs/heads/CaseBranch")

				s, _, _ := h.open(t, reffiles.Options{EnablePackedRefs: true})
				if !s.Properties().CaseConflictsPossible {
					t.Fatalf("expected CaseConflictsPossible=true")
				}
				if err := reflog.Apply(ctx, s,
					reflog.BatchUpdate{Name: head, NoDeref: true, New: reference.SetSymbolic(lower), Log: opt.Of(reflog.Input{Committer: testIdent(10), Message: "checkout"})},
					reflog.BatchUpdate{Name: lower, New: reference.SetDirect(c1), Log: opt.Of(reflog.Input{Committer: testIdent(10), Message: "seed 1"})},
				); err != nil {
					t.Fatal(err)
				}
				if _, err := s.UpdateWithLog(ctx, reflog.Batch{
					TrackedSymref: opt.Of(head),
					Updates: []reflog.BatchUpdate{{
						Name: lower,
						Old:  reference.ExpectID(c1),
						New:  reference.SetDirect(c2),
						Log:  opt.Of(reflog.Input{Committer: testIdent(20), Message: "seed 2"}),
					}},
				}); err != nil {
					t.Fatal(err)
				}

				// Case-only copy must still fail with ErrCaseConflict before mutation.
				if _, err := s.Transfer(ctx, reffiles.TransferOptions{
					TransferRequest: reflog.TransferRequest{
						Source:         lower,
						Destination:    upper,
						Copy:           true,
						OldSource:      reference.ExpectID(c2),
						OldDestination: reference.ExpectNoRef(),
						Committer:      testIdent(25),
					},
				}); !errors.Is(err, reference.ErrCaseConflict) {
					t.Fatalf("case-only Copy = %v, want ErrCaseConflict", err)
				}

				// Wrong-case source (upper -> lower while only lower exists) must fail ErrNotExist.
				if _, err := s.Transfer(ctx, reffiles.TransferOptions{
					TransferRequest: reflog.TransferRequest{
						Source:         upper,
						Destination:    lower,
						OldDestination: reference.ExpectNoRef(),
						Committer:      testIdent(26),
					},
				}); !errors.Is(err, reference.ErrNotExist) {
					t.Fatalf("wrong-case source rename = %v, want ErrNotExist", err)
				}

				// Rename lower -> upper (where dst sorts lexicographically before src!).
				tr1, err := s.Transfer(ctx, reffiles.TransferOptions{
					TransferRequest: reflog.TransferRequest{
						Source:          lower,
						Destination:     upper,
						OldSource:       reference.ExpectID(c2),
						OldDestination:  reference.ExpectNoRef(),
						Committer:       testIdent(30),
						Message:         "rename to upper",
						RetargetSymref:  opt.Of(head),
						RecordLog:       true,
						RecordSymrefLog: true,
					},
				})
				if err != nil {
					t.Fatalf("Transfer(%s -> %s): %v", lower, upper, err)
				}
				if !tr1.History.HasDestRef || tr1.History.HasSourceRef || tr1.History.NewDestRef.TargetID() != c2 {
					t.Fatalf("unexpected Transfer result: %+v", tr1.History)
				}
				if got := collectNames(t, s, "refs/heads/"); !slices.Equal(got, []string{upper.String()}) {
					t.Fatalf("Each(refs/heads/) after lower->upper = %v, want [%s]", got, upper)
				}
				if hVal, err := s.Lookup(ctx, head); err != nil || !hVal.IsSymbolic() || hVal.Target() != upper {
					t.Fatalf("HEAD after rename = (%v, %v), want Symbolic(%s)", hVal, err, upper)
				}
				hist1, err := s.History(ctx, upper)
				if err != nil || len(hist1) != 3 || hist1[0].Message != "rename to upper" || hist1[0].OldID != c2 || hist1[0].NewID != c2 || hist1[2].Message != "seed 1" {
					t.Fatalf("History(%s) = (%+v, %v), want 3 entries", upper, hist1, err)
				}
				hNames1, err := s.HistoryNames(ctx)
				if err != nil || !slices.Contains(hNames1, upper) || slices.Contains(hNames1, lower) {
					t.Fatalf("HistoryNames after lower->upper = (%v, %v), want %s without %s", hNames1, err, upper, lower)
				}

				// Reverse rename: upper -> lower (where src sorts before dst!).
				if _, err := s.Transfer(ctx, reffiles.TransferOptions{
					TransferRequest: reflog.TransferRequest{
						Source:         upper,
						Destination:    lower,
						OldSource:      reference.ExpectID(c2),
						OldDestination: reference.ExpectNoRef(),
						Committer:      testIdent(40),
						Message:        "rename back to lower",
						RetargetSymref: opt.Of(head),
						RecordLog:      true,
					},
				}); err != nil {
					t.Fatalf("reverse Transfer(%s -> %s): %v", upper, lower, err)
				}
				if got := collectNames(t, s, "refs/heads/"); !slices.Equal(got, []string{lower.String()}) {
					t.Fatalf("Each(refs/heads/) after upper->lower = %v, want [%s]", got, lower)
				}
				if hVal, err := s.Lookup(ctx, head); err != nil || !hVal.IsSymbolic() || hVal.Target() != lower {
					t.Fatalf("HEAD after reverse rename = (%v, %v), want Symbolic(%s)", hVal, err, lower)
				}
				hist2, err := s.History(ctx, lower)
				if err != nil || len(hist2) != 4 || hist2[0].Message != "rename back to lower" {
					t.Fatalf("History(%s) = (%+v, %v), want 4 entries", lower, hist2, err)
				}
			})

			t.Run("packed_source_case_only_rename_and_preexisting_loose_dst_conflict", func(t *testing.T) {
				t.Parallel()
				src := reference.MustNewName("refs/heads/packedcase")
				dst := reference.MustNewName("refs/heads/PackedCase")

				s, writeRaw, _ := h.open(t, reffiles.Options{EnablePackedRefs: true})
				if err := reflog.Apply(ctx, s, reflog.BatchUpdate{
					Name: src,
					New:  reference.SetDirect(c1),
					Log:  opt.Of(reflog.Input{Committer: testIdent(10), Message: "packed seed"}),
				}); err != nil {
					t.Fatal(err)
				}
				if _, err := s.PackRefs(ctx, reffiles.PackOptions{Prune: true}); err != nil {
					t.Fatal(err)
				}

				if _, err := s.Transfer(ctx, reffiles.TransferOptions{
					TransferRequest: reflog.TransferRequest{
						Source:         src,
						Destination:    dst,
						OldSource:      reference.ExpectID(c1),
						OldDestination: reference.ExpectNoRef(),
						Committer:      testIdent(20),
						Message:        "packed case rename",
					},
				}); err != nil {
					t.Fatalf("Transfer(packed %s -> %s): %v", src, dst, err)
				}
				if got := collectNames(t, s, "refs/heads/"); !slices.Equal(got, []string{dst.String()}) {
					t.Fatalf("Each after packed case rename = %v, want [%s]", got, dst)
				}
				hist, err := s.History(ctx, dst)
				if err != nil || len(hist) != 2 || hist[1].Message != "packed seed" {
					t.Fatalf("History(%s) = (%+v, %v), want 2 entries", dst, hist, err)
				}

				// Packed source + preexisting loose destination with ExpectNoRef must fail ErrAlreadyExists.
				src2 := reference.MustNewName("refs/heads/pcollide")
				dst2 := reference.MustNewName("refs/heads/PCollide")
				writeRaw("packed-refs", []byte(c1.String()+" "+src2.String()+"\n"))
				writeRaw("refs/heads/PCollide", []byte(c2.String()+"\n"))
				if _, err := s.Transfer(ctx, reffiles.TransferOptions{
					TransferRequest: reflog.TransferRequest{
						Source:         src2,
						Destination:    dst2,
						OldSource:      reference.ExpectID(c1),
						OldDestination: reference.ExpectNoRef(),
						Committer:      testIdent(30),
					},
				}); !errors.Is(err, reference.ErrAlreadyExists) {
					t.Fatalf("packed src + loose dst with ExpectNoRef = %v, want ErrAlreadyExists", err)
				}
			})

			t.Run("directory_case_and_case_folded_prefix_renames", func(t *testing.T) {
				t.Parallel()
				dirLowerA := reference.MustNewName("refs/heads/dir/a")
				dirUpperA := reference.MustNewName("refs/heads/DIR/a")
				dirLowerB := reference.MustNewName("refs/heads/dir/b")
				dirLowerOther := reference.MustNewName("refs/heads/dir/other")

				s, _, _ := h.open(t, reffiles.Options{
					RetainEmptyDir: func(rel string) bool { return rel == "refs" || rel == "refs/heads" },
				})
				if err := reflog.Apply(ctx, s, reflog.BatchUpdate{
					Name: dirLowerA,
					New:  reference.SetDirect(c1),
					Log:  opt.Of(reflog.Input{Committer: testIdent(10), Message: "dir init"}),
				}); err != nil {
					t.Fatal(err)
				}

				// Sibling in refs/heads/dir/ blocks directory-case rename to refs/heads/DIR/a.
				if err := reference.Apply(ctx, s, reference.Update{Name: dirLowerOther, Old: reference.ExpectNoRef(), New: reference.SetDirect(c2)}); err != nil {
					t.Fatal(err)
				}
				if _, err := s.Transfer(ctx, reffiles.TransferOptions{
					TransferRequest: reflog.TransferRequest{
						Source:         dirLowerA,
						Destination:    dirUpperA,
						OldSource:      reference.ExpectID(c1),
						OldDestination: reference.ExpectNoRef(),
						Committer:      testIdent(15),
					},
				}); !errors.Is(err, reference.ErrCaseConflict) {
					t.Fatalf("dir case rename with sibling = %v, want ErrCaseConflict", err)
				}
				if err := reference.Apply(ctx, s, reference.Update{Name: dirLowerOther, Old: reference.ExpectID(c2), New: reference.Delete()}); err != nil {
					t.Fatal(err)
				}

				// Same leaf under differently-cased dir: refs/heads/dir/a -> refs/heads/DIR/a.
				if _, err := s.Transfer(ctx, reffiles.TransferOptions{
					TransferRequest: reflog.TransferRequest{
						Source:         dirLowerA,
						Destination:    dirUpperA,
						OldSource:      reference.ExpectID(c1),
						OldDestination: reference.ExpectNoRef(),
						Committer:      testIdent(20),
						Message:        "dir upper",
					},
				}); err != nil {
					t.Fatalf("Transfer(dir/a -> DIR/a): %v", err)
				}
				if got := collectNames(t, s, "refs/heads/"); !slices.Equal(got, []string{dirUpperA.String()}) {
					t.Fatalf("Each after dir/a->DIR/a = %v, want [%s]", got, dirUpperA)
				}
				if hNames, err := s.HistoryNames(ctx); err != nil || !slices.Contains(hNames, dirUpperA) || slices.Contains(hNames, dirLowerA) {
					t.Fatalf("HistoryNames after dir/a->DIR/a = (%v, %v), want %s without %s", hNames, err, dirUpperA, dirLowerA)
				}

				// Different leaf under differently-cased dir: refs/heads/DIR/a -> refs/heads/dir/b.
				if _, err := s.Transfer(ctx, reffiles.TransferOptions{
					TransferRequest: reflog.TransferRequest{
						Source:         dirUpperA,
						Destination:    dirLowerB,
						OldSource:      reference.ExpectID(c1),
						OldDestination: reference.ExpectNoRef(),
						Committer:      testIdent(30),
						Message:        "dir lower b",
					},
				}); err != nil {
					t.Fatalf("Transfer(DIR/a -> dir/b): %v", err)
				}
				if got := collectNames(t, s, "refs/heads/"); !slices.Equal(got, []string{dirLowerB.String()}) {
					t.Fatalf("Each after DIR/a->dir/b = %v, want [%s]", got, dirLowerB)
				}
				if hNames, err := s.HistoryNames(ctx); err != nil || !slices.Contains(hNames, dirLowerB) || slices.Contains(hNames, dirUpperA) {
					t.Fatalf("HistoryNames after DIR/a->dir/b = (%v, %v), want %s without %s", hNames, err, dirLowerB, dirUpperA)
				}

				// Retained dir case change: refs/heads/dir/b -> refs/HEADS/only.
				headsUpper := reference.MustNewName("refs/HEADS/only")
				if _, err := s.Transfer(ctx, reffiles.TransferOptions{
					TransferRequest: reflog.TransferRequest{
						Source:         dirLowerB,
						Destination:    headsUpper,
						OldSource:      reference.ExpectID(c1),
						OldDestination: reference.ExpectNoRef(),
						Committer:      testIdent(35),
					},
				}); err != nil {
					t.Fatalf("Transfer(refs/heads/dir/b -> refs/HEADS/only): %v", err)
				}
				if got := collectNames(t, s, "refs/"); !slices.Equal(got, []string{headsUpper.String()}) {
					t.Fatalf("Each(refs/) after refs/heads->refs/HEADS = %v, want [%s]", got, headsUpper)
				}

				// Case-folded prefix rename forward & reverse: refs/heads/CasePre <-> refs/heads/casepre/child.
				casePre := reference.MustNewName("refs/heads/CasePre")
				casePreChild := reference.MustNewName("refs/heads/casepre/child")
				if err := reference.Apply(ctx, s, reference.Update{Name: headsUpper, Old: reference.ExpectID(c1), New: reference.Delete()}); err != nil {
					t.Fatal(err)
				}
				if err := reflog.Apply(ctx, s, reflog.BatchUpdate{
					Name: casePre,
					New:  reference.SetDirect(c2),
					Log:  opt.Of(reflog.Input{Committer: testIdent(40), Message: "pre init"}),
				}); err != nil {
					t.Fatal(err)
				}
				if _, err := s.Transfer(ctx, reffiles.TransferOptions{
					TransferRequest: reflog.TransferRequest{
						Source:         casePre,
						Destination:    casePreChild,
						OldSource:      reference.ExpectID(c2),
						OldDestination: reference.ExpectNoRef(),
						Committer:      testIdent(50),
						Message:        "to child",
					},
				}); err != nil {
					t.Fatalf("Transfer(CasePre -> casepre/child): %v", err)
				}
				if got := collectNames(t, s, "refs/heads/"); !slices.Equal(got, []string{casePreChild.String()}) {
					t.Fatalf("Each after CasePre->casepre/child = %v, want [%s]", got, casePreChild)
				}
				if _, err := s.Transfer(ctx, reffiles.TransferOptions{
					TransferRequest: reflog.TransferRequest{
						Source:         casePreChild,
						Destination:    casePre,
						OldSource:      reference.ExpectID(c2),
						OldDestination: reference.ExpectNoRef(),
						Committer:      testIdent(60),
						Message:        "back to parent",
					},
				}); err != nil {
					t.Fatalf("Transfer(casepre/child -> CasePre): %v", err)
				}
				if got := collectNames(t, s, "refs/heads/"); !slices.Equal(got, []string{casePre.String()}) {
					t.Fatalf("Each after casepre/child->CasePre = %v, want [%s]", got, casePre)
				}
				hist, err := s.History(ctx, casePre)
				if err != nil || len(hist) != 3 || hist[0].Message != "back to parent" || hist[2].Message != "pre init" {
					t.Fatalf("History(%s) = (%+v, %v), want 3 entries", casePre, hist, err)
				}
			})

			t.Run("custom_retarget_symref_case_conflicts_and_failed_transfer_dir_cleanup", func(t *testing.T) {
				t.Parallel()
				src := reference.MustNewName("refs/heads/src")
				sym := reference.MustNewName("refs/heads/SymTarget")
				symLower := reference.MustNewName("refs/heads/symtarget")
				srcUpper := reference.MustNewName("refs/heads/SRC")
				dst := reference.MustNewName("refs/heads/dst")

				s, _, existsRaw := h.open(t, reffiles.Options{})
				if err := reference.Apply(ctx, s,
					reference.Update{Name: src, Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)},
					reference.Update{Name: sym, NoDeref: true, Old: reference.ExpectNoRef(), New: reference.SetSymbolic(src)},
				); err != nil {
					t.Fatal(err)
				}

				// Renaming src -> symLower with RetargetSymref=sym must report ErrCaseConflict, not ErrLockHeld.
				if _, err := s.Transfer(ctx, reffiles.TransferOptions{
					TransferRequest: reflog.TransferRequest{
						Source:         src,
						Destination:    symLower,
						OldSource:      reference.ExpectID(c1),
						OldDestination: reference.ExpectNoRef(),
						Committer:      testIdent(10),
						RetargetSymref: opt.Of(sym),
					},
				}); !errors.Is(err, reference.ErrCaseConflict) {
					t.Fatalf("Transfer(dst conflicts with RetargetSymref) = %v, want ErrCaseConflict", err)
				}

				// Failed transfer to a deep nonexistent dst subdir cleans up pre-transfer lock dir.
				deepDst := reference.MustNewName("refs/heads/cleanme/deep/dst")
				if _, err := s.Transfer(ctx, reffiles.TransferOptions{
					TransferRequest: reflog.TransferRequest{
						Source:         src,
						Destination:    deepDst,
						OldSource:      reference.ExpectID(c2), // wrong old -> fails before mutation
						OldDestination: reference.ExpectNoRef(),
						Committer:      testIdent(15),
					},
				}); !errors.Is(err, reference.ErrWrongOldValue) {
					t.Fatalf("Transfer(wrong old) = %v, want ErrWrongOldValue", err)
				}
				if existsRaw("refs/heads/cleanme") {
					t.Fatalf("expected refs/heads/cleanme cleaned up after failed transfer")
				}

				// Non-existent RetargetSymref matching src's case must not self-deadlock.
				if _, err := s.Transfer(ctx, reffiles.TransferOptions{
					TransferRequest: reflog.TransferRequest{
						Source:         src,
						Destination:    dst,
						OldSource:      reference.ExpectID(c1),
						OldDestination: reference.ExpectNoRef(),
						Committer:      testIdent(20),
						RetargetSymref: opt.Of(srcUpper),
					},
				}); err != nil {
					t.Fatalf("Transfer(RetargetSymref case-aliases src) = %v, want nil", err)
				}
			})

			t.Run("top_level_refs_case_rename_avoids_logs_refs_self_obstruction", func(t *testing.T) {
				t.Parallel()
				s, _, _ := h.open(t, reffiles.Options{})
				refsFoo := reference.MustNewName("refs/foo")
				upperRefs := reference.MustNewName("Refs")
				upperRefsFoo := reference.MustNewName("REFS/foo")

				if err := reflog.Apply(ctx, s, reflog.BatchUpdate{
					Name: refsFoo,
					New:  reference.SetDirect(c1),
					Log:  opt.Of(reflog.Input{Committer: testIdent(10), Message: "refs/foo init"}),
				}); err != nil {
					t.Fatal(err)
				}
				// refs/foo -> Refs must store its transfer temporary in logs/ rather than logs/refs/.
				if _, err := s.Transfer(ctx, reffiles.TransferOptions{
					TransferRequest: reflog.TransferRequest{
						Source:         refsFoo,
						Destination:    upperRefs,
						OldSource:      reference.ExpectID(c1),
						OldDestination: reference.ExpectNoRef(),
						Committer:      testIdent(20),
						Message:        "to Refs",
					},
				}); err != nil {
					t.Fatalf("Transfer(refs/foo -> Refs): %v", err)
				}
				if got := collectNames(t, s, ""); !slices.Contains(got, "Refs") || slices.Contains(got, "refs/foo") {
					t.Fatalf("Each after refs/foo->Refs = %v", got)
				}
				if hNames, err := s.HistoryNames(ctx); err != nil || !slices.Contains(hNames, upperRefs) || slices.Contains(hNames, refsFoo) {
					t.Fatalf("HistoryNames after refs/foo->Refs = (%v, %v)", hNames, err)
				}

				// Refs -> refs/foo -> REFS/foo must materialize REFS/foo in both loose and logs/.
				if _, err := s.Transfer(ctx, reffiles.TransferOptions{
					TransferRequest: reflog.TransferRequest{
						Source:         upperRefs,
						Destination:    refsFoo,
						OldSource:      reference.ExpectID(c1),
						OldDestination: reference.ExpectNoRef(),
						Committer:      testIdent(25),
						Message:        "back to refs/foo",
					},
				}); err != nil {
					t.Fatalf("Transfer(Refs -> refs/foo): %v", err)
				}
				if _, err := s.Transfer(ctx, reffiles.TransferOptions{
					TransferRequest: reflog.TransferRequest{
						Source:         refsFoo,
						Destination:    upperRefsFoo,
						OldSource:      reference.ExpectID(c1),
						OldDestination: reference.ExpectNoRef(),
						Committer:      testIdent(30),
						Message:        "to REFS/foo",
					},
				}); err != nil {
					t.Fatalf("Transfer(refs/foo -> REFS/foo): %v", err)
				}
				if got := collectNames(t, s, ""); !slices.Contains(got, "REFS/foo") || slices.Contains(got, "refs/foo") {
					t.Fatalf("Each after refs/foo->REFS/foo = %v", got)
				}
				if hNames, err := s.HistoryNames(ctx); err != nil || !slices.Contains(hNames, upperRefsFoo) || slices.Contains(hNames, refsFoo) {
					t.Fatalf("HistoryNames after refs/foo->REFS/foo = (%v, %v)", hNames, err)
				}
			})

			t.Run("case_aliased_ancestor_and_wrong_case_non_conflict_transfers", func(t *testing.T) {
				t.Parallel()
				s, _, _ := h.open(t, reffiles.Options{})
				casePre := reference.MustNewName("refs/heads/CasePre")
				casePreChild := reference.MustNewName("refs/heads/casepre/child")
				src := reference.MustNewName("refs/heads/src")
				bar := reference.MustNewName("refs/heads/bar")
				barUpper := reference.MustNewName("refs/heads/Bar")

				if err := reference.Apply(ctx, s,
					reference.Update{Name: casePre, Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)},
					reference.Update{Name: src, Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)},
					reference.Update{Name: barUpper, Old: reference.ExpectNoRef(), New: reference.SetDirect(c2)},
				); err != nil {
					t.Fatal(err)
				}
				// Absent casepre/child -> CasePre must return ErrNotExist, not ErrNameConflict.
				if _, err := s.Transfer(ctx, reffiles.TransferOptions{
					TransferRequest: reflog.TransferRequest{
						Source:         casePreChild,
						Destination:    casePre,
						OldDestination: reference.ExpectID(c1),
						Committer:      testIdent(10),
					},
				}); !errors.Is(err, reference.ErrNotExist) {
					t.Fatalf("absent casepre/child -> CasePre = %v, want ErrNotExist", err)
				}
				// src -> casepre/child with loose CasePre must return ErrCaseConflict, not ErrNameConflict.
				if _, err := s.Transfer(ctx, reffiles.TransferOptions{
					TransferRequest: reflog.TransferRequest{
						Source:         src,
						Destination:    casePreChild,
						OldSource:      reference.ExpectID(c1),
						OldDestination: reference.ExpectNoRef(),
						Committer:      testIdent(15),
					},
				}); !errors.Is(err, reference.ErrCaseConflict) {
					t.Fatalf("src -> casepre/child with loose CasePre = %v, want ErrCaseConflict", err)
				}
				// Wrong-case src with non-conflicting dst must fail ErrNotExist (never alias CasePre).
				if _, err := s.Transfer(ctx, reffiles.TransferOptions{
					TransferRequest: reflog.TransferRequest{
						Source:         reference.MustNewName("refs/heads/casepre"),
						Destination:    reference.MustNewName("refs/heads/other"),
						OldDestination: reference.ExpectNoRef(),
						Committer:      testIdent(20),
					},
				}); !errors.Is(err, reference.ErrNotExist) {
					t.Fatalf("wrong-case src -> other = %v, want ErrNotExist", err)
				}
				// src -> bar with ExpectNoRef when Bar exists must report ErrCaseConflict, not ErrAlreadyExists.
				if _, err := s.Transfer(ctx, reffiles.TransferOptions{
					TransferRequest: reflog.TransferRequest{
						Source:         src,
						Destination:    bar,
						OldSource:      reference.ExpectID(c1),
						OldDestination: reference.ExpectNoRef(),
						Committer:      testIdent(25),
					},
				}); !errors.Is(err, reference.ErrCaseConflict) {
					t.Fatalf("src -> bar when Bar exists = %v, want ErrCaseConflict", err)
				}
			})

			t.Run("obstructed_directory_case_rename_fails_before_deleting_source", func(t *testing.T) {
				t.Parallel()
				// Subcase A: leftover reflog in logs/refs/heads/dir/ obstructs dir/a -> DIR/a.
				sA, writeRawA, _ := h.open(t, reffiles.Options{})
				dirA := reference.MustNewName("refs/heads/dir/a")
				dirUpperA := reference.MustNewName("refs/heads/DIR/a")
				if err := reflog.Apply(ctx, sA, reflog.BatchUpdate{
					Name: dirA,
					New:  reference.SetDirect(c1),
					Log:  opt.Of(reflog.Input{Committer: testIdent(10), Message: "dir a"}),
				}); err != nil {
					t.Fatal(err)
				}
				writeRawA("logs/refs/heads/dir/oldbranch", []byte{})
				if _, err := sA.Transfer(ctx, reffiles.TransferOptions{
					TransferRequest: reflog.TransferRequest{
						Source:         dirA,
						Destination:    dirUpperA,
						OldSource:      reference.ExpectID(c1),
						OldDestination: reference.ExpectNoRef(),
						Committer:      testIdent(20),
					},
				}); !errors.Is(err, reference.ErrStorageFailure) {
					t.Fatalf("dir/a -> DIR/a with leftover reflog = %v, want ErrStorageFailure", err)
				}
				if got := collectNames(t, sA, "refs/heads/"); !slices.Equal(got, []string{dirA.String()}) {
					t.Fatalf("source ref was mutated on obstructed dir-case log rename: %v", got)
				}

				// Subcase B: non-member file in refs/heads/dir/ obstructs dir/a -> DIR/a.
				sB, writeRawB, _ := h.open(t, reffiles.Options{})
				if err := reflog.Apply(ctx, sB, reflog.BatchUpdate{
					Name: dirA,
					New:  reference.SetDirect(c1),
					Log:  opt.Of(reflog.Input{Committer: testIdent(10), Message: "dir a"}),
				}); err != nil {
					t.Fatal(err)
				}
				writeRawB("refs/heads/dir/.DS_Store", []byte("junk"))
				if _, err := sB.Transfer(ctx, reffiles.TransferOptions{
					TransferRequest: reflog.TransferRequest{
						Source:         dirA,
						Destination:    dirUpperA,
						OldSource:      reference.ExpectID(c1),
						OldDestination: reference.ExpectNoRef(),
						Committer:      testIdent(20),
					},
				}); !errors.Is(err, reference.ErrStorageFailure) {
					t.Fatalf("dir/a -> DIR/a with .DS_Store = %v, want ErrStorageFailure", err)
				}
				if got := collectNames(t, sB, "refs/heads/"); !slices.Equal(got, []string{dirA.String()}) {
					t.Fatalf("source ref was mutated on obstructed dir-case loose rename: %v", got)
				}

				// Subcase C: CompanionPID > 0 creates <src>~pid.lock while src is locked and
				// must NOT be treated as an obstruction during directory-case rename.
				sC, _, _ := h.open(t, reffiles.Options{CompanionPID: os.Getpid()})
				if err := reflog.Apply(ctx, sC, reflog.BatchUpdate{
					Name: dirA,
					New:  reference.SetDirect(c1),
					Log:  opt.Of(reflog.Input{Committer: testIdent(10), Message: "pid dir a"}),
				}); err != nil {
					t.Fatal(err)
				}
				if _, err := sC.Transfer(ctx, reffiles.TransferOptions{
					TransferRequest: reflog.TransferRequest{
						Source:         dirA,
						Destination:    dirUpperA,
						OldSource:      reference.ExpectID(c1),
						OldDestination: reference.ExpectNoRef(),
						Committer:      testIdent(20),
						Message:        "pid dir upper",
					},
				}); err != nil {
					t.Fatalf("Transfer(dir/a -> DIR/a with CompanionPID > 0): %v", err)
				}
				if got := collectNames(t, sC, "refs/heads/"); !slices.Equal(got, []string{dirUpperA.String()}) {
					t.Fatalf("Each after CompanionPID dir/a->DIR/a = %v, want [%s]", got, dirUpperA)
				}

				// Subcase D: descendant-to-parent case-folded rename (foo/bar -> Foo)
				// must delegate leaf-path directory clearing to prepareLooseAndLogPathsBeforeInstall:
				// (1) leftover descendant reflog logs/refs/heads/foo/oldbranch is cleared and succeeds;
				// (2) live descendant lock refs/heads/foo/other.lock on a real case-folding FS
				//     fails with ErrLockHeld (never ErrStorageFailure).
				sD1, writeRawD1, _ := h.open(t, reffiles.Options{})
				foldChild := reference.MustNewName("refs/heads/foldleaf/bar")
				foldParent := reference.MustNewName("refs/heads/FoldLeaf")
				if err := reflog.Apply(ctx, sD1, reflog.BatchUpdate{
					Name: foldChild,
					New:  reference.SetDirect(c1),
					Log:  opt.Of(reflog.Input{Committer: testIdent(10), Message: "fold child"}),
				}); err != nil {
					t.Fatal(err)
				}
				writeRawD1("logs/refs/heads/foldleaf/oldbranch", []byte{})
				if _, err := sD1.Transfer(ctx, reffiles.TransferOptions{
					TransferRequest: reflog.TransferRequest{
						Source:         foldChild,
						Destination:    foldParent,
						OldSource:      reference.ExpectID(c1),
						OldDestination: reference.ExpectNoRef(),
						Committer:      testIdent(20),
						Message:        "to FoldLeaf",
					},
				}); err != nil {
					t.Fatalf("Transfer(foldleaf/bar -> FoldLeaf with leftover descendant log): %v", err)
				}
				if got := collectNames(t, sD1, "refs/heads/"); !slices.Equal(got, []string{foldParent.String()}) {
					t.Fatalf("Each after foldleaf/bar->FoldLeaf = %v, want [%s]", got, foldParent)
				}
				if hNames, err := sD1.HistoryNames(ctx); err != nil || !slices.Contains(hNames, foldParent) {
					t.Fatalf("HistoryNames after foldleaf/bar->FoldLeaf = (%v, %v), want %s", hNames, err, foldParent)
				}

				if h.realFold {
					sD2, writeRawD2, _ := h.open(t, reffiles.Options{})
					if err := reflog.Apply(ctx, sD2, reflog.BatchUpdate{
						Name: foldChild,
						New:  reference.SetDirect(c1),
						Log:  opt.Of(reflog.Input{Committer: testIdent(10), Message: "fold child"}),
					}); err != nil {
						t.Fatal(err)
					}
					writeRawD2("refs/heads/foldleaf/other.lock", []byte("held descendant lock"))
					if _, err := sD2.Transfer(ctx, reffiles.TransferOptions{
						TransferRequest: reflog.TransferRequest{
							Source:         foldChild,
							Destination:    foldParent,
							OldSource:      reference.ExpectID(c1),
							OldDestination: reference.ExpectNoRef(),
							Committer:      testIdent(20),
						},
					}); !errors.Is(err, reference.ErrLockHeld) {
						t.Fatalf("Transfer(foldleaf/bar -> FoldLeaf with descendant .lock) = %v, want ErrLockHeld", err)
					}
				}
			})

			t.Run("deferred_symref_dst_lock_checked_before_temp_and_packed_src_symref_retarget_and_no_log_overwrite", func(t *testing.T) {
				t.Parallel()
				// Subcase A: dst deferred due to absent RetargetSymref with live dst.lock fails
				// ErrLockHeld before writing any transfer temporary.
				sA, writeRawA, existsRawA := h.open(t, reffiles.Options{})
				srcA := reference.MustNewName("refs/heads/src")
				dstA := reference.MustNewName("refs/heads/symdst")
				symA := reference.MustNewName("refs/heads/SymDst")
				if err := reference.Apply(ctx, sA, reference.Update{Name: srcA, Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)}); err != nil {
					t.Fatal(err)
				}
				writeRawA("refs/heads/symdst.lock", []byte("held"))
				if _, err := sA.Transfer(ctx, reffiles.TransferOptions{
					TransferRequest: reflog.TransferRequest{
						Source:         srcA,
						Destination:    dstA,
						OldSource:      reference.ExpectID(c1),
						OldDestination: reference.ExpectNoRef(),
						Committer:      testIdent(10),
						RetargetSymref: opt.Of(symA),
					},
				}); !errors.Is(err, reference.ErrLockHeld) {
					t.Fatalf("Transfer(deferred dst with held lock) = %v, want ErrLockHeld", err)
				}
				if existsRawA("logs/refs") {
					t.Fatalf("expected no logs/refs transfer temporary written when deferred dst lock was held")
				}

				// Subcase B: packed-only src + loose RetargetSymref case-aliasing src still retargets!
				sB, writeRawB, _ := h.open(t, reffiles.Options{EnablePackedRefs: true})
				srcB := reference.MustNewName("refs/heads/packsrc")
				symB := reference.MustNewName("refs/heads/PackSrc")
				dstB := reference.MustNewName("refs/heads/renamed")
				writeRawB("packed-refs", []byte(c1.String()+" "+srcB.String()+"\n"))
				writeRawB("refs/heads/PackSrc", []byte("ref: "+srcB.String()+"\n"))
				if _, err := sB.Transfer(ctx, reffiles.TransferOptions{
					TransferRequest: reflog.TransferRequest{
						Source:         srcB,
						Destination:    dstB,
						OldSource:      reference.ExpectID(c1),
						OldDestination: reference.ExpectNoRef(),
						Committer:      testIdent(20),
						RetargetSymref: opt.Of(symB),
					},
				}); err != nil {
					t.Fatalf("Transfer(packed src with case-aliased loose RetargetSymref): %v", err)
				}
				if v, err := sB.Lookup(ctx, symB); err != nil || !v.IsSymbolic() || v.Target() != dstB {
					t.Fatalf("Lookup(%s) after rename = (%v, %v), want Symbolic(%s)", symB, v, err, dstB)
				}

				// Subcase C: packed src (no log) overwriting preexisting loose dst (with log)
				// without RecordLog removes dst log and reports LogExists == false.
				sC, writeRawC, _ := h.open(t, reffiles.Options{EnablePackedRefs: true})
				srcC := reference.MustNewName("refs/heads/nolog")
				dstC := reference.MustNewName("refs/heads/NoLog")
				if err := reflog.Apply(ctx, sC, reflog.BatchUpdate{
					Name: dstC,
					New:  reference.SetDirect(c2),
					Log:  opt.Of(reflog.Input{Committer: testIdent(10), Message: "old dst log"}),
				}); err != nil {
					t.Fatal(err)
				}
				writeRawC("packed-refs", []byte(c1.String()+" "+srcC.String()+"\n"))
				trC, err := sC.Transfer(ctx, reffiles.TransferOptions{
					TransferRequest: reflog.TransferRequest{
						Source:         srcC,
						Destination:    dstC,
						OldSource:      reference.ExpectID(c1),
						OldDestination: reference.ExpectID(c2),
						Committer:      testIdent(30),
					},
				})
				if err != nil {
					t.Fatalf("Transfer(packed no-log src overwriting loose dst): %v", err)
				}
				if trC.History.LogExists {
					t.Fatalf("expected LogExists=false when src had no log and RecordLog=false")
				}
				if has, err := sC.HasHistory(ctx, dstC); err != nil || has {
					t.Fatalf("HasHistory(%s) = (%v, %v), want (false, nil)", dstC, has, err)
				}
			})
		})
	}
}
