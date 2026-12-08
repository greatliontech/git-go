package refreftable_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/reference/reftable"
	"github.com/greatliontech/git-go/stores/reference/reftable"
)

func TestOpenPropertiesAndOptionPrecedence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	// Invalid options MUST fail with ErrInvalidOptions ahead of cancellation and storage access.
	negDur := -5 * time.Millisecond
	badCases := []refreftable.Options{
		{Writer: reftable.WriterOptions{BlockSize: -1}},
		{Writer: reftable.WriterOptions{BlockSize: reftable.MaxBlockSize + 1}},
		{Writer: reftable.WriterOptions{Unaligned: true, BlockSize: 4096}},
		{Writer: reftable.WriterOptions{RestartInterval: -1}},
		{Writer: reftable.WriterOptions{RestartInterval: reftable.MaxRestartInterval + 1}},
		{CompactionFactor: -1},
		{CompactionFactor: 256},
		{LockTimeout: negDur},
		{CoordinationLockTimeout: negDur},
	}
	for i, opts := range badCases {
		_, err := refreftable.Open(canceledCtx, filepath.Join(t.TempDir(), "does-not-exist"), object.SHA1, opts)
		if !errors.Is(err, reftable.ErrInvalidOptions) {
			t.Fatalf("case %d: Open error = %v, want ErrInvalidOptions", i, err)
		}
	}

	// Valid options + already-cancelled context fails with context.Canceled before touching storage.
	_, err := refreftable.Open(canceledCtx, filepath.Join(t.TempDir(), "does-not-exist"), object.SHA1, refreftable.Options{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Open(canceledCtx) = %v, want context.Canceled", err)
	}

	// Dummy repository recognition files and unlisted .ref files are ignored (REQ-reftable-dummy-files, REQ-reftable-list-membership).
	repoDir := t.TempDir()
	stackDir := filepath.Join(repoDir, "reftable")
	if err := os.MkdirAll(stackDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "HEAD"), []byte("ref: refs/heads/.invalid\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoDir, "refs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "refs", "heads"), []byte("this repository uses the reftable format\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Write an unlisted .ref file and a tables.list with blank lines.
	unlistedBytes, err := reftable.WriteTable(object.SHA1, 9, 9, []reftable.RefRecord{{
		Name:        "refs/heads/unlisted",
		UpdateIndex: 9,
		Type:        reftable.RefTypeDirect,
		ID:          testID(object.SHA1, 0x11),
	}}, nil, reftable.WriterOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stackDir, "0x000000000009-0x000000000009-deadbeef.ref"), unlistedBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stackDir, "tables.list"), []byte("\n\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	store, err := refreftable.Open(ctx, stackDir, object.SHA1, refreftable.Options{})
	if err != nil {
		t.Fatalf("Open empty stack: %v", err)
	}
	props := store.Properties()
	rprops := store.ReflogProperties()
	if props.AtomicScope != reference.AtomicWholeStore ||
		!props.ScanSnapshot ||
		props.CaseConflictsPossible ||
		len(props.RefusedTransitions) != 0 ||
		rprops.Retention != reflog.RetentionSurvivesSymbolicDelete ||
		rprops.MaxEntryBytes != 0 ||
		rprops.MaxRecordBytes != reftable.MaxHistoryRecordBytes {
		t.Fatalf("unexpected Properties()=%+v ReflogProperties()=%+v", props, rprops)
	}

	var seen []string
	if err := store.Each(ctx, "", func(r reference.Ref) error {
		seen = append(seen, r.Name)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 0 {
		t.Fatalf("Each saw dummy/unlisted refs: %v", seen)
	}
	if _, err := store.Lookup(ctx, reference.RawName("HEAD")); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("Lookup(HEAD) = %v, want ErrNotExist", err)
	}

	// Per-operation negative LockTimeout rejected ahead of invalid name and cancellation (REQ-reftable-reference-precedence, REQ-reftable-maintenance-precedence).
	negOpt := opt.Of(negDur)
	if _, err := store.Update(canceledCtx, reference.Batch{LockTimeout: negOpt}); !errors.Is(err, reftable.ErrInvalidOptions) {
		t.Fatalf("Update negative LockTimeout = %v, want ErrInvalidOptions", err)
	}
	if err := store.AppendHistory(canceledCtx, reflog.AppendRequest{Name: reference.RawName("refs/heads/bad\nname"), LockTimeout: negOpt}); !errors.Is(err, reftable.ErrInvalidOptions) {
		t.Fatalf("AppendHistory negative LockTimeout = %v, want ErrInvalidOptions", err)
	}
	if _, err := store.DeleteHistory(canceledCtx, reflog.DeleteRequest{Name: reference.RawName("refs/heads/bad\nname"), LockTimeout: negOpt}); !errors.Is(err, reftable.ErrInvalidOptions) {
		t.Fatalf("DeleteHistory negative LockTimeout = %v, want ErrInvalidOptions", err)
	}
	if _, err := store.Compact(canceledCtx, reftable.CompactOptions{LockTimeout: negOpt}); !errors.Is(err, reftable.ErrInvalidOptions) {
		t.Fatalf("Compact negative LockTimeout = %v, want ErrInvalidOptions", err)
	}
	if _, err := store.CleanUnlisted(canceledCtx, reftable.CleanupOptions{LockTimeout: negOpt}); !errors.Is(err, reftable.ErrInvalidOptions) {
		t.Fatalf("CleanUnlisted negative LockTimeout = %v, want ErrInvalidOptions", err)
	}
}

func TestCoherentStackReadsSnapshotAndMissingTables(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stackDir := filepath.Join(t.TempDir(), "reftable")
	if err := os.MkdirAll(stackDir, 0o755); err != nil {
		t.Fatal(err)
	}

	store, err := refreftable.Open(ctx, stackDir, object.SHA1, refreftable.Options{})
	if err != nil {
		t.Fatal(err)
	}

	id1 := testID(object.SHA1, 0x10)
	id2 := testID(object.SHA1, 0x20)
	id3 := testID(object.SHA1, 0x30)

	for i, name := range []string{"refs/heads/a", "refs/heads/b", "refs/heads/c"} {
		if err := reference.Apply(ctx, store, reference.Update{
			Name: reference.MustNewName(name),
			Old:  reference.ExpectNoRef(),
			New:  reference.SetDirect(testID(object.SHA1, byte(0x10+i))),
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Start a Scanner.Each iteration, pause after the first ref, compact and mutate
	// the stack concurrently (unlinking all 3 original .ref files!), then verify
	// the in-flight scan still observes its exact initial snapshot (REQ-reftable-view-snapshot).
	entered := make(chan struct{})
	resume := make(chan struct{})
	var scanned []string
	scanDone := make(chan error, 1)
	go func() {
		err := store.Each(ctx, "refs/heads/", func(r reference.Ref) error {
			scanned = append(scanned, fmt.Sprintf("%s=%s", r.Name, r.Value.TargetID()))
			if len(scanned) == 1 {
				close(entered)
				<-resume
			}
			return nil
		})
		scanDone <- err
	}()

	<-entered
	if err := reference.Apply(ctx, store,
		reference.Update{
			Name: reference.MustNewName("refs/heads/b"),
			Old:  reference.ExpectAny(),
			New:  reference.SetDirect(id3),
		},
		reference.Update{
			Name: reference.MustNewName("refs/heads/c"),
			Old:  reference.ExpectAny(),
			New:  reference.Delete(),
		},
	); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Compact(ctx, reftable.CompactOptions{}); err != nil {
		t.Fatal(err)
	}
	close(resume)
	if err := <-scanDone; err != nil {
		t.Fatalf("in-flight Each failed across compaction: %v", err)
	}
	wantSnap := []string{
		fmt.Sprintf("refs/heads/a=%s", id1),
		fmt.Sprintf("refs/heads/b=%s", testID(object.SHA1, 0x11)),
		fmt.Sprintf("refs/heads/c=%s", testID(object.SHA1, 0x12)),
	}
	if !slices.Equal(scanned, wantSnap) {
		t.Fatalf("Each snapshot = %v, want %v", scanned, wantSnap)
	}
	_ = id2

	// Persistent missing listed table in unchanged tables.list fails with ErrStorageFailure (REQ-reftable-stack-missing).
	listBytes, err := os.ReadFile(filepath.Join(stackDir, "tables.list"))
	if err != nil {
		t.Fatal(err)
	}
	names, err := reftable.ParseTablesList(listBytes)
	if err != nil || len(names) == 0 {
		t.Fatalf("ParseTablesList = %v, %v", names, err)
	}
	if err := os.Remove(filepath.Join(stackDir, names[0])); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Lookup(ctx, reference.MustNewName("refs/heads/a")); !errors.Is(err, reference.ErrStorageFailure) {
		t.Fatalf("Lookup with missing listed table = %v, want ErrStorageFailure", err)
	}
}

func TestProtectedNonMemberRecordsNotDeletableAsBrokenUnderDefaultProfile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stackDir := filepath.Join(t.TempDir(), "reftable")
	c1 := testID(object.SHA1, 1)
	c2 := testID(object.SHA1, 2)

	natWithMeta := testPolicyValidator{
		allowOneLevel:          true,
		allowMetadata:          true,
		compareResolvedNoDeref: true,
	}
	natNoMeta := testPolicyValidator{
		allowOneLevel:          true,
		allowMetadata:          false,
		compareResolvedNoDeref: true,
	}

	if err := os.MkdirAll(stackDir, 0o755); err != nil {
		t.Fatal(err)
	}
	baseStore, err := refreftable.Open(ctx, stackDir, object.SHA1, refreftable.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defStore := baseStore.BindValidator(testPolicyValidator{})
	metaStore := baseStore.BindValidator(natWithMeta)
	noMetaStore := baseStore.BindValidator(natNoMeta)

	cfgName := reference.RawName("config")
	fooName := reference.RawName("FOO")
	mainRef := reference.MustNewName("refs/heads/main")
	secretRef := reference.MustNewName("refs/heads/secret")

	if _, err := metaStore.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: cfgName, NoDeref: true, New: reference.SetDirect(c1)},
			{Name: fooName, NoDeref: true, New: reference.SetDirect(c1)},
			{Name: mainRef, NoDeref: true, New: reference.SetDirect(c1)},
			{Name: secretRef, NoDeref: true, New: reference.SetDirect(c1)},
		},
	}); err != nil {
		t.Fatalf("seed native records: %v", err)
	}

	// Neither Default profile nor ProfileNativeUpdateRef without AllowMetadataPaths may delete "config",
	// and Default profile may not delete non-member "FOO".
	for _, tc := range []struct {
		label string
		store reference.Store
		name  reference.Name
	}{
		{label: "default-config", store: defStore, name: cfgName},
		{label: "default-FOO", store: defStore, name: fooName},
		{label: "native-no-meta-config", store: noMetaStore, name: cfgName},
	} {
		if _, err := tc.store.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: tc.name, Old: reference.ExpectAny(), New: reference.Delete()}},
		}); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("%s: delete(%q) = %v, want ErrInvalidName", tc.label, tc.name, err)
		}
	}
	if val, err := metaStore.Lookup(ctx, cfgName); err != nil || val.TargetID() != c1 {
		t.Fatalf("Lookup(config) after rejected deletes = (%v, %v), want %s", val, err, c1)
	}
	if val, err := metaStore.Lookup(ctx, fooName); err != nil || val.TargetID() != c1 {
		t.Fatalf("Lookup(FOO) after rejected deletes = (%v, %v), want %s", val, err, c1)
	}

	// A reference-membership entry rejected by ValidateOpLookup IS reported Broken in Each
	// and accepts unconstrained deletion while leaving healthy refs updatable.
	denySecret := reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if !isTestRefNameValid(req.OriginalName.String(), false) {
			return &reference.InvalidNameError{Name: req.OriginalName.String(), Reason: "invalid"}
		}
		if (req.Op == reference.ValidateOpLookup || req.Op == reference.ValidateOpUpdateOperand) && req.OriginalName == secretRef {
			return &reference.InvalidNameError{Name: secretRef.String(), Reason: "secret denied"}
		}
		return nil
	})
	restricted := baseStore.BindValidator(denySecret)
	var secretBroken bool
	if err := restricted.Each(ctx, "", func(r reference.Ref) error {
		if r.Name == secretRef.String() {
			secretBroken = r.Broken && r.ValidName.IsZero() && r.Value.IsZero()
		}
		return nil
	}); err != nil || !secretBroken {
		t.Fatalf("restricted.Each secretBroken=%v err=%v", secretBroken, err)
	}
	if _, err := restricted.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: mainRef, Old: reference.ExpectID(c1), New: reference.SetDirect(c2)},
			{Name: secretRef, Old: reference.ExpectAny(), New: reference.Delete()},
		},
	}); err != nil {
		t.Fatalf("restricted.Update(main + delete broken secret): %v", err)
	}
	if _, err := baseStore.Lookup(ctx, secretRef); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("Lookup(secretRef) after unconstrained delete = %v, want ErrNotExist", err)
	}
}

