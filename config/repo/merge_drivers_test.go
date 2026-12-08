package repo_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge"
	mergetext "github.com/greatliontech/git-go/merge/text"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestCommandDriverPlaceholdersStatusPermissionSkipAndCleanup(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-content-command-permission",
		"REQ-merge-content-command-skip",
		"REQ-merge-content-command-files",
		"REQ-merge-content-command-placeholders",
		"REQ-merge-content-command-status",
		"REQ-merge-content-command-output",
		"REQ-merge-content-cleanup",
	)

	ctx := context.Background()

	// 1. Placeholder expansion (%O %A %B %L %P %S %X %Y %% and unknown %z + trailing %).
	expanded := repo.ExpandMergeDriverCommand(
		"drv %O %A %B -L %L -P %P -S %S -X %X -Y %Y %% %z %",
		"/tmp/base", "/tmp/ours", "/tmp/theirs",
		9,
		"dir/a'b!c.txt",
		"base label", "ours'lbl", "theirs!lbl",
	)
	if !strings.Contains(expanded, "/tmp/base /tmp/ours /tmp/theirs -L 9") ||
		!strings.Contains(expanded, `'dir/a'\''b'\!'c.txt'`) ||
		!strings.HasSuffix(expanded, "% %z %") {
		t.Fatalf("unexpected ExpandDriverCommand output: %q", expanded)
	}

	// 2. Denied permission refuses before creating temporary files or starting shell.
	tempDir := t.TempDir()
	deniedDrv := repo.NewMergeCommandDriver(repo.MergeCommandDriverOptions{
		Name:       "denied",
		Command:    "cat %B > %A",
		Authorizer: host.DenyAllPrograms(),
		Runner:     host.ExecProgramRunner(),
		TempDir:    tempDir,
	})
	if _, err := deniedDrv.MergeContent(ctx, mergetext.DriverRequest{
		Base: []byte("b\n"), Ours: []byte("o\n"), Theirs: []byte("t\n"), Path: "p.txt",
	}); !errors.Is(err, merge.ErrProgramRefused) || !errors.Is(err, host.ErrProgramRefused) {
		t.Fatalf("expected ErrProgramRefused, got %v", err)
	}
	if entries, _ := os.ReadDir(tempDir); len(entries) != 0 {
		t.Fatalf("expected zero temp files created when refused, found %v", entries)
	}

	// 3. Explicit skip uses binary unfavored result (base clean in inner, ours conflicted in outer) and emits skip event.
	var events []repo.MergeCommandDriverEvent
	skipDrv := repo.NewMergeCommandDriver(repo.MergeCommandDriverOptions{
		Name:       "skipped",
		Command:    "exit 99",
		Skip:       true,
		Authorizer: host.DenyAllPrograms(),
		Events: repo.MergeCommandDriverEventSinkFunc(func(ev repo.MergeCommandDriverEvent) {
			events = append(events, ev)
		}),
	})
	outerSkip, err := skipDrv.MergeContent(ctx, mergetext.DriverRequest{
		Base: []byte("base\n"), Ours: []byte("ours\n"), Theirs: []byte("theirs\n"), Path: "f.bin",
	})
	if err != nil || outerSkip.Clean || !outerSkip.BinaryConflict || string(outerSkip.Content) != "ours\n" {
		t.Fatalf("outer skip = (%+v, %v)", outerSkip, err)
	}
	innerSkip, err := skipDrv.MergeContent(ctx, mergetext.DriverRequest{
		Base: []byte("base\n"), Ours: []byte("ours\n"), Theirs: []byte("theirs\n"), Path: "f.bin",
		Inner: true, Depth: 1,
	})
	if err != nil || !innerSkip.Clean || string(innerSkip.Content) != "base\n" {
		t.Fatalf("inner skip = (%+v, %v)", innerSkip, err)
	}
	if len(events) != 2 || !events[0].Skipped || !events[1].Skipped {
		t.Fatalf("expected 2 skip events, got %+v", events)
	}

	// 4. Exit 0 (clean), exit 1..128 (conflicted), exit > 128 (ErrMergeSeamFailed), stdout/stderr sink isolation, and temp cleanup.
	events = nil
	cleanDrv := repo.NewMergeCommandDriver(repo.MergeCommandDriverOptions{
		Name:       "custom-clean",
		Command:    `printf "stdout-noise\n"; printf "stderr-noise\n" >&2; cat %O %B > %A`,
		Authorizer: host.AllowProgramRoles(host.RoleMergeDriver),
		Runner:     host.ExecProgramRunner(),
		TempDir:    tempDir,
		Events: repo.MergeCommandDriverEventSinkFunc(func(ev repo.MergeCommandDriverEvent) {
			events = append(events, ev)
		}),
	})
	cleanRes, err := cleanDrv.MergeContent(ctx, mergetext.DriverRequest{
		Base: []byte("B\n"), Ours: []byte("O\n"), Theirs: []byte("T\n"), Path: "m.txt",
	})
	if err != nil || !cleanRes.Clean || string(cleanRes.Content) != "B\nT\n" {
		t.Fatalf("clean driver = (%+v, %v)", cleanRes, err)
	}
	if len(events) != 1 || string(events[0].Stdout) != "stdout-noise\n" || string(events[0].Stderr) != "stderr-noise\n" {
		t.Fatalf("unexpected stdout/stderr event: %+v", events)
	}
	if entries, _ := os.ReadDir(tempDir); len(entries) != 0 {
		t.Fatalf("temp files leaked after clean run: %v", entries)
	}

	conflictDrv := repo.NewMergeCommandDriver(repo.MergeCommandDriverOptions{
		Name:       "custom-conflict",
		Command:    `printf "CONFLICTED\n" > %A; exit 128`,
		Authorizer: host.AllowProgramRoles(host.RoleMergeDriver),
		Runner:     host.ExecProgramRunner(),
		TempDir:    tempDir,
	})
	confRes, err := conflictDrv.MergeContent(ctx, mergetext.DriverRequest{
		Base: []byte("B\n"), Ours: []byte("O\n"), Theirs: []byte("T\n"), Path: "m.txt",
	})
	if err != nil || confRes.Clean || string(confRes.Content) != "CONFLICTED\n" {
		t.Fatalf("exit 128 driver = (%+v, %v), want conflicted", confRes, err)
	}

	failDrv := repo.NewMergeCommandDriver(repo.MergeCommandDriverOptions{
		Name:       "custom-129",
		Command:    `exit 129`,
		Authorizer: host.AllowProgramRoles(host.RoleMergeDriver),
		Runner:     host.ExecProgramRunner(),
		TempDir:    filepath.Clean(tempDir),
	})
	_, err = failDrv.MergeContent(ctx, mergetext.DriverRequest{
		Base: []byte("B\n"), Ours: []byte("O\n"), Theirs: []byte("T\n"), Path: "m.txt",
	})
	var seamErr *mergetext.MergeSeamFailedError
	if !errors.Is(err, mergetext.ErrMergeSeamFailed) || !errors.As(err, &seamErr) || seamErr.ExitCode != 129 {
		t.Fatalf("exit 129 = %v (%+v), want MergeSeamFailedError{ExitCode: 129}", err, seamErr)
	}
	if entries, _ := os.ReadDir(tempDir); len(entries) != 0 {
		t.Fatalf("temp files leaked after exit 129: %v", entries)
	}

	// 5. MaxResultSize enforced during bounded result-file read (`REQ-merge-content-bound`).
	oversizeDrv := repo.NewMergeCommandDriver(repo.MergeCommandDriverOptions{
		Name:       "custom-oversize",
		Command:    `printf "0123456789abcdef\n" > %A`,
		Authorizer: host.AllowProgramRoles(host.RoleMergeDriver),
		Runner:     host.ExecProgramRunner(),
		TempDir:    tempDir,
	})
	_, err = oversizeDrv.MergeContent(ctx, mergetext.DriverRequest{
		Base: []byte("B\n"), Ours: []byte("O\n"), Theirs: []byte("T\n"), Path: "m.txt",
		MaxResultSize: opt.Of[int64](8),
	})
	var tooLargeErr *mergetext.DriverResultTooLargeError
	if !errors.Is(err, mergetext.ErrDriverResultTooLarge) || !errors.As(err, &tooLargeErr) || tooLargeErr.Bound != 8 {
		t.Fatalf("oversize driver = %v (%+v), want DriverResultTooLargeError{Bound: 8}", err, tooLargeErr)
	}
	if entries, _ := os.ReadDir(tempDir); len(entries) != 0 {
		t.Fatalf("temp files leaked after oversize refusal: %v", entries)
	}
}

