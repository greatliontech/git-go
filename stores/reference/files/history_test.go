package reffiles_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/stores/reference/files"
	"github.com/greatliontech/git-go/stores/reference/mem"
)

func TestSelfMigrationIdentityAndRootHistoryValidator(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("duplicate Open handles including symlink refuse Migrate upfront with zero live refs and logs/HEAD", func(t *testing.T) {
		t.Parallel()
		parent := t.TempDir()
		root := filepath.Join(parent, "repo.git")
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}
		symRoot := filepath.Join(parent, "repo-link.git")
		if err := os.Symlink(root, symRoot); err != nil {
			t.Fatal(err)
		}

		s1, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{})
		if err != nil {
			t.Fatal(err)
		}
		s2, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{})
		if err != nil {
			t.Fatal(err)
		}
		sSym, err := reffiles.Open(ctx, symRoot, object.SHA1, reffiles.Options{})
		if err != nil {
			t.Fatal(err)
		}

		c1 := oid(t, object.SHA1, 'a')
		if err := s1.AppendHistory(ctx, reflog.AppendRequest{
			Name:      reference.MustNewName("HEAD"),
			OldID:     reference.NullID(object.SHA1),
			NewID:     c1,
			Committer: testIdent(100),
			Message:   "unborn-head-log",
		}); err != nil {
			t.Fatal(err)
		}

		for _, tc := range []struct {
			name string
			dst  *reffiles.Store
		}{
			{name: "same-path", dst: s2},
			{name: "symlink-path", dst: sSym},
		} {
			mErr := reflog.Migrate(ctx, s1, tc.dst, reflog.MigrateOptions{})
			if !errors.Is(mErr, reference.ErrMigrationRefused) {
				t.Fatalf("%s: Migrate err = %v, want ErrMigrationRefused", tc.name, mErr)
			}

			rawLog, rErr := os.ReadFile(filepath.Join(root, "logs", "HEAD"))
			if rErr != nil {
				t.Fatalf("%s: ReadFile(logs/HEAD): %v", tc.name, rErr)
			}
			entries, pErr := reflog.ParseLog(object.SHA1, "HEAD", rawLog)
			if pErr != nil {
				t.Fatalf("%s: ParseLog(logs/HEAD): %v", tc.name, pErr)
			}
			if len(entries) != 1 {
				t.Fatalf("%s: logs/HEAD entry count = %d, want 1 (no self-append duplication)", tc.name, len(entries))
			}
		}
	})

	t.Run("HistoryNames NewRootSource and Migrate skip root logs rejected by ValidateOpHistory", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		rawStore, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{})
		if err != nil {
			t.Fatal(err)
		}
		c1 := oid(t, object.SHA1, '1')
		c2 := oid(t, object.SHA1, '2')
		mainRef := reference.MustNewName("refs/heads/main")
		headRef := reference.MustNewName("HEAD")

		if err := reflog.Apply(ctx, rawStore, reflog.BatchUpdate{
			Name: mainRef,
			New:  reference.SetDirect(c1),
			Log:  opt.Of(reflog.Input{Committer: testIdent(10), Message: "init-main"}),
		}); err != nil {
			t.Fatal(err)
		}
		if err := reflog.Apply(ctx, rawStore, reflog.BatchUpdate{
			Name:    headRef,
			New:     reference.SetDirect(c2),
			NoDeref: true,
			Log:     opt.Of(reflog.Input{Committer: testIdent(11), Message: "detach-head"}),
		}); err != nil {
			t.Fatal(err)
		}

		guarded := rawStore.BindValidator(rejectHeadHistoryValidator{})
		names, err := guarded.HistoryNames(ctx)
		if err != nil {
			t.Fatalf("HistoryNames: %v", err)
		}
		if !slices.Equal(names, []reference.Name{mainRef}) {
			t.Fatalf("HistoryNames = %v, want [%s]", names, mainRef)
		}

		roots, err := reflog.NewRootSource(guarded).Roots(ctx)
		if err != nil {
			t.Fatalf("NewRootSource.Roots: %v", err)
		}
		if !slices.Contains(roots, c1) || !slices.Contains(roots, c2) {
			t.Fatalf("Roots = %v, want both %s and %s", roots, c1, c2)
		}

		dst, storeErr := refmem.New(object.SHA1, refmem.DefaultOptions())
		if storeErr != nil {
			t.Fatalf("refmem.New: %v", storeErr)
		}
		if err := reflog.Migrate(ctx, guarded, dst, reflog.MigrateOptions{}); err != nil {
			t.Fatalf("Migrate: %v", err)
		}
		dstHistNames, err := dst.HistoryNames(ctx)
		if err != nil || !slices.Equal(dstHistNames, []reference.Name{mainRef}) {
			t.Fatalf("dst.HistoryNames = (%v, %v), want ([%s], nil)", dstHistNames, err, mainRef)
		}
		if hasHeadLog, hErr := dst.HasHistory(ctx, headRef); hErr != nil || hasHeadLog {
			t.Fatalf("dst.HasHistory(HEAD) = (%v, %v), want (false, nil)", hasHeadLog, hErr)
		}
	})

	t.Run("NativeUpdateRefValidatorWithoutMetadataAuthorityProtectsRootMetadataAndLookupValidationFiltersEachAndRefsForObject", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		c1 := oid(t, object.SHA1, '1')
		mainRef := reference.MustNewName("refs/heads/main")
		secretRef := reference.MustNewName("refs/heads/secret")
		headRef := reference.MustNewName("HEAD")

		configPath := filepath.Join(root, "config")
		configBytes := []byte("[core]\n\trepositoryformatversion = 0\n")
		if err := os.WriteFile(configPath, configBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		shallowPath := filepath.Join(root, "shallow")
		shallowBytes := []byte(c1.String() + "\n")
		if err := os.WriteFile(shallowPath, shallowBytes, 0o644); err != nil {
			t.Fatal(err)
		}

		natStore, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{
			EnablePackedRefs: true,
			Validator:        testNativeUpdateRefValidator{},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := natStore.Update(ctx, reference.Batch{
			Updates: []reference.Update{
				{Name: mainRef, NoDeref: true, New: reference.SetDirect(c1)},
				{Name: secretRef, NoDeref: true, New: reference.SetDirect(c1)},
				{Name: headRef, NoDeref: true, New: reference.SetDirect(c1)},
			},
		}); err != nil {
			t.Fatal(err)
		}

		// Without AllowMetadataPaths, DeleteHistory, TransferHistory, AppendHistory, and ImportHistory
		// on protected root metadata files fail upfront with ErrInvalidName and leave disk files untouched.
		if _, err := natStore.DeleteHistory(ctx, reflog.DeleteRequest{
			Name:      reference.RawName("config"),
			RemoveAll: true,
			DeleteRef: true,
		}); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("DeleteHistory(config) = %v, want ErrInvalidName", err)
		}
		if _, err := natStore.TransferHistory(ctx, reflog.TransferRequest{
			Source:      reference.RawName("shallow"),
			Destination: reference.MustNewName("refs/heads/stolen"),
			Committer:   testIdent(20),
		}); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("TransferHistory(shallow -> branch) = %v, want ErrInvalidName", err)
		}
		if _, err := natStore.TransferHistory(ctx, reflog.TransferRequest{
			Source:      mainRef,
			Destination: reference.RawName("config"),
			Committer:   testIdent(21),
		}); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("TransferHistory(main -> config) = %v, want ErrInvalidName", err)
		}
		if err := natStore.AppendHistory(ctx, reflog.AppendRequest{
			Name:      reference.RawName("config"),
			NewID:     c1,
			Committer: testIdent(22),
			Message:   "blocked",
		}); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("AppendHistory(config) = %v, want ErrInvalidName", err)
		}
		if err := natStore.ImportHistory(ctx, reference.RawName("shallow"), nil); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("ImportHistory(shallow) = %v, want ErrInvalidName", err)
		}

		gotConfig, err := os.ReadFile(configPath)
		if err != nil || !bytes.Equal(gotConfig, configBytes) {
			t.Fatalf("config file after rejected history ops = (%q, %v), want intact", gotConfig, err)
		}
		gotShallow, err := os.ReadFile(shallowPath)
		if err != nil || !bytes.Equal(gotShallow, shallowBytes) {
			t.Fatalf("shallow file after rejected history ops = (%q, %v), want intact", gotShallow, err)
		}
		if _, err := os.Stat(filepath.Join(root, "logs", "config")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("logs/config stat = %v, want ErrNotExist", err)
		}
		if _, err := os.Stat(filepath.Join(root, "logs", "shallow")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("logs/shallow stat = %v, want ErrNotExist", err)
		}

		// Each and RefsForObject enforce ValidateOpLookup on root and refs/* loose entries,
		// and unconstrained delete removes loose entries reported as Broken by Each.
		c2 := oid(t, object.SHA1, '2')
		denyBoth := reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
			if !testIsValidRefName(req.OriginalName.String()) {
				return &reference.InvalidNameError{Name: req.OriginalName.String(), Reason: "invalid"}
			}
			if (req.Op == reference.ValidateOpLookup || req.Op == reference.ValidateOpUpdateOperand) &&
				(req.OriginalName == headRef || req.OriginalName == secretRef) {
				return &reference.InvalidNameError{Name: req.OriginalName.String(), Reason: "denied"}
			}
			return nil
		})
		filtered := natStore.BindValidator(denyBoth)
		scanned := make(map[string]reference.Ref)
		if err := filtered.Each(ctx, "", func(r reference.Ref) error {
			scanned[r.Name] = r
			return nil
		}); err != nil {
			t.Fatalf("filtered.Each: %v", err)
		}
		for _, denied := range []string{"HEAD", secretRef.String()} {
			r, ok := scanned[denied]
			if !ok || !r.Broken || !r.ValidName.IsZero() || !r.Value.IsZero() {
				t.Fatalf("filtered.Each[%q] = %+v (ok=%v), want Broken=true with zero ValidName/Value", denied, r, ok)
			}
		}
		if m := scanned[mainRef.String()]; m.Broken || m.ValidName != mainRef || m.Value.TargetID() != c1 {
			t.Fatalf("filtered.Each[main] = %+v, want valid ref", m)
		}
		refsForC1, err := filtered.RefsForObject(ctx, c1)
		if err != nil || !slices.Equal(refsForC1, []reference.Name{mainRef}) {
			t.Fatalf("filtered.RefsForObject = (%v, %v), want [%s]", refsForC1, err, mainRef)
		}
		// Unconstrained delete of loose broken secretRef succeeds.
		if _, err := filtered.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: secretRef, Old: reference.ExpectAny(), New: reference.Delete()}},
		}); err != nil {
			t.Fatalf("unconstrained delete of loose broken secretRef: %v", err)
		}

		// Non-ErrInvalidName validator errors abort and propagate from Each and RefsForObject.
		opErr := &reference.StorageFailureError{Path: root, Err: errors.New("validator I/O fault")}
		failing := natStore.BindValidator(reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
			if req.Op == reference.ValidateOpLookup {
				return opErr
			}
			return nil
		}))
		if err := failing.Each(ctx, "", func(reference.Ref) error { return nil }); !errors.Is(err, opErr) {
			t.Fatalf("failing.Each = %v, want %v", err, opErr)
		}
		if _, err := failing.RefsForObject(ctx, c1); !errors.Is(err, opErr) {
			t.Fatalf("failing.RefsForObject = %v, want %v", err, opErr)
		}

		// Re-create secretRef and pack all shared refs into packed-refs: Open, Lookup(mainRef),
		// Each, RefsForObject, Update(mainRef), and unconstrained delete of packed secretRef
		// must all succeed without whole-file packed-refs ErrCorrupt poisoning.
		if _, err := natStore.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: secretRef, NoDeref: true, New: reference.SetDirect(c1)}},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := natStore.PackRefs(ctx, reffiles.PackOptions{Prune: true}); err != nil {
			t.Fatalf("PackRefs: %v", err)
		}
		openedFiltered, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{
			EnablePackedRefs: true,
			Validator:        denyBoth,
		})
		if err != nil {
			t.Fatalf("Open with packed denied ref failed: %v", err)
		}
		if val, err := openedFiltered.Lookup(ctx, mainRef); err != nil || val.TargetID() != c1 {
			t.Fatalf("openedFiltered.Lookup(main) = (%v, %v), want %s", val, err, c1)
		}
		packedScanned := make(map[string]reference.Ref)
		if err := openedFiltered.Each(ctx, "", func(r reference.Ref) error {
			packedScanned[r.Name] = r
			return nil
		}); err != nil {
			t.Fatalf("openedFiltered.Each: %v", err)
		}
		if sec, ok := packedScanned[secretRef.String()]; !ok || !sec.Broken || !sec.ValidName.IsZero() || !sec.Value.IsZero() {
			t.Fatalf("openedFiltered.Each[secret] = %+v (ok=%v), want Broken=true with zero ValidName/Value", sec, ok)
		}
		if m := packedScanned[mainRef.String()]; m.Broken || m.ValidName != mainRef || m.Value.TargetID() != c1 {
			t.Fatalf("openedFiltered.Each[main] = %+v, want valid ref", m)
		}
		if packedRefsC1, err := openedFiltered.RefsForObject(ctx, c1); err != nil || !slices.Equal(packedRefsC1, []reference.Name{mainRef}) {
			t.Fatalf("openedFiltered.RefsForObject = (%v, %v), want [%s]", packedRefsC1, err, mainRef)
		}
		if _, err := openedFiltered.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: mainRef, Old: reference.ExpectID(c1), New: reference.SetDirect(c2)}},
		}); err != nil {
			t.Fatalf("openedFiltered.Update(main) failed: %v", err)
		}
		if _, err := openedFiltered.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: secretRef, Old: reference.ExpectAny(), New: reference.Delete()}},
		}); err != nil {
			t.Fatalf("unconstrained delete of packed broken secretRef failed: %v", err)
		}
		if _, err := natStore.Lookup(ctx, secretRef); !errors.Is(err, reference.ErrNotExist) {
			t.Fatalf("Lookup(secretRef) after packed delete = %v, want ErrNotExist", err)
		}
	})
}

