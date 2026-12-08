package stores_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/config"
	cfgstores "github.com/greatliontech/git-go/config/stores"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/stores/reference/files"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type recordedHookCall struct {
	phase string
	stdin string
}

func TestResolveHooksDirDefaultExpansionRelativeAndOptional(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-ref-hook",
		"REQ-config-path",
	)

	ctx := context.Background()
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on nil ctx in ResolveHooksDir")
			}
		}()
		//nolint:staticcheck // Deliberate nil context check.
		_, _ = cfgstores.ResolveHooksDir(nil, nil, host.Environment{}, "/repo/.git")
	}()

	base := t.TempDir()
	commonDir := filepath.Join(base, "repo", ".git")
	defDir, err := cfgstores.ResolveHooksDir(ctx, nil, host.Environment{}, commonDir)
	if err != nil || defDir != filepath.Join(filepath.Clean(commonDir), "hooks") {
		t.Fatalf("ResolveHooksDir(nil) = (%q, %v)", defDir, err)
	}

	home := filepath.Join(base, "home", "alice")
	wd := filepath.Join(base, "work", "project")
	existingOpt := filepath.Join(wd, "opt-hooks")

	e := host.NewEnvironment(host.EnvironmentOptions{
		HomeDir:    opt.Of(home),
		WorkingDir: wd,
		StatOptional: func(_ context.Context, p string) (bool, error) {
			return filepath.Clean(p) == filepath.Clean(existingOpt), nil
		},
	})

	// ~/custom-hooks expands ~ against HomeDir.
	tildeView := makeConfigView(t, config.Entry{
		Key:   config.MustNewKey("core", "", "hooksPath"),
		Value: "~/custom-hooks",
	})
	gotTilde, err := cfgstores.ResolveHooksDir(ctx, tildeView, e, commonDir)
	if err != nil || gotTilde != filepath.Join(home, "custom-hooks") {
		t.Fatalf("ResolveHooksDir(~/custom-hooks) = (%q, %v)", gotTilde, err)
	}

	// Relative path resolves against WorkingDir.
	relView := makeConfigView(t, config.Entry{
		Key:   config.MustNewKey("core", "", "hooksPath"),
		Value: "rel/hooks",
	})
	gotRel, err := cfgstores.ResolveHooksDir(ctx, relView, e, commonDir)
	if err != nil || gotRel != filepath.Join(wd, "rel", "hooks") {
		t.Fatalf("ResolveHooksDir(rel/hooks) = (%q, %v)", gotRel, err)
	}

	// :(optional) present vs absent.
	optPresentView := makeConfigView(t, config.Entry{
		Key:   config.MustNewKey("core", "", "hooksPath"),
		Value: ":(optional)opt-hooks",
	})
	gotOptPresent, err := cfgstores.ResolveHooksDir(ctx, optPresentView, e, commonDir)
	if err != nil || gotOptPresent != filepath.Clean(existingOpt) {
		t.Fatalf("ResolveHooksDir(:(optional) present) = (%q, %v)", gotOptPresent, err)
	}

	optMissingView := makeConfigView(t, config.Entry{
		Key:   config.MustNewKey("core", "", "hooksPath"),
		Value: ":(optional)missing-hooks",
	})
	gotOptMissing, err := cfgstores.ResolveHooksDir(ctx, optMissingView, e, commonDir)
	if err != nil || gotOptMissing != filepath.Join(filepath.Clean(commonDir), "hooks") {
		t.Fatalf("ResolveHooksDir(:(optional) missing) = (%q, %v)", gotOptMissing, err)
	}
}

