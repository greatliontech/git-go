package gitdir

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/replace"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reftable"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func realTempDir(t testing.TB) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks(TempDir): %v", err)
	}
	return real
}

func TestInitInputPrecedenceBranchConfigAndAliasValidation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-initialization-adapter",
		"REQ-repository-directory-explicit-options",
		"REQ-repository-directory-admission-inputs",
		"REQ-repository-directory-cancel-first",
		"REQ-repository-directory-termination",
		"REQ-repository-directory-create-input",
		"REQ-repository-directory-create-branch",
		"REQ-repository-directory-create-ref-alias",
		"REQ-repository-directory-create-config",
		"REQ-repository-directory-create-extra-files",
		"REQ-repository-creation-destination",
		"REQ-repository-create-capabilities",
		"REQ-repository-create-default-branch",
		"REQ-repository-cancel",
	)

	// Nil context panics as caller misuse.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on nil context")
			}
		}()
		//nolint:staticcheck // intentional nil-context contract test
		_, _ = Init(nil, t.TempDir(), DefaultInitOptions())
	}()

	ctx := context.Background()
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()

	// Invalid options take precedence over cancelled context (`REQ-repository-directory-create-input`).
	badPrecedence := DefaultInitOptions()
	badPrecedence.Bare = true
	badPrecedence.SeparateGitDir = filepath.Join(t.TempDir(), "sep.git")
	if _, err := Init(cancelledCtx, "/never-inspected", badPrecedence); !errors.Is(err, ErrInvalidRepositoryInput) {
		t.Fatalf("Init(Bare+SeparateGitDir, cancelled) = %v, want ErrInvalidRepositoryInput", err)
	}

	// Valid options + cancelled context fail before touching storage (`REQ-repository-directory-cancel-first`, `REQ-repository-cancel`).
	neverCreated := filepath.Join(realTempDir(t), "never-created")
	if _, err := Init(cancelledCtx, neverCreated, DefaultInitOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("Init(cancelled) = %v, want context.Canceled", err)
	}
	if _, sErr := os.Lstat(neverCreated); !errors.Is(sErr, os.ErrNotExist) {
		t.Fatalf("Init(cancelled) touched storage: %v", sErr)
	}

	// Unsupported non-zero Format / RefBackend.
	badFmt := DefaultInitOptions()
	badFmt.Format = object.Format(99)
	if _, err := Init(ctx, neverCreated, badFmt); !errors.Is(err, repository.ErrUnsupportedFormat) {
		t.Fatalf("Init(bad Format) = %v, want ErrUnsupportedFormat", err)
	}
	badBackend := DefaultInitOptions()
	badBackend.RefBackend = RefBackend(99)
	if _, err := Init(ctx, neverCreated, badBackend); !errors.Is(err, repository.ErrUnsupportedFormat) {
		t.Fatalf("Init(bad RefBackend) = %v, want ErrUnsupportedFormat", err)
	}

	// NUL RefStoragePayload, staging-escape Open.Index fields, unpaired origins/capabilities, or Open layout overrides (all checked ahead of ctx.Err()!).
	for name, mutate := range map[string]func(*InitOptions){
		"payload_nul": func(o *InitOptions) { o.RefStoragePayload = opt.Of("/tmp/bad\x00refs") },
		"payload_origin_without_payload": func(o *InitOptions) {
			o.RefStorageOrigin = urlpolicy.Origin{Key: "extensions.refStorage"}
		},
		"invalid_precompose_toggle": func(o *InitOptions) {
			o.Capabilities = FilesystemCapabilities{PrecomposeUnicode: opt.Toggle(99)}
		},
		"bad_hardlink_mode": func(o *InitOptions) {
			o.Adoption.HardLinkMode = HardLinkMode(42)
		},
		"adoption_source_nul": func(o *InitOptions) {
			o.Adoption.SourceDir = "/tmp/bad\x00src"
		},
		"resolve_commondir":    func(o *InitOptions) { o.Open.Resolve.CommonDir = opt.Of("/tmp/x") },
		"ref_backend_override": func(o *InitOptions) { o.Open.RefBackend = RefBackendFiles },
		"ref_backend_origin":   func(o *InitOptions) { o.Open.RefStorageOrigin = urlpolicy.Origin{Key: "GIT_REFERENCE_BACKEND"} },
		"open_index_dir":       func(o *InitOptions) { o.Open.Index.IndexDir = "/tmp/escape-index" },
		"open_index_tree":      func(o *InitOptions) { o.Open.Index.IndexTree = filetree.NewMem(filetree.MemOptions{}) },
		"objects_create_dirs":  func(o *InitOptions) { o.Open.Objects.CreateDirs = true },
		"objects_shared_dir":   func(o *InitOptions) { o.Open.Objects.SharedDir = "/tmp/x" },
		"refs_storage_root":    func(o *InitOptions) { o.Open.References.StorageRoot = "/tmp/x" },
		"child_no_populate": func(o *InitOptions) {
			o.ChildDestinations = []ChildDestination{{GitDirRel: "modules/sub"}}
		},
		"child_part_collision": func(o *InitOptions) {
			o.Populate = func(context.Context, StagedRepository) error { return nil }
			o.ChildDestinations = []ChildDestination{{GitDirRel: "objects/sub"}}
		},
		"child_dup_gitdir": func(o *InitOptions) {
			o.Populate = func(context.Context, StagedRepository) error { return nil }
			o.ChildDestinations = []ChildDestination{{GitDirRel: "modules/a"}, {GitDirRel: "modules/a/b"}}
		},
	} {
		opts := DefaultInitOptions()
		mutate(&opts)
		if _, err := Init(cancelledCtx, neverCreated, opts); !errors.Is(err, ErrInvalidRepositoryInput) {
			t.Fatalf("%s (cancelled): got %v, want ErrInvalidRepositoryInput ahead of context.Canceled", name, err)
		}
		if _, err := Init(ctx, neverCreated, opts); !errors.Is(err, ErrInvalidRepositoryInput) {
			t.Fatalf("%s: got %v, want ErrInvalidRepositoryInput", name, err)
		}
	}

	// Zero-value InitOptions{Bare: true} defaults ImplicitHead to "HEAD" in both Populate and returned Repository!
	zeroBareTarget := filepath.Join(t.TempDir(), "zero-bare.git")
	var stagedImplicitHead reference.Name
	zeroRepo, err := Init(ctx, zeroBareTarget, InitOptions{
		Bare: true,
		Populate: func(pCtx context.Context, staged StagedRepository) error {
			stagedImplicitHead = staged.Repository.ImplicitHead()
			sh, shErr := staged.Repository.ResolveImplicitHead(pCtx, "populate")
			if shErr != nil || !sh.IsSymbolic() || sh.Target().String() != "refs/heads/master" {
				return fmt.Errorf("staged ResolveImplicitHead = (%v, %v)", sh, shErr)
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Init(InitOptions{Bare: true}): %v", err)
	}
	if stagedImplicitHead.String() != "HEAD" || zeroRepo.ImplicitHead().String() != "HEAD" {
		t.Fatalf("ImplicitHead staged=%q returned=%q, want HEAD", stagedImplicitHead, zeroRepo.ImplicitHead())
	}
	resolvedZeroHead, err := zeroRepo.ResolveImplicitHead(ctx, "test")
	if err != nil || !resolvedZeroHead.IsSymbolic() || resolvedZeroHead.Target().String() != "refs/heads/master" {
		t.Fatalf("zeroRepo.ResolveImplicitHead = (%+v, %v), want ref: refs/heads/master", resolvedZeroHead, err)
	}
	_ = Close(zeroRepo)

	// InitialBranch validation before creating any directory (`REQ-repository-directory-create-branch`).
	for _, badBranch := range []reference.Name{
		reference.MustNewName("refs/tags/v1"),
		reference.MustNewName("HEAD"),
	} {
		opts := DefaultInitOptions()
		opts.InitialBranch = badBranch
		if _, err := Init(ctx, neverCreated, opts); !errors.Is(err, reference.ErrInvalidName) {
			t.Fatalf("Init(InitialBranch=%q) = %v, want reference.ErrInvalidName", badBranch, err)
		}
		if _, sErr := os.Lstat(neverCreated); !errors.Is(sErr, os.ErrNotExist) {
			t.Fatalf("Init(InitialBranch=%q) touched target directory: %v", badBranch, sErr)
		}
	}

	// Custom reference validator rejects InitialBranch before creating any directory!
	customValOpts := DefaultInitOptions()
	customValOpts.InitialBranch = reference.MustNewName("refs/heads/forbidden")
	customValOpts.Open.References.Files.Validator = reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if req.OriginalName.String() == "refs/heads/forbidden" {
			return &reference.InvalidNameError{Name: req.OriginalName.String(), Reason: "policy rejected branch"}
		}
		return nil
	})
	if _, err := Init(ctx, neverCreated, customValOpts); !errors.Is(err, reference.ErrInvalidName) {
		t.Fatalf("Init(validator-rejected InitialBranch) = %v, want reference.ErrInvalidName", err)
	}
	if _, sErr := os.Lstat(neverCreated); !errors.Is(sErr, os.ErrNotExist) {
		t.Fatalf("Init(validator-rejected InitialBranch) created target directory: %v", sErr)
	}

	// ExtraFiles collisions & unsafe paths rejected before touching storage.
	for _, badExtra := range [][]ExtraFile{
		{{Path: ""}},
		{{Path: "/abs/file"}},
		{{Path: "../escape"}},
		{{Path: "hooks\\bad"}},
		{{Path: "HEAD", Data: []byte("x")}},
		{{Path: "config", Data: []byte("x")}},
		{{Path: "objects/info/packs", Data: []byte("x")}},
		{{Path: "refs/heads/main", Data: []byte("x")}},
		{{Path: "reftable/tables.list", Data: []byte("x")}},
		{{Path: "info/refs", Data: []byte("x")}},
		{{Path: "MERGE_HEAD", Data: []byte("x")}},
		{{Path: "sharedindex.1234", Data: []byte("x")}},
		{{Path: "hooks/pre-commit"}, {Path: "hooks/pre-commit"}},
		{{Path: "hooks/sub"}, {Path: "hooks/sub/nested"}},
	} {
		opts := DefaultInitOptions()
		opts.ExtraFiles = badExtra
		if _, err := Init(ctx, neverCreated, opts); !errors.Is(err, ErrInvalidRepositoryInput) {
			t.Fatalf("Init(ExtraFiles=%+v) = %v, want ErrInvalidRepositoryInput", badExtra, err)
		}
	}

	// InitialConfig contradictions, unknown extensions, and unsupported versions rejected before touching storage.
	for name, cfgEntry := range map[string]struct {
		entries []config.Entry
		wantErr error
	}{
		"invalid_nul_value": {
			entries: []config.Entry{{Key: config.MustNewKey("user", "", "name"), Value: "bad\x00val"}},
			wantErr: config.ErrInvalidConfig,
		},
		"contradict_bare": {
			entries: []config.Entry{{Key: config.MustNewKey("core", "", "bare"), Value: "true"}},
			wantErr: ErrInvalidRepositoryInput,
		},
		"contradict_worktree": {
			entries: []config.Entry{{Key: config.MustNewKey("core", "", "worktree"), Value: "/somewhere/else"}},
			wantErr: ErrInvalidRepositoryInput,
		},
		"contradict_objectformat": {
			entries: []config.Entry{{Key: config.MustNewKey("extensions", "", "objectformat"), Value: "sha256"}},
			wantErr: ErrInvalidRepositoryInput,
		},
		"contradict_refstorage": {
			entries: []config.Entry{{Key: config.MustNewKey("extensions", "", "refstorage"), Value: "reftable"}},
			wantErr: ErrInvalidRepositoryInput,
		},
		"unsupported_version": {
			entries: []config.Entry{{Key: config.MustNewKey("core", "", "repositoryformatversion"), Value: "2"}},
			wantErr: repository.ErrUnsupportedFormat,
		},
		"unknown_v1_extension": {
			entries: []config.Entry{{Key: config.MustNewKey("extensions", "", "futureunknown"), Value: "true"}},
			wantErr: ErrUnknownExtension,
		},
		"compat_without_mapping_table": {
			entries: []config.Entry{{Key: config.MustNewKey("extensions", "", "compatobjectformat"), Value: "sha256"}},
			wantErr: repository.ErrUnsupportedFormat,
		},
	} {
		opts := DefaultInitOptions()
		opts.InitialConfig = cfgEntry.entries
		if _, err := Init(ctx, neverCreated, opts); !errors.Is(err, cfgEntry.wantErr) {
			t.Fatalf("%s: got %v, want %v", name, err, cfgEntry.wantErr)
		}
	}

	// `files://` and `files://.` alias CommonDir and MUST be rejected before writing (`REQ-repository-directory-create-ref-alias`),
	// whereas `reftable://.` does NOT collide with the files layout and succeeds!
	for _, aliasPayload := range []string{"", ".", "./", "../" + filepath.Base(neverCreated), neverCreated} {
		opts := DefaultInitOptions()
		opts.Bare = true
		opts.RefBackend = RefBackendFiles
		opts.RefStoragePayload = opt.Of(aliasPayload)
		if _, err := Init(ctx, neverCreated, opts); !errors.Is(err, ErrInvalidRepositoryInput) {
			t.Fatalf("Init(files://%s) = %v, want ErrInvalidRepositoryInput", aliasPayload, err)
		}
		if _, sErr := os.Lstat(neverCreated); !errors.Is(sErr, os.ErrNotExist) {
			t.Fatalf("Init(files://%s) touched storage: %v", aliasPayload, sErr)
		}
	}

	reftableDotDir := filepath.Join(t.TempDir(), "reftable-dot.git")
	reftableDotOpts := DefaultInitOptions()
	reftableDotOpts.Bare = true
	reftableDotOpts.RefBackend = RefBackendReftable
	reftableDotOpts.RefStoragePayload = opt.Of(".")
	rtRepo, err := Init(ctx, reftableDotDir, reftableDotOpts)
	if err != nil {
		t.Fatalf("Init(reftable://.) failed: %v", err)
	}
	_ = Close(rtRepo)
}