func TestExcludeNamesIsolationAndTier2Precedence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stackDir := filepath.Join(t.TempDir(), "reftable")
	if err := os.MkdirAll(stackDir, 0o755); err != nil {
		t.Fatal(err)
	}
	c1 := testID(object.SHA1, 1)
	c2 := testID(object.SHA1, 2)
	ident := object.Identity{
		Name:  "Tester",
		Email: "tester@example.com",
		When:  object.RecordedTime{Seconds: 1700000100},
	}

	natV := testPolicyValidator{allowOneLevel: true, compareResolvedNoDeref: true}
	defOpts := refreftable.DefaultOptions()
	defOpts.Validator = natV
	rawStore, err := refreftable.Open(ctx, stackDir, object.SHA1, defOpts)
	if err != nil {
		t.Fatal(err)
	}
	headRef := reference.MustNewName("HEAD")
	mainRef := reference.MustNewName("refs/heads/main")
	symHead := reference.MustNewName("refs/heads/sym-head")
	wtPrivRef := reference.MustNewName("refs/worktree/private")
	fooName := reference.RawName("FOO")

	if _, err := rawStore.UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{
			{Name: headRef, NoDeref: true, New: reference.SetDirect(c1), Log: opt.Of(reflog.Input{Committer: ident, Message: "head init"})},
			{Name: mainRef, New: reference.SetDirect(c1), Log: opt.Of(reflog.Input{Committer: ident, Message: "main init"})},
			{Name: symHead, New: reference.SetSymbolic(headRef)},
			{Name: wtPrivRef, New: reference.SetDirect(c1), Log: opt.Of(reflog.Input{Committer: ident, Message: "priv init"})},
			{Name: fooName, NoDeref: true, New: reference.SetDirect(c1)},
		},
	}); err != nil {
		t.Fatalf("seed rawStore: %v", err)
	}

	sharedView := rawStore.WithExcludeNames(func(n reference.Name) bool {
		return isTestPrivateName(n) || n == fooName
	})
	for _, badBatch := range []reference.Batch{
		{Updates: []reference.Update{{Name: headRef, NoDeref: true, Old: reference.ExpectAny(), New: reference.Delete()}}},
		{Updates: []reference.Update{{Name: wtPrivRef, NoDeref: true, New: reference.SetDirect(c2)}}},
		{Updates: []reference.Update{{Name: symHead, New: reference.SetDirect(c2)}}},
		{Updates: []reference.Update{{Name: fooName, NoDeref: true, New: reference.SetDirect(c2)}}},
	} {
		if _, err := sharedView.Update(ctx, badBatch); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("sharedView.Update(%+v) = %v, want ErrInvalidName", badBatch.Updates, err)
		}
	}
	if err := sharedView.AppendHistory(ctx, reflog.AppendRequest{
		Name:      headRef,
		OldID:     c1,
		NewID:     c2,
		Committer: ident,
		Message:   "denied",
	}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("sharedView.AppendHistory(HEAD) = %v, want ErrInvalidName", err)
	}
	if err := sharedView.ImportHistory(ctx, wtPrivRef, nil); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("sharedView.ImportHistory(wtPrivRef) = %v, want ErrInvalidName", err)
	}
	if _, err := sharedView.DeleteHistory(ctx, reflog.DeleteRequest{
		Name:      headRef,
		RemoveAll: true,
		DeleteRef: true,
	}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("sharedView.DeleteHistory(HEAD) = %v, want ErrInvalidName", err)
	}
	if _, err := sharedView.Transfer(ctx, reflog.TransferRequest{
		Source:      mainRef,
		Destination: wtPrivRef,
		Committer:   ident,
	}, refreftable.TransferOptions{}); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("sharedView.Transfer(main -> wtPrivRef) = %v, want ErrInvalidName", err)
	}

	// Self-transfer scrubs lookup-denied source in Result and propagates operational validator errors.
	denyMainLookup := reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if req.Op == reference.ValidateOpLookup && req.OriginalName == mainRef {
			return &reference.InvalidNameError{Name: mainRef.String(), Reason: "denied"}
		}
		return nil
	})
	_, selfErr := rawStore.BindValidator(denyMainLookup).TransferHistory(ctx, reflog.TransferRequest{
		Source:      mainRef,
		Destination: mainRef,
		Committer:   ident,
	})
	var iho *reflog.InvalidHistoryOpError
	if !errors.As(selfErr, &iho) || iho.Result == nil || iho.Result.HadSourceRef || !iho.Result.OldSourceRef.IsZero() {
		t.Fatalf("self-transfer on lookup-denied ref = (%v, %+v), want InvalidHistoryOpError with scrubbed Result", selfErr, iho)
	}
	opBoom := errors.New("custom validator backend failure")
	boomStore := rawStore.BindValidator(reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if req.Op == reference.ValidateOpLookup {
			return opBoom
		}
		return nil
	}))
	if _, err := boomStore.TransferHistory(ctx, reflog.TransferRequest{
		Source:      mainRef,
		Destination: mainRef,
		Committer:   ident,
	}); !errors.Is(err, opBoom) {
		t.Fatalf("self-transfer operational err = %v, want %v", err, opBoom)
	}

	// Tier 2 oversized reftable log record beats Tier 5 ErrCorrupt, while a custom non-Tier3+ validator
	// error beats Tier 2 log size check.
	oversizedMsg := strings.Repeat("x", reftable.MaxHistoryRecordBytes)
	if _, err := rawStore.BindValidator(denyMainLookup).UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name: mainRef,
			Old:  reference.ExpectID(c1),
			New:  reference.SetDirect(c2),
			Log:  opt.Of(reflog.Input{Committer: ident, Message: oversizedMsg}),
		}},
	}); !errors.Is(err, reflog.ErrInvalidHistoryEntry) {
		t.Fatalf("Tier 2 oversized log vs Tier 5 ErrCorrupt = %v, want ErrInvalidHistoryEntry", err)
	}
	targetBoom := errors.New("custom target policy engine down")
	if _, err := rawStore.BindValidator(reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if req.Op == reference.ValidateOpUpdateTarget {
			return targetBoom
		}
		return nil
	})).UpdateWithLog(ctx, reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name: mainRef,
			New:  reference.SetDirect(c2),
			Log:  opt.Of(reflog.Input{Committer: ident, Message: oversizedMsg}),
		}},
	}); !errors.Is(err, targetBoom) {
		t.Fatalf("Operational validator error vs Tier 2 log size = %v, want %v", err, targetBoom)
	}

	// Raw store private refs and logs remain completely untouched.
	if val, err := rawStore.Lookup(ctx, headRef); err != nil || val.TargetID() != c1 {
		t.Fatalf("rawStore.Lookup(HEAD) = (%v, %v), want %s", val, err, c1)
	}
	if val, err := rawStore.Lookup(ctx, wtPrivRef); err != nil || val.TargetID() != c1 {
		t.Fatalf("rawStore.Lookup(wtPrivRef) = (%v, %v), want %s", val, err, c1)
	}
}

