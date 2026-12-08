package gitdir_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/replace"
	"github.com/greatliontech/git-go/object/translate"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reftable"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/stores/reference/reftable"
	"github.com/greatliontech/git-go/stores/worktree/fs"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func initReftableStackWithHead(t testing.TB, stackDir string, format object.Format, headTarget string) {
	t.Helper()
	ctx := context.Background()

	// DefaultOpenOptions sets Workspace: wtfs.DefaultOptions().
	if def := gitdir.DefaultOpenOptions(); def.Workspace != wtfs.DefaultOptions() {
		t.Fatalf("DefaultOpenOptions().Workspace = %+v, want %+v", def.Workspace, wtfs.DefaultOptions())
	}
	if err := os.MkdirAll(stackDir, 0o755); err != nil {
		t.Fatal(err)
	}
	store, err := refreftable.Open(ctx, stackDir, format, refreftable.DefaultOptions())
	if err != nil {
		t.Fatalf("refreftable.Open: %v", err)
	}
	_, err = store.Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{
				Name: reference.MustNewName("HEAD"),
				New:  reference.SetSymbolic(reference.MustNewName(headTarget)),
			},
		},
	})
	if err != nil {
		t.Fatalf("seed reftable HEAD: %v", err)
	}
}

func writeRawReftableRecord(t testing.TB, stackDir string, format object.Format, rec reftable.RefRecord) {
	t.Helper()
	if err := os.MkdirAll(stackDir, 0o755); err != nil {
		t.Fatal(err)
	}
	tableBytes, err := reftable.WriteTable(format, 1, 1, []reftable.RefRecord{rec}, nil, reftable.DefaultWriterOptions())
	if err != nil {
		t.Fatalf("reftable.WriteTable: %v", err)
	}
	tableName := reftable.FormatTableName(1, 1, 0x01020304)
	if err := os.WriteFile(filepath.Join(stackDir, tableName), tableBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stackDir, "tables.list"), []byte(tableName+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestOpenSuccessFormatsBackendsLeftoversReadOnlyAndReplacements(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-open-success",
		"REQ-repository-directory-open-reads",
		"REQ-repository-directory-open-head-signature-only",
		"REQ-repository-directory-readonly",
		"REQ-repository-directory-native-leftovers",
		"REQ-repository-directory-other-files",
		"REQ-repository-directory-format-precious",
		"REQ-repository-directory-format-partial",
		"REQ-repository-directory-cancel-first",
		"REQ-repository-directory-termination",
		"REQ-repository-directory-open-live",
		"REQ-repository-open-head",
		"REQ-repository-live-open",
	)

	ctx := context.Background()

	// DefaultOpenOptions sets Workspace: wtfs.DefaultOptions().
	if def := gitdir.DefaultOpenOptions(); def.Workspace != wtfs.DefaultOptions() {
		t.Fatalf("DefaultOpenOptions().Workspace = %+v, want %+v", def.Workspace, wtfs.DefaultOptions())
	}

	// Cancellation checked before touching storage.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := gitdir.Open(cancelledCtx, "/never-inspected", gitdir.DefaultOpenOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("Open(cancelled) = %v, want context.Canceled", err)
	}
	if _, err := (gitdir.Layout{GitDir: "/never-inspected"}).Open(cancelledCtx, gitdir.DefaultOpenOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("Layout.Open(cancelled) = %v, want context.Canceled", err)
	}

	// Matrix: SHA1/SHA256 x Files/Reftable.
	for _, format := range []object.Format{object.SHA1, object.SHA256} {
		for _, backend := range []gitdir.RefBackend{gitdir.RefBackendFiles, gitdir.RefBackendReftable} {
			t.Run(format.String()+"_"+backend.String(), func(t *testing.T) {
				t.Parallel()
				wtRoot := filepath.Join(realTempDir(t), "repo")
				dotGit := filepath.Join(wtRoot, ".git")

				cfg := "[core]\n\trepositoryformatversion = 1\n\tbare = false\n[extensions]\n\tobjectFormat = " +
					format.String() + "\n\trefStorage = " + backend.String() + "\n\tpreciousObjects = true\n\tpartialClone = origin\n"
				createMinimalGitDir(t, dotGit, cfg)

				if backend == gitdir.RefBackendReftable {
					if err := os.WriteFile(filepath.Join(dotGit, "HEAD"), []byte(gitdir.DummyRecognitionHead), 0o644); err != nil {
						t.Fatal(err)
					}
					initReftableStackWithHead(t, filepath.Join(dotGit, "reftable"), format, "refs/heads/main")
				}

				// Native leftovers & uninspected auxiliary files (`REQ-repository-directory-native-leftovers`, `REQ-repository-directory-other-files`).
				for rel, body := range map[string]string{
					"index.lock":      "locked",
					"gc.pid":          "99999 host",
					"COMMIT_EDITMSG":  "wip commit\n",
					"description":     "unnamed repo\n",
					"FETCH_HEAD":      "fetch\n",
					"tmp_ stray_file": "temp\n",
				} {
					if err := os.WriteFile(filepath.Join(dotGit, rel), []byte(body), 0o644); err != nil {
						t.Fatal(err)
					}
				}

				layout, err := gitdir.Discover(ctx, wtRoot, gitdir.DefaultDiscoverOptions())
				if err != nil {
					t.Fatalf("Discover: %v", err)
				}
				repo, err := layout.Open(ctx, gitdir.DefaultOpenOptions())
				if err != nil {
					t.Fatalf("Layout.Open: %v", err)
				}
				defer func() { _ = gitdir.Close(repo) }()

				if repo.Format() != format {
					t.Fatalf("repo.Format() = %v, want %v", repo.Format(), format)
				}
				gotLayout, ok := gitdir.LayoutOf(repo)
				if !ok || gotLayout.GitDir != dotGit || gotLayout.Format.RefBackend != backend || !gotLayout.Format.PreciousObjects || !gotLayout.Format.HasPartialClone {
					t.Fatalf("LayoutOf = (%+v, %v)", gotLayout, ok)
				}
				objStore, ok := object.UnwrapAs[*gitdir.ObjectStore](repo.RawObjects())
				if !ok || !objStore.Precious() || !objStore.PromisorConfigured() {
					t.Fatalf("expected ObjectStore with Precious=true and PromisorConfigured=true")
				}

				// Leftovers must remain untouched on disk (`REQ-repository-directory-native-leftovers`, `REQ-repository-directory-readonly`).
				for _, rel := range []string{"index.lock", "gc.pid", "COMMIT_EDITMSG"} {
					if _, err := os.Stat(filepath.Join(dotGit, rel)); err != nil {
						t.Fatalf("leftover %q vanished on Open: %v", rel, err)
					}
				}
			})
		}
	}

	// Broken HEAD value (all-zero OID or trailing bytes) opens cleanly (`REQ-repository-directory-open-head-signature-only`).
	brokenHeadDir := filepath.Join(t.TempDir(), "broken-head.git")
	createMinimalGitDir(t, brokenHeadDir, "[core]\n\trepositoryformatversion = 0\n\tbare = true\n")
	if err := os.WriteFile(filepath.Join(brokenHeadDir, "HEAD"), []byte(strings.Repeat("0", 40)+" trailing\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	brokenRepo, err := gitdir.Open(ctx, brokenHeadDir, gitdir.DefaultOpenOptions())
	if err != nil {
		t.Fatalf("Open(all-zero HEAD with trailing bytes) failed: %v", err)
	}
	_ = gitdir.Close(brokenRepo)

	// Read-only directory (`0o555`) opens without writing or locking (`REQ-repository-directory-readonly`).
	if os.Getuid() > 0 {
		roDir := filepath.Join(t.TempDir(), "readonly.git")
		createMinimalGitDir(t, roDir, "[core]\n\trepositoryformatversion = 0\n\tbare = true\n")
		for _, sub := range []string{
			filepath.Join(roDir, "objects", "pack"),
			filepath.Join(roDir, "objects", "info"),
			filepath.Join(roDir, "objects"),
			filepath.Join(roDir, "refs", "heads"),
			filepath.Join(roDir, "refs"),
			roDir,
		} {
			if err := os.Chmod(sub, 0o555); err != nil {
				t.Fatal(err)
			}
		}
		defer func() {
			for _, sub := range []string{
				roDir,
				filepath.Join(roDir, "refs"),
				filepath.Join(roDir, "refs", "heads"),
				filepath.Join(roDir, "objects"),
				filepath.Join(roDir, "objects", "pack"),
				filepath.Join(roDir, "objects", "info"),
			} {
				_ = os.Chmod(sub, 0o755)
			}
		}()

		roRepo, err := gitdir.Open(ctx, roDir, gitdir.DefaultOpenOptions())
		if err != nil {
			t.Fatalf("Open(read-only storage) failed: %v", err)
		}
		_ = gitdir.Close(roRepo)
	}

	// Opt-in EnableReplacements (`object/replace`) wires replacement lookups onto repo.Objects().
	replDir := filepath.Join(t.TempDir(), "repl.git")
	createMinimalGitDir(t, replDir, "[core]\n\trepositoryformatversion = 0\n\tbare = true\n")
	baseRepo, err := gitdir.Open(ctx, replDir, gitdir.DefaultOpenOptions())
	if err != nil {
		t.Fatal(err)
	}
	origBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("original\n"))
	replBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("replaced\n"))
	if err := baseRepo.RawObjects().Persist(ctx, origBlob, replBlob); err != nil {
		t.Fatal(err)
	}
	replRefName, err := replace.RefName(origBlob.ID())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := baseRepo.RawReferences().Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{
				Name: replRefName,
				New:  reference.SetDirect(replBlob.ID()),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	_ = gitdir.Close(baseRepo)

	optsWithRepl := gitdir.DefaultOpenOptions()
	optsWithRepl.EnableReplacements = true
	replRepo, err := gitdir.Open(ctx, replDir, optsWithRepl)
	if err != nil {
		t.Fatalf("Open(EnableReplacements): %v", err)
	}
	defer func() { _ = gitdir.Close(replRepo) }()

	gotObj, err := replRepo.Objects().Object(ctx, origBlob.ID())
	if err != nil {
		t.Fatalf("Objects().Object(replaced): %v", err)
	}
	gotPayload, err := object.ReadAll(ctx, gotObj)
	if err != nil || string(gotPayload) != "replaced\n" {
		t.Fatalf("replaced payload = (%q, %v), want %q", gotPayload, err, "replaced\n")
	}
}

func TestOpenAdmissionTrustFormatMismatchAndConfinement(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-directory-report-open",
		"REQ-repository-directory-format-before-parts",
		"REQ-repository-directory-format-compat",
		"REQ-repository-directory-ref-environment",
		"REQ-repository-directory-local-path-admission",
		"REQ-repository-directory-ref-admission",
		"REQ-repository-directory-ref-confinement",
		"REQ-repository-directory-open-format-mismatch",
		"REQ-repository-directory-open-outcomes",
	)

	ctx := context.Background()

	// DefaultOpenOptions sets Workspace: wtfs.DefaultOptions().
	if def := gitdir.DefaultOpenOptions(); def.Workspace != wtfs.DefaultOptions() {
		t.Fatalf("DefaultOpenOptions().Workspace = %+v, want %+v", def.Workspace, wtfs.DefaultOptions())
	}

	// 1. Contradictory caller-set layout fields on OpenOptions fail with ErrInvalidRepositoryInput.
	validDir := filepath.Join(t.TempDir(), "valid.git")
	createMinimalGitDir(t, validDir, "[core]\n\trepositoryformatversion = 0\n\tbare = true\n")

	badOptCases := []func(*gitdir.OpenOptions){
		func(o *gitdir.OpenOptions) { o.Objects.CreateDirs = true },
		func(o *gitdir.OpenOptions) { o.Objects.SharedDir = "/other" },
		func(o *gitdir.OpenOptions) { o.References.StorageRoot = "/other" },
		func(o *gitdir.OpenOptions) { o.References.WorktreeDir = "/other" },
		func(o *gitdir.OpenOptions) { o.References.WorktreeID = "wt1" },
		func(o *gitdir.OpenOptions) { o.References.Backend = gitdir.RefBackendReftable },
		func(o *gitdir.OpenOptions) { o.Index.WorktreeID = "wt1" },
	}
	for i, mutate := range badOptCases {
		opts := gitdir.DefaultOpenOptions()
		mutate(&opts)
		if _, err := gitdir.Open(ctx, validDir, opts); !errors.Is(err, gitdir.ErrInvalidRepositoryInput) {
			t.Fatalf("case %d: Open(contradictory opts) = %v, want ErrInvalidRepositoryInput", i, err)
		}
	}

	// Layout.Open rejects non-zero opts.Resolve with ErrInvalidRepositoryInput.
	resolvedValid, err := gitdir.Resolve(ctx, validDir, gitdir.DefaultResolveOptions())
	if err != nil {
		t.Fatal(err)
	}
	nonZeroResolveOpts := gitdir.DefaultOpenOptions()
	nonZeroResolveOpts.Resolve.NoImplicitWorktree = true
	if _, err := resolvedValid.Open(ctx, nonZeroResolveOpts); !errors.Is(err, gitdir.ErrInvalidRepositoryInput) {
		t.Fatalf("Layout.Open(non-zero Resolve) = %v, want ErrInvalidRepositoryInput", err)
	}

	// 2. Layout.Open re-applies Trust BEFORE reading <commonDir>/config when Provenance == ProvenanceWalk,
	// and skips Trust when Provenance == ProvenanceExact (`REQ-repository-directory-report-open`).
	walkDir := filepath.Join(t.TempDir(), "walk-repo")
	walkGit := filepath.Join(walkDir, ".git")
	createMinimalGitDir(t, walkGit, "[core]\n\trepositoryformatversion = 0\n\tbare = false\n")

	walkLayout, err := gitdir.Discover(ctx, walkDir, gitdir.DefaultDiscoverOptions())
	if err != nil {
		t.Fatal(err)
	}
	// Corrupt <commonDir>/config AFTER Discover so if Layout.Open read config before Trust,
	// it would return config.ErrInvalidConfig instead of trustSentinel!
	if err := os.WriteFile(filepath.Join(walkGit, "config"), []byte("[broken ini\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	trustSentinel := errors.New("untrusted on reopen")
	reopenOpts := gitdir.DefaultOpenOptions()
	reopenOpts.Trust = func(_ context.Context, _ gitdir.Candidate) error { return trustSentinel }
	if _, err := walkLayout.Open(ctx, reopenOpts); !errors.Is(err, trustSentinel) {
		t.Fatalf("Layout.Open(ProvenanceWalk) = %v, want trustSentinel before reading config", err)
	}
	if errors.Is(err, config.ErrInvalidConfig) {
		t.Fatal("Layout.Open read local config before re-applying Trust!")
	}

	// Exact provenance does NOT invoke Trust.
	createMinimalGitDir(t, walkGit, "[core]\n\trepositoryformatversion = 0\n\tbare = false\n")
	exactLayout, err := gitdir.Resolve(ctx, walkGit, gitdir.DefaultResolveOptions())
	if err != nil {
		t.Fatal(err)
	}
	exactRepo, err := exactLayout.Open(ctx, reopenOpts)
	if err != nil {
		t.Fatalf("Layout.Open(ProvenanceExact) invoked Trust: %v", err)
	}
	_ = gitdir.Close(exactRepo)

	// 3. Format validated BEFORE opening parts (`REQ-repository-directory-format-before-parts`):
	// Make objects/ a regular executable file (passes recognition, would fail OpenObjects with StorageFailure),
	// and set repositoryformatversion = 2 -> MUST fail with ErrUnsupportedFormat, NOT StorageFailure!
	badFmtBeforeParts := filepath.Join(t.TempDir(), "fmt-before-parts.git")
	if err := os.MkdirAll(filepath.Join(badFmtBeforeParts, "refs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badFmtBeforeParts, "objects"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badFmtBeforeParts, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badFmtBeforeParts, "config"), []byte("[core]\n\trepositoryformatversion = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitdir.Open(ctx, badFmtBeforeParts, gitdir.DefaultOpenOptions()); !errors.Is(err, repository.ErrUnsupportedFormat) {
		t.Fatalf("Open(version 2 with non-dir objects) = %v, want ErrUnsupportedFormat before opening parts", err)
	}

	// 4. CompatObjectFormat rejected when Repository.MappingTable == nil, accepted when supplied (`REQ-repository-directory-format-compat`).
	compatDir := filepath.Join(t.TempDir(), "compat.git")
	createMinimalGitDir(t, compatDir, "[core]\n\trepositoryformatversion = 1\n\tbare = true\n[extensions]\n\tobjectFormat = sha256\n\tcompatObjectFormat = sha1\n")
	if _, err := gitdir.Open(ctx, compatDir, gitdir.DefaultOpenOptions()); !errors.Is(err, repository.ErrUnsupportedFormat) {
		t.Fatalf("Open(compatObjectFormat without MappingTable) = %v, want ErrUnsupportedFormat", err)
	}
	withMappingOpts := gitdir.DefaultOpenOptions()
	mt, err := translate.NewMemoryTable(object.SHA256, "mem")
	if err != nil {
		t.Fatal(err)
	}
	withMappingOpts.Repository.MappingTable = mt
	compatRepo, err := gitdir.Open(ctx, compatDir, withMappingOpts)
	if err != nil {
		t.Fatalf("Open(compatObjectFormat with MappingTable): %v", err)
	}
	_ = gitdir.Close(compatRepo)

	// 5. Invalid RefBackend fails with UnsupportedFormatError naming RefStorageOrigin.Key (defaulting to "RefBackend").
	ovBadOpts := gitdir.DefaultOpenOptions()
	ovBadOpts.RefBackend = gitdir.RefBackend(99)
	var uErr *repository.UnsupportedFormatError
	if _, err := gitdir.Open(ctx, validDir, ovBadOpts); !errors.Is(err, repository.ErrUnsupportedFormat) || !errors.As(err, &uErr) || uErr.Declaration != "RefBackend" {
		t.Fatalf("Open(bad RefBackend, default origin) = %v, want UnsupportedFormatError naming RefBackend", err)
	}
	ovBadOpts.RefStorageOrigin = urlpolicy.Origin{
		Kind:   urlpolicy.OriginEnvironment,
		Source: "GIT_REFERENCE_BACKEND",
		Key:    "GIT_REFERENCE_BACKEND",
	}
	if _, err := gitdir.Open(ctx, validDir, ovBadOpts); !errors.Is(err, repository.ErrUnsupportedFormat) || !errors.As(err, &uErr) || uErr.Declaration != "GIT_REFERENCE_BACKEND" {
		t.Fatalf("Open(bad RefBackend, explicit origin) = %v, want UnsupportedFormatError naming GIT_REFERENCE_BACKEND", err)
	}

	// 6. External & in-worktree payload root admission & confinement:
	// (a) Payload inside worktree root (`../in-wt-refs`) requires URLPolicy consent (without calling Trust!).
	wtPayloadRepo := filepath.Join(realTempDir(t), "wt-payload-repo")
	wtPayloadGit := filepath.Join(wtPayloadRepo, ".git")
	inWTRefs := filepath.Join(wtPayloadRepo, "in-wt-refs")
	createMinimalGitDir(t, wtPayloadGit, "[core]\n\trepositoryformatversion = 1\n\tbare = false\n[extensions]\n\trefStorage = files://../in-wt-refs\n")
	if err := os.MkdirAll(filepath.Join(inWTRefs, "refs", "heads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inWTRefs, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Nil URLPolicy denies with urlpolicy.ErrURLRefused!
	if _, err := gitdir.Open(ctx, wtPayloadGit, gitdir.DefaultOpenOptions()); !errors.Is(err, urlpolicy.ErrURLRefused) {
		t.Fatalf("Open(in-worktree payload, nil URLPolicy) = %v, want urlpolicy.ErrURLRefused", err)
	}

	// Nil TreeSupplier (untyped nil) AND TreeSupplierFunc(nil) AND TreeSupplier returning (nil, nil)
	// fail closed with filetree.ErrOutsideRoot BEFORE touching the external path!
	untypedNilSupplierOpts := gitdir.DefaultOpenOptions()
	untypedNilSupplierOpts.URLPolicy = urlpolicy.AllowAll()
	if _, err := gitdir.Open(ctx, wtPayloadGit, untypedNilSupplierOpts); !errors.Is(err, filetree.ErrOutsideRoot) {
		t.Fatalf("Open(untyped nil TreeSupplier) = %v, want filetree.ErrOutsideRoot", err)
	}

	nilSupplierOpts := gitdir.DefaultOpenOptions()
	nilSupplierOpts.URLPolicy = urlpolicy.AllowAll()
	nilSupplierOpts.TreeSupplier = gitdir.TreeSupplierFunc(nil)
	if _, err := gitdir.Open(ctx, wtPayloadGit, nilSupplierOpts); !errors.Is(err, filetree.ErrOutsideRoot) {
		t.Fatalf("Open(nil TreeSupplierFunc) = %v, want filetree.ErrOutsideRoot", err)
	}

	nilReturnSupplierOpts := gitdir.DefaultOpenOptions()
	nilReturnSupplierOpts.URLPolicy = urlpolicy.AllowAll()
	nilReturnSupplierOpts.TreeSupplier = gitdir.TreeSupplierFunc(func(_ context.Context, _ string) (filetree.Tree, error) {
		return nil, nil
	})
	if _, err := gitdir.Open(ctx, wtPayloadGit, nilReturnSupplierOpts); !errors.Is(err, filetree.ErrOutsideRoot) {
		t.Fatalf("Open((nil, nil) TreeSupplier) = %v, want filetree.ErrOutsideRoot", err)
	}

	// Admitted URLPolicy + custom TreeSupplier opens cleanly WITHOUT calling Trust on the payload root!
	supplierCalled := false
	admittedOpts := gitdir.DefaultOpenOptions()
	admittedOpts.URLPolicy = urlpolicy.PolicyFunc(func(_ context.Context, req urlpolicy.URLCheckRequest) error {
		if req.Origin.Key != "extensions.refStorage" || req.Target != inWTRefs {
			t.Fatalf("unexpected URLCheckRequest: %+v", req)
		}
		return nil
	})
	admittedOpts.Trust = func(_ context.Context, _ gitdir.Candidate) error {
		return errors.New("Trust must NOT be called on payload root or exact Open")
	}
	admittedOpts.TreeSupplier = gitdir.TreeSupplierFunc(func(_ context.Context, root string) (filetree.Tree, error) {
		supplierCalled = true
		return filetree.OpenOS(root, filetree.OSOptions{CreateRoot: false})
	})
	admittedRepo, err := gitdir.Open(ctx, wtPayloadGit, admittedOpts)
	if err != nil {
		t.Fatalf("Open(admitted in-worktree payload): %v", err)
	}
	if !supplierCalled {
		t.Fatal("expected TreeSupplier to be called")
	}
	admittedReg, _ := gitdir.RegistryOf(admittedRepo)
	if admittedReg.URLPolicy() == nil || admittedReg.TreeSupplier() == nil || admittedReg.Trust() == nil {
		t.Fatal("Registry did not retain admission inputs (URLPolicy, TreeSupplier, Trust)")
	}
	_ = gitdir.Close(admittedRepo)

	// (b) Symlinked payload root (both internal and external) refused with filetree.ErrOutsideRoot (`REQ-repository-directory-ref-confinement`)!
	symPayloadGit := filepath.Join(realTempDir(t), "sym-payload.git")
	realTargetRefs := filepath.Join(realTempDir(t), "real-target-refs")
	if err := os.MkdirAll(filepath.Join(realTargetRefs, "refs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realTargetRefs, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	createMinimalGitDir(t, symPayloadGit, "[core]\n\trepositoryformatversion = 1\n\tbare = true\n[extensions]\n\trefStorage = files://sym-refs\n")
	if err := os.Symlink(realTargetRefs, filepath.Join(symPayloadGit, "sym-refs")); err != nil {
		t.Fatal(err)
	}
	allowAllOpts := gitdir.DefaultOpenOptions()
	allowAllOpts.URLPolicy = urlpolicy.AllowAll()
	allowAllOpts.TreeSupplier = gitdir.OSTreeSupplier(fsio.SharedPerm{})
	if _, err := gitdir.Open(ctx, symPayloadGit, allowAllOpts); !errors.Is(err, filetree.ErrOutsideRoot) {
		t.Fatalf("Open(internal symlink payload) = %v, want filetree.ErrOutsideRoot", err)
	}

	// Missing external payload root with nil TreeSupplier fails with filetree.ErrOutsideRoot
	// BEFORE touching disk (rather than ErrNoRepository)!
	missingPayloadPath := filepath.Join(realTempDir(t), "does-not-exist-payload")
	if err := os.WriteFile(filepath.Join(symPayloadGit, "config"), []byte("[core]\n\trepositoryformatversion = 1\n\tbare = true\n[extensions]\n\trefStorage = files://"+strings.ReplaceAll(missingPayloadPath, `\`, `\\`)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	noSupplierOpts := gitdir.DefaultOpenOptions()
	noSupplierOpts.URLPolicy = urlpolicy.AllowAll()
	if _, err := gitdir.Open(ctx, symPayloadGit, noSupplierOpts); !errors.Is(err, filetree.ErrOutsideRoot) {
		t.Fatalf("Open(missing payload with nil TreeSupplier) = %v, want filetree.ErrOutsideRoot before touching disk", err)
	}

	extSymLink := filepath.Join(realTempDir(t), "ext-sym-refs")
	if err := os.Symlink(realTargetRefs, extSymLink); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(symPayloadGit, "config"), []byte("[core]\n\trepositoryformatversion = 1\n\tbare = true\n[extensions]\n\trefStorage = files://"+strings.ReplaceAll(extSymLink, `\`, `\\`)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitdir.Open(ctx, symPayloadGit, allowAllOpts); !errors.Is(err, filetree.ErrOutsideRoot) {
		t.Fatalf("Open(external symlink payload) = %v, want filetree.ErrOutsideRoot", err)
	}

	// (c) Missing payload root and absent real reference-store HEAD fail with repository.ErrNoRepository without creating dirs!
	if err := os.WriteFile(filepath.Join(symPayloadGit, "config"), []byte("[core]\n\trepositoryformatversion = 1\n\tbare = true\n[extensions]\n\trefStorage = files://"+strings.ReplaceAll(missingPayloadPath, `\`, `\\`)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitdir.Open(ctx, symPayloadGit, allowAllOpts); !errors.Is(err, repository.ErrNoRepository) {
		t.Fatalf("Open(missing payload root) = %v, want repository.ErrNoRepository", err)
	}
	if _, stErr := os.Stat(missingPayloadPath); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("Open created missing payload root on disk: %v", stErr)
	}

	// (d) AccessBoundary containment & narrowing: payload outside AccessBoundary fails with filetree.ErrOutsideRoot,
	// and payload inside broader AccessBoundary narrows AccessBoundary to storageRoot!
	broadParent := realTempDir(t)
	confinedSub := filepath.Join(broadParent, "sub-payload")
	if err := os.MkdirAll(filepath.Join(confinedSub, "refs", "heads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(confinedSub, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(symPayloadGit, "HEAD"), []byte(gitdir.DummyRecognitionHead), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(symPayloadGit, "config"), []byte("[core]\n\trepositoryformatversion = 1\n\tbare = true\n[extensions]\n\trefStorage = files://"+strings.ReplaceAll(confinedSub, `\`, `\\`)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	outsideBoundOpts := allowAllOpts
	outsideBoundOpts.References.Files.AccessBoundary = filepath.Join(broadParent, "other-dir")
	if _, err := gitdir.Open(ctx, symPayloadGit, outsideBoundOpts); !errors.Is(err, filetree.ErrOutsideRoot) {
		t.Fatalf("Open(payload outside AccessBoundary) = %v, want filetree.ErrOutsideRoot", err)
	}

	broadBoundOpts := allowAllOpts
	broadBoundOpts.References.Files.AccessBoundary = broadParent
	narrowedRepo, err := gitdir.Open(ctx, symPayloadGit, broadBoundOpts)
	if err != nil {
		t.Fatalf("Open(payload inside broader AccessBoundary): %v", err)
	}
	// Verify AccessBoundary was narrowed to confinedSub (not left at broadParent):
	// a symlinked loose ref inside confinedSub pointing to broadParent/outside-ref MUST be blocked!
	outsideRefTarget := filepath.Join(broadParent, "outside-ref")
	if err := os.WriteFile(outsideRefTarget, []byte("1111111111111111111111111111111111111111\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideRefTarget, filepath.Join(confinedSub, "refs", "heads", "escaped")); err != nil {
		t.Fatal(err)
	}
	if _, err := narrowedRepo.References().Lookup(ctx, reference.MustNewName("refs/heads/escaped")); err == nil {
		t.Fatal("expected symlink escaping narrowed storageRoot into broader AccessBoundary to fail")
	}
	_ = gitdir.Close(narrowedRepo)

	// Payload root exists, <gitDir>/HEAD has DummyRecognitionHead, but payload root lacks real HEAD -> ErrNoRepository!
	headlessPayload := filepath.Join(realTempDir(t), "headless-payload")
	if err := os.MkdirAll(filepath.Join(headlessPayload, "refs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(symPayloadGit, "HEAD"), []byte(gitdir.DummyRecognitionHead), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(symPayloadGit, "config"), []byte("[core]\n\trepositoryformatversion = 1\n\tbare = true\n[extensions]\n\trefStorage = files://"+strings.ReplaceAll(headlessPayload, `\`, `\\`)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitdir.Open(ctx, symPayloadGit, allowAllOpts); !errors.Is(err, repository.ErrNoRepository) {
		t.Fatalf("Open(payload lacking real HEAD) = %v, want repository.ErrNoRepository", err)
	}

	// Reftable stack exists without real HEAD record -> ErrNoRepository!
	headlessReftableGit := filepath.Join(realTempDir(t), "headless-reftable.git")
	createMinimalGitDir(t, headlessReftableGit, "[core]\n\trepositoryformatversion = 1\n\tbare = true\n[extensions]\n\trefStorage = reftable\n")
	if err := os.WriteFile(filepath.Join(headlessReftableGit, "HEAD"), []byte(gitdir.DummyRecognitionHead), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(headlessReftableGit, "reftable"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := gitdir.Open(ctx, headlessReftableGit, gitdir.DefaultOpenOptions()); !errors.Is(err, repository.ErrNoRepository) {
		t.Fatalf("Open(reftable lacking real HEAD) = %v, want repository.ErrNoRepository", err)
	}

	// 7. Hash-format disagreement across parts fails with repository.ErrInconsistentParts (`REQ-repository-directory-open-format-mismatch`).
	// (a) SHA-1 repository format with 64-hex SHA-256 shallow file.
	mismatchObjDir := filepath.Join(t.TempDir(), "mismatch-obj.git")
	createMinimalGitDir(t, mismatchObjDir, "[core]\n\trepositoryformatversion = 0\n\tbare = true\n")
	if err := os.WriteFile(filepath.Join(mismatchObjDir, "shallow"), []byte(strings.Repeat("a", 64)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitdir.Open(ctx, mismatchObjDir, gitdir.DefaultOpenOptions()); !errors.Is(err, repository.ErrInconsistentParts) {
		t.Fatalf("Open(SHA-1 config + SHA-256 shallow) = %v, want repository.ErrInconsistentParts", err)
	}

	// (b) SHA-256 repository format with SHA-1 reftable stack.
	mismatchRefDir := filepath.Join(t.TempDir(), "mismatch-ref.git")
	createMinimalGitDir(t, mismatchRefDir, "[core]\n\trepositoryformatversion = 1\n\tbare = true\n[extensions]\n\tobjectFormat = sha256\n\trefStorage = reftable\n")
	if err := os.WriteFile(filepath.Join(mismatchRefDir, "HEAD"), []byte(gitdir.DummyRecognitionHead), 0o644); err != nil {
		t.Fatal(err)
	}
	initReftableStackWithHead(t, filepath.Join(mismatchRefDir, "reftable"), object.SHA1, "refs/heads/main")
	if _, err := gitdir.Open(ctx, mismatchRefDir, gitdir.DefaultOpenOptions()); !errors.Is(err, repository.ErrInconsistentParts) {
		t.Fatalf("Open(SHA-256 config + SHA-1 reftable) = %v, want repository.ErrInconsistentParts", err)
	}
}

func TestOpenReadOnlyProperty(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		ctx := context.Background()

		// DefaultOpenOptions sets Workspace: wtfs.DefaultOptions().
		if def := gitdir.DefaultOpenOptions(); def.Workspace != wtfs.DefaultOptions() {
			t.Fatalf("DefaultOpenOptions().Workspace = %+v, want %+v", def.Workspace, wtfs.DefaultOptions())
		}
		useSHA256 := rapid.Bool().Draw(rt, "useSHA256")
		useReftable := rapid.Bool().Draw(rt, "useReftable")
		isBare := rapid.Bool().Draw(rt, "isBare")

		format := object.SHA1
		if useSHA256 {
			format = object.SHA256
		}
		backend := gitdir.RefBackendFiles
		if useReftable {
			backend = gitdir.RefBackendReftable
		}

		root := t.TempDir()
		gitDir := filepath.Join(root, "repo", ".git")
		if isBare {
			gitDir = filepath.Join(root, "bare.git")
		}
		bareStr := "false"
		if isBare {
			bareStr = "true"
		}
		cfg := "[core]\n\trepositoryformatversion = 1\n\tbare = " + bareStr +
			"\n[extensions]\n\tobjectFormat = " + format.String() +
			"\n\trefStorage = " + backend.String() + "\n"
		createMinimalGitDir(t, gitDir, cfg)
		if useReftable {
			if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte(gitdir.DummyRecognitionHead), 0o644); err != nil {
				rt.Fatal(err)
			}
			initReftableStackWithHead(t, filepath.Join(gitDir, "reftable"), format, "refs/heads/main")
		}

		repo, err := gitdir.Open(ctx, gitDir, gitdir.DefaultOpenOptions())
		if err != nil {
			rt.Fatalf("Open(%s, %s, bare=%v): %v", format, backend, isBare, err)
		}
		if repo.Format() != format {
			rt.Fatalf("Format() = %v, want %v", repo.Format(), format)
		}
		mainWT, err := repo.Worktree(ctx)
		if err != nil {
			rt.Fatalf("Worktree: %v", err)
		}
		if isBare && mainWT != nil {
			rt.Fatalf("expected nil main worktree for bare repo, got %+v", mainWT)
		}
		if !isBare && mainWT == nil {
			rt.Fatal("expected non-nil main worktree for non-bare repo")
		}
		if err := gitdir.Close(repo); err != nil {
			rt.Fatalf("Close: %v", err)
		}
	})
}

func TestBindRepositoryDecoratesWorktreeReferencesAndObjects(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	root := t.TempDir()
	mainPath := filepath.Join(root, "main-wt")
	commonDir := filepath.Join(mainPath, ".git")
	createMinimalGitDir(t, commonDir, "[core]\n\trepositoryformatversion = 0\n\tbare = false\n")

	wt1Path := filepath.Join(root, "wt1")
	wt1Reg := filepath.Join(commonDir, "worktrees", "wt1")
	if err := os.MkdirAll(wt1Path, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wt1Reg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt1Reg, "gitdir"), []byte(filepath.Join(wt1Path, ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt1Reg, "commondir"), []byte("../..\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt1Reg, "HEAD"), []byte("ref: refs/heads/wt1-branch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt1Path, ".git"), []byte("gitdir: "+wt1Reg+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Seed held blobs, branches, and a replacement ref via a bootstrap open.
	bootRepo, err := gitdir.Open(ctx, commonDir, gitdir.DefaultOpenOptions())
	if err != nil {
		t.Fatal(err)
	}
	origBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("orig-body\n"))
	replBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("repl-body\n"))
	if err := bootRepo.RawObjects().Persist(ctx, origBlob, replBlob); err != nil {
		t.Fatal(err)
	}
	replRefName, err := replace.RefName(origBlob.ID())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bootRepo.RawReferences().Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: reference.MustNewName("refs/heads/main"), New: reference.SetDirect(origBlob.ID())},
			{Name: reference.MustNewName("refs/heads/wt1-branch"), New: reference.SetDirect(origBlob.ID())},
			{Name: replRefName, New: reference.SetDirect(replBlob.ID())},
		},
	}); err != nil {
		t.Fatal(err)
	}
	_ = gitdir.Close(bootRepo)

	openOpts := gitdir.DefaultOpenOptions()
	openOpts.EnableReplacements = true
	repo, err := gitdir.Open(ctx, commonDir, openOpts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = gitdir.Close(repo) }()

	unheldID, err := object.ParseID(object.SHA1, "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef")
	if err != nil {
		t.Fatal(err)
	}

	mainWT, err := repo.Worktree(ctx)
	if err != nil || mainWT == nil {
		t.Fatalf("repo.Worktree = (%v, %v)", mainWT, err)
	}
	linkedWTs, err := repo.Worktrees(ctx)
	if err != nil || len(linkedWTs) != 1 {
		t.Fatalf("repo.Worktrees = (%d, %v)", len(linkedWTs), err)
	}
	linkedWT := linkedWTs[0]

	// 1. Both mainWT.References().Update and linkedWT.References().Update MUST reject unheld targets with repository.ErrUnheldTarget!
	for label, wtRefs := range map[string]reference.Store{
		"main":   mainWT.References(),
		"linked": linkedWT.References(),
	} {
		_, uErr := wtRefs.Update(ctx, reference.Batch{
			Updates: []reference.Update{
				{Name: reference.MustNewName("refs/heads/unheld-test"), New: reference.SetDirect(unheldID)},
			},
		})
		if !errors.Is(uErr, repository.ErrUnheldTarget) {
			t.Fatalf("%s wt.References().Update(unheld) = %v, want repository.ErrUnheldTarget", label, uErr)
		}
	}

	// 2. Both mainWT.References().Update and linkedWT.References().Update MUST enforce ErrCheckedOutBranch!
	if _, err := mainWT.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: reference.MustNewName("refs/heads/main"), New: reference.Delete()},
		},
	}); !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("mainWT delete checked-out refs/heads/main = %v, want repository.ErrCheckedOutBranch", err)
	}
	if _, err := linkedWT.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: reference.MustNewName("refs/heads/wt1-branch"), New: reference.Delete()},
		},
	}); !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("linkedWT delete checked-out refs/heads/wt1-branch = %v, want repository.ErrCheckedOutBranch", err)
	}

	// 3. Both mainWT.Objects() and linkedWT.Objects() MUST serve replacements when EnableReplacements: true!
	for label, wtObjs := range map[string]object.Store{
		"main":   mainWT.Objects(),
		"linked": linkedWT.Objects(),
	} {
		got, oErr := wtObjs.Object(ctx, origBlob.ID())
		if oErr != nil {
			t.Fatalf("%s wt.Objects().Object: %v", label, oErr)
		}
		payload, rErr := object.ReadAll(ctx, got)
		if rErr != nil || string(payload) != "repl-body\n" {
			t.Fatalf("%s wt.Objects() payload = (%q, %v), want %q", label, payload, rErr, "repl-body\n")
		}
	}
}

func TestLayoutOpenPreConfigTrustCandidateAndPostTrustRevalidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// (a) Untrusted repo with core.worktree = /safe/path in .git/config CANNOT spoof TrustFunc during Layout.Open!
	spoofRoot := realTempDir(t)
	untrustedDir := filepath.Join(spoofRoot, "untrusted-dir")
	safeDir := filepath.Join(spoofRoot, "safe-dir")
	if err := os.MkdirAll(safeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	untrustedGit := filepath.Join(untrustedDir, ".git")
	createMinimalGitDir(t, untrustedGit, "[core]\n\trepositoryformatversion = 0\n\tbare = false\n\tworktree = "+strings.ReplaceAll(safeDir, `\`, `\\`)+"\n")

	discLayout, err := gitdir.Discover(ctx, untrustedDir, gitdir.DefaultDiscoverOptions())
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if discLayout.WorktreeRoot != safeDir || discLayout.DiscoveredDir != untrustedDir || discLayout.InPlaceDiscovery {
		t.Fatalf("unexpected discLayout = %+v", discLayout)
	}

	var observedCand gitdir.Candidate
	trustErr := errors.New("untrusted worktree root")
	trustCheckOpts := gitdir.DefaultOpenOptions()
	trustCheckOpts.Trust = func(_ context.Context, cand gitdir.Candidate) error {
		observedCand = cand
		if cand.WorktreeRoot == safeDir {
			return nil // Spoof would bypass trust if Layout.Open passed post-config WorktreeRoot!
		}
		return trustErr
	}
	if _, err := discLayout.Open(ctx, trustCheckOpts); !errors.Is(err, trustErr) {
		t.Fatalf("Layout.Open(spoofed core.worktree) = %v, want trustErr", err)
	}
	if observedCand.WorktreeRoot != untrustedDir || observedCand.IsBare || observedCand.InPlaceDiscovery {
		t.Fatalf("Layout.Open pre-config Candidate = %+v, want WorktreeRoot=%q IsBare=false InPlaceDiscovery=false", observedCand, untrustedDir)
	}

	// (b) Symlinked .git -> /admin/repo-dir with core.bare = true keeps InPlaceDiscovery == false on Layout.Open!
	symRoot := realTempDir(t)
	adminRepoDir := filepath.Join(symRoot, "admin", "repo-dir")
	containingWorkDir := filepath.Join(symRoot, "work")
	if err := os.MkdirAll(containingWorkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	createMinimalGitDir(t, adminRepoDir, "[core]\n\trepositoryformatversion = 0\n\tbare = true\n")
	if err := os.Symlink(adminRepoDir, filepath.Join(containingWorkDir, ".git")); err != nil {
		t.Fatal(err)
	}

	symLayout, err := gitdir.Discover(ctx, containingWorkDir, gitdir.DefaultDiscoverOptions())
	if err != nil {
		t.Fatalf("Discover(symlinked .git): %v", err)
	}
	if symLayout.InPlaceDiscovery || symLayout.DiscoveredDir != containingWorkDir || !symLayout.Bare || symLayout.WorktreeRoot != "" {
		t.Fatalf("unexpected symLayout = %+v", symLayout)
	}

	var symObservedCand gitdir.Candidate
	symOpenOpts := gitdir.DefaultOpenOptions()
	symOpenOpts.Trust = func(_ context.Context, cand gitdir.Candidate) error {
		symObservedCand = cand
		return nil
	}
	symRepo, err := symLayout.Open(ctx, symOpenOpts)
	if err != nil {
		t.Fatalf("symLayout.Open: %v", err)
	}
	_ = gitdir.Close(symRepo)
	if symObservedCand.InPlaceDiscovery || symObservedCand.IsBare || symObservedCand.WorktreeRoot != containingWorkDir {
		t.Fatalf("symLayout.Open Candidate = %+v, want InPlaceDiscovery=false IsBare=false WorktreeRoot=%q", symObservedCand, containingWorkDir)
	}

	// (c) Post-trust revalidation on Layout.Open: changed core.bare and invalid config.worktree syntax are revalidated!
	revalRoot := filepath.Join(realTempDir(t), "reval-repo")
	revalGit := filepath.Join(revalRoot, ".git")
	createMinimalGitDir(t, revalGit, "[core]\n\trepositoryformatversion = 1\n\tbare = false\n[extensions]\n\tworktreeConfig = true\n")
	revalLayout, err := gitdir.Discover(ctx, revalRoot, gitdir.DefaultDiscoverOptions())
	if err != nil {
		t.Fatal(err)
	}
	if revalLayout.Bare || revalLayout.WorktreeRoot != revalRoot {
		t.Fatalf("initial revalLayout = %+v", revalLayout)
	}

	// Flip core.bare = true in .git/config after Discover -> Layout.Open must recompute Bare=true, WorktreeRoot=""!
	if err := os.WriteFile(filepath.Join(revalGit, "config"), []byte("[core]\n\trepositoryformatversion = 1\n\tbare = true\n[extensions]\n\tworktreeConfig = true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	revalRepo, err := revalLayout.Open(ctx, gitdir.DefaultOpenOptions())
	if err != nil {
		t.Fatalf("revalLayout.Open(after bare=true): %v", err)
	}
	revalOpenedLayout, _ := gitdir.LayoutOf(revalRepo)
	if !revalOpenedLayout.Bare || revalOpenedLayout.WorktreeRoot != "" {
		t.Fatalf("revalidated LayoutOf = %+v, want Bare=true WorktreeRoot=empty", revalOpenedLayout)
	}
	_ = gitdir.Close(revalRepo)

	// Corrupt config.worktree syntax -> Layout.Open must fail with config.ErrInvalidConfig!
	if err := os.WriteFile(filepath.Join(revalGit, "config.worktree"), []byte("[broken worktree ini\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := revalLayout.Open(ctx, gitdir.DefaultOpenOptions()); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("revalLayout.Open(broken config.worktree) = %v, want config.ErrInvalidConfig", err)
	}
}

func TestReftableRawHeadSignatureAndBrokenWorktreeHeadProtection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Reftable null-OID direct HEAD opens cleanly and is repairable via batch!
	nullRTGit := filepath.Join(t.TempDir(), "null-head-reftable.git")
	createMinimalGitDir(t, nullRTGit, "[core]\n\trepositoryformatversion = 1\n\tbare = true\n[extensions]\n\trefStorage = reftable\n")
	if err := os.WriteFile(filepath.Join(nullRTGit, "HEAD"), []byte(gitdir.DummyRecognitionHead), 0o644); err != nil {
		t.Fatal(err)
	}
	nullOID, err := object.SHA1.NullID()
	if err != nil {
		t.Fatal(err)
	}
	writeRawReftableRecord(t, filepath.Join(nullRTGit, "reftable"), object.SHA1, reftable.RefRecord{
		Name:        "HEAD",
		UpdateIndex: 1,
		Type:        reftable.RefTypeDirect,
		ID:          nullOID,
	})

	nullRTRepo, err := gitdir.Open(ctx, nullRTGit, gitdir.DefaultOpenOptions())
	if err != nil {
		t.Fatalf("Open(reftable null-OID HEAD): %v", err)
	}
	if _, err := nullRTRepo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{
				Name:    reference.MustNewName("HEAD"),
				New:     reference.SetSymbolic(reference.MustNewName("refs/heads/repaired")),
				NoDeref: true,
			},
		},
	}); err != nil {
		t.Fatalf("repair reftable null-OID HEAD: %v", err)
	}
	_ = gitdir.Close(nullRTRepo)

	// 2. Reftable Symbolic("HEAD") (target not starting with "refs/") is rejected with repository.ErrNoRepository!
	badSymRTGit := filepath.Join(t.TempDir(), "badsym-reftable.git")
	createMinimalGitDir(t, badSymRTGit, "[core]\n\trepositoryformatversion = 1\n\tbare = true\n[extensions]\n\trefStorage = reftable\n")
	if err := os.WriteFile(filepath.Join(badSymRTGit, "HEAD"), []byte(gitdir.DummyRecognitionHead), 0o644); err != nil {
		t.Fatal(err)
	}
	writeRawReftableRecord(t, filepath.Join(badSymRTGit, "reftable"), object.SHA1, reftable.RefRecord{
		Name:        "HEAD",
		UpdateIndex: 1,
		Type:        reftable.RefTypeSymbolic,
		Target:      "HEAD",
	})
	if _, err := gitdir.Open(ctx, badSymRTGit, gitdir.DefaultOpenOptions()); !errors.Is(err, repository.ErrNoRepository) {
		t.Fatalf("Open(reftable Symbolic(HEAD)) = %v, want repository.ErrNoRepository", err)
	}

	// 3. Non-bare broken .git/HEAD (both direct all-zero HEAD and symref to corrupt loose ref)
	// preserves wt.HeadRef() == "HEAD", allows unrelated batch updates, and protects HEAD / checked-out branch!
	brokenWTDir := filepath.Join(t.TempDir(), "broken-wt")
	brokenWTGit := filepath.Join(brokenWTDir, ".git")
	createMinimalGitDir(t, brokenWTGit, "[core]\n\trepositoryformatversion = 0\n\tbare = false\n")
	if err := os.WriteFile(filepath.Join(brokenWTGit, "HEAD"), []byte("ref: refs/heads/corrupt-branch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(brokenWTGit, "refs", "heads", "corrupt-branch"), []byte("not-a-valid-oid\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	brokenWTRepo, err := gitdir.Open(ctx, brokenWTGit, gitdir.DefaultOpenOptions())
	if err != nil {
		t.Fatalf("Open(non-bare with corrupt checked-out branch): %v", err)
	}
	defer func() { _ = gitdir.Close(brokenWTRepo) }()

	wt, err := brokenWTRepo.Worktree(ctx)
	if err != nil || wt == nil {
		t.Fatalf("Worktree() = (%v, %v)", wt, err)
	}
	if wt.HeadRef().String() != "HEAD" {
		t.Fatalf("wt.HeadRef() = %q, want HEAD", wt.HeadRef())
	}

	blob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("ok\n"))
	if err := brokenWTRepo.RawObjects().Persist(ctx, blob); err != nil {
		t.Fatal(err)
	}
	// Updating an unrelated ref succeeds cleanly without failing on ErrCorrupt in snapshotCheckedOut!
	if _, err := brokenWTRepo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: reference.MustNewName("refs/heads/unrelated"), New: reference.SetDirect(blob.ID())},
		},
	}); err != nil {
		t.Fatalf("update unrelated ref while checked-out branch is corrupt: %v", err)
	}
	// Deleting the corrupt checked-out branch is STILL refused with ErrCheckedOutBranch!
	if _, err := brokenWTRepo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: reference.MustNewName("refs/heads/corrupt-branch"), New: reference.Delete()},
		},
	}); !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("delete corrupt checked-out branch = %v, want repository.ErrCheckedOutBranch", err)
	}

	// Also verify direct all-zero .git/HEAD on non-bare worktree keeps wt.HeadRef() == "HEAD" and protects HEAD!
	if err := os.WriteFile(filepath.Join(brokenWTGit, "HEAD"), []byte(strings.Repeat("0", 40)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wtNullHead, err := brokenWTRepo.Worktree(ctx)
	if err != nil || wtNullHead == nil || wtNullHead.HeadRef().String() != "HEAD" {
		t.Fatalf("Worktree(all-zero HEAD) = (%v, %v), want HeadRef=HEAD", wtNullHead, err)
	}
	if _, err := brokenWTRepo.References().Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{Name: reference.MustNewName("HEAD"), New: reference.Delete()},
		},
	}); !errors.Is(err, repository.ErrCheckedOutBranch) {
		t.Fatalf("delete broken direct HEAD = %v, want repository.ErrCheckedOutBranch", err)
	}
}

func TestAbsoluteAdminSymlinkPayloadExactRevalidationAndAccessBoundarySymlinkEscape(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Absolute refStorage payload traversing a symlink inside CommonDir (`files://<commonDir>/escape/missing`
	// where `<commonDir>/escape -> /outside`) MUST fail immediately with filetree.ErrOutsideRoot (not ErrNoRepository)!
	adminRoot := realTempDir(t)
	outsideTarget := filepath.Join(adminRoot, "outside-unconsented")
	if err := os.MkdirAll(outsideTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	absAdminGit := filepath.Join(adminRoot, "repo.git")
	absEscapeMissing := filepath.Join(absAdminGit, "escape", "missing")
	createMinimalGitDir(t, absAdminGit, "[core]\n\trepositoryformatversion = 1\n\tbare = true\n[extensions]\n\trefStorage = files://"+strings.ReplaceAll(absEscapeMissing, `\`, `\\`)+"\n")
	if err := os.Symlink(outsideTarget, filepath.Join(absAdminGit, "escape")); err != nil {
		t.Fatal(err)
	}
	var outErr *filetree.OutsideRootError
	if _, err := gitdir.Open(ctx, absAdminGit, gitdir.DefaultOpenOptions()); !errors.Is(err, filetree.ErrOutsideRoot) || !errors.As(err, &outErr) || outErr.Path != filepath.Join(absAdminGit, "escape") {
		t.Fatalf("Open(absolute <commonDir>/escape/missing symlink) = %v (outErr=%+v), want OutsideRootError naming symlink component %q", err, outErr, filepath.Join(absAdminGit, "escape"))
	}
	// Also verify when core.worktree = <commonDir>/subwt makes <commonDir>/subwt/escape/missing !inAdmin:
	// admin symlink traversal MUST reject with filetree.ErrOutsideRoot BEFORE URLPolicy (which is nil and would return ErrURLRefused)!
	subWT := filepath.Join(absAdminGit, "subwt")
	if err := os.MkdirAll(subWT, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideTarget, filepath.Join(subWT, "escape")); err != nil {
		t.Fatal(err)
	}
	subWTEscape := filepath.Join(subWT, "escape", "missing")
	if err := os.WriteFile(filepath.Join(absAdminGit, "config"), []byte("[core]\n\trepositoryformatversion = 1\n\tbare = false\n\tworktree = "+strings.ReplaceAll(subWT, `\`, `\\`)+"\n[extensions]\n\trefStorage = files://"+strings.ReplaceAll(subWTEscape, `\`, `\\`)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitdir.Open(ctx, absAdminGit, gitdir.DefaultOpenOptions()); !errors.Is(err, filetree.ErrOutsideRoot) {
		t.Fatalf("Open(absolute <commonDir>/subwt/escape/missing symlink) = %v, want filetree.ErrOutsideRoot before URLPolicy", err)
	}

	// 2. Exact Resolve(ctx, gitDir, DefaultResolveOptions()) with core.worktree = wt-old followed by editing
	// <gitDir>/config to core.bare = true or core.worktree = wt-new revalidates Bare and WorktreeRoot on Layout.Open!
	exactRevalRoot := realTempDir(t)
	wtOld := filepath.Join(exactRevalRoot, "wt-old")
	wtNew := filepath.Join(exactRevalRoot, "wt-new")
	for _, d := range []string{wtOld, wtNew} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	exactAdmin := filepath.Join(exactRevalRoot, "admin.git")
	createMinimalGitDir(t, exactAdmin, "[core]\n\trepositoryformatversion = 0\n\tbare = false\n\tworktree = "+strings.ReplaceAll(wtOld, `\`, `\\`)+"\n")

	exactLayout, err := gitdir.Resolve(ctx, exactAdmin, gitdir.DefaultResolveOptions())
	if err != nil {
		t.Fatalf("Resolve(core.worktree = wt-old): %v", err)
	}
	if exactLayout.WorktreeRoot != wtOld || exactLayout.WorktreeOverride != "" {
		t.Fatalf("initial exactLayout = %+v, want WorktreeRoot=%q WorktreeOverride=empty", exactLayout, wtOld)
	}

	// Edit <gitDir>/config to core.worktree = wt-new -> Layout.Open must report WorktreeRoot == wtNew!
	if err := os.WriteFile(filepath.Join(exactAdmin, "config"), []byte("[core]\n\trepositoryformatversion = 0\n\tbare = false\n\tworktree = "+strings.ReplaceAll(wtNew, `\`, `\\`)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	repoNewWT, err := exactLayout.Open(ctx, gitdir.DefaultOpenOptions())
	if err != nil {
		t.Fatalf("exactLayout.Open(core.worktree = wt-new): %v", err)
	}
	gotNewWTLayout, _ := gitdir.LayoutOf(repoNewWT)
	if gotNewWTLayout.WorktreeRoot != wtNew || gotNewWTLayout.Bare {
		t.Fatalf("LayoutOf(core.worktree = wt-new) = %+v, want WorktreeRoot=%q Bare=false", gotNewWTLayout, wtNew)
	}
	_ = gitdir.Close(repoNewWT)

	// Edit <gitDir>/config to core.bare = true -> Layout.Open must report Bare == true, WorktreeRoot == ""!
	if err := os.WriteFile(filepath.Join(exactAdmin, "config"), []byte("[core]\n\trepositoryformatversion = 0\n\tbare = true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	repoBare, err := exactLayout.Open(ctx, gitdir.DefaultOpenOptions())
	if err != nil {
		t.Fatalf("exactLayout.Open(core.bare = true): %v", err)
	}
	gotBareLayout, _ := gitdir.LayoutOf(repoBare)
	if !gotBareLayout.Bare || gotBareLayout.WorktreeRoot != "" {
		t.Fatalf("LayoutOf(core.bare = true) = %+v, want Bare=true WorktreeRoot=empty", gotBareLayout)
	}
	_ = gitdir.Close(repoBare)

	// NUL byte in manual Layout.WorktreeOverride fails with ErrInvalidRepositoryInput.
	nulOverrideLayout := exactLayout
	nulOverrideLayout.WorktreeOverride = "bad\x00override"
	if _, err := nulOverrideLayout.Open(ctx, gitdir.DefaultOpenOptions()); !errors.Is(err, gitdir.ErrInvalidRepositoryInput) {
		t.Fatalf("Layout.Open(NUL WorktreeOverride) = %v, want ErrInvalidRepositoryInput", err)
	}

	// 3. Symlink inside AccessBoundary pointing outside AccessBoundary to a missing leaf
	// (`files:///admitted/sym-escape/missing`) fails with filetree.ErrOutsideRoot (not ErrNoRepository),
	// AND custom TreeSupplier runs BEFORE host OS probing!
	boundBase := realTempDir(t)
	admittedDir := filepath.Join(boundBase, "admitted")
	outsideEscapeDir := filepath.Join(boundBase, "escaped-outside")
	for _, d := range []string{admittedDir, outsideEscapeDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outsideEscapeDir, filepath.Join(admittedDir, "sym-escape")); err != nil {
		t.Fatal(err)
	}
	escapeLeaf := filepath.Join(admittedDir, "sym-escape", "missing")
	boundGit := filepath.Join(boundBase, "bound.git")
	createMinimalGitDir(t, boundGit, "[core]\n\trepositoryformatversion = 1\n\tbare = true\n[extensions]\n\trefStorage = files://"+strings.ReplaceAll(escapeLeaf, `\`, `\\`)+"\n")

	// (a) Custom TreeSupplier refusal runs BEFORE checkPayloadWithinAccessBoundary probes host OS!
	supplierErr := errors.New("supplier rejected before host OS probe")
	preProbeOpts := gitdir.DefaultOpenOptions()
	preProbeOpts.URLPolicy = urlpolicy.AllowAll()
	preProbeOpts.References.Files.AccessBoundary = admittedDir
	preProbeOpts.TreeSupplier = gitdir.TreeSupplierFunc(func(_ context.Context, _ string) (filetree.Tree, error) {
		return nil, supplierErr
	})
	if _, err := gitdir.Open(ctx, boundGit, preProbeOpts); !errors.Is(err, supplierErr) {
		t.Fatalf("Open(TreeSupplier rejection before host probe) = %v, want supplierErr", err)
	}

	// (b) Both OSTreeSupplier AND a custom TreeSupplier returning ErrNoEntry reject /admitted/sym-escape/missing
	// with filetree.ErrOutsideRoot rather than ErrNoRepository!
	osSupplierBoundOpts := gitdir.DefaultOpenOptions()
	osSupplierBoundOpts.URLPolicy = urlpolicy.AllowAll()
	osSupplierBoundOpts.References.Files.AccessBoundary = admittedDir
	osSupplierBoundOpts.TreeSupplier = gitdir.OSTreeSupplier(fsio.SharedPerm{})
	if _, err := gitdir.Open(ctx, boundGit, osSupplierBoundOpts); !errors.Is(err, filetree.ErrOutsideRoot) {
		t.Fatalf("Open(OSTreeSupplier + sym-escape/missing) = %v, want filetree.ErrOutsideRoot", err)
	}

	noEntrySupplierBoundOpts := osSupplierBoundOpts
	noEntrySupplierBoundOpts.TreeSupplier = gitdir.TreeSupplierFunc(func(_ context.Context, root string) (filetree.Tree, error) {
		return nil, &filetree.NoEntryError{Path: root, Reason: "missing"}
	})
	if _, err := gitdir.Open(ctx, boundGit, noEntrySupplierBoundOpts); !errors.Is(err, filetree.ErrOutsideRoot) {
		t.Fatalf("Open(NoEntry TreeSupplier + sym-escape/missing outside AccessBoundary) = %v, want filetree.ErrOutsideRoot", err)
	}

	// 4. Unpaired RefStoragePayload / RefStorageOrigin without RefBackend fails with ErrInvalidRepositoryInput.
	badOverrideOpts := gitdir.DefaultOpenOptions()
	badOverrideOpts.RefStoragePayload = opt.Of("/tmp/ext-refs")
	if _, err := gitdir.Open(ctx, boundGit, badOverrideOpts); !errors.Is(err, gitdir.ErrInvalidRepositoryInput) {
		t.Fatalf("Open(RefStoragePayload without RefBackend) = %v, want ErrInvalidRepositoryInput", err)
	}
	badOriginOpts := gitdir.DefaultOpenOptions()
	badOriginOpts.RefStorageOrigin = urlpolicy.Origin{Key: "GIT_REFERENCE_BACKEND"}
	if _, err := gitdir.Open(ctx, boundGit, badOriginOpts); !errors.Is(err, gitdir.ErrInvalidRepositoryInput) {
		t.Fatalf("Open(RefStorageOrigin without RefBackend) = %v, want ErrInvalidRepositoryInput", err)
	}

	// 5. Zero-value OpenOptions{} defaults Repository.ImplicitHead to "HEAD" so ResolveImplicitHead works.
	zeroOpenGit := filepath.Join(boundBase, "zero-open.git")
	createMinimalGitDir(t, zeroOpenGit, "[core]\n\trepositoryformatversion = 0\n\tbare = true\n")
	zeroRepo, err := gitdir.Open(ctx, zeroOpenGit, gitdir.OpenOptions{})
	if err != nil {
		t.Fatalf("Open(OpenOptions{}): %v", err)
	}
	if zeroRepo.ImplicitHead().String() != "HEAD" {
		t.Fatalf("zeroRepo.ImplicitHead() = %q, want HEAD", zeroRepo.ImplicitHead())
	}
	resHead, err := zeroRepo.ResolveImplicitHead(ctx, "test")
	if err != nil || !resHead.IsSymbolic() || resHead.Target().String() != "refs/heads/main" {
		t.Fatalf("zeroRepo.ResolveImplicitHead = (%+v, %v), want ref: refs/heads/main", resHead, err)
	}
	_ = gitdir.Close(zeroRepo)

	// 6. Symlink cycle (`a -> b`, `b -> a`) in OSTreeSupplier and external payload root returns filetree.ErrOutsideRoot.
	loopA := filepath.Join(boundBase, "loop-a")
	loopB := filepath.Join(boundBase, "loop-b")
	if err := os.Symlink(loopB, loopA); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(loopA, loopB); err != nil {
		t.Fatal(err)
	}
	if _, err := gitdir.OSTreeSupplier(fsio.SharedPerm{}).OpenTree(ctx, loopA); !errors.Is(err, filetree.ErrOutsideRoot) {
		t.Fatalf("OSTreeSupplier(symlink cycle) = %v, want filetree.ErrOutsideRoot", err)
	}
	loopGit := filepath.Join(boundBase, "loop-payload.git")
	createMinimalGitDir(t, loopGit, "[core]\n\trepositoryformatversion = 1\n\tbare = true\n[extensions]\n\trefStorage = files://"+strings.ReplaceAll(loopA, `\`, `\\`)+"\n")
	loopOpts := gitdir.DefaultOpenOptions()
	loopOpts.URLPolicy = urlpolicy.AllowAll()
	loopOpts.TreeSupplier = gitdir.OSTreeSupplier(fsio.SharedPerm{})
	if _, err := gitdir.Open(ctx, loopGit, loopOpts); !errors.Is(err, filetree.ErrOutsideRoot) {
		t.Fatalf("Open(symlink-cycle payload via OSTreeSupplier) = %v, want filetree.ErrOutsideRoot", err)
	}
	loopNoEntryOpts := loopOpts
	loopNoEntryOpts.TreeSupplier = gitdir.TreeSupplierFunc(func(_ context.Context, root string) (filetree.Tree, error) {
		return nil, &filetree.NoEntryError{Path: root, Reason: "missing"}
	})
	if _, err := gitdir.Open(ctx, loopGit, loopNoEntryOpts); !errors.Is(err, filetree.ErrOutsideRoot) {
		t.Fatalf("Open(symlink-cycle payload via custom TreeSupplier) = %v, want filetree.ErrOutsideRoot", err)
	}
}

func TestCloseClosesStandaloneRegistryPartsAndRepoClose(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	if err := gitdir.Close(nil); err != nil {
		t.Fatalf("gitdir.Close(nil) = %v, want nil", err)
	}

	root := t.TempDir()
	repoDir := filepath.Join(root, "standalone.git")
	initOpts := gitdir.DefaultInitOptions()
	initOpts.Bare = true
	seedRepo, err := gitdir.Init(ctx, repoDir, initOpts)
	if err != nil {
		t.Fatal(err)
	}
	if err := seedRepo.Close(); err != nil {
		t.Fatalf("seedRepo.Close(): %v", err)
	}

	layout, err := gitdir.Resolve(ctx, repoDir, gitdir.DefaultResolveOptions())
	if err != nil {
		t.Fatal(err)
	}
	objs, err := gitdir.OpenObjects(ctx, layout.ObjectsDir, object.SHA1, gitdir.DefaultObjectOptions())
	if err != nil {
		t.Fatal(err)
	}
	refs, err := gitdir.OpenReferences(ctx, layout.CommonDir, object.SHA1, gitdir.DefaultReferenceOptions())
	if err != nil {
		t.Fatal(err)
	}
	reg, err := gitdir.NewRegistry(layout, objs, refs, gitdir.DefaultRegistryOptions())
	if err != nil {
		t.Fatal(err)
	}
	repoOpts := repository.DefaultOptions()
	repoOpts.Registry = reg
	standaloneRepo, err := repository.New(objs, refs, repoOpts)
	if err != nil {
		t.Fatal(err)
	}

	// gitdir.Close delegates to standaloneRepo.Close(), closing reg, objs, AND refs
	// even though standaloneRepo was not constructed via gitdir.Open!
	if err := gitdir.Close(standaloneRepo); err != nil {
		t.Fatalf("gitdir.Close(standaloneRepo): %v", err)
	}
	if _, err := objs.Has(ctx, sampleID(object.SHA1, 0x11)); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("objs.Has after gitdir.Close = %v, want object.ErrStorageFailure", err)
	}
	if _, err := refs.Lookup(ctx, reference.MustNewName("HEAD")); !errors.Is(err, reference.ErrStorageFailure) {
		t.Fatalf("refs.Lookup after gitdir.Close = %v, want reference.ErrStorageFailure", err)
	}

	// Closing a repository assembled over a linked-worktree peer ReferenceStore view
	// (mainRefs.OpenWorktree) closes only the peer's private reftable store and leaves
	// mainRefs's borrowed shared reftable store open.
	rtRepoDir := filepath.Join(root, "reftable-peer.git")
	rtInit := gitdir.DefaultInitOptions()
	rtInit.Bare = true
	rtInit.RefBackend = gitdir.RefBackendReftable
	rtSeed, err := gitdir.Init(ctx, rtRepoDir, rtInit)
	if err != nil {
		t.Fatal(err)
	}
	_ = rtSeed.Close()

	rtLayout, err := gitdir.Resolve(ctx, rtRepoDir, gitdir.DefaultResolveOptions())
	if err != nil {
		t.Fatal(err)
	}
	rtObjs, err := gitdir.OpenObjects(ctx, rtLayout.ObjectsDir, object.SHA1, gitdir.DefaultObjectOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rtObjs.Close() }()
	blob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("peer"))
	if err != nil {
		t.Fatal(err)
	}
	if err := rtObjs.Persist(ctx, blob); err != nil {
		t.Fatal(err)
	}

	rtRefOpts := gitdir.DefaultReferenceOptions()
	rtRefOpts.Backend = gitdir.RefBackendReftable
	mainRT, err := gitdir.OpenReferences(ctx, rtLayout.CommonDir, object.SHA1, rtRefOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mainRT.Close() }()
	branchRef := reference.MustNewName("refs/heads/main")
	if err := reference.Apply(ctx, mainRT, reference.Update{
		Name: branchRef,
		New:  reference.SetDirect(blob.ID()),
	}); err != nil {
		t.Fatal(err)
	}

	wtAdminDir := filepath.Join(root, "wt-peer-admin")
	if err := os.MkdirAll(filepath.Join(wtAdminDir, "reftable"), 0o755); err != nil {
		t.Fatal(err)
	}
	initReftableStackWithHead(t, filepath.Join(wtAdminDir, "reftable"), object.SHA1, "refs/heads/main")
	wtPeerRefs, err := mainRT.OpenWorktree(ctx, wtAdminDir, "wt-peer")
	if err != nil {
		t.Fatal(err)
	}
	wtPeerObjs, err := gitdir.OpenObjects(ctx, rtLayout.ObjectsDir, object.SHA1, gitdir.DefaultObjectOptions())
	if err != nil {
		t.Fatal(err)
	}
	wtPeerRepo, err := repository.New(wtPeerObjs, wtPeerRefs, repository.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if err := wtPeerRepo.Close(); err != nil {
		t.Fatalf("wtPeerRepo.Close(): %v", err)
	}
	if _, err := wtPeerRefs.Lookup(ctx, reference.MustNewName("HEAD")); !errors.Is(err, reference.ErrStorageFailure) {
		t.Fatalf("wtPeerRefs.Lookup after wtPeerRepo.Close = %v, want reference.ErrStorageFailure", err)
	}
	if got, err := mainRT.Lookup(ctx, branchRef); err != nil || got.TargetID() != blob.ID() {
		t.Fatalf("mainRT.Lookup(shared branch) after wtPeerRepo.Close = (%v, %v), want %s", got, err, blob.ID())
	}
}
