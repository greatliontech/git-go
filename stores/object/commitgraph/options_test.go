package objcommitgraph

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/revision/commitgraph"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestOptionsDefaultsValidationAndLayerPath(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-inputs",
		"REQ-commit-graph-paths",
		"REQ-commit-graph-error-data",
	)

	def := DefaultOptions()
	if def.Trust != commitgraph.TrustNativeChecksum || def.Damage != commitgraph.DamageFallback || def.BloomVersion != commitgraph.BloomVersionInherit || def.DeferInitialDiscovery {
		t.Fatalf("DefaultOptions() = %+v", def)
	}
	if err := def.Validate(); err != nil {
		t.Fatalf("DefaultOptions().Validate(): %v", err)
	}

	wDef := DefaultWriteOptions()
	if wDef.Selection != commitgraph.SelectAllHeld || wDef.Split != commitgraph.SplitNone || wDef.SizeMultiple != 2 || wDef.MaxCommits != 0 || wDef.MaxNewFilters != -1 {
		t.Fatalf("DefaultWriteOptions() = %+v", wDef)
	}

	eDef := DefaultExpireOptions()
	if !eDef.ExpireBefore.IsZero() {
		t.Fatalf("DefaultExpireOptions() = %+v, want zero ExpireBefore", eDef)
	}

	id, err := object.ParseID(object.SHA1, "0123456789abcdef0123456789abcdef01234567")
	if err != nil {
		t.Fatalf("ParseID: %v", err)
	}
	if got, want := LayerFilePath(id), "info/commit-graphs/graph-0123456789abcdef0123456789abcdef01234567.graph"; got != want {
		t.Fatalf("LayerFilePath = %q, want %q", got, want)
	}

	badTrust := DefaultOptions()
	badTrust.Trust = commitgraph.TrustMode(99)
	if err := badTrust.Validate(); !errors.Is(err, commitgraph.ErrInvalidOptions) {
		t.Fatalf("bad Trust err = %v, want ErrInvalidOptions", err)
	}

	badDamage := DefaultOptions()
	badDamage.Damage = commitgraph.DamagePolicy(99)
	if err := badDamage.Validate(); !errors.Is(err, commitgraph.ErrInvalidOptions) {
		t.Fatalf("bad Damage err = %v, want ErrInvalidOptions", err)
	}

	badBloom := DefaultOptions()
	badBloom.BloomVersion = commitgraph.BloomHashVersion(99)
	if err := badBloom.Validate(); !errors.Is(err, commitgraph.ErrInvalidOptions) {
		t.Fatalf("bad BloomVersion err = %v, want ErrInvalidOptions", err)
	}
}

func TestPreflightErrorPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-commit-graph-preflight",
		"REQ-commit-graph-outcomes",
		"REQ-commit-graph-open-format",
	)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	sha1Store := newTestMemObjectStore(object.SHA1)
	sha256Store := newTestMemObjectStore(object.SHA256)
	c256 := persistTestCommit(t, sha256Store, 1000, nil, testFixtureCommitOpts{files: map[string]string{"a.txt": "1"}})
	wrongFmtID := c256.ID()
	nullSHA1, _ := object.SHA1.NullID()

	memTree := newMemTree()
	ft := newFaultTree(memTree)
	ft.forbidMutate = true
	ft.readHook = func(string) error {
		return errors.New("unexpected file read before preflight rejection")
	}

	// 1. OpenFile preflight order: invalid tree path > missing capability > invalid format > canceled ctx > header format mismatch.
	if _, err := OpenFile(canceledCtx, nil, "../outside", object.Format(99)); !errors.Is(err, filetree.ErrOutsideRoot) {
		t.Fatalf("OpenFile step 1 (invalid path) = %v, want ErrOutsideRoot", err)
	}
	if _, err := OpenFile(canceledCtx, nil, SingleGraphPath, object.Format(99)); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("OpenFile step 2 (nil tree) = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := OpenFile(canceledCtx, ft, SingleGraphPath, object.Format(99)); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("OpenFile step 3 (invalid format) = %v, want ErrInvalidID", err)
	}
	if _, err := OpenFile(canceledCtx, ft, SingleGraphPath, object.SHA1); !errors.Is(err, context.Canceled) {
		t.Fatalf("OpenFile step 6 (canceled ctx) = %v, want context.Canceled", err)
	}

	// Header format mismatch in OpenFile is decided ONLY after reading the header.
	built256, err := commitgraph.Build(context.Background(), sha256Store, nil, commitgraph.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("Build(SHA256): %v", err)
	}
	rawTree := newMemTree()
	if err := rawTree.PublishFile(context.Background(), SingleGraphPath, built256.Bytes, filetree.WriteOptions{CreateParents: true}); err != nil {
		t.Fatalf("PublishFile: %v", err)
	}
	var fmtErr *object.FormatMismatchError
	if _, err := OpenFile(context.Background(), rawTree, SingleGraphPath, object.SHA1); !errors.As(err, &fmtErr) {
		t.Fatalf("OpenFile(SHA256 in SHA1) = %v, want *object.FormatMismatchError", err)
	} else if fmtErr.Expected != object.SHA1 || fmtErr.Actual != object.SHA256 {
		t.Fatalf("FormatMismatchError = %+v, want Expected=sha1 Actual=sha256", fmtErr)
	}

	// 2. Open & OpenTree preflight order.
	badOpts := DefaultOptions()
	badOpts.Trust = commitgraph.TrustMode(77)
	if _, err := Open(canceledCtx, "", nil, object.Format(99), nil, nil, badOpts); !errors.Is(err, filetree.ErrStorageFailure) {
		t.Fatalf("Open step 1 (empty dir) = %v, want filetree.ErrStorageFailure", err)
	}
	if _, err := Open(canceledCtx, t.TempDir(), []string{"bad\x00alt"}, object.Format(99), nil, nil, badOpts); !errors.Is(err, filetree.ErrStorageFailure) {
		t.Fatalf("Open step 1 (NUL altDir) = %v, want filetree.ErrStorageFailure", err)
	}
	if _, err := Open(canceledCtx, t.TempDir(), nil, object.Format(99), nil, nil, badOpts); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Open step 2 (nil base) = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := Open(canceledCtx, t.TempDir(), nil, object.Format(99), sha1Store, nil, badOpts); !errors.Is(err, commitgraph.ErrInvalidOptions) {
		t.Fatalf("Open step 3 (invalid Options) = %v, want ErrInvalidOptions", err)
	}
	if _, err := OpenTree(canceledCtx, nil, nil, object.SHA1, nil, nil, badOpts); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("OpenTree step 2 (nil tree) = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := OpenTree(canceledCtx, ft, []filetree.Reader{nil}, object.SHA1, sha1Store, nil, badOpts); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("OpenTree step 2 (nil alternate reader) = %v, want ErrCapabilityUnavailable", err)
	}
	if _, err := OpenTree(canceledCtx, ft, nil, object.SHA1, sha1Store, nil, DefaultOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("OpenTree step 6 (canceled ctx) = %v, want context.Canceled", err)
	}

	// Shallow source ID validation on OpenTree: wrong-format ID before absent/null ID.
	if _, err := OpenTree(
		context.Background(),
		ft,
		nil,
		object.SHA1,
		sha1Store,
		shallow.SourceFunc(func(context.Context) ([]object.ID, error) {
			return []object.ID{nullSHA1, wrongFmtID}, nil
		}),
		DefaultOptions(),
	); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("OpenTree shallow wrong-format ID = %v, want ErrFormatMismatch", err)
	}
	if _, err := OpenTree(
		context.Background(),
		ft,
		nil,
		object.SHA1,
		sha1Store,
		shallow.SourceFunc(func(context.Context) ([]object.ID, error) {
			return []object.ID{nullSHA1}, nil
		}),
		DefaultOptions(),
	); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("OpenTree shallow null ID = %v, want ErrInvalidLookupArgument", err)
	}

	// 3. Store.Write preflight order:
	// invalid tree path > missing Scanner capability > invalid write options > wrong-format ID > absent/null ID > canceled ctx.
	noScannerStore, err := OpenTree(context.Background(), newMemTree(), nil, object.SHA1, readerOnlyAdapter{
		format: object.SHA1,
		inner:  sha1Store,
	}, nil, DefaultOptions())
	if err != nil {
		t.Fatalf("OpenTree(noScanner): %v", err)
	}

	// Step 1 beats missing capability, invalid options, wrong-format ID, null ID, and canceled ctx.
	w1 := DefaultWriteOptions()
	w1.PackIndexes = []string{"../escape.idx"}
	w1.SizeMultiple = -5
	w1.Commits = []object.ID{nullSHA1, wrongFmtID}
	if _, err := noScannerStore.Write(canceledCtx, w1); !errors.Is(err, filetree.ErrOutsideRoot) {
		t.Fatalf("Write step 1 (invalid pack path) = %v, want ErrOutsideRoot", err)
	}

	// Step 2 (missing Scanner capability under SelectAllHeld) beats invalid options and canceled ctx.
	w2 := DefaultWriteOptions()
	w2.SizeMultiple = -5
	if _, err := noScannerStore.Write(canceledCtx, w2); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Write step 2 (missing Scanner) = %v, want ErrCapabilityUnavailable", err)
	}

	// Shallow boundary supplied via s.base when s.shallowSrc == nil validates wrong-format ID before null ID.
	baseShallowWrongStore, err := OpenTree(
		context.Background(),
		ft,
		nil,
		object.SHA1,
		shallow.WithSource(sha1Store, shallow.SourceFunc(func(context.Context) ([]object.ID, error) {
			return []object.ID{nullSHA1, wrongFmtID}, nil
		})),
		nil,
		DefaultOptions(),
	)
	if err != nil {
		t.Fatalf("OpenTree(baseShallowWrongStore): %v", err)
	}
	if _, err := baseShallowWrongStore.Write(context.Background(), DefaultWriteOptions()); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("Write shallow wrong-format ID via base = %v, want ErrFormatMismatch", err)
	}

	fullStore, err := OpenTree(context.Background(), ft, nil, object.SHA1, sha1Store, nil, DefaultOptions())
	if err != nil {
		t.Fatalf("OpenTree(fullStore): %v", err)
	}

	// Step 3 (invalid write options) beats wrong-format ID, null ID, and canceled ctx.
	w3 := DefaultWriteOptions()
	w3.Selection = commitgraph.SelectCommits
	w3.SizeMultiple = -1
	w3.Commits = []object.ID{nullSHA1, wrongFmtID}
	if _, err := fullStore.Write(canceledCtx, w3); !errors.Is(err, commitgraph.ErrInvalidOptions) {
		t.Fatalf("Write step 3 (invalid write options) = %v, want ErrInvalidOptions", err)
	}

	// Step 4 (wrong-format ID) beats absent/null ID and canceled ctx.
	w4 := DefaultWriteOptions()
	w4.Selection = commitgraph.SelectCommits
	w4.Commits = []object.ID{nullSHA1, wrongFmtID}
	if _, err := fullStore.Write(canceledCtx, w4); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("Write step 4 (wrong-format ID) = %v, want ErrFormatMismatch", err)
	}

	// Step 5 (absent/null ID) beats canceled ctx.
	w5 := DefaultWriteOptions()
	w5.Selection = commitgraph.SelectCommits
	w5.Commits = []object.ID{nullSHA1}
	if _, err := fullStore.Write(canceledCtx, w5); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("Write step 5 (null ID) = %v, want ErrInvalidLookupArgument", err)
	}

	// Step 6 (already-raised cancellation) runs before any file/lock read or write.
	w6 := DefaultWriteOptions()
	if _, err := fullStore.Write(canceledCtx, w6); !errors.Is(err, context.Canceled) {
		t.Fatalf("Write step 6 (canceled ctx) = %v, want context.Canceled", err)
	}
	if ft.mutationCount() != 0 {
		t.Fatalf("Write preflight mutated tree %d times, want 0", ft.mutationCount())
	}

	// 4. WriteOptions.Validate, PreflightWrite, and CommitGraphWriter.
	if err := DefaultWriteOptions().Validate(); err != nil {
		t.Fatalf("DefaultWriteOptions().Validate(): %v", err)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on nil ctx in PreflightWrite")
			}
		}()
		_ = PreflightWrite(nil, object.SHA1, DefaultWriteOptions()) //nolint:staticcheck // intentional nil-context panic check
	}()
	if err := PreflightWrite(canceledCtx, object.Format(99), w1); !errors.Is(err, filetree.ErrOutsideRoot) {
		t.Fatalf("PreflightWrite(outside root) = %v, want ErrOutsideRoot", err)
	}
	if err := PreflightWrite(canceledCtx, object.Format(99), WriteOptions{PackIndexes: []string{"bad.pack"}}); !errors.Is(err, commitgraph.ErrInvalidOptions) {
		t.Fatalf("PreflightWrite(non-.idx) = %v, want ErrInvalidOptions", err)
	}
	if err := PreflightWrite(canceledCtx, object.Format(99), w3); !errors.Is(err, commitgraph.ErrInvalidOptions) {
		t.Fatalf("PreflightWrite(invalid options) = %v, want ErrInvalidOptions", err)
	}
	if err := PreflightWrite(canceledCtx, object.Format(99), DefaultWriteOptions()); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("PreflightWrite(invalid format) = %v, want ErrInvalidID", err)
	}
	if err := PreflightWrite(canceledCtx, object.SHA1, w4); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("PreflightWrite(wrong-format ID) = %v, want ErrFormatMismatch", err)
	}
	if err := PreflightWrite(canceledCtx, object.SHA1, w5); !errors.Is(err, object.ErrInvalidLookupArgument) {
		t.Fatalf("PreflightWrite(null ID) = %v, want ErrInvalidLookupArgument", err)
	}
	if err := PreflightWrite(canceledCtx, object.SHA1, DefaultWriteOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("PreflightWrite(canceled) = %v, want context.Canceled", err)
	}

	var writer CommitGraphWriter = fullStore
	if _, err := writer.WriteCommitGraph(canceledCtx, DefaultWriteOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("CommitGraphWriter.WriteCommitGraph(canceled) = %v, want context.Canceled", err)
	}

	// 5. DeferInitialDiscovery defers DamageError discovery until locked operation execution.
	corruptTree := newMemTree()
	if err := corruptTree.PublishFile(context.Background(), SingleGraphPath, []byte("damaged-graph"), filetree.WriteOptions{CreateParents: true}); err != nil {
		t.Fatalf("PublishFile(damaged): %v", err)
	}
	eagerDamageOpts := DefaultOptions()
	eagerDamageOpts.Damage = commitgraph.DamageError
	if _, err := OpenTree(context.Background(), corruptTree, nil, object.SHA1, sha1Store, nil, eagerDamageOpts); !errors.Is(err, object.ErrCorrupt) {
		t.Fatalf("OpenTree(DeferInitialDiscovery=false, DamageError) = %v, want ErrCorrupt", err)
	}

	deferredDamageOpts := eagerDamageOpts
	deferredDamageOpts.DeferInitialDiscovery = true
	deferredStore, err := OpenTree(context.Background(), corruptTree, nil, object.SHA1, sha1Store, nil, deferredDamageOpts)
	if err != nil {
		t.Fatalf("OpenTree(DeferInitialDiscovery=true, DamageError): %v", err)
	}
	// With info/commit-graphs absent, Expire returns empty summary without reading info/commit-graph.
	if sum, err := deferredStore.Expire(context.Background(), DefaultExpireOptions()); err != nil || len(sum.Removed) != 0 {
		t.Fatalf("deferredStore.Expire(no SplitGraphsDir) = (%+v, %v), want empty/nil", sum, err)
	}
	// With info/commit-graph.lock held, Write and Expire report ErrLockHeld rather than unlocked ErrCorrupt.
	if err := corruptTree.AddFile(context.Background(), SingleGraphLockPath, nil, filetree.WriteOptions{CreateParents: true}); err != nil {
		t.Fatalf("AddFile(lock): %v", err)
	}
	if _, err := deferredStore.Write(context.Background(), DefaultWriteOptions()); !errors.Is(err, object.ErrLockHeld) {
		t.Fatalf("deferredStore.Write(lock held) = %v, want ErrLockHeld", err)
	}
	if _, err := deferredStore.Expire(context.Background(), DefaultExpireOptions()); !errors.Is(err, object.ErrLockHeld) {
		t.Fatalf("deferredStore.Expire(lock held) = %v, want ErrLockHeld", err)
	}
}