func TestInitDestinationOccupancyAndExternalPayloadAdmission(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-create-ref-payload",
		"REQ-repository-directory-create-ref-stubs",
		"REQ-repository-directory-ref-head-stub",
		"REQ-repository-directory-create-publish",
		"REQ-repository-create-exists",
		"REQ-repository-creation-destination",
	)

	ctx := context.Background()
	root := realTempDir(t)

	// 1. Existing bare repository & existing non-bare repository -> ErrRepositoryExists.
	existingBare := filepath.Join(root, "existing-bare.git")
	rBare, err := Init(ctx, existingBare, InitOptions{Bare: true})
	if err != nil {
		t.Fatal(err)
	}
	_ = Close(rBare)
	if _, err := Init(ctx, existingBare, InitOptions{Bare: true}); !errors.Is(err, repository.ErrRepositoryExists) {
		t.Fatalf("Init(existing bare) = %v, want ErrRepositoryExists", err)
	}

	existingWT := filepath.Join(root, "existing-wt")
	rWT, err := Init(ctx, existingWT, DefaultInitOptions())
	if err != nil {
		t.Fatal(err)
	}
	_ = Close(rWT)
	if _, err := Init(ctx, existingWT, DefaultInitOptions()); !errors.Is(err, repository.ErrRepositoryExists) {
		t.Fatalf("Init(existing worktree) = %v, want ErrRepositoryExists", err)
	}

	// 2. Non-empty non-repository directory, regular file, and symlink -> ErrLocationOccupied.
	nonEmptyDir := filepath.Join(root, "non-empty")
	if err := os.MkdirAll(nonEmptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	keepMarker := filepath.Join(nonEmptyDir, "README.txt")
	if err := os.WriteFile(keepMarker, []byte("keep me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Init(ctx, nonEmptyDir, DefaultInitOptions()); !errors.Is(err, ErrLocationOccupied) {
		t.Fatalf("Init(non-empty dir) = %v, want ErrLocationOccupied", err)
	}
	if raw, rErr := os.ReadFile(keepMarker); rErr != nil || string(raw) != "keep me\n" {
		t.Fatalf("keepMarker altered: (%q, %v)", raw, rErr)
	}

	regFile := filepath.Join(root, "plain-file")
	if err := os.WriteFile(regFile, []byte("file"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Init(ctx, regFile, DefaultInitOptions()); !errors.Is(err, ErrLocationOccupied) {
		t.Fatalf("Init(regular file) = %v, want ErrLocationOccupied", err)
	}

	symTarget := filepath.Join(root, "sym-dir")
	if err := os.MkdirAll(symTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	symLink := filepath.Join(root, "sym-link")
	if err := os.Symlink(symTarget, symLink); err != nil {
		t.Fatal(err)
	}
	if _, err := Init(ctx, symLink, DefaultInitOptions()); !errors.Is(err, ErrLocationOccupied) {
		t.Fatalf("Init(symlink target) = %v, want ErrLocationOccupied", err)
	}

	// 3. Pre-existing EMPTY target directory succeeds (`t.TempDir()` pattern).
	emptyTarget := filepath.Join(root, "preexisting-empty")
	if err := os.MkdirAll(emptyTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	emptyRepo, err := Init(ctx, emptyTarget, DefaultInitOptions())
	if err != nil {
		t.Fatalf("Init(preexisting empty dir): %v", err)
	}
	_ = Close(emptyRepo)

	// 4. External RefStoragePayload admission (`URLPolicy` + `TreeSupplier` + stub layout).
	extRepoDir := filepath.Join(root, "ext-repo.git")
	extPayloadDir := filepath.Join(root, "ext-payload-refs")

	optsNoPolicy := DefaultInitOptions()
	optsNoPolicy.Bare = true
	optsNoPolicy.RefBackend = RefBackendFiles
	optsNoPolicy.RefStoragePayload = opt.Of(extPayloadDir)
	if _, err := Init(ctx, extRepoDir, optsNoPolicy); !errors.Is(err, urlpolicy.ErrURLRefused) {
		t.Fatalf("Init(external payload without URLPolicy) = %v, want urlpolicy.ErrURLRefused", err)
	}

	optsNoSupplier := optsNoPolicy
	optsNoSupplier.Open.URLPolicy = urlpolicy.AllowAll()
	if _, err := Init(ctx, extRepoDir, optsNoSupplier); !errors.Is(err, filetree.ErrOutsideRoot) {
		t.Fatalf("Init(external payload without TreeSupplier) = %v, want filetree.ErrOutsideRoot", err)
	}

	optsDeniedBoundary := optsNoSupplier
	optsDeniedBoundary.Open.TreeSupplier = TreeSupplierFunc(func(_ context.Context, path string) (filetree.Tree, error) {
		return nil, &filetree.OutsideRootError{Path: path, Reason: "outside root"}
	})
	if _, err := Init(ctx, extRepoDir, optsDeniedBoundary); !errors.Is(err, filetree.ErrOutsideRoot) {
		t.Fatalf("Init(external payload outside boundary) = %v, want filetree.ErrOutsideRoot", err)
	}

	// Admitted external payload (`files://<extPayloadDir>` and `reftable://<extRtPayloadDir>`).
	for _, backend := range []RefBackend{RefBackendFiles, RefBackendReftable} {
		repoPath := filepath.Join(root, "admitted-ext-"+backend.String()+".git")
		payloadPath := filepath.Join(root, "payload-"+backend.String())
		optsExt := DefaultInitOptions()
		optsExt.Bare = true
		optsExt.RefBackend = backend
		optsExt.RefStoragePayload = opt.Of(payloadPath)
		optsExt.InitialBranch = reference.MustNewName("refs/heads/trunk")
		optsExt.Open.URLPolicy = urlpolicy.AllowAll()
		optsExt.Open.TreeSupplier = OSTreeSupplier(fsio.SharedPerm{})

		extRepo, err := Init(ctx, repoPath, optsExt)
		if err != nil {
			t.Fatalf("Init(external %s): %v", backend, err)
		}
		headVal, err := extRepo.References().Lookup(ctx, reference.MustNewName("HEAD"))
		if err != nil || !headVal.IsSymbolic() || headVal.Target().String() != "refs/heads/trunk" {
			t.Fatalf("extRepo HEAD = (%v, %v)", headVal, err)
		}
		_ = Close(extRepo)

		// Verify `<gitDir>/HEAD` is dummy stub and `<gitDir>/refs/heads` is alternate refs storage stub!
		headRaw, err := os.ReadFile(filepath.Join(repoPath, "HEAD"))
		if err != nil || string(headRaw) != DummyRecognitionHead {
			t.Fatalf("gitDir/HEAD = (%q, %v), want %q", headRaw, err, DummyRecognitionHead)
		}
		stubRaw, err := os.ReadFile(filepath.Join(repoPath, "refs", "heads"))
		if err != nil || string(stubRaw) != alternateStubRefsHeads {
			t.Fatalf("gitDir/refs/heads = (%q, %v), want %q", stubRaw, err, alternateStubRefsHeads)
		}
	}
}

func TestInitMatrixConfigCapabilitiesInitialRefsAndAlternates(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-create-directories",
		"REQ-repository-directory-create-config",
		"REQ-repository-directory-create-bare",
		"REQ-repository-directory-create-filemode",
		"REQ-repository-directory-create-symlinks",
		"REQ-repository-directory-create-ignorecase",
		"REQ-repository-directory-create-precompose",
		"REQ-repository-directory-create-log-setting",
		"REQ-repository-directory-create-head",
		"REQ-repository-directory-create-table",
		"REQ-repository-directory-create-dummies",
		"REQ-repository-directory-create-extra-files",
		"REQ-repository-directory-create-alternates",
		"REQ-repository-directory-create-durable",
		"REQ-repository-directory-create-live",
		"REQ-repository-directory-create-outcomes",
		"REQ-repository-creation-private",
		"REQ-repository-creation-publish",
		"REQ-repository-creation-release",
		"REQ-repository-create-initialization",
		"REQ-repository-create-default-branch",
		"REQ-repository-create-initial-refs",
		"REQ-repository-create-state",
		"REQ-repository-create-guarantee",
		"REQ-repository-create-order",
		"REQ-repository-create-failed",
		"REQ-repository-create-parts",
		"REQ-repository-create-outcomes",
		"REQ-repository-create-dependency-errors",
		"REQ-repository-live-create",
		"REQ-repository-alternate-targets",
	)

	ctx := context.Background()

	type layoutMode struct {
		name     string
		bare     bool
		separate bool
	}
	modes := []layoutMode{
		{name: "bare", bare: true},
		{name: "inplace", bare: false},
		{name: "separate", bare: false, separate: true},
	}

	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		for _, backend := range []RefBackend{RefBackendFiles, RefBackendReftable} {
			for _, mode := range modes {
				t.Run(fmt.Sprintf("%s_%s_%s", format, backend, mode.name), func(t *testing.T) {
					t.Parallel()
					root := t.TempDir()

					// Create an alternate object store holding a commit so `InitialRefs` proves `REQ-repository-alternate-targets`!
					altRepoDir := filepath.Join(root, "alt.git")
					altRepo, err := Init(ctx, altRepoDir, InitOptions{Bare: true, Format: format})
					if err != nil {
						t.Fatal(err)
					}
					blob, _ := object.NewBlob(ctx, format, object.NewStringContent("hello init\n"))
					entry, _ := object.NewEntry("hello.txt", object.ModeRegular, blob)
					tree, _ := object.NewTree(ctx, format, []object.Entry{entry})
					ident := object.Identity{Name: "Init", Email: "init@example.com", When: object.RecordedTime{Seconds: 1700060000}}
					altCommit, _ := object.NewCommit(ctx, format, object.CommitSpec{
						Tree: tree, Author: ident, Committer: ident, Message: object.NewStringContent("alt commit\n"),
					})
					for _, o := range []object.Object{blob, tree, altCommit} {
						if err := altRepo.Objects().Persist(ctx, o); err != nil {
							t.Fatal(err)
						}
					}
					_ = Close(altRepo)

					targetDir := filepath.Join(root, "target")
					var sepGitDir string
					finalGitDir := targetDir
					if !mode.bare {
						if mode.separate {
							sepGitDir = filepath.Join(root, "sep.git")
							finalGitDir = sepGitDir
						} else {
							finalGitDir = filepath.Join(targetDir, ".git")
						}
					}
					relAlt, err := filepath.Rel(filepath.Join(finalGitDir, "objects"), filepath.Join(altRepoDir, "objects"))
					if err != nil {
						t.Fatal(err)
					}

					opts := InitOptions{
						Bare:                mode.bare,
						SeparateGitDir:      sepGitDir,
						Format:              format,
						RefBackend:          backend,
						SubmodulePathConfig: format == object.SHA256 && mode.bare,
						InitialBranch:       reference.Name{}, // exercise zero -> "refs/heads/master" default!
						Capabilities: FilesystemCapabilities{
							ExecutableReliable: false,
							SymlinksSupported:  false,
							CaseInsensitive:    true,
							PrecomposeUnicode:  opt.ToggleTrue,
						},
						InitialConfig: []config.Entry{
							{Key: config.MustNewKey("remote", "origin", "url"), Value: "https://example.invalid/repo.git"},
						},
						Alternates: []string{relAlt},
						InitialRefs: []reference.Update{
							{
								Name: reference.MustNewName("refs/tags/from-alt"),
								Old:  reference.ExpectNoRef(),
								New:  reference.SetDirect(altCommit.ID()),
							},
						},
						ExtraFiles: []ExtraFile{
							{Path: "hooks/pre-commit", Data: []byte("#!/bin/sh\nexit 0\n"), Mode: 0o755},
							{Path: "info/exclude", Data: []byte("*.o\n"), Mode: 0o644},
							{Path: "description", Data: []byte("custom description\n"), Mode: 0o644},
						},
						Open: DefaultOpenOptions(),
					}

					repo, err := Init(ctx, targetDir, opts)
					if err != nil {
						t.Fatalf("Init: %v", err)
					}
					defer func() { _ = Close(repo) }()

					if repo.Format() != format {
						t.Fatalf("repo.Format() = %v, want %v", repo.Format(), format)
					}
					if repo.ImplicitHead().String() != "HEAD" {
						t.Fatalf("ImplicitHead = %q, want HEAD", repo.ImplicitHead())
					}

					layout, ok := LayoutOf(repo)
					if !ok {
						t.Fatal("LayoutOf returned false")
					}
					if layout.Bare != mode.bare {
						t.Fatalf("layout.Bare = %v, want %v", layout.Bare, mode.bare)
					}
					if !mode.bare && layout.WorktreeRoot != fsio.CanonicalizeBestEffort(targetDir) {
						t.Fatalf("layout.WorktreeRoot = %q, want %q", layout.WorktreeRoot, fsio.CanonicalizeBestEffort(targetDir))
					}
					if mode.separate {
						gitFileRaw, rErr := os.ReadFile(filepath.Join(targetDir, ".git"))
						if rErr != nil || string(gitFileRaw) != "gitdir: "+fsio.CanonicalizeBestEffort(sepGitDir)+"\n" {
							t.Fatalf(".git link file = (%q, %v)", gitFileRaw, rErr)
						}
					}

					// Symbolic HEAD points to default "refs/heads/master", and unborn branch does NOT exist yet (`REQ-repository-directory-create-head`).
					headVal, err := repo.References().Lookup(ctx, reference.MustNewName("HEAD"))
					if err != nil || !headVal.IsSymbolic() || headVal.Target().String() != "refs/heads/master" {
						t.Fatalf("HEAD = (%v, %v)", headVal, err)
					}
					if _, err := repo.References().Lookup(ctx, reference.MustNewName("refs/heads/master")); !errors.Is(err, reference.ErrNotExist) {
						t.Fatalf("unborn refs/heads/master Lookup = %v, want ErrNotExist", err)
					}

					// InitialRefs tag targeting alternate commit succeeded!
					tagVal, err := repo.References().Lookup(ctx, reference.MustNewName("refs/tags/from-alt"))
					if err != nil || tagVal.TargetID() != altCommit.ID() {
						t.Fatalf("refs/tags/from-alt = (%v, %v), want %s", tagVal, err, altCommit.ID())
					}

					// Verify config entries (`REQ-repository-directory-create-config` .. `-log-setting`).
					cfgRaw, err := os.ReadFile(filepath.Join(finalGitDir, "config"))
					if err != nil {
						t.Fatal(err)
					}
					cfgSrc, err := config.Parse(cfgRaw, config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: "config"})
					if err != nil {
						t.Fatalf("config.Parse generated config: %v", err)
					}
					cfgView, err := config.NewView(cfgSrc)
					if err != nil {
						t.Fatal(err)
					}
					lookupStr := func(sec, sub, name string) (string, bool) {
						e, ok, _, lErr := config.LookupEffective(cfgView, config.MustNewKey(sec, sub, name), config.ValueSelector{})
						if lErr != nil {
							t.Fatalf("LookupEffective(%s.%s): %v", sec, name, lErr)
						}
						return e.Value, ok
					}
					wantVer := "0"
					if format != object.SHA1 || backend != RefBackendFiles || opts.SubmodulePathConfig {
						wantVer = "1"
					}
					if v, ok := lookupStr("core", "", "repositoryformatversion"); !ok || v != wantVer {
						t.Fatalf("core.repositoryformatversion = (%q, %v), want %q", v, ok, wantVer)
					}
					if v, ok := lookupStr("core", "", "filemode"); !ok || v != "false" {
						t.Fatalf("core.filemode = (%q, %v), want false", v, ok)
					}
					if v, ok := lookupStr("core", "", "symlinks"); !ok || v != "false" {
						t.Fatalf("core.symlinks = (%q, %v), want false", v, ok)
					}
					if v, ok := lookupStr("core", "", "ignorecase"); !ok || v != "true" {
						t.Fatalf("core.ignorecase = (%q, %v), want true", v, ok)
					}
					if v, ok := lookupStr("core", "", "precomposeunicode"); !ok || v != "true" {
						t.Fatalf("core.precomposeunicode = (%q, %v), want true", v, ok)
					}
					if _, ok := lookupStr("core", "", "logallrefupdates"); ok {
						t.Fatal("core.logallrefupdates must not be written unless requested in InitialConfig")
					}
					if v, ok := lookupStr("remote", "origin", "url"); !ok || v != "https://example.invalid/repo.git" {
						t.Fatalf("remote.origin.url = (%q, %v)", v, ok)
					}
					_, hasWTKey := lookupStr("core", "", "worktree")
					if hasWTKey != mode.separate {
						t.Fatalf("has core.worktree = %v, want %v", hasWTKey, mode.separate)
					}

					// Verify ExtraFiles bytes and executable permissions.
					hookFI, err := os.Lstat(filepath.Join(finalGitDir, "hooks", "pre-commit"))
					if err != nil {
						t.Fatalf("Lstat hook: %v", err)
					}
					if runtime.GOOS != "windows" && hookFI.Mode().Perm()&0o111 == 0 {
						t.Fatalf("expected executable hook mode, got %v", hookFI.Mode())
					}
					descRaw, err := os.ReadFile(filepath.Join(finalGitDir, "description"))
					if err != nil || string(descRaw) != "custom description\n" {
						t.Fatalf("description = (%q, %v)", descRaw, err)
					}

					// Live write & reopen check via both Discover+Layout.Open and exact Open (`REQ-repository-live-create`).
					liveBlob, _ := object.NewBlob(ctx, format, object.NewStringContent("live-write\n"))
					if err := repo.Objects().Persist(ctx, liveBlob); err != nil {
						t.Fatalf("Persist on returned repo: %v", err)
					}
					dLayout, err := Discover(ctx, targetDir, DefaultDiscoverOptions())
					if err != nil {
						t.Fatalf("Discover(%s): %v", targetDir, err)
					}
					reopened, err := dLayout.Open(ctx, DefaultOpenOptions())
					if err != nil {
						t.Fatalf("dLayout.Open(%s): %v", targetDir, err)
					}
					if ok, err := reopened.Objects().Has(ctx, liveBlob.ID()); err != nil || !ok {
						t.Fatalf("reopened Has(liveBlob) = (%v, %v)", ok, err)
					}
					_ = Close(reopened)

					exactOpened, err := Open(ctx, finalGitDir, DefaultOpenOptions())
					if err != nil {
						t.Fatalf("exact Open(%s): %v", finalGitDir, err)
					}
					_ = Close(exactOpened)
				})
			}
		}
	}

	// Verify pure reftable Init without InitialRefs writes a single initial table at UpdateIndex == 1 (`REQ-repository-directory-create-table`).
	rtPureDir := filepath.Join(t.TempDir(), "pure-reftable.git")
	rtPureOpts := DefaultInitOptions()
	rtPureOpts.Bare = true
	rtPureOpts.RefBackend = RefBackendReftable
	rtPureOpts.InitialBranch = reference.MustNewName("refs/heads/main")
	rtPureRepo, err := Init(ctx, rtPureDir, rtPureOpts)
	if err != nil {
		t.Fatalf("Init(pure reftable): %v", err)
	}
	_ = Close(rtPureRepo)

	listRaw, err := os.ReadFile(filepath.Join(rtPureDir, "reftable", "tables.list"))
	if err != nil {
		t.Fatal(err)
	}
	tables := strings.Split(strings.TrimSpace(string(listRaw)), "\n")
	if len(tables) != 1 {
		t.Fatalf("expected 1 initial reftable, got %v", tables)
	}
	tblBytes, err := os.ReadFile(filepath.Join(rtPureDir, "reftable", tables[0]))
	if err != nil {
		t.Fatal(err)
	}
	tr, err := reftable.OpenTable(bytes.NewReader(tblBytes), int64(len(tblBytes)), object.SHA1)
	if err != nil {
		t.Fatalf("reftable.OpenTable: %v", err)
	}
	if tr.Meta().MinUpdateIndex != 1 || tr.Meta().MaxUpdateIndex != 1 {
		t.Fatalf("initial reftable UpdateIndex = [%d, %d], want [1, 1]", tr.Meta().MinUpdateIndex, tr.Meta().MaxUpdateIndex)
	}
	headStubRaw, err := os.ReadFile(filepath.Join(rtPureDir, "HEAD"))
	if err != nil || string(headStubRaw) != DummyRecognitionHead {
		t.Fatalf("reftable HEAD stub = (%q, %v)", headStubRaw, err)
	}
	refsHeadsStub, err := os.ReadFile(filepath.Join(rtPureDir, "refs", "heads"))
	if err != nil || string(refsHeadsStub) != reftableStubRefsHeads {
		t.Fatalf("reftable refs/heads stub = (%q, %v)", refsHeadsStub, err)
	}

	// InitialRefs failure cases (`ErrUnheldTarget` and `ErrPublicationDenied`) leave target absent!
	missingObjTarget := filepath.Join(t.TempDir(), "unheld-target.git")
	missingID, err := object.ParseID(object.SHA1, strings.Repeat("a", 40))
	if err != nil {
		t.Fatal(err)
	}
	unheldOpts := DefaultInitOptions()
	unheldOpts.Bare = true
	unheldOpts.InitialRefs = []reference.Update{
		{
			Name: reference.MustNewName("refs/heads/master"),
			New:  reference.SetDirect(missingID),
		},
	}
	if _, err := Init(ctx, missingObjTarget, unheldOpts); !errors.Is(err, repository.ErrUnheldTarget) {
		t.Fatalf("Init(missing InitialRefs target) = %v, want ErrUnheldTarget", err)
	}
	if _, sErr := os.Lstat(missingObjTarget); !errors.Is(sErr, os.ErrNotExist) {
		t.Fatalf("missingObjTarget left residue: %v", sErr)
	}

	deniedTarget := filepath.Join(t.TempDir(), "denied-target.git")
	deniedOpts := DefaultInitOptions()
	deniedOpts.Bare = true
	deniedOpts.InitialRefs = []reference.Update{
		{
			Name: reference.MustNewName("refs/heads/vetoed"),
			New:  reference.SetSymbolic(reference.MustNewName("refs/heads/master")),
		},
	}
	deniedOpts.Open.Repository.ReferenceValidator = reference.ValidatorFunc(func(_ context.Context, req reference.ValidationRequest) error {
		if req.OriginalName.String() == "refs/heads/vetoed" {
			return errors.New("publication vetoed")
		}
		return nil
	})
	if _, err := Init(ctx, deniedTarget, deniedOpts); !errors.Is(err, repository.ErrPublicationDenied) {
		t.Fatalf("Init(denied InitialRefs) = %v, want ErrPublicationDenied", err)
	}
	if _, sErr := os.Lstat(deniedTarget); !errors.Is(sErr, os.ErrNotExist) {
		t.Fatalf("deniedTarget left residue: %v", sErr)
	}
}

func TestInitPopulateStagingIsolationChildDestinationsAndRollback(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-create-stage",
		"REQ-repository-directory-create-stage-head",
		"REQ-repository-directory-create-cleanup",
		"REQ-repository-directory-populate-paths",
		"REQ-repository-directory-populate-private-head",
		"REQ-repository-directory-populate-ownership",
		"REQ-repository-directory-populate-observers",
		"REQ-repository-directory-populate-publication",
		"REQ-repository-directory-populate-crash",
		"REQ-repository-populate-open",
		"REQ-repository-populate-guarantee",
		"REQ-repository-populate-failure",
	)

	ctx := context.Background()

	// 1. Successful Populate across both Files and Reftable with SeparateGitDir + ChildDestinations:
	for _, backend := range []RefBackend{RefBackendFiles, RefBackendReftable} {
		t.Run("populate_success_"+backend.String(), func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			wtDir := filepath.Join(root, "worktree")
			sepGitDir := filepath.Join(root, "separate.git")
			childWTDir := filepath.Join(wtDir, "sub")

			var popCommitID object.ID
			opts := DefaultInitOptions()
			opts.SeparateGitDir = sepGitDir
			opts.RefBackend = backend
			opts.ChildDestinations = []ChildDestination{
				{GitDirRel: "modules/sub", WorktreeDir: childWTDir},
			}
			opts.Populate = func(pCtx context.Context, staged StagedRepository) error {
				// Staged Git directory MUST NOT be recognizable during Populate (`REQ-repository-directory-create-stage-head`, `REQ-repository-directory-populate-private-head`).
				rec, rErr := IsRecognizedGitDir(staged.StagedGitDir, "", "")
				if rErr != nil {
					return fmt.Errorf("IsRecognizedGitDir(staged): %w", rErr)
				}
				if rec {
					return errors.New("stagedGitDir became recognizable before Populate finished")
				}

				// Concurrent observers at final destinations see no repository (`REQ-repository-directory-populate-observers`).
				if _, oErr := Open(pCtx, wtDir, DefaultOpenOptions()); !errors.Is(oErr, repository.ErrNoRepository) {
					return fmt.Errorf("Open(wtDir) during Populate = %v, want ErrNoRepository", oErr)
				}
				if _, oErr := Open(pCtx, sepGitDir, DefaultOpenOptions()); !errors.Is(oErr, repository.ErrNoRepository) {
					return fmt.Errorf("Open(sepGitDir) during Populate = %v, want ErrNoRepository", oErr)
				}

				// Staged repository is open & usable (`REQ-repository-populate-open`):
				// persist commit, update HEAD + branch, write worktree file, and initialize child submodule in staged `modules/sub`.
				blob, _ := object.NewBlob(pCtx, object.SHA1, object.NewStringContent("populated file\n"))
				entry, _ := object.NewEntry("README.md", object.ModeRegular, blob)
				tree, _ := object.NewTree(pCtx, object.SHA1, []object.Entry{entry})
				ident := object.Identity{Name: "Clone", Email: "clone@example.com", When: object.RecordedTime{Seconds: 1700070000}}
				commit, _ := object.NewCommit(pCtx, object.SHA1, object.CommitSpec{
					Tree: tree, Author: ident, Committer: ident, Message: object.NewStringContent("populated commit\n"),
				})
				for _, o := range []object.Object{blob, tree, commit} {
					if err := staged.Repository.Objects().Persist(pCtx, o); err != nil {
						return err
					}
				}
				popCommitID = commit.ID()

				if _, err := staged.Repository.References().Update(reference.WithAllowCheckedOut(pCtx), reference.Batch{
					Updates: []reference.Update{
						{
							Name: reference.MustNewName("refs/heads/main"),
							Old:  reference.ExpectNoRef(),
							New:  reference.SetDirect(commit.ID()),
						},
						{
							Name:    reference.MustNewName("HEAD"),
							New:     reference.SetSymbolic(reference.MustNewName("refs/heads/main")),
							NoDeref: true,
						},
					},
				}); err != nil {
					return fmt.Errorf("update staged refs: %w", err)
				}

				if err := os.WriteFile(filepath.Join(staged.StagedWorktreeDir, "README.md"), []byte("populated file\n"), 0o644); err != nil {
					return err
				}

				// Initialize nested submodule repository inside staged `modules/sub` (`ChildDestinations`).
				childStagedGit := filepath.Join(staged.StagedGitDir, "modules", "sub")
				childStagedWT := filepath.Join(staged.StagedWorktreeDir, "sub")
				childOpts := DefaultInitOptions()
				childOpts.SeparateGitDir = childStagedGit
				childRepo, cErr := Init(pCtx, childStagedWT, childOpts)
				if cErr != nil {
					return fmt.Errorf("Init staged child submodule: %w", cErr)
				}
				_ = Close(childRepo)
				// Rewrite child's `.git` and `core.worktree` to final paths as submodule materialization would.
				finalChildGit := filepath.Join(staged.FinalGitDir, "modules", "sub")
				if err := os.WriteFile(filepath.Join(childStagedWT, ".git"), []byte("gitdir: "+finalChildGit+"\n"), 0o644); err != nil {
					return err
				}

				// Confirm stagedGitDir is STILL unrecognizable after ref updates inside Populate!
				if recAfter, err := IsRecognizedGitDir(staged.StagedGitDir, "", ""); err != nil || recAfter {
					return fmt.Errorf("stagedGitDir became recognizable after ref update: (%v, %v)", recAfter, err)
				}
				return nil
			}

			repo, err := Init(ctx, wtDir, opts)
			if err != nil {
				t.Fatalf("Init(Populate): %v", err)
			}
			defer func() { _ = Close(repo) }()

			headVal, err := repo.References().Lookup(ctx, reference.MustNewName("HEAD"))
			if err != nil || !headVal.IsSymbolic() || headVal.Target().String() != "refs/heads/main" {
				t.Fatalf("published HEAD = (%v, %v)", headVal, err)
			}
			mainVal, err := repo.References().Lookup(ctx, reference.MustNewName("refs/heads/main"))
			if err != nil || mainVal.TargetID() != popCommitID {
				t.Fatalf("published refs/heads/main = (%v, %v), want %s", mainVal, err, popCommitID)
			}
			readmeBytes, err := os.ReadFile(filepath.Join(wtDir, "README.md"))
			if err != nil || string(readmeBytes) != "populated file\n" {
				t.Fatalf("published README.md = (%q, %v)", readmeBytes, err)
			}
			if ok, err := IsRecognizedGitDir(filepath.Join(sepGitDir, "modules", "sub"), "", ""); err != nil || !ok {
				t.Fatalf("published child modules/sub recognized = (%v, %v)", ok, err)
			}
		})
	}

	// 2. Failed Populate rolls back staged work, external payload, and new destinations while preserving pre-existing empty targetDir!
	failRoot := realTempDir(t)
	preEmptyWT := filepath.Join(failRoot, "preexisting-empty-wt")
	if err := os.MkdirAll(preEmptyWT, 0o755); err != nil {
		t.Fatal(err)
	}
	newSepGit := filepath.Join(failRoot, "new-sep.git")
	newExtPayload := filepath.Join(failRoot, "new-ext-payload")

	errPopAbort := errors.New("populate aborted mid-flight")
	failOpts := DefaultInitOptions()
	failOpts.SeparateGitDir = newSepGit
	failOpts.RefBackend = RefBackendReftable
	failOpts.RefStoragePayload = opt.Of(newExtPayload)
	failOpts.Open.URLPolicy = urlpolicy.AllowAll()
	failOpts.Open.TreeSupplier = OSTreeSupplier(fsio.SharedPerm{})
	failOpts.Populate = func(pCtx context.Context, staged StagedRepository) error {
		b, _ := object.NewBlob(pCtx, object.SHA1, object.NewStringContent("transient\n"))
		if err := staged.Repository.Objects().Persist(pCtx, b); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(staged.StagedWorktreeDir, "dirty.txt"), []byte("dirty"), 0o644); err != nil {
			return err
		}
		return errPopAbort
	}
	if _, err := Init(ctx, preEmptyWT, failOpts); !errors.Is(err, errPopAbort) {
		t.Fatalf("Init(failed Populate) = %v, want %v", err, errPopAbort)
	}
	// Pre-existing empty worktree root must still exist and remain empty!
	wtEntries, err := os.ReadDir(preEmptyWT)
	if err != nil || len(wtEntries) != 0 {
		t.Fatalf("preEmptyWT after rollback = (%v, %v), want empty dir", wtEntries, err)
	}
	// Newly created SeparateGitDir and external payload must be removed, and no `.gitdir-init-*` staging dir may remain!
	for _, absent := range []string{newSepGit, newExtPayload} {
		if _, sErr := os.Lstat(absent); !errors.Is(sErr, os.ErrNotExist) {
			t.Fatalf("%s remained after failed Populate: %v", absent, sErr)
		}
	}
	rootEntries, err := os.ReadDir(failRoot)
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range rootEntries {
		if strings.HasPrefix(ent.Name(), ".gitdir-init-") {
			t.Fatalf("staging directory %q leaked in %s", ent.Name(), failRoot)
		}
	}
}

