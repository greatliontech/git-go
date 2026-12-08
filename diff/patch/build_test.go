package patch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/regex/stdlib"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestBuildContentWorktreeSymlinkSubmoduleAndTypeChange(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-inputs",
		"REQ-patch-nondirectory",
		"REQ-patch-order",
		"REQ-patch-content",
		"REQ-patch-options-data",
		"REQ-patch-worktree",
		"REQ-patch-links",
		"REQ-patch-submodule",
		"REQ-patch-typechange",
		"REQ-patch-binary-request",
		"REQ-line-diff-size-first",
		"REQ-line-diff-size-no-load",
	)

	ctx := context.Background()

	// 1. Metadata-only change (mode change with identical IDs) does not open blob stream.
	sOld, bOld := makeSide("exec.sh", object.ModeRegular, []byte("#!/bin/sh\necho hi\n"))
	sNew := sOld
	sNew.Mode = object.ModeExecutable
	metaDiff := diff.TreeDifference{
		Status: diff.StatusModified,
		Old:    sOld,
		New:    sNew,
	}
	metaPatch, err := Build(ctx, []diff.TreeDifference{metaDiff}, DefaultBuildOptions())
	if err != nil {
		t.Fatalf("Build metadata-only failed: %v", err)
	}
	if bOld.openCalls.Load() != 0 {
		t.Fatalf("metadata-only change opened blob stream %d times, want 0", bOld.openCalls.Load())
	}
	if len(metaPatch.Files) != 1 || len(metaPatch.Files[0].Hunks) != 0 {
		t.Fatalf("expected 1 file with 0 hunks, got %+v", metaPatch.Files)
	}

	// Missing ObjectReader when Side.Entry has no inline object and SideContent does not satisfy the side returns ErrInvalidPatchOptions (distinct from diff.ErrInvalidComparisonOptions).
	idOnlySide := diff.Side{
		Present: true,
		Path:    "missing-reader.txt",
		Mode:    object.ModeRegular,
		ID:      bOld.ID(),
	}
	_, missingReaderErr := Build(ctx, []diff.TreeDifference{{
		Status: diff.StatusAdded,
		New:    idOnlySide,
	}}, DefaultBuildOptions())
	if !errors.Is(missingReaderErr, ErrInvalidPatchOptions) || errors.Is(missingReaderErr, diff.ErrInvalidComparisonOptions) {
		t.Fatalf("expected ErrInvalidPatchOptions (distinct from diff.ErrInvalidComparisonOptions) when ObjectReader is missing, got %v", missingReaderErr)
	}

	// Directory rows on Old or New side are rejected as ErrInvalidPatchOptions ahead of cancellation and reads (REQ-patch-nondirectory, REQ-patch-precedence).
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	for _, dirDiff := range []diff.TreeDifference{
		{Status: diff.StatusDeleted, Old: diff.Side{Present: true, Path: "dir/old", Mode: object.ModeDir}},
		{Status: diff.StatusAdded, New: diff.Side{Present: true, Path: "dir/new", Mode: object.ModeDir}},
	} {
		_, dirErr := Build(canceledCtx, []diff.TreeDifference{dirDiff}, DefaultBuildOptions())
		if !errors.Is(dirErr, ErrInvalidPatchOptions) || errors.Is(dirErr, diff.ErrInvalidComparisonOptions) {
			t.Fatalf("expected ErrInvalidPatchOptions on ModeDir row %+v, got %v", dirDiff, dirErr)
		}
	}

	// 2. Size-first admission without loading oversized blob stream (REQ-line-diff-size-first, REQ-line-diff-size-no-load).
	var orderMu sync.Mutex
	var callOrder []string
	bigBlob := newTestBlob(object.SHA1, []byte("small payload"))
	oversized := uint64(diff.DefaultBinarySizeThreshold + 100)
	bigBlob.declaredSize = &oversized
	bigBlob.orderMu = &orderMu
	bigBlob.callOrder = &callOrder
	bigBlob.label = "big"
	sBig := diff.Side{
		Present: true,
		Path:    "big.bin",
		Mode:    object.ModeRegular,
		ID:      bigBlob.ID(),
		Entry: &testEntry{
			format:    object.SHA1,
			name:      "big.bin",
			mode:      object.ModeRegular,
			targetID:  bigBlob.ID(),
			targetObj: bigBlob,
		},
	}
	bigPatch, err := Build(ctx, []diff.TreeDifference{{
		Status: diff.StatusAdded,
		Old:    diff.Side{Present: false, Path: "big.bin"},
		New:    sBig,
	}}, DefaultBuildOptions())
	if err != nil {
		t.Fatalf("Build oversized binary failed: %v", err)
	}
	if !bigPatch.Files[0].IsBinary || !bigPatch.Files[0].BinaryNotice {
		t.Fatalf("expected binary notice for oversized blob, got %+v", bigPatch.Files[0])
	}
	if bigBlob.openCalls.Load() != 0 {
		t.Fatalf("oversized blob should not be opened without BinaryPayload, openCalls=%d", bigBlob.openCalls.Load())
	}

	// Explicit BinaryPayload request reads complete content even when size > threshold (REQ-patch-binary-request).
	sBinOld, bBinOld := makeSide("bin.dat", object.ModeRegular, []byte("hello world"))
	sBinNew, bBinNew := makeSide("bin.dat", object.ModeRegular, []byte("hello git!!"))
	binPayloadOpts := DefaultBuildOptions()
	binPayloadOpts.Content.BinarySizeThreshold = 4
	binPayloadOpts.Render.BinaryPayload = true
	binPayloadPatch, err := Build(ctx, []diff.TreeDifference{{
		Status: diff.StatusModified,
		Old:    sBinOld,
		New:    sBinNew,
	}}, binPayloadOpts)
	if err != nil {
		t.Fatalf("Build with BinaryPayload failed: %v", err)
	}
	if !binPayloadPatch.Files[0].HasBinaryPayload || bBinOld.openCalls.Load() == 0 || bBinNew.openCalls.Load() == 0 {
		t.Fatalf("expected BinaryPayload to read both sides and build payload")
	}

	// 3. Worktree regular-file inbound conversion vs symbolic link target preservation (REQ-patch-worktree, REQ-patch-links).
	sRegOld, _ := makeSide("crlf.txt", object.ModeRegular, []byte("line1\nline2\n"))
	sRegNew, _ := makeSide("crlf.txt", object.ModeRegular, []byte("line1\r\nline2\r\n"))
	sSymOld, _ := makeSide("link.lnk", object.ModeSymlink, []byte("target\r"))
	sSymNew, _ := makeSide("link.lnk", object.ModeSymlink, []byte("target2\r"))

	converterCalledFor := make(map[string]int)
	inbound := diff.InboundConverterFunc(func(_ context.Context, path string, contentBytes []byte) ([]byte, bool, error) {
		converterCalledFor[path]++
		replaced := bytes.ReplaceAll(contentBytes, []byte("\r\n"), []byte("\n"))
		return replaced, !bytes.Equal(replaced, contentBytes), nil
	})

	wtOpts := DefaultBuildOptions()
	wtOpts.WorktreeNewSide = true
	wtOpts.InboundConverter = inbound
	wtPatch, err := Build(ctx, []diff.TreeDifference{
		{Status: diff.StatusModified, Old: sRegOld, New: sRegNew},
		{Status: diff.StatusModified, Old: sSymOld, New: sSymNew},
	}, wtOpts)
	if err != nil {
		t.Fatalf("Build worktree & symlink failed: %v", err)
	}
	if converterCalledFor["crlf.txt"] != 1 || converterCalledFor["link.lnk"] != 0 {
		t.Fatalf("unexpected inbound converter calls: %v", converterCalledFor)
	}
	if len(wtPatch.Files[0].Hunks) != 0 {
		t.Fatalf("expected 0 hunks after CRLF->LF inbound conversion, got %d", len(wtPatch.Files[0].Hunks))
	}
	if wtPatch.Files[0].Reconstruction != ReconstructionLossyOrNormalized {
		t.Fatalf("expected ReconstructionLossyOrNormalized for inbound-converted file, got %v", wtPatch.Files[0].Reconstruction)
	}
	// Symlink renders target bytes without trailing LF (emits NoNewlineMarker).
	symOut, err := FormatFilePatch(ctx, wtPatch.Files[1], DefaultRenderOptions())
	if err != nil {
		t.Fatalf("FormatFilePatch symlink failed: %v", err)
	}
	if !strings.Contains(string(symOut), NoNewlineMarker) {
		t.Fatalf("expected symlink patch to contain NoNewlineMarker, got:\n%s", string(symOut))
	}

	// 4. Short submodule rendering with FormatSubmoduleShort and -dirty suffix without reading commit object (REQ-patch-submodule).
	commitID1, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	commitID2, _ := object.ParseID(object.SHA1, "2222222222222222222222222222222222222222")
	if gotClean := string(FormatSubmoduleShort(commitID1, false)); gotClean != "Subproject commit "+commitID1.String()+"\n" {
		t.Fatalf("FormatSubmoduleShort(clean) = %q", gotClean)
	}
	if gotDirty := string(FormatSubmoduleShort(commitID2, true)); gotDirty != "Subproject commit "+commitID2.String()+"-dirty\n" {
		t.Fatalf("FormatSubmoduleShort(dirty) = %q", gotDirty)
	}
	subDiff := diff.TreeDifference{
		Status: diff.StatusModified,
		Old:    diff.Side{Present: true, Path: "sub", Mode: object.ModeGitlink, ID: commitID1},
		New:    diff.Side{Present: true, Path: "sub", Mode: object.ModeGitlink, ID: commitID2},
	}
	subOpts := DefaultBuildOptions()
	subOpts.NewDirtySubmodules = map[string]bool{"sub": true}
	subPatch, err := Build(ctx, []diff.TreeDifference{subDiff}, subOpts)
	if err != nil {
		t.Fatalf("Build submodule failed: %v", err)
	}
	subBytes, err := Format(ctx, subPatch, DefaultRenderOptions())
	if err != nil {
		t.Fatalf("Format submodule failed: %v", err)
	}
	wantSubLines := "-Subproject commit " + commitID1.String() + "\n+Subproject commit " + commitID2.String() + "-dirty\n"
	if !strings.Contains(string(subBytes), wantSubLines) {
		t.Fatalf("submodule patch missing expected lines:\ngot:\n%s\nwant substring:\n%s", string(subBytes), wantSubLines)
	}

	// Unsupported SubmoduleMode fails with ErrInvalidPatchOptions.
	badSubOpts := DefaultBuildOptions()
	badSubOpts.SubmoduleMode = SubmoduleMode("log")
	if _, err := Build(ctx, []diff.TreeDifference{subDiff}, badSubOpts); !errors.Is(err, ErrInvalidPatchOptions) {
		t.Fatalf("expected ErrInvalidPatchOptions for unsupported SubmoduleMode, got %v", err)
	}

	// 5. Type change splits into deletion + addition sections while retaining single type-change provenance (REQ-patch-typechange).
	sTypeOld, _ := makeSide("entry", object.ModeRegular, []byte("regular file\n"))
	sTypeNew, _ := makeSide("entry", object.ModeSymlink, []byte("symlink-target"))
	tcDiff := diff.TreeDifference{
		Status: diff.StatusTypeChanged,
		Old:    sTypeOld,
		New:    sTypeNew,
	}
	tcPatch, err := Build(ctx, []diff.TreeDifference{tcDiff}, DefaultBuildOptions())
	if err != nil {
		t.Fatalf("Build typechange failed: %v", err)
	}
	if len(tcPatch.Files) != 1 || !tcPatch.Files[0].TypeChangeSplit || len(tcPatch.Files[0].SplitHalves) != 2 {
		t.Fatalf("expected 1 split FilePatch with 2 halves, got %+v", tcPatch.Files)
	}
	tcBytes, err := Format(ctx, tcPatch, DefaultRenderOptions())
	if err != nil {
		t.Fatalf("Format typechange failed: %v", err)
	}
	if strings.Count(string(tcBytes), "diff --git a/entry b/entry\n") != 2 {
		t.Fatalf("expected two diff --git sections for type change, got:\n%s", string(tcBytes))
	}
}