func TestBrokenFenceDoesNotLeakLockfileSentinels(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "tables.list"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := refreftable.Open(ctx, root, object.SHA1, refreftable.Options{})
	if err != nil {
		t.Fatal(err)
	}

	main := reference.MustNewName("refs/heads/main")
	c1 := testID(object.SHA1, 1)

	_, upErr := s.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: main, New: reference.SetDirect(c1)},
		},
		Callback: reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			if ev.Phase == reference.PhasePrepared && len(ev.HeldLocks) > 0 {
				lk := ev.HeldLocks[0]
				if err := os.Remove(lk); err != nil {
					return err
				}
				return os.WriteFile(lk, []byte("intruder\n"), 0o644)
			}
			return nil
		}),
	})
	if !errors.Is(upErr, reference.ErrStorageFailure) {
		t.Fatalf("Update on broken fence = %v, want reference.ErrStorageFailure", upErr)
	}
	if errors.Is(upErr, lockfile.ErrBrokenFence) || errors.Is(upErr, lockfile.ErrStorageFailure) {
		t.Fatalf("Update leaked lockfile sentinel: %v", upErr)
	}
}

func TestValidateLockTimeoutAndRawStoreClearsValidatorAndExcludeNames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	if refreftable.DefaultLockTimeout != 100*time.Millisecond {
		t.Fatalf("DefaultLockTimeout = %v, want 100ms", refreftable.DefaultLockTimeout)
	}
	var zeroOpts refreftable.Options
	if zeroOpts.LockTimeout != 0 || zeroOpts.CoordinationLockTimeout != 0 || zeroOpts.Writer.WriteObjectIndex {
		t.Fatalf("zero Options = %+v, want 0 lock timeouts and WriteObjectIndex=false", zeroOpts)
	}
	defOpts := refreftable.DefaultOptions()
	if defOpts.LockTimeout != refreftable.DefaultLockTimeout ||
		defOpts.CoordinationLockTimeout != refreftable.DefaultCoordinationLockTimeout ||
		defOpts.CompactionFactor != reftable.DefaultCompactionFactor ||
		!defOpts.Writer.WriteObjectIndex {
		t.Fatalf("DefaultOptions() = %+v, want DefaultLockTimeout/DefaultCoordinationLockTimeout/DefaultCompactionFactor/WriteObjectIndex=true", defOpts)
	}
	if d, err := refreftable.ValidateLockTimeout(0); err != nil || d != 0 {
		t.Fatalf("ValidateLockTimeout(0) = (%v, %v), want (0, nil)", d, err)
	}
	pos := 250 * time.Millisecond
	if d, err := refreftable.ValidateLockTimeout(pos); err != nil || d != pos {
		t.Fatalf("ValidateLockTimeout(250ms) = (%v, %v), want (250ms, nil)", d, err)
	}
	neg := -1 * time.Millisecond
	_, negErr := refreftable.ValidateLockTimeout(neg)
	var optErr *reftable.InvalidOptionsError
	if !errors.Is(negErr, reftable.ErrInvalidOptions) || !errors.As(negErr, &optErr) || optErr.Option != "LockTimeout" {
		t.Fatalf("ValidateLockTimeout(-1ms) = %v, want *reftable.InvalidOptionsError(LockTimeout)", negErr)
	}

	// Verify Options{} omits 'o' object-index section whereas DefaultOptions() writes 'o' section, and verify EachPeeled!
	zeroDir := filepath.Join(t.TempDir(), "zero-rt")
	if err := os.MkdirAll(zeroDir, 0o755); err != nil {
		t.Fatal(err)
	}
	zeroStore, err := refreftable.Open(ctx, zeroDir, object.SHA1, refreftable.Options{})
	if err != nil {
		t.Fatal(err)
	}
	tagID := testID(object.SHA1, 0x51)
	commitID := testID(object.SHA1, 0x52)
	if err := reference.Apply(ctx, zeroStore,
		reference.Update{Name: reference.MustNewName("refs/tags/v1"), New: reference.SetValue(mustDirectPeeled(tagID, commitID))},
	); err != nil {
		t.Fatal(err)
	}
	zSnap, err := zeroStore.OpenPhysicalStack(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(zSnap.Tables) != 1 || zSnap.Tables[0].Reader.Meta().HasObjs {
		_ = zSnap.Close()
		t.Fatalf("Options{} wrote object-index section unexpectedly: %+v", zSnap.Tables)
	}
	_ = zSnap.Close()

	defDir := filepath.Join(t.TempDir(), "def-rt")
	if err := os.MkdirAll(defDir, 0o755); err != nil {
		t.Fatal(err)
	}
	defStoreOpen, err := refreftable.Open(ctx, defDir, object.SHA1, refreftable.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if err := reference.Apply(ctx, defStoreOpen,
		reference.Update{Name: reference.MustNewName("refs/heads/main"), New: reference.SetDirect(commitID)},
		reference.Update{Name: reference.MustNewName("refs/tags/v1"), New: reference.SetValue(mustDirectPeeled(tagID, commitID))},
	); err != nil {
		t.Fatal(err)
	}
	dSnap, err := defStoreOpen.OpenPhysicalStack(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(dSnap.Tables) != 1 || !dSnap.Tables[0].Reader.Meta().HasObjs {
		_ = dSnap.Close()
		t.Fatalf("DefaultOptions() omitted object-index section: %+v", dSnap.Tables)
	}
	_ = dSnap.Close()

	ps, ok := reference.UnwrapAs[reference.PeeledScanner](defStoreOpen)
	if !ok {
		t.Fatal("Store must implement reference.PeeledScanner")
	}
	var gotPeeled []string
	if err := ps.EachPeeled(ctx, "", func(r reference.Ref) error {
		pID, hasP := r.Value.PeeledID()
		gotPeeled = append(gotPeeled, fmt.Sprintf("%s:%v:%s", r.Name, hasP, pID))
		return nil
	}); err != nil {
		t.Fatalf("EachPeeled: %v", err)
	}
	wantPeeled := []string{
		fmt.Sprintf("refs/heads/main:false:%s", object.ID{}),
		fmt.Sprintf("refs/tags/v1:true:%s", commitID),
	}
	if !slices.Equal(gotPeeled, wantPeeled) {
		t.Fatalf("EachPeeled = %v, want %v", gotPeeled, wantPeeled)
	}

	stackDir := filepath.Join(t.TempDir(), "reftable")
	if err := os.MkdirAll(stackDir, 0o755); err != nil {
		t.Fatal(err)
	}
	headRef := reference.MustNewName("HEAD")
	filtered, err := refreftable.Open(ctx, stackDir, object.SHA1, refreftable.Options{
		Validator: testPolicyValidator{},
		ExcludeNames: func(n reference.Name) bool {
			return n == headRef || n.String() == "refs/worktree/private"
		},
		TrackedSymref:  headRef,
		RetargetSymref: headRef,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Filtered view suppresses excluded TrackedSymref/RetargetSymref and rejects bad..name + excluded names.
	if fp := filtered.ReflogProperties(); !fp.TrackedSymref.IsZero() || !fp.RetargetSymref.IsZero() {
		t.Fatalf("filtered ReflogProperties leaked excluded symref: %+v", fp)
	}

	rv, ok := reference.UnwrapAs[reference.RawViewProvider](filtered)
	if !ok {
		t.Fatal("Store must implement reference.RawViewProvider")
	}
	rawView := rv.RawStore()
	rawTyped, ok := rawView.(*refreftable.Store)
	if !ok {
		t.Fatalf("RawStore() concrete type = %T, want *refreftable.Store", rawView)
	}
	if rawTyped.Validator() != nil {
		t.Fatalf("RawStore().Validator() = %v, want nil", rawTyped.Validator())
	}
	if rawTyped.StoreIdentity() != filtered.StoreIdentity() {
		t.Fatalf("RawStore().StoreIdentity() = %v, want %v", rawTyped.StoreIdentity(), filtered.StoreIdentity())
	}
	if rp := rawTyped.ReflogProperties(); rp.TrackedSymref != headRef || rp.RetargetSymref != headRef {
		t.Fatalf("RawStore().ReflogProperties() did not clear ExcludeNames: %+v", rp)
	}

	// RawStore admits both policy-invalid names (bad..name) and previously excluded names (HEAD, refs/worktree/private).
	c1 := testID(object.SHA1, 0x41)
	badName := reference.RawName("refs/heads/bad..name")
	privName := reference.MustNewName("refs/worktree/private")
	if err := reference.Apply(ctx, rawView,
		reference.Update{Name: headRef, NoDeref: true, Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)},
		reference.Update{Name: privName, NoDeref: true, Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)},
		reference.Update{Name: badName, NoDeref: true, Old: reference.ExpectNoRef(), New: reference.SetDirect(c1)},
	); err != nil {
		t.Fatalf("RawStore().Update failed: %v", err)
	}

	for _, name := range []reference.Name{headRef, privName, badName} {
		if v, err := rawView.Lookup(ctx, name); err != nil || v.TargetID() != c1 {
			t.Fatalf("RawStore().Lookup(%q) = (%v, %v), want %s", name, v, err, c1)
		}
	}
	// Meanwhile, the filtered view still hides excluded names and rejects policy-invalid names.
	if _, err := filtered.Lookup(ctx, privName); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("filtered.Lookup(privName) = %v, want ErrNotExist", err)
	}
	if _, err := filtered.Lookup(ctx, badName); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("filtered.Lookup(badName) = %v, want ErrInvalidName", err)
	}
}