func TestInitAtomicRenamePrecheckConcurrentOccupantCleanupFailureAndLateCancel(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-create-container",
		"REQ-repository-directory-create-atomic-required",
		"REQ-repository-directory-create-publish",
		"REQ-repository-directory-create-cleanup-failure",
		"REQ-repository-directory-create-late-cancel",
		"REQ-repository-directory-create-unknown",
		"REQ-repository-directory-create-outcomes",
		"REQ-repository-truthful",
	)

	ctx := context.Background()

	// 1. Missing atomic rename capability fails BEFORE Populate runs (`REQ-repository-directory-create-container`).
	noRenameTarget := filepath.Join(realTempDir(t), "no-rename.git")
	populateRan := false
	noRenameOpts := DefaultInitOptions()
	noRenameOpts.Bare = true
	noRenameOpts.Populate = func(context.Context, StagedRepository) error {
		populateRan = true
		return nil
	}
	var renameErr error
	if _, renameErr = initWithHooks(ctx, noRenameTarget, noRenameOpts, initHooks{
		checkAtomicRename: func(_, _ string) error {
			return testErrEXDEV()
		},
	}); !errors.Is(renameErr, ErrStorageFailure) {
		t.Fatalf("Init(EXDEV rename precheck) = %v, want ErrStorageFailure", renameErr)
	}
	if !strings.Contains(renameErr.Error(), strconv.Quote(filepath.Dir(noRenameTarget))) || !strings.Contains(renameErr.Error(), strconv.Quote(noRenameTarget)) {
		t.Fatalf("probeAtomicDirRenameCapability error %q missing stagingParent or finalDst", renameErr.Error())
	}
	if populateRan {
		t.Fatal("Populate ran despite atomic rename precheck failing")
	}
	if _, sErr := os.Lstat(noRenameTarget); !errors.Is(sErr, os.ErrNotExist) {
		t.Fatalf("noRenameTarget left residue: %v", sErr)
	}

	// 2. Concurrent repository installed before final atomic move -> ErrRepositoryExists, concurrent repo untouched!
	raceRepoTarget := filepath.Join(t.TempDir(), "race-repo.git")
	raceRepoOpts := DefaultInitOptions()
	raceRepoOpts.Bare = true
	if _, err := initWithHooks(ctx, raceRepoTarget, raceRepoOpts, initHooks{
		beforeFinalMove: func() {
			winner, err := Init(context.Background(), raceRepoTarget, InitOptions{
				Bare:          true,
				InitialBranch: reference.MustNewName("refs/heads/winner"),
			})
			if err == nil {
				_ = Close(winner)
			}
		},
	}); !errors.Is(err, repository.ErrRepositoryExists) {
		t.Fatalf("Init(concurrent repo winner) = %v, want ErrRepositoryExists", err)
	}
	winnerOpened, err := Open(ctx, raceRepoTarget, DefaultOpenOptions())
	if err != nil {
		t.Fatalf("Open(winner): %v", err)
	}
	winnerHead, err := winnerOpened.References().Lookup(ctx, reference.MustNewName("HEAD"))
	if err != nil || winnerHead.Target().String() != "refs/heads/winner" {
		t.Fatalf("winner HEAD = (%v, %v), want refs/heads/winner", winnerHead, err)
	}
	_ = Close(winnerOpened)

	// 2b. SeparateGitDir pre-final-move rollback race: a racer initializes sepGitDir right
	// before finalMoveDst after wtDir/.git was published -> Init returns ErrRepositoryExists,
	// removes wtDir/.git, wtDir, and stagingDir, and leaves racer's sepGitDir completely intact!
	sepRaceRoot := t.TempDir()
	sepRaceWT := filepath.Join(sepRaceRoot, "wt")
	sepRaceGit := filepath.Join(sepRaceRoot, "sep.git")
	sepRaceOpts := DefaultInitOptions()
	sepRaceOpts.SeparateGitDir = sepRaceGit
	if _, err := initWithHooks(ctx, sepRaceWT, sepRaceOpts, initHooks{
		beforeFinalMove: func() {
			racer, rErr := Init(context.Background(), sepRaceGit, InitOptions{
				Bare:          true,
				InitialBranch: reference.MustNewName("refs/heads/racer"),
			})
			if rErr == nil {
				_ = Close(racer)
			}
		},
	}); !errors.Is(err, repository.ErrRepositoryExists) {
		t.Fatalf("Init(SeparateGitDir racer at sepGitDir) = %v, want ErrRepositoryExists", err)
	}
	if _, sErr := os.Lstat(sepRaceWT); !errors.Is(sErr, os.ErrNotExist) {
		t.Fatalf("sepRaceWT left behind after SeparateGitDir rollback: %v", sErr)
	}
	sepRootEntries, err := os.ReadDir(sepRaceRoot)
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range sepRootEntries {
		if strings.HasPrefix(ent.Name(), ".gitdir-init-") {
			t.Fatalf("staging directory %q leaked in %s", ent.Name(), sepRaceRoot)
		}
	}
	racerOpened, err := Open(ctx, sepRaceGit, DefaultOpenOptions())
	if err != nil {
		t.Fatalf("Open(racer sepGitDir): %v", err)
	}
	racerHead, err := racerOpened.References().Lookup(ctx, reference.MustNewName("HEAD"))
	if err != nil || racerHead.Target().String() != "refs/heads/racer" {
		t.Fatalf("racer HEAD = (%v, %v), want refs/heads/racer", racerHead, err)
	}
	_ = Close(racerOpened)

	// 3. Concurrent non-empty occupant installed before final move -> ErrLocationOccupied, occupant untouched!
	raceOccTarget := filepath.Join(t.TempDir(), "race-occ")
	raceOccOpts := DefaultInitOptions()
	if _, err := initWithHooks(ctx, raceOccTarget, raceOccOpts, initHooks{
		beforeFinalMove: func() {
			_ = os.MkdirAll(filepath.Join(raceOccTarget, ".git"), 0o755)
			_ = os.WriteFile(filepath.Join(raceOccTarget, ".git", "foreign.txt"), []byte("foreign"), 0o644)
		},
	}); !errors.Is(err, ErrLocationOccupied) {
		t.Fatalf("Init(concurrent non-repo occupant) = %v, want ErrLocationOccupied", err)
	}
	if raw, rErr := os.ReadFile(filepath.Join(raceOccTarget, ".git", "foreign.txt")); rErr != nil || string(raw) != "foreign" {
		t.Fatalf("foreign occupant altered: (%q, %v)", raw, rErr)
	}

	// 4. Cleanup failure during rollback attaches *ResidueSpec (`ResidueOf(err)`) & wraps abandonment cause (`REQ-repository-directory-create-cleanup-failure`).
	cleanupFailRoot := t.TempDir()
	cleanupFailTarget := filepath.Join(cleanupFailRoot, "cleanup-fail.git")
	errAbandon := errors.New("populate failed before cleanup fault")
	cfOpts := DefaultInitOptions()
	cfOpts.Bare = true
	cfOpts.Populate = func(context.Context, StagedRepository) error {
		return errAbandon
	}
	_, err = initWithHooks(ctx, cleanupFailTarget, cfOpts, initHooks{
		cleanupSyncDir: func(string) error {
			return testErrEIO()
		},
	})
	var sfErr *StorageFailureError
	if !errors.Is(err, ErrStorageFailure) || !errors.As(err, &sfErr) {
		t.Fatalf("Init(cleanup failure) = %v, want *StorageFailureError", err)
	}
	if !errors.Is(err, errAbandon) {
		t.Fatalf("Init(cleanup failure) did not preserve abandonment error %v: %v", errAbandon, err)
	}
	resSpec, hasRes := ResidueOf(err)
	if !hasRes || resSpec == nil || resSpec.StagingDir == "" {
		t.Fatalf("ResidueOf(err) = (%+v, %v), want valid *ResidueSpec", resSpec, hasRes)
	}
	if _, retryErr := CleanupResidue(ctx, *resSpec); retryErr != nil {
		t.Fatalf("CleanupResidue retry failed: %v", retryErr)
	}

	// 5. Late cancellation AFTER final recognition move (`REQ-repository-directory-create-late-cancel` vs `REQ-repository-directory-create-unknown`).
	lateOKCtx, lateOKCancel := context.WithCancel(ctx)
	lateOKTarget := filepath.Join(realTempDir(t), "late-cancel-ok.git")
	lateOKOpts := DefaultInitOptions()
	lateOKOpts.Bare = true
	lateRepo, err := initWithHooks(lateOKCtx, lateOKTarget, lateOKOpts, initHooks{
		afterFinalMove: func() {
			lateOKCancel()
		},
	})
	if err != nil {
		t.Fatalf("Init(late cancellation after final move with healthy syncDir) = %v, want nil", err)
	}
	_ = Close(lateRepo)

	lateUnknownCtx, lateUnknownCancel := context.WithCancel(ctx)
	lateUnknownTarget := filepath.Join(realTempDir(t), "late-cancel-unknown.git")
	lateUnknownOpts := DefaultInitOptions()
	lateUnknownOpts.Bare = true
	if _, err := initWithHooks(lateUnknownCtx, lateUnknownTarget, lateUnknownOpts, initHooks{
		afterFinalMove: func() {
			lateUnknownCancel()
		},
		syncDir: func(p string) error {
			// Fail the post-publication parent SyncDir!
			if p == filepath.Dir(lateUnknownTarget) {
				return testErrEIO()
			}
			return fsio.SyncDir(p)
		},
	}); !errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("Init(post-move SyncDir failure) = %v, want ErrOutcomeUnknown", err)
	}
}

func TestInitPropertyRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-create-cleanup",
		"REQ-repository-directory-create-stage-head",
		"REQ-repository-directory-create-live",
		"REQ-repository-create-failed",
		"REQ-repository-live-create",
	)
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()
		root := t.TempDir()

		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")
		backend := rapid.SampledFrom([]RefBackend{RefBackendFiles, RefBackendReftable}).Draw(rt, "backend")
		bare := rapid.Bool().Draw(rt, "bare")
		useSeparate := !bare && rapid.Bool().Draw(rt, "useSeparate")
		preCreateEmpty := rapid.Bool().Draw(rt, "preCreateEmpty")
		failPopulate := rapid.Bool().Draw(rt, "failPopulate")
		branchLeaf := rapid.SampledFrom([]string{"master", "main", "topic/sub"}).Draw(rt, "branchLeaf")

		targetDir := filepath.Join(root, "repo")
		if preCreateEmpty {
			if err := os.MkdirAll(targetDir, 0o755); err != nil {
				rt.Fatal(err)
			}
		}
		var sepDir string
		if useSeparate {
			sepDir = filepath.Join(root, "sep.git")
		}

		opts := DefaultInitOptions()
		opts.Bare = bare
		opts.SeparateGitDir = sepDir
		opts.Format = format
		opts.RefBackend = backend
		opts.InitialBranch = reference.MustNewName("refs/heads/" + branchLeaf)
		opts.Capabilities = FilesystemCapabilities{
			ExecutableReliable: rapid.Bool().Draw(rt, "execReliable"),
			SymlinksSupported:  rapid.Bool().Draw(rt, "symlinks"),
			CaseInsensitive:    rapid.Bool().Draw(rt, "ignoreCase"),
		}
		if failPopulate {
			opts.Populate = func(pCtx context.Context, staged StagedRepository) error {
				if rec, _ := IsRecognizedGitDir(staged.StagedGitDir, "", ""); rec {
					rt.Fatal("staged repo recognizable during Populate")
				}
				return errors.New("injected populate failure")
			}
		}

		repo, err := Init(ctx, targetDir, opts)
		if failPopulate {
			if err == nil {
				_ = Close(repo)
				rt.Fatal("expected error on injected Populate failure")
			}
			if _, oErr := Open(ctx, targetDir, DefaultOpenOptions()); !errors.Is(oErr, repository.ErrNoRepository) {
				rt.Fatalf("Open after failed Init = %v, want ErrNoRepository", oErr)
			}
			if preCreateEmpty {
				entries, rErr := os.ReadDir(targetDir)
				if rErr != nil || len(entries) != 0 {
					rt.Fatalf("pre-existing empty targetDir not preserved cleanly: (%v, %v)", entries, rErr)
				}
			} else if _, sErr := os.Lstat(targetDir); !errors.Is(sErr, os.ErrNotExist) {
				rt.Fatalf("targetDir left behind after rollback: %v", sErr)
			}
			return
		}
		if err != nil {
			rt.Fatalf("Init failed: %v", err)
		}
		defer func() { _ = Close(repo) }()

		if repo.Format() != format {
			rt.Fatalf("repo.Format() = %v, want %v", repo.Format(), format)
		}
		headVal, err := repo.References().Lookup(ctx, reference.MustNewName("HEAD"))
		if err != nil || !headVal.IsSymbolic() || headVal.Target().String() != "refs/heads/"+branchLeaf {
			rt.Fatalf("HEAD = (%v, %v)", headVal, err)
		}
	})
}