func TestDriversTextconvCacheAndCleanup(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-driver-values",
		"REQ-patch-driver-builtins",
		"REQ-patch-driver-select",
		"REQ-patch-driver-permission",
		"REQ-patch-driver-skip",
		"REQ-patch-driver-function",
		"REQ-patch-textconv",
		"REQ-patch-cache",
		"REQ-patch-cache-equivalence",
		"REQ-patch-no-write",
		"REQ-patch-cleanup",
		"REQ-patch-events",
		"REQ-patch-driver-failure",
		"REQ-patch-precedence",
		"REQ-line-diff-textconv-classify",
	)

	ctx := context.Background()

	// 1. Profile Funcname override over DefaultFuncnameFinder, old-side preference over new-side, and ExplicitFuncname precedence (REQ-patch-driver-values, REQ-patch-driver-select).
	fnOldBytes := []byte("def alpha():\n    x = 1\n    y = 2\n    z = 3\n    old = 4\n")
	fnNewBytes := []byte("def alpha():\n    x = 1\n    y = 2\n    z = 3\n    new = 4\n")
	sFnOld, bFnOld := makeSide("mod.old", object.ModeRegular, fnOldBytes)
	sFnNew, bFnNew := makeSide("mod.new", object.ModeRegular, fnNewBytes)
	fnStore := newTestObjectReader(object.SHA1, bFnOld, bFnNew)
	fnProfiles := &mapProfileResolver{
		profiles: map[string]content.PathProfile{
			"mod.old": {
				Name: "py_old",
				Funcname: content.FuncnamePattern{
					Pattern: "^def ([a-z_]+)",
					Dialect: regex.DialectERE,
				},
			},
			"mod.new": {
				Name: "py_new",
				Funcname: content.FuncnamePattern{
					Pattern: "^NEVER_MATCH",
					Dialect: regex.DialectERE,
				},
			},
		},
	}
	fnOpts := DefaultBuildOptions()
	fnOpts.Source = diff.ReaderContentSource(fnStore)
	fnOpts.Content.Lines.ContextLines = 1
	fnOpts.Content.Profiles = fnProfiles
	fnOpts.Content.RegexCompiler = stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
	fnPatch, err := Build(ctx, []diff.TreeDifference{{
		Status: diff.StatusRenamed,
		Score:  diff.RawAdapterGitScore(80),
		Old:    sFnOld,
		New:    sFnNew,
	}}, fnOpts)
	if err != nil {
		t.Fatalf("Build with profile Funcname failed: %v", err)
	}
	if len(fnPatch.Files) != 1 || len(fnPatch.Files[0].Hunks) != 1 || fnPatch.Files[0].Hunks[0].Heading != "alpha" {
		t.Fatalf("expected capture-group heading 'alpha' from old-side profile overriding DefaultFuncnameFinder, got %+v", fnPatch.Files)
	}

	// ExplicitFuncname overrides profile Funcname.
	expFnOpts := fnOpts
	expFnOpts.Content.ExplicitFuncname = &content.FuncnamePattern{
		Pattern: "^def [a-z_]+\\(\\):",
		Dialect: regex.DialectERE,
	}
	expFnPatch, err := Build(ctx, []diff.TreeDifference{{
		Status: diff.StatusRenamed,
		Score:  diff.RawAdapterGitScore(80),
		Old:    sFnOld,
		New:    sFnNew,
	}}, expFnOpts)
	if err != nil {
		t.Fatalf("Build with ExplicitFuncname failed: %v", err)
	}
	if expFnPatch.Files[0].Hunks[0].Heading != "def alpha():" {
		t.Fatalf("expected ExplicitFuncname heading 'def alpha():', got %q", expFnPatch.Files[0].Hunks[0].Heading)
	}

	// 2. Textconv converts NUL-containing binary data before classification, with explicit cache, permission gating, and diagnostic recording
	// (REQ-line-diff-textconv-classify, REQ-patch-textconv, REQ-patch-cache, REQ-patch-cache-equivalence, REQ-patch-events, REQ-patch-driver-function).
	sBinOld, _ := makeSide("doc.bin", object.ModeRegular, []byte("old\x00binary"))
	sBinNew, _ := makeSide("doc.bin", object.ModeRegular, []byte("new\x00binary"))
	pair := diff.TreeDifference{Status: diff.StatusModified, Old: sBinOld, New: sBinNew}

	errProgRefused := errors.New("external textconv program refused")
	errDrvFailed := errors.New("textconv helper crashed")

	cache := newMemTextconvCache()
	var diags []string
	converterCalls := 0
	requiresPermission := true

	makeTextconvProfile := func(identity string, tc content.TextconvFunc) *mapProfileResolver {
		return &mapProfileResolver{
			profiles: map[string]content.PathProfile{
				"doc.bin": {
					Name:             "binconv",
					TextconvIdentity: identity,
					Textconv:         tc,
				},
			},
		}
	}

	cachedProgramTC := func(ctx context.Context, in content.TextconvInput) ([]byte, error) {
		key := textconvCacheKey{sideID: in.SideID, identity: "bin2txt:v1"}
		if cached, ok, lErr := cache.Lookup(ctx, key); lErr != nil {
			return nil, lErr
		} else if ok {
			return cached, nil
		}
		if requiresPermission && !in.AllowProgramExec {
			return nil, fmt.Errorf("%w: %s", errProgRefused, in.Path)
		}
		converterCalls++
		diags = append(diags, "stderr:"+in.Path)
		replaced := bytes.ReplaceAll(in.Content, []byte{0}, []byte(" "))
		out := append(replaced, '\n')
		if sErr := cache.Store(ctx, key, out); sErr != nil {
			return nil, sErr
		}
		return out, nil
	}

	// When program execution is required and AllowProgramExec is false, a cache miss fails with the permission error (REQ-patch-driver-permission).
	denyOpts := DefaultBuildOptions()
	denyOpts.Content.AllowTextconv = true
	denyOpts.Content.Profiles = makeTextconvProfile("bin2txt:v1", cachedProgramTC)
	if _, err := Build(ctx, []diff.TreeDifference{pair}, denyOpts); !errors.Is(err, errProgRefused) {
		t.Fatalf("expected errProgRefused on unpermitted textconv, got %v", err)
	}

	// In-process converter (requiresPermission=false) populates cache and emits text hunks without program permission (REQ-patch-driver-function).
	requiresPermission = false
	tcOpts := DefaultBuildOptions()
	tcOpts.Content.AllowTextconv = true
	tcOpts.Content.Profiles = makeTextconvProfile("bin2txt:v1", cachedProgramTC)
	tcPatch, err := Build(ctx, []diff.TreeDifference{pair}, tcOpts)
	if err != nil {
		t.Fatalf("Build with textconv failed: %v", err)
	}
	if tcPatch.Files[0].IsBinary || len(tcPatch.Files[0].Hunks) != 1 || !tcPatch.Files[0].Stage.TextConverted {
		t.Fatalf("expected text hunk after textconv, got %+v", tcPatch.Files[0])
	}
	if converterCalls != 2 || cache.puts != 2 || len(diags) != 2 {
		t.Fatalf("converterCalls=%d, cache.puts=%d, len(diags)=%d", converterCalls, cache.puts, len(diags))
	}

	// Second build hits cache without invoking converter, even when requiresPermission=true and AllowProgramExec=false (REQ-patch-cache-equivalence).
	requiresPermission = true
	tcPatchCached, err := Build(ctx, []diff.TreeDifference{pair}, tcOpts)
	if err != nil {
		t.Fatalf("Build with cached textconv failed: %v", err)
	}
	if converterCalls != 2 || cache.hits != 2 {
		t.Fatalf("expected 0 new converter calls and 2 cache hits, got calls=%d, hits=%d", converterCalls, cache.hits)
	}
	b1, _ := Format(ctx, tcPatch, DefaultRenderOptions())
	b2, _ := Format(ctx, tcPatchCached, DefaultRenderOptions())
	if !bytes.Equal(b1, b2) {
		t.Fatalf("cache hit output differed from uncached output")
	}

	// Explicitly skipping textconv uses original binary bytes without running program (REQ-patch-driver-skip).
	skipOpts := DefaultBuildOptions()
	skipOpts.Content.AllowTextconv = false
	skipOpts.Content.Profiles = makeTextconvProfile("bin2txt:v2-uncached", cachedProgramTC)
	skippedPatch, err := Build(ctx, []diff.TreeDifference{pair}, skipOpts)
	if err != nil {
		t.Fatalf("Build with AllowTextconv=false failed: %v", err)
	}
	if !skippedPatch.Files[0].IsBinary {
		t.Fatalf("expected binary patch when textconv is skipped")
	}

	// Textconv failure propagates without falling back to built-in output, while SideContent errors propagate directly (REQ-patch-driver-failure).
	failOpts := DefaultBuildOptions()
	failOpts.Content.AllowTextconv = true
	failOpts.Content.Profiles = makeTextconvProfile("fail", func(_ context.Context, _ content.TextconvInput) ([]byte, error) {
		return nil, errDrvFailed
	})
	if _, err := Build(ctx, []diff.TreeDifference{pair}, failOpts); !errors.Is(err, errDrvFailed) {
		t.Fatalf("expected errDrvFailed on textconv error, got %v", err)
	}

	sideReadSentinel := errors.New("worktree read failed")
	sideErrOpts := DefaultBuildOptions()
	sideErrOpts.Source = diff.FuncContentSource{
		SizeFunc: func(_ context.Context, _ diff.Side) (uint64, error) {
			return 0, sideReadSentinel
		},
		ReadFunc: func(_ context.Context, _ diff.Side) ([]byte, error) {
			return nil, sideReadSentinel
		},
	}
	sideErrOpts.Content.AllowTextconv = true
	sideErrOpts.Content.Profiles = makeTextconvProfile("bin2txt:v1", cachedProgramTC)
	if _, err := Build(ctx, []diff.TreeDifference{pair}, sideErrOpts); !errors.Is(err, sideReadSentinel) {
		t.Fatalf("expected Source error to propagate untouched, got %v", err)
	}

	// PathProfile.Textconv returning an error matching object.ErrStorageFailure wraps into *StorageFailureError (Operation: "textconv_cache", Paths: ["doc.bin"]) (REQ-patch-outcomes).
	errCache := newMemTextconvCache()
	errCache.getErr = fmt.Errorf("cache lookup io error: %w", object.ErrStorageFailure)
	cacheErrOpts := DefaultBuildOptions()
	cacheErrOpts.Content.AllowTextconv = true
	cacheErrOpts.Content.Profiles = makeTextconvProfile("cache-fail", func(ctx context.Context, in content.TextconvInput) ([]byte, error) {
		_, _, lErr := errCache.Lookup(ctx, textconvCacheKey{sideID: in.SideID, identity: "cache-fail"})
		return nil, lErr
	})
	_, cacheBuildErr := Build(ctx, []diff.TreeDifference{pair}, cacheErrOpts)
	var tcStorageErr *StorageFailureError
	if !errors.Is(cacheBuildErr, ErrStorageFailure) || !errors.Is(cacheBuildErr, object.ErrStorageFailure) || !errors.As(cacheBuildErr, &tcStorageErr) {
		t.Fatalf("expected *StorageFailureError matching ErrStorageFailure on textconv cache failure, got %v", cacheBuildErr)
	}
	if tcStorageErr.Operation != "textconv_cache" || len(tcStorageErr.Paths) != 1 || tcStorageErr.Paths[0] != "doc.bin" {
		t.Fatalf("unexpected StorageFailureError fields: %+v", tcStorageErr)
	}

	// Failed temporary-file cleanup ends in ErrStorageFailure carrying retained paths (REQ-patch-cleanup).
	cleanOpts := DefaultBuildOptions()
	cleanOpts.TempCleaner = TempFileCleanerFunc(func() ([]string, error) {
		return []string{"/tmp/leaked1"}, errors.New("unlink failed")
	})
	_, cleanErr := Build(ctx, nil, cleanOpts)
	var sfErr *StorageFailureError
	if !errors.As(cleanErr, &sfErr) || len(sfErr.Paths) != 1 || sfErr.Paths[0] != "/tmp/leaked1" {
		t.Fatalf("expected StorageFailureError with retained path, got %v", cleanErr)
	}

	// 4-level algorithm precedence (Lines.Algorithm > PathProfile.Algorithm > ConfiguredAlgorithm > Myers),
	// FilePatch.Stage.AlgorithmName provenance, rename old-path selection, and absent-old addition path selection
	// (REQ-patch-driver-select, REQ-patch-stage-provenance).
	algOldBytes := []byte("U\na\na\na\n")
	algNewBytes := []byte("a\na\na\nU\n")
	sPatOld, pObjA := makeSide("f.pat", object.ModeRegular, algOldBytes)
	sPatNew, pObjB := makeSide("f.pat", object.ModeRegular, algNewBytes)
	sPlainOld, pObjC := makeSide("old.txt", object.ModeRegular, algOldBytes)
	sPlainNew, pObjD := makeSide("old.txt", object.ModeRegular, algNewBytes)
	sRenameNewPat, pObjE := makeSide("new.pat", object.ModeRegular, algNewBytes)
	sAddedPat, pObjF := makeSide("added.pat", object.ModeRegular, algNewBytes)
	algReader := newTestObjectReader(object.SHA1, pObjA, pObjB, pObjC, pObjD, pObjE, pObjF)

	patProf := content.PathProfile{Name: "pat", Algorithm: lines.Patience()}
	algProfiles := &mapProfileResolver{
		profiles: map[string]content.PathProfile{
			"f.pat":     patProf,
			"new.pat":   patProf,
			"added.pat": patProf,
		},
	}

	// Profile Patience overrides ConfiguredAlgorithm Myers on f.pat (recording Stage.AlgorithmName="patience"),
	// while old.txt in the same Build call uses ConfiguredAlgorithm Myers ("myers", +1/-1).
	multiAlgOpts := DefaultBuildOptions()
	multiAlgOpts.Source = diff.ReaderContentSource(algReader)
	multiAlgOpts.Content.Profiles = algProfiles
	multiAlgOpts.Content.ConfiguredAlgorithm = lines.Myers()
	multiAlgPatch, err := Build(ctx, []diff.TreeDifference{
		{Status: diff.StatusModified, Old: sPatOld, New: sPatNew},
		{Status: diff.StatusModified, Old: sPlainOld, New: sPlainNew},
		{Status: diff.StatusRenamed, Score: diff.RawAdapterGitScore(60), Old: sPlainOld, New: sRenameNewPat},
		{Status: diff.StatusAdded, Old: diff.Side{Present: false, Path: "stale.txt"}, New: sAddedPat},
	}, multiAlgOpts)
	if err != nil || len(multiAlgPatch.Files) != 4 {
		t.Fatalf("multiAlgPatch Build failed: (%+v, %v)", multiAlgPatch, err)
	}
	if multiAlgPatch.Files[0].Stage.AlgorithmName != "patience" ||
		multiAlgPatch.Files[0].LineDiff.AddedLines != 3 || multiAlgPatch.Files[0].LineDiff.RemovedLines != 3 {
		t.Fatalf("f.pat expected patience +3/-3, got stage=%+v diff=%+v", multiAlgPatch.Files[0].Stage, multiAlgPatch.Files[0].LineDiff)
	}
	if multiAlgPatch.Files[1].Stage.AlgorithmName != "myers" ||
		multiAlgPatch.Files[1].LineDiff.AddedLines != 1 || multiAlgPatch.Files[1].LineDiff.RemovedLines != 1 {
		t.Fatalf("old.txt expected myers +1/-1, got stage=%+v diff=%+v", multiAlgPatch.Files[1].Stage, multiAlgPatch.Files[1].LineDiff)
	}
	if multiAlgPatch.Files[2].Stage.AlgorithmName != "myers" ||
		multiAlgPatch.Files[2].LineDiff.AddedLines != 1 || multiAlgPatch.Files[2].LineDiff.RemovedLines != 1 {
		t.Fatalf("rename old.txt -> new.pat expected myers +1/-1 from old.txt, got stage=%+v diff=%+v", multiAlgPatch.Files[2].Stage, multiAlgPatch.Files[2].LineDiff)
	}
	if multiAlgPatch.Files[3].Stage.DriverName != "pat" || multiAlgPatch.Files[3].Stage.AlgorithmName != "patience" {
		t.Fatalf("addition with absent stale.txt Old.Path expected added.pat driver 'pat' / 'patience', got %+v", multiAlgPatch.Files[3].Stage)
	}

	// Single-file patch with profile Patience also records Stage.AlgorithmName="patience" at top-level Patch.Stage,
	// while explicit Lines.Algorithm Myers overrides both profile Patience and ConfiguredAlgorithm Patience.
	singlePatOpts := DefaultBuildOptions()
	singlePatOpts.Source = diff.ReaderContentSource(algReader)
	singlePatOpts.Content.Profiles = algProfiles
	singlePat, err := Build(ctx, []diff.TreeDifference{
		{Status: diff.StatusModified, Old: sPatOld, New: sPatNew},
	}, singlePatOpts)
	if err != nil || singlePat.Stage.AlgorithmName != "patience" || singlePat.Files[0].Stage.AlgorithmName != "patience" {
		t.Fatalf("singlePat expected Stage.AlgorithmName='patience', got (%+v, %v)", singlePat, err)
	}
	overrideOpts := DefaultBuildOptions()
	overrideOpts.Source = diff.ReaderContentSource(algReader)
	overrideOpts.Content.Lines.Algorithm = lines.Myers()
	overrideOpts.Content.Profiles = algProfiles
	overrideOpts.Content.ConfiguredAlgorithm = lines.Patience()
	overrideMyers, err := Build(ctx, []diff.TreeDifference{
		{Status: diff.StatusModified, Old: sPatOld, New: sPatNew},
	}, overrideOpts)
	if err != nil || overrideMyers.Files[0].Stage.AlgorithmName != "myers" ||
		overrideMyers.Files[0].LineDiff.AddedLines != 1 || overrideMyers.Files[0].LineDiff.RemovedLines != 1 {
		t.Fatalf("explicit Lines.Algorithm Myers expected +1/-1 and Stage.AlgorithmName='myers', got (%+v, %v)", overrideMyers, err)
	}
}