func TestNewRefTransactionHookPermissionsPhasesRefusalsAndNativeUnits(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-ref-hook",
		"REQ-repository-ref-hook-refusal",
		"REQ-repository-ref-hook-once",
		"REQ-repository-ref-hook-native-units",
		"REQ-repository-ref-hook-permission",
		"REQ-repository-admission-native",
	)

	ctx := context.Background()
	root := realTempDir(t)
	repoDir := filepath.Join(root, "repo.git")
	initOpts := gitdir.DefaultInitOptions()
	initOpts.Bare = true
	repo, err := gitdir.Init(ctx, repoDir, initOpts)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	blob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("hook payload\n"))
	tree, _ := object.NewTree(ctx, object.SHA1, nil)
	sig := object.Identity{Name: "Hook", Email: "hook@example.com", When: object.RecordedTime{Seconds: 1_700_000_000}}
	commitA, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{Tree: tree, Author: sig, Committer: sig, Message: object.NewStringContent("A\n")})
	commitB, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{Tree: tree, Parents: []object.Commit{commitA}, Author: sig, Committer: sig, Message: object.NewStringContent("B\n")})
	if err := repo.Objects().Persist(ctx, blob, tree, commitA, commitB); err != nil {
		t.Fatal(err)
	}
	_ = gitdir.Close(repo)

	hooksDir := filepath.Join(repoDir, "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hookFile := filepath.Join(hooksDir, "reference-transaction")

	// 1. Absent hook (and non-executable hook on Unix) skips without requiring program permission!
	deniedHook := cfgstores.NewRefTransactionHook(
		host.DenyAllPrograms(),
		host.RefuseProgramRunner(),
		cfgstores.RefTransactionHookOptions{Format: object.SHA1, HooksDir: hooksDir},
	)
	authIface, ok := deniedHook.(reference.TransactionAuthorizer)
	if !ok {
		t.Fatal("NewRefTransactionHook must implement reference.TransactionAuthorizer")
	}
	if err := authIface.AuthorizeTransaction(ctx); err != nil {
		t.Fatalf("absent hook AuthorizeTransaction = %v, want nil", err)
	}
	if runtime.GOOS != "windows" {
		if err := os.WriteFile(hookFile, []byte("#!/bin/sh\nexit 0\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := authIface.AuthorizeTransaction(ctx); err != nil {
			t.Fatalf("non-executable hook AuthorizeTransaction = %v, want nil", err)
		}
	}

	// Install executable hook!
	if err := os.WriteFile(hookFile, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(hookFile, 0o755); err != nil {
		t.Fatal(err)
	}

	// 2. Installed executable hook with denied ProgramAuthorizer fails BEFORE preparing with ErrProgramRefused!
	openDenied := gitdir.DefaultOpenOptions()
	openDenied.Repository.TransactionHook = deniedHook
	repoDenied, err := gitdir.Open(ctx, repoDir, openDenied)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gitdir.Close(repoDenied) }()

	err = reference.Apply(ctx, repoDenied.References(), reference.Update{
		Name: reference.MustNewName("refs/heads/master"),
		Old:  reference.ExpectNoRef(),
		New:  reference.SetDirect(commitA.ID()),
	})
	if !errors.Is(err, host.ErrProgramRefused) || errors.Is(err, reference.ErrHookRefused) {
		t.Fatalf("Update with DenyAllPrograms = %v, want program.ErrProgramRefused (not HookRefused)", err)
	}

	// 3. Authorized runner records exact phases & stdin lines, refuses on nonzero preparing/prepared, and ignores nonzero committed/aborted!
	var (
		mu          sync.Mutex
		calls       []recordedHookCall
		failAtPhase string
		failCommit  bool
	)
	runner := host.ProgramRunnerFunc(func(_ context.Context, req host.ProgramRequest) (host.ProgramResult, error) {
		var inBytes []byte
		if req.Stdin != nil {
			inBytes, _ = io.ReadAll(req.Stdin)
		}
		phase := ""
		if len(req.Args) > 0 {
			phase = req.Args[0]
		}
		mu.Lock()
		calls = append(calls, recordedHookCall{phase: phase, stdin: string(inBytes)})
		fp := failAtPhase
		fc := failCommit
		mu.Unlock()

		if fp != "" && phase == fp {
			return host.ProgramResult{Stderr: []byte("policy blocked at " + phase + "\n"), ExitCode: 1}, nil
		}
		if phase == "aborted" || (fc && phase == "committed") {
			return host.ProgramResult{Stderr: []byte("ignored exit\n"), ExitCode: 2}, nil
		}
		return host.ProgramResult{ExitCode: 0}, nil
	})

	openAllowed := gitdir.DefaultOpenOptions()
	openAllowed.Repository.TransactionHook = cfgstores.NewRefTransactionHook(
		host.AllowProgramRoles(host.RoleHook),
		runner,
		cfgstores.RefTransactionHookOptions{Format: object.SHA1, HooksDir: hooksDir},
	)
	repoAllowed, err := gitdir.Open(ctx, repoDir, openAllowed)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gitdir.Close(repoAllowed) }()

	// Refusal at prepared runs preparing -> prepared -> aborted (ignoring aborted exit 2) and leaves ref absent!
	failAtPhase = "prepared"
	refErr := reference.Apply(ctx, repoAllowed.References(), reference.Update{
		Name: reference.MustNewName("refs/heads/master"),
		Old:  reference.ExpectNoRef(),
		New:  reference.SetDirect(commitA.ID()),
	})
	var hrErr *reference.HookRefusedError
	if !errors.Is(refErr, reference.ErrHookRefused) || !errors.As(refErr, &hrErr) || hrErr.Phase != reference.PhasePrepared {
		t.Fatalf("refused at prepared = %v (%+v), want HookRefusedError(prepared)", refErr, hrErr)
	}
	if _, lErr := repoAllowed.References().Lookup(ctx, reference.MustNewName("refs/heads/master")); !errors.Is(lErr, reference.ErrNotExist) {
		t.Fatalf("Lookup after prepared refusal = %v, want ErrNotExist", lErr)
	}
	if gotPhases := extractPhases(calls); !slices.Equal(gotPhases, []string{"preparing", "prepared", "aborted"}) {
		t.Fatalf("phases on prepared refusal = %v, want [preparing prepared aborted]", gotPhases)
	}

	// Committed nonzero exit is ignored and batch commits!
	calls = nil
	failAtPhase = ""
	failCommit = true
	if err := reference.Apply(ctx, repoAllowed.References(),
		reference.Update{Name: reference.MustNewName("refs/heads/master"), Old: reference.ExpectNoRef(), New: reference.SetDirect(commitA.ID())},
		reference.Update{Name: reference.MustNewName("refs/tags/v1"), Old: reference.ExpectNoRef(), New: reference.SetDirect(commitB.ID())},
	); err != nil {
		t.Fatalf("Apply with nonzero committed exit failed: %v", err)
	}
	if gotPhases := extractPhases(calls); !slices.Equal(gotPhases, []string{"preparing", "prepared", "committed"}) {
		t.Fatalf("phases on commit = %v, want [preparing prepared committed]", gotPhases)
	}
	wantLine1 := reference.NullID(object.SHA1).String() + " " + commitA.ID().String() + " refs/heads/master\n"
	if !strings.Contains(calls[0].stdin, wantLine1) {
		t.Fatalf("preparing stdin = %q, missing %q", calls[0].stdin, wantLine1)
	}

	// 4. Pack refs and compare NativeUnits=false (once per state) vs NativeUnits=true (packed-refs unit + outer)!
	rawRS, _ := reference.UnwrapAs[*gitdir.ReferenceStore](repoAllowed.RawReferences())
	_, sharedFiles := rawRS.FilesStores()
	if _, err := sharedFiles.PackRefs(ctx, reffiles.PackOptions{Include: []pattern.Matcher{pattern.Func(func(s string) bool { return strings.HasPrefix(s, "refs/tags/") })}, Prune: true}); err != nil {
		t.Fatalf("PackRefs: %v", err)
	}
	// Seed a second packed tag so we can test NativeUnits=true too!
	if err := reference.Apply(ctx, repoAllowed.References(),
		reference.Update{Name: reference.MustNewName("refs/tags/v2"), Old: reference.ExpectNoRef(), New: reference.SetDirect(commitB.ID())},
	); err != nil {
		t.Fatal(err)
	}
	if _, err := sharedFiles.PackRefs(ctx, reffiles.PackOptions{Include: []pattern.Matcher{pattern.Func(func(s string) bool { return strings.HasPrefix(s, "refs/tags/") })}, Prune: true}); err != nil {
		t.Fatal(err)
	}

	calls = nil
	failCommit = false
	if err := reference.Apply(ctx, repoAllowed.References(),
		reference.Update{Name: reference.MustNewName("refs/tags/v1"), Old: reference.ExpectID(commitB.ID()), New: reference.Delete()},
	); err != nil {
		t.Fatalf("delete packed tag (NativeUnits=false): %v", err)
	}
	if gotPhases := extractPhases(calls); !slices.Equal(gotPhases, []string{"preparing", "prepared", "committed"}) {
		t.Fatalf("NativeUnits=false phases = %v, want [preparing prepared committed] (once per state)", gotPhases)
	}

	openNative := gitdir.DefaultOpenOptions()
	openNative.Repository.TransactionHook = cfgstores.NewRefTransactionHook(
		host.AllowProgramRoles(host.RoleHook),
		runner,
		cfgstores.RefTransactionHookOptions{Format: object.SHA1, HooksDir: hooksDir, NativeUnits: true},
	)
	repoNative, err := gitdir.Open(ctx, repoDir, openNative)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gitdir.Close(repoNative) }()

	calls = nil
	if err := reference.Apply(ctx, repoNative.References(),
		reference.Update{Name: reference.MustNewName("refs/tags/v2"), Old: reference.ExpectID(commitB.ID()), New: reference.Delete()},
	); err != nil {
		t.Fatalf("delete packed tag (NativeUnits=true): %v", err)
	}
	if gotPhases := extractPhases(calls); !slices.Equal(gotPhases, []string{"preparing", "preparing", "prepared", "prepared", "committed", "committed"}) {
		t.Fatalf("NativeUnits=true phases = %v, want [preparing preparing prepared prepared committed committed]", gotPhases)
	}
}