func TestInitExternalChildDestinationsAndPrePublishRevalidation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(
		t,
		"REQ-repository-directory-populate-paths",
		"REQ-repository-directory-populate-ownership",
		"REQ-repository-directory-populate-publication",
		"REQ-repository-directory-create-stage-head",
		"REQ-repository-directory-create-config",
		"REQ-repository-directory-create-outcomes",
	)

	ctx := context.Background()

	// 1. External ChildDestination (`Bare: true` parent + external `WorktreeDir`) populated via
	// `staged.ChildDestinations[0]`: atomic publication on success and zero-residue rollback on failure.
	extRoot := t.TempDir()
	bareParent := filepath.Join(extRoot, "parent.git")
	extChildWT := filepath.Join(extRoot, "ext-child-wt")

	extOpts := DefaultInitOptions()
	extOpts.Bare = true
	extOpts.ChildDestinations = []ChildDestination{
		{GitDirRel: "modules/ext", WorktreeDir: extChildWT},
	}
	extOpts.Populate = func(pCtx context.Context, staged StagedRepository) error {
		if len(staged.ChildDestinations) != 1 {
			return fmt.Errorf("len(ChildDestinations) = %d, want 1", len(staged.ChildDestinations))
		}
		cd := staged.ChildDestinations[0]
		if cd.GitDirRel != "modules/ext" ||
			cd.StagedGitDir == "" ||
			cd.StagedWorktreeDir == "" ||
			cd.FinalGitDir != filepath.Join(staged.FinalGitDir, "modules", "ext") ||
			cd.FinalWorktreeDir != filepath.Clean(cd.FinalWorktreeDir) {
			return fmt.Errorf("unexpected StagedChildDestination: %+v", cd)
		}
		childOpts := DefaultInitOptions()
		childOpts.SeparateGitDir = cd.StagedGitDir
		childRepo, cErr := Init(pCtx, cd.StagedWorktreeDir, childOpts)
		if cErr != nil {
			return cErr
		}
		_ = Close(childRepo)
		if err := os.WriteFile(filepath.Join(cd.StagedWorktreeDir, "child.txt"), []byte("external-child\n"), 0o644); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(cd.StagedWorktreeDir, ".git"), []byte("gitdir: "+cd.FinalGitDir+"\n"), 0o644); err != nil {
			return err
		}
		return nil
	}
	parentRepo, err := Init(ctx, bareParent, extOpts)
	if err != nil {
		t.Fatalf("Init(external ChildDestination): %v", err)
	}
	_ = Close(parentRepo)
	if got, err := os.ReadFile(filepath.Join(extChildWT, "child.txt")); err != nil || string(got) != "external-child\n" {
		t.Fatalf("published external child.txt = (%q, %v)", got, err)
	}
	if ok, err := IsRecognizedGitDir(filepath.Join(bareParent, "modules", "ext"), "", ""); err != nil || !ok {
		t.Fatalf("published external child modules/ext recognized = (%v, %v)", ok, err)
	}

	// Failed Populate with external ChildDestination leaves neither parent nor external child worktree!
	failExtRoot := t.TempDir()
	failParent := filepath.Join(failExtRoot, "fail-parent.git")
	failChildWT := filepath.Join(failExtRoot, "fail-ext-child-wt")
	errExtBoom := errors.New("external child populate failed")
	failExtOpts := DefaultInitOptions()
	failExtOpts.Bare = true
	failExtOpts.ChildDestinations = []ChildDestination{
		{GitDirRel: "modules/ext", WorktreeDir: failChildWT},
	}
	failExtOpts.Populate = func(_ context.Context, staged StagedRepository) error {
		if err := os.WriteFile(filepath.Join(staged.ChildDestinations[0].StagedWorktreeDir, "dirty.txt"), []byte("dirty"), 0o644); err != nil {
			return err
		}
		return errExtBoom
	}
	if _, err := Init(ctx, failParent, failExtOpts); !errors.Is(err, errExtBoom) {
		t.Fatalf("Init(failed external ChildDestination) = %v, want %v", err, errExtBoom)
	}
	for _, absent := range []string{failParent, failChildWT} {
		if _, sErr := os.Lstat(absent); !errors.Is(sErr, os.ErrNotExist) {
			t.Fatalf("%s left behind after rollback: %v", absent, sErr)
		}
	}

	// 2. Pre-publication re-validation of `<stagedGitDir>/config` after Populate:
	for _, tc := range []struct {
		name    string
		bare    bool
		format  object.Format
		corrupt func(stagedConfigPath string) error
		check   func(error) bool
	}{
		{
			name:   "syntax_error",
			bare:   true,
			format: object.SHA1,
			corrupt: func(p string) error {
				return os.WriteFile(p, []byte("[core\n\tbare = true\n"), 0o644)
			},
			check: func(err error) bool { return errors.Is(err, config.ErrInvalidConfig) },
		},
		{
			name:   "contradictory_bare",
			bare:   false,
			format: object.SHA1,
			corrupt: func(p string) error {
				return os.WriteFile(p, []byte("[core]\n\trepositoryformatversion = 0\n\tbare = true\n"), 0o644)
			},
			check: func(err error) bool { return errors.Is(err, ErrInvalidRepositoryInput) },
		},
		{
			name:   "contradictory_object_format",
			bare:   true,
			format: object.SHA1,
			corrupt: func(p string) error {
				return os.WriteFile(p, []byte("[core]\n\trepositoryformatversion = 1\n\tbare = true\n[extensions]\n\tobjectFormat = sha256\n"), 0o644)
			},
			check: func(err error) bool { return errors.Is(err, ErrInvalidRepositoryInput) },
		},
		{
			name:   "contradictory_ref_storage",
			bare:   true,
			format: object.SHA1,
			corrupt: func(p string) error {
				return os.WriteFile(p, []byte("[core]\n\trepositoryformatversion = 1\n\tbare = true\n[extensions]\n\trefStorage = reftable\n"), 0o644)
			},
			check: func(err error) bool { return errors.Is(err, ErrInvalidRepositoryInput) },
		},
		{
			name:   "compat_format_without_mapping_table",
			bare:   true,
			format: object.SHA1,
			corrupt: func(p string) error {
				return os.WriteFile(p, []byte("[core]\n\trepositoryformatversion = 1\n\tbare = true\n[extensions]\n\tobjectFormat = sha1\n\tcompatObjectFormat = sha256\n"), 0o644)
			},
			check: func(err error) bool { return errors.Is(err, repository.ErrUnsupportedFormat) },
		},
	} {
		t.Run("post_populate_config_"+tc.name, func(t *testing.T) {
			t.Parallel()
			dst := filepath.Join(t.TempDir(), "repo")
			opts := DefaultInitOptions()
			opts.Bare = tc.bare
			opts.Format = tc.format
			opts.Populate = func(_ context.Context, staged StagedRepository) error {
				return tc.corrupt(filepath.Join(staged.StagedGitDir, "config"))
			}
			_, err := Init(ctx, dst, opts)
			if !tc.check(err) {
				t.Fatalf("Init(%s) = %v, unexpected error", tc.name, err)
			}
			if _, sErr := os.Lstat(dst); !errors.Is(sErr, os.ErrNotExist) {
				t.Fatalf("%s left published residue at %s: %v", tc.name, dst, sErr)
			}
		})
	}

	// 3. Pre-publication re-validation of staged real HEAD across files, files-payload, and reftable:
	for _, tc := range []struct {
		name       string
		backend    RefBackend
		hasPayload bool
	}{
		{name: "files_default", backend: RefBackendFiles, hasPayload: false},
		{name: "files_payload", backend: RefBackendFiles, hasPayload: true},
		{name: "reftable", backend: RefBackendReftable, hasPayload: false},
	} {
		t.Run("post_populate_bad_head_"+tc.name, func(t *testing.T) {
			t.Parallel()
			dst := filepath.Join(t.TempDir(), "bad-head.git")
			opts := DefaultInitOptions()
			opts.Bare = true
			opts.RefBackend = tc.backend
			if tc.hasPayload {
				opts.RefStoragePayload = opt.Of("alt-refs")
			}
			opts.Populate = func(pCtx context.Context, staged StagedRepository) error {
				_, uErr := staged.Repository.RawReferences().Update(pCtx, reference.Batch{
					Updates: []reference.Update{
						{
							Name:    reference.MustNewName("HEAD"),
							New:     reference.SetSymbolic(reference.MustNewName("OUTSIDE_REFS_HEAD")),
							NoDeref: true,
						},
					},
				})
				return uErr
			}
			_, err := Init(ctx, dst, opts)
			var invErr *InvalidRepositoryInputError
			if !errors.Is(err, ErrInvalidRepositoryInput) || !errors.As(err, &invErr) || invErr.Field != "HEAD" {
				t.Fatalf("Init(%s bad HEAD) = %v, want *InvalidRepositoryInputError(Field=HEAD)", tc.name, err)
			}
			if _, sErr := os.Lstat(dst); !errors.Is(sErr, os.ErrNotExist) {
				t.Fatalf("%s left residue at %s: %v", tc.name, dst, sErr)
			}
		})
	}

	// 4. Pre-publication re-validation of `refs/replace/*` when `Open.EnableReplacements` is true:
	replTarget := filepath.Join(t.TempDir(), "bad-replace.git")
	replOpts := DefaultInitOptions()
	replOpts.Bare = true
	replOpts.Open.EnableReplacements = true
	replOpts.Populate = func(pCtx context.Context, staged StagedRepository) error {
		b, _ := object.NewBlob(pCtx, object.SHA1, object.NewStringContent("x\n"))
		if err := staged.Repository.Objects().Persist(pCtx, b); err != nil {
			return err
		}
		_, err := staged.Repository.References().Update(pCtx, reference.Batch{
			Updates: []reference.Update{
				{
					Name: reference.MustNewName("refs/replace/not-valid-hex"),
					Old:  reference.ExpectNoRef(),
					New:  reference.SetDirect(b.ID()),
				},
			},
		})
		return err
	}
	if _, err := Init(ctx, replTarget, replOpts); !errors.Is(err, replace.ErrInvalidReplacement) {
		t.Fatalf("Init(EnableReplacements + bad refs/replace/*) = %v, want replace.ErrInvalidReplacement", err)
	}
	if _, sErr := os.Lstat(replTarget); !errors.Is(sErr, os.ErrNotExist) {
		t.Fatalf("replTarget left published residue: %v", sErr)
	}
}