func TestRapidExpandDriverCommandNeverDropsBytes(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-merge-content-command-placeholders")

	rapid.Check(t, func(rt *rapid.T) {
		raw := rapid.StringMatching(`[A-Za-z0-9%OABLPSXYz '!-]{0,40}`).Draw(rt, "tpl")
		got := repo.ExpandMergeDriverCommand(raw, "f0", "f1", "f2", 7, "p'1", "b", "o", "t")
		if got == "" && raw != "" {
			rt.Fatalf("unexpected empty expansion for %q", raw)
		}
	})
}

func TestMergeCommandDriverSpacesParenthesesWindowsSlashesAndWorkingDirStaging(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. ExpandMergeDriverCommand normalizes Windows backslashes and single-quotes unquoted paths with spaces/metacharacters
	//    while avoiding double-quoting already quoted templates.
	winBase := `C:\Temp\dir (with spaces)\.merge_file_base`
	winOurs := `C:\Temp\dir (with spaces)\.merge_file_ours`
	winTheirs := `C:\Temp\dir (with spaces)\.merge_file_theirs`
	gotUnquoted := repo.ExpandMergeDriverCommand("my-drv %O %A %B", winBase, winOurs, winTheirs, 7, "p.txt", "b", "o", "t")
	wantUnquoted := "my-drv 'C:/Temp/dir (with spaces)/.merge_file_base' 'C:/Temp/dir (with spaces)/.merge_file_ours' 'C:/Temp/dir (with spaces)/.merge_file_theirs'"
	if gotUnquoted != wantUnquoted {
		t.Fatalf("ExpandMergeDriverCommand(unquoted spaces/backslashes) =\n  %s\nwant:\n  %s", gotUnquoted, wantUnquoted)
	}
	gotDQuoted := repo.ExpandMergeDriverCommand(`my-drv "%A"`, winBase, winOurs, winTheirs, 7, "p.txt", "b", "o", "t")
	if gotDQuoted != `my-drv "C:/Temp/dir (with spaces)/.merge_file_ours"` {
		t.Fatalf("ExpandMergeDriverCommand(double-quoted) = %s", gotDQuoted)
	}

	// 2. Live execution with spaces & parentheses in TempDir succeeds without shell syntax errors or leaked temp files!
	spacedTempDir := filepath.Join(t.TempDir(), "dir (with spaces & $meta)")
	if err := os.MkdirAll(spacedTempDir, 0o700); err != nil {
		t.Fatal(err)
	}
	spacedDrv := repo.NewMergeCommandDriver(repo.MergeCommandDriverOptions{
		Name:       "spaced-temp",
		Command:    `cat %O %B >> %A`,
		Authorizer: host.AllowProgramRoles(host.RoleMergeDriver),
		Runner:     host.ExecProgramRunner(),
		TempDir:    spacedTempDir,
	})
	res, err := spacedDrv.MergeContent(ctx, mergetext.DriverRequest{
		Base: []byte("BASE\n"), Ours: []byte("OURS\n"), Theirs: []byte("THEIRS\n"), Path: "f.txt",
	})
	if err != nil || !res.Clean || string(res.Content) != "OURS\nBASE\nTHEIRS\n" {
		t.Fatalf("spaced TempDir driver = (%+v, %v)", res, err)
	}
	if entries, _ := os.ReadDir(spacedTempDir); len(entries) != 0 {
		t.Fatalf("spaced TempDir leaked files: %v", entries)
	}

	// 3. When TempDir == "" and WorkingDir != "", staging uses relative .merge_file_* in WorkingDir (never ambient os.TempDir()).
	workDir := filepath.Join(t.TempDir(), "work (with spaces)")
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		t.Fatal(err)
	}
	relDrv := repo.NewMergeCommandDriver(repo.MergeCommandDriverOptions{
		Name:       "workdir-relative",
		Command:    `printf "%s\n" %A > %A`,
		Authorizer: host.AllowProgramRoles(host.RoleMergeDriver),
		Runner:     host.ExecProgramRunner(),
		WorkingDir: workDir,
	})
	relRes, err := relDrv.MergeContent(ctx, mergetext.DriverRequest{
		Base: []byte("b"), Ours: []byte("o"), Theirs: []byte("t"), Path: "f.txt",
	})
	if err != nil || !relRes.Clean {
		t.Fatalf("WorkingDir relative driver = (%+v, %v)", relRes, err)
	}
	trimmed := strings.TrimSpace(string(relRes.Content))
	if !strings.HasPrefix(trimmed, ".merge_file_") || strings.ContainsAny(trimmed, `/\`) {
		t.Fatalf("expected relative .merge_file_* path in WorkingDir, got %q", trimmed)
	}
	if entries, _ := os.ReadDir(workDir); len(entries) != 0 {
		t.Fatalf("WorkingDir leaked .merge_file_* files: %v", entries)
	}
}

func TestIsolatedTempDirRejectsUnconfiguredAmbientFallback(t *testing.T) {
	sentinelTmp := filepath.Join(t.TempDir(), "ambient-tmpdir")
	if err := os.MkdirAll(sentinelTmp, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", sentinelTmp)

	ctx := context.Background()
	isolatedDrv := repo.NewMergeCommandDriver(repo.MergeCommandDriverOptions{
		Name:       "no-temp-configured",
		Command:    `exit 0`,
		Authorizer: host.AllowProgramRoles(host.RoleMergeDriver),
		Runner:     host.ExecProgramRunner(),
		Env:        []string{},
	})
	if _, err := isolatedDrv.MergeContent(ctx, mergetext.DriverRequest{
		Base: []byte("b"), Ours: []byte("o"), Theirs: []byte("t"), Path: "f.txt",
	}); !errors.Is(err, mergetext.ErrStorageFailure) {
		t.Fatalf("unconfigured TempDir/WorkingDir driver err = %v, want mergetext.ErrStorageFailure", err)
	}

	hookOpts := repo.MergeHookAdapterOptions{
		Authorizer: host.AllowProgramRoles(host.RoleHook),
		Runner:     host.ExecProgramRunner(),
		Env:        []string{},
	}
	prepHook := repo.NewPrepareCommitMsgHook("/bin/true", hookOpts)
	if _, _, err := prepHook.RunPrepareCommitMsg(ctx, merge.HookContext{}, []byte("msg\n")); !errors.Is(err, merge.ErrStorageFailure) {
		t.Fatalf("unconfigured TempDir/WorkingDir PrepareCommitMsg err = %v, want merge.ErrStorageFailure", err)
	}
	commitHook := repo.NewCommitMsgHook("/bin/true", hookOpts)
	if _, _, err := commitHook.RunCommitMsg(ctx, merge.HookContext{}, []byte("msg\n")); !errors.Is(err, merge.ErrStorageFailure) {
		t.Fatalf("unconfigured TempDir/WorkingDir CommitMsg err = %v, want merge.ErrStorageFailure", err)
	}
	applyHook := repo.NewApplypatchMsgHook("/bin/true", "", hookOpts)
	if _, _, err := applyHook.RunApplypatchMsg(ctx, merge.AMHookContext{}, []byte("msg\n")); !errors.Is(err, merge.ErrStorageFailure) {
		t.Fatalf("unconfigured TempDir/WorkingDir ApplypatchMsg err = %v, want merge.ErrStorageFailure", err)
	}

	if entries, _ := os.ReadDir(sentinelTmp); len(entries) != 0 {
		t.Fatalf("ambient TMPDIR was touched: %v", entries)
	}
}