func extractPhases(calls []recordedHookCall) []string {
	out := make([]string, len(calls))
	for i, c := range calls {
		out[i] = c.phase
	}
	return out
}

func TestRefTransactionHookRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-ref-hook-refusal",
		"REQ-repository-ref-hook-once",
	)
	ctx := context.Background()

	hooksDir := realTempDir(t)
	hookPath := filepath.Join(hooksDir, "reference-transaction")
	if err := os.WriteFile(hookPath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(hookPath, 0o755); err != nil {
		t.Fatal(err)
	}

	rapid.Check(t, func(rt *rapid.T) {
		format := rapid.SampledFrom([]object.Format{object.SHA1, object.SHA256}).Draw(rt, "format")
		refusePrep := rapid.Bool().Draw(rt, "refusePrep")
		nUpdates := rapid.IntRange(1, 4).Draw(rt, "nUpdates")

		var seen []string
		runner := host.ProgramRunnerFunc(func(_ context.Context, req host.ProgramRequest) (host.ProgramResult, error) {
			phase := req.Args[0]
			seen = append(seen, phase)
			if refusePrep && phase == "preparing" {
				return host.ProgramResult{Stderr: []byte("no\n"), ExitCode: 1}, nil
			}
			return host.ProgramResult{ExitCode: 0}, nil
		})

		hook := cfgstores.NewRefTransactionHook(
			host.AllowProgramRoles(host.RoleHook),
			runner,
			cfgstores.RefTransactionHookOptions{Format: format, HooksDir: hooksDir},
		)

		nullID := reference.NullID(format)
		var updates []reference.Update
		for i := range nUpdates {
			updates = append(updates, reference.Update{
				Name: reference.MustNewName(fmt.Sprintf("refs/heads/b%d", i)),
				Old:  reference.ExpectNoRef(),
				New:  reference.SetSymbolic(reference.MustNewName("refs/heads/main")),
			})
		}
		_ = nullID

		sess := reference.NewTransactionSession(reference.Batch{
			Updates:  updates,
			Callback: hook,
		})
		_, err := sess.Preparing(ctx, "test")
		if refusePrep {
			if !errors.Is(err, reference.ErrHookRefused) {
				rt.Fatalf("expected ErrHookRefused, got %v", err)
			}
			if !slices.Equal(seen, []string{"preparing", "aborted"}) {
				rt.Fatalf("seen = %v, want [preparing aborted]", seen)
			}
			return
		}
		if err != nil {
			rt.Fatalf("Preparing: %v", err)
		}
		txUpdates := make([]reference.TransactionUpdate, len(updates))
		for i, u := range updates {
			txUpdates[i] = reference.TransactionUpdate{Original: u, TargetName: u.Name}
		}
		if _, err := sess.Prepared(ctx, txUpdates, nil, nil, "test", nil); err != nil {
			rt.Fatalf("Prepared: %v", err)
		}
		if err := sess.Commit(ctx, txUpdates); err != nil {
			rt.Fatalf("Commit: %v", err)
		}
		if !slices.Equal(seen, []string{"preparing", "prepared", "committed"}) {
			rt.Fatalf("seen = %v, want [preparing prepared committed]", seen)
		}
	})
}