func TestInitExternalPayloadInsideWorktreeAndSymlinkConfinement(t *testing.T) {
	t.Parallel()
	stipulate.Covers(
		t,
		"REQ-repository-directory-local-path-admission",
		"REQ-repository-directory-ref-admission",
		"REQ-repository-directory-ref-confinement",
		"REQ-repository-directory-create-ref-payload",
		"REQ-repository-directory-create-ref-alias",
	)

	ctx := context.Background()
	realTmp := realTempDir(t)

	// 1. External RefStoragePayload strictly inside WorktreeRoot (both inPlaceWorktree and SeparateGitDir):
	for _, useSep := range []bool{false, true} {
		for _, backend := range []RefBackend{RefBackendFiles, RefBackendReftable} {
			t.Run(fmt.Sprintf("wt_payload_sep_%v_%s", useSep, backend), func(t *testing.T) {
				t.Parallel()
				sub := filepath.Join(realTmp, fmt.Sprintf("wt-case-%v-%s", useSep, backend))
				if err := os.MkdirAll(sub, 0o755); err != nil {
					t.Fatal(err)
				}
				wtDir := filepath.Join(sub, "wt")
				payloadInsideWT := filepath.Join(wtDir, "ext-refs")

				baseOpts := DefaultInitOptions()
				baseOpts.RefBackend = backend
				baseOpts.RefStoragePayload = opt.Of(payloadInsideWT)
				if useSep {
					baseOpts.SeparateGitDir = filepath.Join(sub, "sep.git")
				}

				// Without URLPolicy, external payload inside WorktreeRoot MUST fail with urlpolicy.ErrURLRefused!
				if _, err := Init(ctx, wtDir, baseOpts); !errors.Is(err, urlpolicy.ErrURLRefused) {
					t.Fatalf("Init(unconsented payload inside worktree) = %v, want urlpolicy.ErrURLRefused", err)
				}
				if _, sErr := os.Lstat(wtDir); !errors.Is(sErr, os.ErrNotExist) {
					t.Fatalf("unconsented Init touched wtDir: %v", sErr)
				}

				// With AllowAll + OSTreeSupplier, Init stages `<wtDir>/ext-refs` inside stagedWorktreeDir,
				// publishes atomically, and subsequent Open succeeds cleanly!
				okOpts := baseOpts
				okOpts.Open.URLPolicy = urlpolicy.AllowAll()
				okOpts.Open.TreeSupplier = OSTreeSupplier(fsio.SharedPerm{})
				repo, err := Init(ctx, wtDir, okOpts)
				if err != nil {
					t.Fatalf("Init(consented payload inside worktree): %v", err)
				}
				headVal, err := repo.References().Lookup(ctx, reference.MustNewName("HEAD"))
				if err != nil || !headVal.IsSymbolic() || headVal.Target().String() != "refs/heads/master" {
					t.Fatalf("HEAD = (%v, %v)", headVal, err)
				}
				_ = Close(repo)

				reopened, err := Open(ctx, filepath.Join(wtDir, ".git"), okOpts.Open)
				if err != nil {
					t.Fatalf("Open(reopened payload inside worktree): %v", err)
				}
				_ = Close(reopened)
			})
		}
	}

	// 2. Symlinked ancestor alias `/tmp/symdir/repo.git` pointing to `realdir/repo.git` is NOT
	// treated as internal: fails with ErrURLRefused when unconsented and ErrOutsideRoot when consented!
	realParent := filepath.Join(realTmp, "realdir")
	symParent := filepath.Join(realTmp, "symdir")
	if err := os.MkdirAll(realParent, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realParent, symParent); err != nil {
		t.Fatal(err)
	}
	realRepoTarget := filepath.Join(realParent, "repo.git")
	symRepoAlias := filepath.Join(symParent, "repo.git")

	symAliasOpts := DefaultInitOptions()
	symAliasOpts.Bare = true
	symAliasOpts.RefBackend = RefBackendReftable
	symAliasOpts.RefStoragePayload = opt.Of(symRepoAlias)
	if _, err := Init(ctx, realRepoTarget, symAliasOpts); !errors.Is(err, urlpolicy.ErrURLRefused) {
		t.Fatalf("Init(symlinked ancestor alias without URLPolicy) = %v, want urlpolicy.ErrURLRefused", err)
	}
	symAliasOpts.Open.URLPolicy = urlpolicy.AllowAll()
	symAliasOpts.Open.TreeSupplier = OSTreeSupplier(fsio.SharedPerm{})
	if _, err := Init(ctx, realRepoTarget, symAliasOpts); !errors.Is(err, filetree.ErrOutsideRoot) {
		t.Fatalf("Init(symlinked ancestor alias with OSTreeSupplier) = %v, want filetree.ErrOutsideRoot", err)
	}
	if _, sErr := os.Lstat(realRepoTarget); !errors.Is(sErr, os.ErrNotExist) {
		t.Fatalf("realRepoTarget left residue: %v", sErr)
	}

	// 3. Symlink cycle (`loopA -> loopB`, `loopB -> loopA`) in RefStoragePayload returns filetree.ErrOutsideRoot!
	loopA := filepath.Join(realTmp, "init-loop-a")
	loopB := filepath.Join(realTmp, "init-loop-b")
	if err := os.Symlink(loopB, loopA); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(loopA, loopB); err != nil {
		t.Fatal(err)
	}
	loopTarget := filepath.Join(realTmp, "loop-target.git")
	loopOpts := DefaultInitOptions()
	loopOpts.Bare = true
	loopOpts.RefStoragePayload = opt.Of(loopA)
	loopOpts.Open.URLPolicy = urlpolicy.AllowAll()
	loopOpts.Open.TreeSupplier = OSTreeSupplier(fsio.SharedPerm{})
	if _, err := Init(ctx, loopTarget, loopOpts); !errors.Is(err, filetree.ErrOutsideRoot) {
		t.Fatalf("Init(symlink cycle via OSTreeSupplier) = %v, want filetree.ErrOutsideRoot", err)
	}
	loopNoEntryOpts := loopOpts
	loopNoEntryOpts.Open.TreeSupplier = TreeSupplierFunc(func(_ context.Context, root string) (filetree.Tree, error) {
		return nil, &filetree.NoEntryError{Path: root, Reason: "missing"}
	})
	if _, err := Init(ctx, loopTarget, loopNoEntryOpts); !errors.Is(err, filetree.ErrOutsideRoot) {
		t.Fatalf("Init(symlink cycle via custom NoEntry TreeSupplier) = %v, want filetree.ErrOutsideRoot", err)
	}
}

