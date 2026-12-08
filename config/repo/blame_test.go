package repo_test

import (
	"context"
	"errors"
	"fmt"
	"github.com/greatliontech/git-go/lib/opt"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/revision/blame"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestTranslateBlameConfigAndOverrides(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-blame-config",
		"REQ-blame-inputs",
		"REQ-blame-options",
		"REQ-blame-defaults",
	)

	ctx := context.Background()

	def := repo.DefaultBlameConfig()
	if def.Algorithm == nil || lines.AlgorithmName(def.Algorithm) != "myers" || !def.IndentHeuristic || len(def.IgnoreRevsFiles) != 0 {
		t.Fatalf("unexpected DefaultBlameConfig(): %+v", def)
	}

	// Nil view returns defaults.
	gotNil, err := repo.TranslateBlameConfig(ctx, nil, config.PathContext{})
	if err != nil {
		t.Fatalf("TranslateBlameConfig(nil): %v", err)
	}
	if lines.AlgorithmName(gotNil.Algorithm) != "myers" || !gotNil.IndentHeuristic || len(gotNil.IgnoreRevsFiles) != 0 {
		t.Fatalf("TranslateBlameConfig(nil) = %+v", gotNil)
	}

	// Display-only blame.* presentation keys and diff.renames=false are ignored,
	// while diff.algorithm, diff.indentHeuristic, and blame.ignoreRevsFile (with
	// ~ expansion, :(optional) probing, and "" reset preservation) are translated.
	rawCfg := strings.Join([]string{
		"[blame]",
		"\tcoloring = repeatedLines",
		"\tdate = short",
		"\tblankBoundary = true",
		"\tshowRoot = true",
		"\tshowEmail = true",
		"\tmarkUnblamableLines = true",
		"\tmarkIgnoredLines = true",
		"\tignoreRevsFile = ~/.git-blame-ignore",
		"\tignoreRevsFile = :(optional)/absent/ignore",
		"\tignoreRevsFile = \"\"",
		"\tignoreRevsFile = :(optional)/existing/ignore",
		"\tignoreRevsFile = .git-blame-ignore-revs",
		"[color \"blame\"]",
		"\trepeatedLines = cyan",
		"\thighlightRecent = blue,1 month ago,red",
		"[diff]",
		"\talgorithm = histogram",
		"\tindentHeuristic = false",
		"\trenames = false",
	}, "\n") + "\n"

	view := mustParseConfigView(t, config.ScopeLocal, rawCfg)
	pctx := config.PathContext{
		Home: opt.Of("/home/alice"),
		PathExists: func(_ context.Context, path string) (bool, error) {
			return path == "/existing/ignore", nil
		},
	}

	cfg, err := repo.TranslateBlameConfig(ctx, view, pctx)
	if err != nil {
		t.Fatalf("TranslateBlameConfig failed: %v", err)
	}
	if lines.AlgorithmName(cfg.Algorithm) != "histogram" || cfg.IndentHeuristic {
		t.Fatalf("unexpected algorithm/heuristic: alg=%s indent=%v", lines.AlgorithmName(cfg.Algorithm), cfg.IndentHeuristic)
	}
	wantFiles := []string{
		"/home/alice/.git-blame-ignore",
		"",
		"/existing/ignore",
		".git-blame-ignore-revs",
	}
	if !slices.Equal(cfg.IgnoreRevsFiles, wantFiles) {
		t.Fatalf("IgnoreRevsFiles = %q, want %q", cfg.IgnoreRevsFiles, wantFiles)
	}

	applied := cfg.ApplyToOptions(blame.DefaultOptions())
	if lines.AlgorithmName(applied.Algorithm) != "histogram" || applied.IndentHeuristic || !applied.FollowRenames {
		t.Fatalf("ApplyToOptions = %+v (FollowRenames must stay true despite diff.renames=false)", applied)
	}

	// Explicit overrides beat configuration (even if overridden config key has invalid syntax).
	badDiffView := mustParseConfigView(t, config.ScopeLocal, "[diff]\n\talgorithm = bogus\n\tindentHeuristic = notabool\n")
	overridden, err := repo.TranslateBlameConfigWithOverrides(ctx, badDiffView, pctx, repo.BlameOverrides{
		Algorithm:       lines.Patience(),
		IndentHeuristic: opt.ToggleTrue,
	})
	if err != nil {
		t.Fatalf("TranslateBlameConfigWithOverrides failed: %v", err)
	}
	if lines.AlgorithmName(overridden.Algorithm) != "patience" || !overridden.IndentHeuristic {
		t.Fatalf("unexpected overridden config: %+v", overridden)
	}

	// Algorithm override works directly without a companion flag, and ToggleFalse overrides to false.
	algOnly, err := repo.TranslateBlameConfigWithOverrides(ctx, view, pctx, repo.BlameOverrides{
		Algorithm: lines.Minimal(),
	})
	if err != nil {
		t.Fatalf("TranslateBlameConfigWithOverrides(Algorithm only) failed: %v", err)
	}
	if lines.AlgorithmName(algOnly.Algorithm) != "minimal" || algOnly.IndentHeuristic {
		t.Fatalf("unexpected algOnly config: %+v", algOnly)
	}
	indentFalseView := mustParseConfigView(t, config.ScopeLocal, "[diff]\n\tindentHeuristic = true\n")
	indentOff, err := repo.TranslateBlameConfigWithOverrides(ctx, indentFalseView, pctx, repo.BlameOverrides{
		IndentHeuristic: opt.ToggleFalse,
	})
	if err != nil {
		t.Fatalf("TranslateBlameConfigWithOverrides(IndentHeuristic=false) failed: %v", err)
	}
	if indentOff.IndentHeuristic {
		t.Fatalf("expected IndentHeuristic=false override, got %+v", indentOff)
	}

	// Invalid overrides fail with blame.ErrInvalidOptions ahead of canceled context.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := repo.TranslateBlameConfigWithOverrides(canceledCtx, view, pctx, repo.BlameOverrides{
		Algorithm: lines.AlgorithmFunc(nil),
	}); !errors.Is(err, blame.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidOptions for typed-nil AlgorithmFunc override, got %v", err)
	}
	if _, err := repo.TranslateBlameConfigWithOverrides(canceledCtx, view, pctx, repo.BlameOverrides{
		IndentHeuristic: opt.Toggle(99),
	}); !errors.Is(err, blame.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidOptions for invalid Toggle override, got %v", err)
	}
	if _, err := repo.TranslateBlameConfig(canceledCtx, view, pctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// Invalid configuration values fail with config.ErrInvalidConfig.
	for _, badRaw := range []string{
		"[diff]\n\talgorithm\n",
		"[diff]\n\talgorithm = unknown-solver\n",
		"[diff]\n\tindentHeuristic = maybe\n",
		"[blame]\n\tignoreRevsFile\n",
	} {
		bv := mustParseConfigView(t, config.ScopeLocal, badRaw)
		if _, err := repo.TranslateBlameConfig(ctx, bv, pctx); !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("TranslateBlameConfig(%q): got %v, want config.ErrInvalidConfig", badRaw, err)
		}
	}

	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on nil ctx")
			}
		}()
		_, _ = repo.TranslateBlameConfig(nil, view, pctx) //nolint:staticcheck
	}()
}