func TestStoreTablesListStatterExternalReloadAndClose(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stackDir := filepath.Join(t.TempDir(), "reftable")
	if err := os.MkdirAll(stackDir, 0o755); err != nil {
		t.Fatal(err)
	}

	s1, err := refreftable.Open(ctx, stackDir, object.SHA1, refreftable.DefaultOptions())
	if err != nil {
		t.Fatalf("Open s1: %v", err)
	}
	defer func() { _ = s1.Close() }()

	s2, err := refreftable.Open(ctx, stackDir, object.SHA1, refreftable.DefaultOptions())
	if err != nil {
		t.Fatalf("Open s2: %v", err)
	}
	defer func() { _ = s2.Close() }()

	mainRef := reference.MustNewName("refs/heads/main")
	id1 := testID(object.SHA1, 0x11)
	id2 := testID(object.SHA1, 0x22)

	// Empty stack stat reports absent without error.
	if _, exists, err := s1.StatTablesList(ctx); err != nil || exists {
		t.Fatalf("StatTablesList(empty) = (exists=%v, err=%v), want (false, nil)", exists, err)
	}

	// External writer s2 commits a table; s1 must observe it via StatTablesList miss.
	if _, err := s2.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: mainRef, New: reference.SetDirect(id1)}},
	}); err != nil {
		t.Fatalf("s2.Update 1: %v", err)
	}
	if val, err := s1.Lookup(ctx, mainRef); err != nil || val.TargetID() != id1 {
		t.Fatalf("s1.Lookup after external write 1 = (%v, %v), want %s", val, err, id1)
	}

	stamp1, exists1, err := s1.StatTablesList(ctx)
	if err != nil || !exists1 || (runtime.GOOS != "js" && runtime.GOOS != "wasip1" && !stamp1.Valid) {
		t.Fatalf("StatTablesList(after write 1) = (%+v, %v, %v), want valid exists=true", stamp1, exists1, err)
	}
	data1, rStamp1, rExists1, err := s1.ReadTablesListStamped(ctx)
	if err != nil || !rExists1 || len(data1) == 0 || rStamp1 != stamp1 {
		t.Fatalf("ReadTablesListStamped = (len=%d, stamp=%+v, exists=%v, err=%v), want stamp=%+v", len(data1), rStamp1, rExists1, err, stamp1)
	}

	// Second external write atomically replaces tables.list with a new inode; s1 reloads immediately.
	if _, err := s2.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: mainRef, Old: reference.ExpectID(id1), New: reference.SetDirect(id2)}},
	}); err != nil {
		t.Fatalf("s2.Update 2: %v", err)
	}
	if val, err := s1.Lookup(ctx, mainRef); err != nil || val.TargetID() != id2 {
		t.Fatalf("s1.Lookup after external write 2 = (%v, %v), want %s", val, err, id2)
	}

	// Close is idempotent, nil-safe, and rejects post-close operations with fs.ErrClosed.
	var nilStore *refreftable.Store
	if err := nilStore.Close(); err != nil {
		t.Fatalf("nil Store.Close: %v", err)
	}
	if err := s1.Close(); err != nil {
		t.Fatalf("s1.Close #1: %v", err)
	}
	if err := s1.Close(); err != nil {
		t.Fatalf("s1.Close #2: %v", err)
	}

	// Corrupt directory at tables.list fails ReadTablesListStamped with a non-missing/non-ENOTDIR storage error.
	corruptStackDir := filepath.Join(t.TempDir(), "corrupt-reftable")
	if err := os.MkdirAll(filepath.Join(corruptStackDir, "tables.list"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, openDirErr := refreftable.Open(ctx, corruptStackDir, object.SHA1, refreftable.DefaultOptions())
	if !errors.Is(openDirErr, reference.ErrStorageFailure) || fsio.IsMissingOrNotDir(openDirErr) {
		t.Fatalf("Open(tables.list is dir) = %v, want ErrStorageFailure with IsMissingOrNotDir=false", openDirErr)
	}
	if _, err := s1.Lookup(ctx, mainRef); !errors.Is(err, reference.ErrStorageFailure) || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("s1.Lookup after Close = %v, want ErrStorageFailure wrapping fs.ErrClosed", err)
	}
	// Closing s1 must not affect independent handle s2.
	if val, err := s2.Lookup(ctx, mainRef); err != nil || val.TargetID() != id2 {
		t.Fatalf("s2.Lookup after s1.Close = (%v, %v), want %s", val, err, id2)
	}
}