func TestPopulateInitAndStagedConfinedTrees(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-populate-paths",
		"REQ-repository-directory-populate-publication",
		"REQ-repository-populate-open",
	)

	ctx := context.Background()
	tmp := realTempDir(t)

	// 1. Validation: nil populate or contradictory opts.Populate fails with ErrInvalidRepositoryInput.
	if _, _, err := PopulateInit[int](ctx, filepath.Join(tmp, "nil-pop"), DefaultInitOptions(), nil); !errors.Is(err, ErrInvalidRepositoryInput) {
		t.Fatalf("PopulateInit(nil) = %v, want ErrInvalidRepositoryInput", err)
	}
	contradictOpts := DefaultInitOptions()
	contradictOpts.Populate = func(context.Context, StagedRepository) error { return nil }
	if _, _, err := PopulateInit(ctx, filepath.Join(tmp, "both-pop"), contradictOpts, func(context.Context, StagedRepository) (int, error) {
		return 1, nil
	}); !errors.Is(err, ErrInvalidRepositoryInput) {
		t.Fatalf("PopulateInit(both opts.Populate and populate) = %v, want ErrInvalidRepositoryInput", err)
	}

	// 2. Non-bare PopulateInit: OpenGitTree & OpenWorktreeTree write confined files and return typed result.
	target := filepath.Join(tmp, "populated-repo")
	type popSummary struct {
		commitID object.ID
		wtFile   string
	}
	repo, res, err := PopulateInit(ctx, target, DefaultInitOptions(), func(ctx context.Context, staged StagedRepository) (popSummary, error) {
		gt, err := staged.OpenGitTree(fsio.SharedPerm{})
		if err != nil {
			return popSummary{}, err
		}
		defer func() { _ = gt.Close() }()
		if err := gt.PublishFile(ctx, "info/custom-note", []byte("staged-note\n"), filetree.WriteOptions{CreateParents: true}); err != nil {
			return popSummary{}, err
		}

		wtTree, err := staged.OpenWorktreeTree(fsio.SharedPerm{})
		if err != nil {
			return popSummary{}, err
		}
		defer func() { _ = wtTree.Close() }()
		if err := wtTree.PublishFile(ctx, "hello.txt", []byte("hello world\n"), filetree.WriteOptions{}); err != nil {
			return popSummary{}, err
		}

		b, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hello world\n"))
		if err != nil {
			return popSummary{}, err
		}
		ent, err := object.NewEntry("hello.txt", object.ModeRegular, b)
		if err != nil {
			return popSummary{}, err
		}
		tr, err := object.NewTree(ctx, object.SHA1, []object.Entry{ent})
		if err != nil {
			return popSummary{}, err
		}
		ident := object.Identity{Name: "A", Email: "a@example.com", When: object.RecordedTime{Seconds: 1700000000}}
		cm, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree:      tr,
			Author:    ident,
			Committer: ident,
			Message:   object.NewStringContent("initial\n"),
		})
		if err != nil {
			return popSummary{}, err
		}
		if err := staged.Repository.Objects().Persist(ctx, cm); err != nil {
			return popSummary{}, err
		}
		if _, err := staged.Repository.References().Update(reference.WithAllowCheckedOut(ctx), reference.Batch{
			Updates: []reference.Update{
				{
					Name: reference.MustNewName("refs/heads/master"),
					Old:  reference.ExpectNoRef(),
					New:  reference.SetDirect(cm.ID()),
				},
			},
		}); err != nil {
			return popSummary{}, err
		}
		return popSummary{commitID: cm.ID(), wtFile: "hello.txt"}, nil
	})
	if err != nil {
		t.Fatalf("PopulateInit: %v", err)
	}
	defer func() { _ = Close(repo) }()

	if !res.commitID.IsSet() || res.wtFile != "hello.txt" {
		t.Fatalf("unexpected PopulateInit result: %+v", res)
	}
	if has, hErr := repo.Objects().Has(ctx, res.commitID); hErr != nil || !has {
		t.Fatalf("published repo missing populated commit: has=%v err=%v", has, hErr)
	}
	gotWT, err := os.ReadFile(filepath.Join(target, "hello.txt"))
	if err != nil || string(gotWT) != "hello world\n" {
		t.Fatalf("published worktree hello.txt = (%q, %v)", gotWT, err)
	}
	gotNote, err := os.ReadFile(filepath.Join(target, ".git", "info", "custom-note"))
	if err != nil || string(gotNote) != "staged-note\n" {
		t.Fatalf("published .git/info/custom-note = (%q, %v)", gotNote, err)
	}

	// 3. Bare StagedRepository rejects OpenWorktreeTree cleanly, and zero StagedRepository rejects OpenGitTree.
	if _, err := (StagedRepository{}).OpenGitTree(fsio.SharedPerm{}); !errors.Is(err, ErrInvalidRepositoryInput) {
		t.Fatalf("zero StagedRepository.OpenGitTree = %v, want ErrInvalidRepositoryInput", err)
	}
	bareOpts := DefaultInitOptions()
	bareOpts.Bare = true
	bareRepo, _, err := PopulateInit(ctx, filepath.Join(tmp, "bare.git"), bareOpts, func(_ context.Context, staged StagedRepository) (struct{}, error) {
		if _, wErr := staged.OpenWorktreeTree(fsio.SharedPerm{}); !errors.Is(wErr, ErrInvalidRepositoryInput) {
			return struct{}{}, fmt.Errorf("bare OpenWorktreeTree = %v, want ErrInvalidRepositoryInput", wErr)
		}
		return struct{}{}, nil
	})
	if err != nil {
		t.Fatalf("bare PopulateInit: %v", err)
	}
	_ = Close(bareRepo)
}