func TestDeleteHistoryCleansEmptyLockDirs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c1 := oid(t, object.SHA1, '1')

	// Seed a packed-only ref with a reflog and no loose refs/heads/sub/ directory.
	setupPacked := func(t *testing.T) (string, *reffiles.Store, reference.Name) {
		t.Helper()
		root := t.TempDir()
		name := reference.MustNewName("refs/heads/sub/deep/branch")
		s, err := reffiles.Open(ctx, root, object.SHA1, reffiles.Options{EnablePackedRefs: true})
		if err != nil {
			t.Fatal(err)
		}
		if err := reflog.Apply(ctx, s, reflog.BatchUpdate{
			Name: name,
			New:  reference.SetDirect(c1),
			Log:  opt.Of(reflog.Input{Committer: testIdent(10), Message: "init"}),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.PackRefs(ctx, reffiles.PackOptions{Prune: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(root, "refs", "heads", "sub")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected loose refs/heads/sub pruned after PackRefs, err = %v", err)
		}
		return root, s, name
	}

	t.Run("noop_empty_selection_cleans_created_lock_dirs", func(t *testing.T) {
		t.Parallel()
		root, s, name := setupPacked(t)
		if _, err := s.DeleteHistory(ctx, reflog.DeleteRequest{
			Name:      name,
			Predicate: func(int, reflog.Entry) bool { return false },
		}); err != nil {
			t.Fatalf("DeleteHistory(no-op): %v", err)
		}
		if _, err := os.Stat(filepath.Join(root, "refs", "heads", "sub")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected refs/heads/sub absent after no-op DeleteHistory, err = %v", err)
		}
	})

	t.Run("log_lock_held_error_cleans_created_lock_dirs", func(t *testing.T) {
		t.Parallel()
		root, s, name := setupPacked(t)
		logLockPath := filepath.Join(root, "logs", "refs", "heads", "sub", "deep", "branch.lock")
		if err := os.WriteFile(logLockPath, []byte("held"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := s.DeleteHistory(ctx, reflog.DeleteRequest{
			Name:      name,
			Predicate: func(int, reflog.Entry) bool { return true },
		})
		if !errors.Is(err, reference.ErrLockHeld) {
			t.Fatalf("DeleteHistory(held log lock) = %v, want ErrLockHeld", err)
		}
		if _, err := os.Stat(filepath.Join(root, "refs", "heads", "sub")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected refs/heads/sub absent after log-lock failure, err = %v", err)
		}
	})
}