func TestPropertyBuildPatch(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-patch-inputs",
		"REQ-patch-content",
		"REQ-patch-reconstruction-status",
		"REQ-patch-stage-provenance",
	)

	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		oldLines := rapid.SliceOfN(rapid.StringMatching(`[a-z0-9]{1,8}`), 0, 8).Draw(rt, "oldLines")
		newLines := rapid.SliceOfN(rapid.StringMatching(`[a-z0-9]{1,8}`), 0, 8).Draw(rt, "newLines")
		ctxLines := rapid.IntRange(0, 4).Draw(rt, "ctxLines")
		ignoreAllSpace := rapid.Bool().Draw(rt, "ignoreAllSpace")

		oldData := []byte(strings.Join(oldLines, "\n"))
		if len(oldLines) > 0 {
			oldData = append(oldData, '\n')
		}
		newData := []byte(strings.Join(newLines, "\n"))
		if len(newLines) > 0 {
			newData = append(newData, '\n')
		}

		sOld, bOld := makeSide("prop.txt", object.ModeRegular, oldData)
		sNew, bNew := makeSide("prop.txt", object.ModeRegular, newData)
		store := newTestObjectReader(object.SHA1, bOld, bNew)

		var wsFlags lines.WhitespaceFlags
		if ignoreAllSpace {
			wsFlags = lines.IgnoreAllSpace
		}

		opts := DefaultBuildOptions()
		opts.Source = diff.ReaderContentSource(store)
		opts.Content.Lines.ContextLines = ctxLines
		opts.Content.Lines.Whitespace = wsFlags

		built, err := Build(ctx, []diff.TreeDifference{{
			Status: diff.StatusModified,
			Old:    sOld,
			New:    sNew,
		}}, opts)
		if err != nil {
			rt.Fatalf("Build: %v", err)
		}
		if !built.OptionsKnown || !built.Stage.Available || len(built.Files) != 1 {
			rt.Fatalf("unexpected Build result metadata: %+v", built)
		}
		fp := built.Files[0]
		if err := validateConstructedFilePatch(0, fp); err != nil {
			rt.Fatalf("built FilePatch failed structural validation: %v", err)
		}
		if bytes.Equal(oldData, newData) {
			if fp.Reconstruction != ReconstructionByteExact || len(fp.Hunks) != 0 {
				rt.Fatalf("identical sides expected ByteExact with 0 hunks, got recon=%v hunks=%d", fp.Reconstruction, len(fp.Hunks))
			}
		} else if ignoreAllSpace {
			if fp.Reconstruction != ReconstructionLossyOrNormalized {
				rt.Fatalf("IgnoreAllSpace expected ReconstructionLossyOrNormalized, got %v", fp.Reconstruction)
			}
		} else if fp.Reconstruction != ReconstructionByteExact {
			rt.Fatalf("unnormalized text diff expected ReconstructionByteExact, got %v", fp.Reconstruction)
		}
	})
}