func TestReftableCloseAndRemoveAllTeardown(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rootDir := filepath.Join(t.TempDir(), "rt-teardown")
	sharedDir := filepath.Join(rootDir, "shared")
	privDir := filepath.Join(rootDir, "priv")
	peerDir := filepath.Join(rootDir, "peer")
	for _, d := range []string{sharedDir, privDir, peerDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	c1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	c2, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")
	mainRef := reference.MustNewName("refs/heads/main")
	headRef := reference.MustNewName("HEAD")

	part, err := refreftable.OpenPartition(ctx, refreftable.PartitionOptions{
		SharedStackDir:  sharedDir,
		PrivateStackDir: privDir,
		Format:          object.SHA1,
		Reftable:        refreftable.DefaultOptions(),
		PrivateNames:    func(n reference.Name) bool { return n == headRef },
	})
	if err != nil {
		t.Fatal(err)
	}
	peer, err := refreftable.OpenPeer(ctx, part, refreftable.PeerOptions{PrivateStackDir: peerDir})
	if err != nil {
		t.Fatal(err)
	}
	if err := reference.Apply(ctx, part,
		reference.Update{Name: mainRef, New: reference.SetDirect(c1)},
		reference.Update{Name: headRef, NoDeref: true, New: reference.SetDirect(c1)},
	); err != nil {
		t.Fatal(err)
	}
	if err := reference.Apply(ctx, peer,
		reference.Update{Name: mainRef, Old: reference.ExpectID(c1), New: reference.SetDirect(c2)},
		reference.Update{Name: headRef, NoDeref: true, New: reference.SetDirect(c2)},
	); err != nil {
		t.Fatal(err)
	}
	if _, err := part.Lookup(ctx, mainRef); err != nil {
		t.Fatal(err)
	}
	if _, err := peer.Lookup(ctx, headRef); err != nil {
		t.Fatal(err)
	}

	// StageTable + canceled Publish leaves existing .ref files intact and cleans up temp file.
	privPart, sharedPart := part.Partitions()
	peerPrivPart, _ := peer.Partitions()
	sharedBrick, _ := reference.UnwrapAs[*refreftable.Store](sharedPart)
	privBrick, _ := reference.UnwrapAs[*refreftable.Store](privPart)
	peerPrivBrick, _ := reference.UnwrapAs[*refreftable.Store](peerPrivPart)

	staged, err := sharedBrick.StageTable(ctx, []byte("staged"))
	if err != nil {
		t.Fatal(err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, pErr := staged.Publish(canceledCtx, 1, 1); !errors.Is(pErr, context.Canceled) {
		t.Fatalf("staged.Publish(canceled) = %v, want context.Canceled", pErr)
	}
	_ = staged.Cleanup()

	for _, st := range []*refreftable.Store{peerPrivBrick, privBrick, sharedBrick} {
		if err := st.Close(); err != nil {
			t.Fatalf("Close(): %v", err)
		}
	}
	if err := os.RemoveAll(rootDir); err != nil {
		t.Fatalf("os.RemoveAll(rootDir) after Close(): %v", err)
	}
}