func TestRefTransactionHookDefaultOptionsInvalidFormatTypedNilRunnersStdinAndConcurrency(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-repository-ref-hook",
		"REQ-repository-ref-hook-once",
		"REQ-repository-ref-hook-native-units",
		"REQ-repository-ref-hook-permission",
	)
	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	def := cfgstores.DefaultRefTransactionHookOptions()
	if def.Format != object.SHA1 || def.NativeUnits || def.HooksDir != "" {
		t.Fatalf("DefaultRefTransactionHookOptions() = %+v, want Format=SHA1, NativeUnits=false", def)
	}

	hooksDir := realTempDir(t)
	hookPath := filepath.Join(hooksDir, "reference-transaction")
	if err := os.WriteFile(hookPath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(hookPath, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Invalid non-zero Format fails with object.ErrInvalidID in AuthorizeTransaction and OnTransaction.
	badFmtHook := cfgstores.NewRefTransactionHook(
		host.AllowProgramRoles(host.RoleHook),
		host.RefuseProgramRunner(),
		cfgstores.RefTransactionHookOptions{Format: object.Format(99), HooksDir: hooksDir},
	)
	if auth, ok := badFmtHook.(reference.TransactionAuthorizer); !ok {
		t.Fatal("expected TransactionAuthorizer")
	} else if err := auth.AuthorizeTransaction(canceledCtx); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("AuthorizeTransaction(invalid Format) = %v, want object.ErrInvalidID", err)
	}
	if err := badFmtHook.OnTransaction(canceledCtx, reference.TransactionEvent{Phase: reference.PhasePreparing}); !errors.Is(err, object.ErrInvalidID) {
		t.Fatalf("OnTransaction(invalid Format) = %v, want object.ErrInvalidID", err)
	}

	// 2. nil, ProgramRunnerFunc(nil), and RefuseProgramRunner() all fail in AuthorizeTransaction
	//    with unwrapped *program.ProgramRefusedError BEFORE PhasePreparing (zero PhaseAborted)!
	for name, r := range map[string]host.ProgramRunner{
		"nil":            nil,
		"typed-nil-func": host.ProgramRunnerFunc(nil),
		"refuse-runner":  host.RefuseProgramRunner(),
	} {
		var sidePhases []reference.TransactionPhase
		sideHook := reference.TransactionHookFunc(func(_ context.Context, ev reference.TransactionEvent) error {
			sidePhases = append(sidePhases, ev.Phase)
			return nil
		})
		hook := cfgstores.NewRefTransactionHook(
			host.AllowProgramRoles(host.RoleHook),
			r,
			cfgstores.RefTransactionHookOptions{Format: object.SHA1, HooksDir: hooksDir},
		)
		chained := reference.ChainTransactionHooks(hook, sideHook)
		sess := reference.NewTransactionSession(reference.Batch{
			Updates: []reference.Update{{
				Name: reference.MustNewName("refs/heads/main"),
				New:  reference.Delete(),
			}},
			Callback: chained,
		})
		_, err := sess.Preparing(ctx, "auth-check")
		if !errors.Is(err, host.ErrProgramRefused) || errors.Is(err, reference.ErrHookRefused) {
			t.Fatalf("%s: Preparing err = %v, want unwrapped program.ErrProgramRefused", name, err)
		}
		if len(sidePhases) != 0 {
			t.Fatalf("%s: unexpected phases delivered: %v", name, sidePhases)
		}
	}

	// 3. packed-refs inner-unit stdin emits "<zero-oid> <zero-oid> <resolved-target-ref>\n" across
	//    preparing, prepared, committed, AND post-prepared aborted!
	idOld, _ := object.ParseID(object.SHA1, strings.Repeat("1", 40))
	nullHex := reference.NullID(object.SHA1).String()

	var unitCalls []recordedHookCall
	unitRunner := host.ProgramRunnerFunc(func(_ context.Context, req host.ProgramRequest) (host.ProgramResult, error) {
		b, _ := io.ReadAll(req.Stdin)
		unitCalls = append(unitCalls, recordedHookCall{phase: req.Args[0], stdin: string(b)})
		return host.ProgramResult{ExitCode: 0}, nil
	})
	unitHook := cfgstores.NewRefTransactionHook(
		host.AllowProgramRoles(host.RoleHook),
		unitRunner,
		cfgstores.RefTransactionHookOptions{
			Format:      object.SHA1,
			HooksDir:    hooksDir,
			NativeUnits: true,
		},
	)

	origDel := reference.Update{
		Name: reference.MustNewName("HEAD"),
		Old:  reference.ExpectID(idOld),
		New:  reference.Delete(),
	}
	txDel := []reference.TransactionUpdate{{
		Original:      origDel,
		TargetName:    reference.MustNewName("refs/heads/packed-branch"),
		CurrentValue:  reference.MustDirect(idOld),
		CurrentExists: true,
	}}
	packedUnit := []reference.TransactionUnit{{Kind: "packed-refs", UpdateIndices: []int{0}}}

	sessCommit := reference.NewTransactionSession(reference.Batch{Updates: []reference.Update{origDel}, Callback: unitHook})
	if _, err := sessCommit.Preparing(ctx, "prep"); err != nil {
		t.Fatal(err)
	}
	if _, err := sessCommit.Prepared(ctx, txDel, nil, packedUnit, "prepared", nil); err != nil {
		t.Fatal(err)
	}
	if err := sessCommit.Commit(ctx, txDel); err != nil {
		t.Fatal(err)
	}

	wantInnerLine := nullHex + " " + nullHex + " refs/heads/packed-branch\n"
	wantOuterPrepLine := idOld.String() + " " + nullHex + " HEAD\n"
	wantOuterTargetLine := idOld.String() + " " + nullHex + " refs/heads/packed-branch\n"
	wantCommitCalls := []recordedHookCall{
		{phase: "preparing", stdin: wantOuterPrepLine},
		{phase: "preparing", stdin: wantInnerLine},
		{phase: "prepared", stdin: wantInnerLine},
		{phase: "prepared", stdin: wantOuterTargetLine},
		{phase: "committed", stdin: wantInnerLine},
		{phase: "committed", stdin: wantOuterTargetLine},
	}
	if !slices.Equal(unitCalls, wantCommitCalls) {
		t.Fatalf("NativeUnits packed-refs commit calls =\n%+v\nwant:\n%+v", unitCalls, wantCommitCalls)
	}

	// Post-Prepared Abort also delivers aborted to inner packed-refs unit then outer batch!
	unitCalls = nil
	sessAbort := reference.NewTransactionSession(reference.Batch{Updates: []reference.Update{origDel}, Callback: unitHook})
	if _, err := sessAbort.Preparing(ctx, "prep"); err != nil {
		t.Fatal(err)
	}
	if _, err := sessAbort.Prepared(ctx, txDel, nil, packedUnit, "prepared", nil); err != nil {
		t.Fatal(err)
	}
	if err := sessAbort.Abort(ctx, txDel); err != nil {
		t.Fatal(err)
	}
	wantAbortCalls := []recordedHookCall{
		{phase: "preparing", stdin: wantOuterPrepLine},
		{phase: "preparing", stdin: wantInnerLine},
		{phase: "prepared", stdin: wantInnerLine},
		{phase: "prepared", stdin: wantOuterTargetLine},
		{phase: "aborted", stdin: wantInnerLine},
		{phase: "aborted", stdin: wantOuterTargetLine},
	}
	if !slices.Equal(unitCalls, wantAbortCalls) {
		t.Fatalf("NativeUnits packed-refs abort calls =\n%+v\nwant:\n%+v", unitCalls, wantAbortCalls)
	}

	// 4. Stateless concurrency safety: 16 concurrent batches sharing ONE NewRefTransactionHook(NativeUnits: true).
	var recMu sync.Mutex
	perRefCounts := make(map[string]map[string]int)
	concRunner := host.ProgramRunnerFunc(func(_ context.Context, req host.ProgramRequest) (host.ProgramResult, error) {
		b, _ := io.ReadAll(req.Stdin)
		line := strings.TrimSpace(string(b))
		fields := strings.Fields(line)
		if len(fields) == 3 {
			recMu.Lock()
			if perRefCounts[fields[2]] == nil {
				perRefCounts[fields[2]] = make(map[string]int)
			}
			perRefCounts[fields[2]][req.Args[0]]++
			recMu.Unlock()
		}
		return host.ProgramResult{ExitCode: 0}, nil
	})
	sharedHook := cfgstores.NewRefTransactionHook(
		host.AllowProgramRoles(host.RoleHook),
		concRunner,
		cfgstores.RefTransactionHookOptions{
			Format:      object.SHA1,
			HooksDir:    hooksDir,
			NativeUnits: true,
		},
	)

	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for g := range 16 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			refName := reference.MustNewName(fmt.Sprintf("refs/heads/conc-%02d", idx))
			u := reference.Update{Name: refName, Old: reference.ExpectID(idOld), New: reference.Delete()}
			tx := []reference.TransactionUpdate{{Original: u, TargetName: refName}}
			var units []reference.TransactionUnit
			if idx%2 == 0 {
				units = []reference.TransactionUnit{{Kind: "packed-refs", UpdateIndices: []int{0}}}
			}
			s := reference.NewTransactionSession(reference.Batch{Updates: []reference.Update{u}, Callback: sharedHook})
			if _, pErr := s.Preparing(ctx, "prep"); pErr != nil {
				errCh <- pErr
				return
			}
			if _, pErr := s.Prepared(ctx, tx, nil, units, "prepared", nil); pErr != nil {
				errCh <- pErr
				return
			}
			if cErr := s.Commit(ctx, tx); cErr != nil {
				errCh <- cErr
				return
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for cErr := range errCh {
		t.Fatalf("concurrent shared hook batch failed: %v", cErr)
	}
	for g := range 16 {
		key := fmt.Sprintf("refs/heads/conc-%02d", g)
		want := 1
		if g%2 == 0 {
			want = 2 // 1 inner packed-refs + 1 outer
		}
		got := perRefCounts[key]
		if got["preparing"] != want || got["prepared"] != want || got["committed"] != want {
			t.Fatalf("ref %s phase counts = %+v, want %d each", key, got, want)
		}
	}
}