type blameTestObjectStore struct {
	format   object.Format
	byID     map[object.ID]object.Object
	promised map[object.ID]bool
	failures map[object.ID]error
}

func (s *blameTestObjectStore) Format() object.Format { return s.format }

func (s *blameTestObjectStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return nil, err
	}
	if err, ok := s.failures[id]; ok {
		return nil, err
	}
	if s.promised[id] {
		return nil, &promisor.PromisedError{ID: id, Reason: "origin"}
	}
	obj, ok := s.byID[id]
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return object.BindReader(obj, s), nil
}

func TestResolveBlameIgnoreRevsFilesResetAndExplicitRevisions(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-blame-ignore-files",
		"REQ-blame-config",
		"REQ-blame-endings",
	)

	ctx := context.Background()

	// Nil adapter direct calls fail cleanly with blame.ErrInvalidOptions, while nil ctx panics.
	var nilFileReader repo.IgnoreFileReaderFunc
	if _, err := nilFileReader.ReadIgnoreFile(ctx, "x"); !errors.Is(err, blame.ErrInvalidOptions) {
		t.Fatalf("nil IgnoreFileReaderFunc.ReadIgnoreFile = %v, want ErrInvalidOptions", err)
	}
	var nilResolver repo.RevisionResolverFunc
	if _, err := nilResolver.ResolveRevision(ctx, "HEAD"); !errors.Is(err, blame.ErrInvalidOptions) {
		t.Fatalf("nil RevisionResolverFunc.ResolveRevision = %v, want ErrInvalidOptions", err)
	}
	nonNilFileReader := repo.IgnoreFileReaderFunc(func(_ context.Context, _ string) ([]byte, error) {
		return nil, nil
	})
	nonNilResolver := repo.RevisionResolverFunc(func(_ context.Context, _ string) (object.ID, error) {
		return object.ID{}, nil
	})
	for _, fn := range []func(){
		func() { _, _ = nilFileReader.ReadIgnoreFile(nil, "x") },                                      //nolint:staticcheck
		func() { _, _ = nonNilFileReader.ReadIgnoreFile(nil, "x") },                                   //nolint:staticcheck
		func() { _, _ = nilResolver.ResolveRevision(nil, "HEAD") },                                    //nolint:staticcheck
		func() { _, _ = nonNilResolver.ResolveRevision(nil, "HEAD") },                                 //nolint:staticcheck
		func() { _, _ = repo.ResolveBlameIgnoreRevs(nil, nil, object.SHA1, nil, nil, nil, nil, nil) }, //nolint:staticcheck
	} {
		func(call func()) {
			defer func() {
				if recover() == nil {
					t.Fatal("expected panic on nil context.Context")
				}
			}()
			call()
		}(fn)
	}

	emptyTree, err := object.NewTree(ctx, object.SHA1, nil)
	if err != nil {
		t.Fatal(err)
	}
	blobObj, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("payload\n"))
	if err != nil {
		t.Fatal(err)
	}
	mkCommit := func(sec int64, msg string, parents ...object.Commit) object.Commit {
		id := object.Identity{Name: "A", Email: "a@b", When: object.RecordedTime{Seconds: sec}}
		c, cErr := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree: emptyTree, Parents: parents, Author: id, Committer: id, Message: object.NewStringContent(msg),
		})
		if cErr != nil {
			t.Fatal(cErr)
		}
		return c
	}
	c1 := mkCommit(1000, "c1\n")
	c2 := mkCommit(2000, "c2\n", c1)
	c3 := mkCommit(3000, "c3\n", c2)
	c4 := mkCommit(4000, "c4\n", c3)

	tagIdent := object.Identity{Name: "T", Email: "t@b", When: object.RecordedTime{Seconds: 4100}}
	tagC3, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target: c3, Name: "v-c3", Tagger: opt.Of(tagIdent), Message: object.NewStringContent("tag c3\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	outerTagC3, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target: tagC3, Name: "v-c3-outer", Tagger: opt.Of(tagIdent), Message: object.NewStringContent("outer\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	tagTree, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target: emptyTree, Name: "v-tree", Tagger: opt.Of(tagIdent), Message: object.NewStringContent("tree tag\n"),
	})
	if err != nil {
		t.Fatal(err)
	}

	missingID, _ := object.ParseID(object.SHA1, strings.Repeat("9", object.SHA1HexSize))
	promisedID, _ := object.ParseID(object.SHA1, strings.Repeat("8", object.SHA1HexSize))

	store := &blameTestObjectStore{
		format: object.SHA1,
		byID: map[object.ID]object.Object{
			emptyTree.ID():  emptyTree,
			blobObj.ID():    blobObj,
			c1.ID():         c1,
			c2.ID():         c2,
			c3.ID():         c3,
			c4.ID():         c4,
			tagC3.ID():      tagC3,
			outerTagC3.ID(): outerTagC3,
			tagTree.ID():    tagTree,
		},
		promised: map[object.ID]bool{
			promisedID: true,
		},
		failures: make(map[object.ID]error),
	}

	fileMap := map[string]string{
		"cfg1": c1.ID().String() + "\n",
		"cfg2": c2.ID().String() + "\n" + emptyTree.ID().String() + "\n" + missingID.String() + "\n",
		"exp1": outerTagC3.ID().String() + "\n" + blobObj.ID().String() + "\n" + promisedID.String() + "\n",
		"bad":  "NOREV\n",
	}
	readErrSentinel := errors.New("read permission denied")
	fileReader := repo.IgnoreFileReaderFunc(func(_ context.Context, path string) ([]byte, error) {
		if path == "unreadable" {
			return nil, readErrSentinel
		}
		raw, ok := fileMap[path]
		if !ok {
			return nil, fmt.Errorf("missing ignore file %q", path)
		}
		return []byte(raw), nil
	})

	revMap := map[string]object.ID{
		"HEAD~1":     c4.ID(),
		"v-c3-outer": outerTagC3.ID(),
		"X^{tree}":   emptyTree.ID(),
		"v-tree":     tagTree.ID(),
		"missing":    missingID,
		"promised":   promisedID,
	}
	resolver := repo.RevisionResolverFunc(func(_ context.Context, spec string) (object.ID, error) {
		id, ok := revMap[spec]
		if !ok {
			return object.ID{}, fmt.Errorf("unknown revision %q", spec)
		}
		return id, nil
	})

	// 1. Configured then explicit order + deduplication + non-commit/missing skip in files + tag peeling.
	got1, err := repo.ResolveBlameIgnoreRevs(
		ctx, store, object.SHA1, fileReader, resolver,
		[]string{"cfg1", "cfg2"},
		[]string{"exp1"},
		[]string{"v-c3-outer", "HEAD~1"},
	)
	if err != nil {
		t.Fatalf("ResolveBlameIgnoreRevs failed: %v", err)
	}
	want1 := []object.ID{c1.ID(), c2.ID(), c3.ID(), c4.ID()}
	if !slices.Equal(got1, want1) {
		t.Fatalf("got %v, want %v", got1, want1)
	}

	// 2. Empty "" in configuredFiles clears earlier configured IDs ("cfg1");
	// empty "" in explicitFiles clears ALL earlier file-derived IDs ("cfg2") without clearing subsequent explicit files or explicitRevs!
	gotResetCfg, err := repo.ResolveBlameIgnoreRevs(
		ctx, store, object.SHA1, fileReader, resolver,
		[]string{"cfg1", "", "cfg2"},
		[]string{"exp1"},
		nil,
	)
	if err != nil {
		t.Fatalf("ResolveBlameIgnoreRevs(reset in config) failed: %v", err)
	}
	if !slices.Equal(gotResetCfg, []object.ID{c2.ID(), c3.ID()}) {
		t.Fatalf("gotResetCfg = %v, want [c2, c3]", gotResetCfg)
	}

	gotResetExp, err := repo.ResolveBlameIgnoreRevs(
		ctx, store, object.SHA1, fileReader, resolver,
		[]string{"cfg1", "cfg2"},
		[]string{"", "exp1"},
		[]string{"HEAD~1"},
	)
	if err != nil {
		t.Fatalf("ResolveBlameIgnoreRevs(reset in explicit) failed: %v", err)
	}
	if !slices.Equal(gotResetExp, []object.ID{c3.ID(), c4.ID()}) {
		t.Fatalf("gotResetExp = %v, want [c3, c4]", gotResetExp)
	}

	// 3. Empty/"" files succeed with untyped nil reader and untyped nil resolver (hex fallback),
	// whereas typed-nil *Func(nil) adapters fail upfront ahead of canceled context.
	gotHexOnly, err := repo.ResolveBlameIgnoreRevs(
		ctx, store, object.SHA1, nil, nil,
		[]string{""},
		nil,
		[]string{strings.ToUpper(outerTagC3.ID().String()), c1.ID().String()},
	)
	if err != nil {
		t.Fatalf("ResolveBlameIgnoreRevs(hex fallback) failed: %v", err)
	}
	if !slices.Equal(gotHexOnly, []object.ID{c3.ID(), c1.ID()}) {
		t.Fatalf("gotHexOnly = %v, want [c3, c1]", gotHexOnly)
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	var invOpt *blame.InvalidOptionsError
	if _, err := repo.ResolveBlameIgnoreRevs(canceledCtx, store, object.SHA1, nilFileReader, nil, nil, nil, nil); !errors.As(err, &invOpt) || invOpt.Option != "IgnoreFileReader" {
		t.Fatalf("expected InvalidOptionsError(IgnoreFileReader) for typed-nil IgnoreFileReaderFunc, got %v", err)
	}
	invOpt = nil
	if _, err := repo.ResolveBlameIgnoreRevs(canceledCtx, store, object.SHA1, nil, nilResolver, nil, nil, nil); !errors.As(err, &invOpt) || invOpt.Option != "RevisionResolver" {
		t.Fatalf("expected InvalidOptionsError(RevisionResolver) for typed-nil RevisionResolverFunc, got %v", err)
	}

	// 4. Error propagation: failed file read is NOT treated as empty; malformed hex in file fails; nil reader on non-empty path fails.
	if _, err := repo.ResolveBlameIgnoreRevs(ctx, store, object.SHA1, fileReader, resolver, []string{"unreadable"}, nil, nil); !errors.Is(err, readErrSentinel) {
		t.Fatalf("expected readErrSentinel, got %v", err)
	}
	if _, err := repo.ResolveBlameIgnoreRevs(ctx, store, object.SHA1, fileReader, resolver, nil, []string{"bad"}, nil); !errors.Is(err, blame.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidOptions on malformed hex in file, got %v", err)
	}
	if _, err := repo.ResolveBlameIgnoreRevs(ctx, store, object.SHA1, nil, resolver, []string{"cfg1"}, nil, nil); !errors.Is(err, blame.ErrInvalidOptions) {
		t.Fatalf("expected ErrInvalidOptions on nil IgnoreFileReader with non-empty file, got %v", err)
	}

	// 5. Explicit revisions (--ignore-rev) MUST fail on unknown, tree, tag-to-tree, missing, promised, empty, or malformed hex!
	for _, badRev := range []string{"", "NOREV", "X^{tree}", "v-tree", "missing", "promised"} {
		if _, err := repo.ResolveBlameIgnoreRevs(ctx, store, object.SHA1, fileReader, resolver, nil, nil, []string{badRev}); !errors.Is(err, blame.ErrInvalidOptions) {
			t.Fatalf("explicit rev %q with resolver: expected ErrInvalidOptions, got %v", badRev, err)
		}
	}
	for _, badHexRev := range []string{
		"",
		"NOREV",
		strings.Repeat("0", object.SHA1HexSize),
		emptyTree.ID().String(),
		missingID.String(),
		promisedID.String(),
	} {
		if _, err := repo.ResolveBlameIgnoreRevs(ctx, store, object.SHA1, nil, nil, nil, nil, []string{badHexRev}); !errors.Is(err, blame.ErrInvalidOptions) {
			t.Fatalf("explicit rev %q without resolver: expected ErrInvalidOptions, got %v", badHexRev, err)
		}
	}

	// Invalid format / nil store fail with ErrInvalidOptions.
	if _, err := repo.ResolveBlameIgnoreRevs(ctx, nil, object.SHA1, nil, nil, nil, nil, nil); !errors.Is(err, blame.ErrInvalidOptions) {
		t.Fatalf("expected nil store error, got %v", err)
	}
	if _, err := repo.ResolveBlameIgnoreRevs(ctx, store, object.SHA256, nil, nil, nil, nil, nil); !errors.Is(err, blame.ErrInvalidOptions) {
		t.Fatalf("expected format mismatch error, got %v", err)
	}

	// Property test: arbitrary configured + explicit file lists with "" resets and explicit revisions.
	pool := []object.ID{c1.ID(), c2.ID(), c3.ID(), c4.ID()}
	propFiles := map[string]string{
		"f0": pool[0].String() + "\n",
		"f1": pool[1].String() + "\n" + emptyTree.ID().String() + "\n",
		"f2": pool[2].String() + "\n",
		"f3": pool[3].String() + "\n",
	}
	propReader := repo.IgnoreFileReaderFunc(func(_ context.Context, p string) ([]byte, error) {
		return []byte(propFiles[p]), nil
	})

	rapid.Check(t, func(rt *rapid.T) {
		cfgList := rapid.SliceOfN(rapid.SampledFrom([]string{"", "f0", "f1", "f2"}), 0, 5).Draw(rt, "cfg")
		expList := rapid.SliceOfN(rapid.SampledFrom([]string{"", "f1", "f2", "f3"}), 0, 5).Draw(rt, "exp")
		revIdxs := rapid.SliceOfN(rapid.IntRange(0, len(pool)-1), 0, 3).Draw(rt, "revs")
		revs := make([]string, len(revIdxs))
		for i, idx := range revIdxs {
			revs[i] = pool[idx].String()
		}

		got, err := repo.ResolveBlameIgnoreRevs(ctx, store, object.SHA1, propReader, nil, cfgList, expList, revs)
		if err != nil {
			rt.Fatalf("ResolveBlameIgnoreRevs failed: %v", err)
		}

		// Reference state-machine model.
		var modelFileIDs []object.ID
		applyPath := func(p string) {
			if p == "" {
				modelFileIDs = nil
				return
			}
			switch p {
			case "f0":
				modelFileIDs = append(modelFileIDs, pool[0])
			case "f1":
				modelFileIDs = append(modelFileIDs, pool[1])
			case "f2":
				modelFileIDs = append(modelFileIDs, pool[2])
			case "f3":
				modelFileIDs = append(modelFileIDs, pool[3])
			}
		}
		for _, p := range cfgList {
			applyPath(p)
		}
		for _, p := range expList {
			applyPath(p)
		}
		var want []object.ID
		seen := make(map[object.ID]bool)
		for _, id := range modelFileIDs {
			if !seen[id] {
				seen[id] = true
				want = append(want, id)
			}
		}
		for _, idx := range revIdxs {
			id := pool[idx]
			if !seen[id] {
				seen[id] = true
				want = append(want, id)
			}
		}
		if !slices.Equal(got, want) {
			rt.Fatalf("got %v, want %v (cfg=%q exp=%q revs=%q)", got, want, cfgList, expList, revs)
		}
	})
}