func TestBuildNilFuncnameSuppressesProfileHeadings(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	sOld, bOld := makeSide("main.go", object.ModeRegular, []byte("func alpha() {\n\tkeep()\n\told()\n}\n"))
	sNew, bNew := makeSide("main.go", object.ModeRegular, []byte("func alpha() {\n\tkeep()\n\tnew()\n}\n"))
	store := newTestObjectReader(object.SHA1, bOld, bNew)

	profResolver := content.ProfileResolverFunc(func(_ context.Context, _ string) (content.PathProfile, error) {
		return content.PathProfile{
			Name: "golang",
			Funcname: content.FuncnamePattern{
				Pattern: "^func",
				Dialect: regex.DialectERE,
			},
		}, nil
	})

	opts := DefaultBuildOptions()
	opts.Source = diff.ReaderContentSource(store)
	opts.Content.Lines.Funcname = nil
	opts.Content.Lines.ContextLines = 1
	opts.Content.Profiles = profResolver

	// With RegexCompiler == nil, Lines.Funcname == nil must not compile profile funcname.
	built, err := Build(ctx, []diff.TreeDifference{{
		Status: diff.StatusModified,
		Old:    sOld,
		New:    sNew,
	}}, opts)
	if err != nil {
		t.Fatalf("Build with nil Funcname and nil RegexCompiler failed: %v", err)
	}
	if len(built.Files) != 1 || len(built.Files[0].Hunks) != 1 || built.Files[0].Hunks[0].Heading != "" {
		t.Fatalf("expected suppressed hunk heading, got %+v", built.Files)
	}

	// With RegexCompiler != nil, Lines.Funcname == nil still suppresses profile funcname.
	opts.Content.RegexCompiler = stdlib.NewCompiler(stdlib.Options{AllowPOSIXDialects: true})
	builtWithRegex, err := Build(ctx, []diff.TreeDifference{{
		Status: diff.StatusModified,
		Old:    sOld,
		New:    sNew,
	}}, opts)
	if err != nil {
		t.Fatalf("Build with nil Funcname and non-nil RegexCompiler failed: %v", err)
	}
	if len(builtWithRegex.Files) != 1 || len(builtWithRegex.Files[0].Hunks) != 1 || builtWithRegex.Files[0].Hunks[0].Heading != "" {
		t.Fatalf("expected suppressed hunk heading with RegexCompiler, got %+v", builtWithRegex.Files)
	}
}