func TestLoadTemplateDirSymlinksDotfilesAndPartExclusion(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-repository-directory-create-extra-files")

	ctx := context.Background()
	tmp := t.TempDir()
	realTmpl := filepath.Join(tmp, "real-templates")
	extHooks := filepath.Join(tmp, "external-hooks")
	if err := os.MkdirAll(realTmpl, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(extHooks, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realTmpl, "config"), []byte("[custom]\n\ta = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realTmpl, ".hidden"), []byte("skip\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realTmpl, "HEAD"), []byte("ref: refs/heads/bad\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extHooks, "pre-commit.sample"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Symlinked subdirectory + symlinked template root + symlink cycle back to root.
	if err := os.Symlink(extHooks, filepath.Join(realTmpl, "hooks")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realTmpl, filepath.Join(extHooks, "cycle")); err != nil {
		t.Fatal(err)
	}
	symRoot := filepath.Join(tmp, "sym-templates")
	if err := os.Symlink(realTmpl, symRoot); err != nil {
		t.Fatal(err)
	}

	extras, cfgBytes, err := LoadTemplateDir(ctx, symRoot)
	if err != nil {
		t.Fatalf("LoadTemplateDir(symRoot): %v", err)
	}
	if string(cfgBytes) != "[custom]\n\ta = 1\n" {
		t.Fatalf("cfgBytes = %q", cfgBytes)
	}
	if len(extras) != 1 || extras[0].Path != "hooks/pre-commit.sample" {
		t.Fatalf("extras = %+v, want [hooks/pre-commit.sample]", extras)
	}
}

func TestInitReftableRollbackClosesStagedRefsBeforeCleanup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := realTempDir(t)
	targetDir := filepath.Join(root, "abort-rt")

	sentinelErr := errors.New("simulated populate abort")
	var capturedRefs reference.Store
	var sawClosedBeforeCleanup bool

	opts := DefaultInitOptions()
	opts.RefBackend = RefBackendReftable
	opts.Populate = func(pCtx context.Context, st StagedRepository) error {
		capturedRefs = st.Repository.RawReferences()
		// Prime stagedRefs reftable cache by reading HEAD.
		if _, err := capturedRefs.Lookup(pCtx, reference.MustNewName("HEAD")); err != nil {
			return err
		}
		return sentinelErr
	}

	_, err := initWithHooks(ctx, targetDir, opts, initHooks{
		cleanupSyncDir: func(dir string) error {
			if capturedRefs != nil {
				_, lErr := capturedRefs.Lookup(ctx, reference.MustNewName("HEAD"))
				if errors.Is(lErr, reference.ErrStorageFailure) && errors.Is(lErr, fs.ErrClosed) {
					sawClosedBeforeCleanup = true
				}
			}
			return fsio.SyncDir(dir)
		},
	})
	if !errors.Is(err, sentinelErr) {
		t.Fatalf("initWithHooks(reftable Populate error) = %v, want %v", err, sentinelErr)
	}
	if capturedRefs == nil {
		t.Fatal("Populate did not run")
	}
	if !sawClosedBeforeCleanup {
		t.Fatal("stagedRefs was still open when rollback cleanup ran")
	}
	if _, lErr := capturedRefs.Lookup(ctx, reference.MustNewName("HEAD")); !errors.Is(lErr, reference.ErrStorageFailure) || !errors.Is(lErr, fs.ErrClosed) {
		t.Fatalf("capturedRefs.Lookup after Init rollback = %v, want ErrStorageFailure wrapping fs.ErrClosed", lErr)
	}
	if ents, dErr := os.ReadDir(root); dErr != nil || len(ents) != 0 {
		t.Fatalf("root after rollback = (%v, %v), want empty directory", ents, dErr)
	}
}