func TestBuildNullIDModifiedPairLoadsContent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	nullID, _ := object.SHA1.NullID()
	opts := DefaultBuildOptions()
	opts.Source = diff.FuncContentSource{
		SizeFunc: func(_ context.Context, _ diff.Side) (uint64, error) { return 4, nil },
		ReadFunc: func(sCtx context.Context, _ diff.Side) ([]byte, error) {
			if isNew, _ := diff.SideDirection(sCtx); isNew {
				return []byte("new\n"), nil
			}
			return []byte("old\n"), nil
		},
	}

	built, err := Build(ctx, []diff.TreeDifference{{
		Status: diff.StatusModified,
		Old:    diff.Side{Present: true, Path: "wt.txt", Mode: object.ModeRegular, ID: nullID},
		New:    diff.Side{Present: true, Path: "wt.txt", Mode: object.ModeRegular, ID: nullID},
	}}, opts)
	if err != nil {
		t.Fatalf("Build on NullID modified pair failed: %v", err)
	}
	if len(built.Files) != 1 || len(built.Files[0].Hunks) != 1 {
		t.Fatalf("expected 1 hunk for NullID modified pair with distinct SideContent, got %+v", built.Files)
	}

	// EntryContentSource() on an ID-only Side maps to ErrInvalidPatchOptions (not diff.ErrCapabilityUnavailable).
	entryOnlyBuildOpts := DefaultBuildOptions()
	entryOnlyBuildOpts.Source = diff.EntryContentSource()
	idOnlySide := diff.Side{Present: true, Path: "id-only.txt", Mode: object.ModeRegular, ID: computeObjectID(object.SHA1, object.KindBlob, []byte("x\n"))}
	if _, err := Build(ctx, []diff.TreeDifference{{Status: diff.StatusAdded, New: idOnlySide}}, entryOnlyBuildOpts); !errors.Is(err, ErrInvalidPatchOptions) {
		t.Fatalf("Build(EntryContentSource on ID-only side) = %v, want ErrInvalidPatchOptions", err)
	}
}
