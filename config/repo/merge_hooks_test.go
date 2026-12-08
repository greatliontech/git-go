package repo_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
)

func runMergeHookHelper(mode string) {
	if mode == "sh" {
		if len(os.Args) != 3 || os.Args[1] != "-c" {
			os.Exit(2)
		}
		switch os.Args[2] {
		case "printf hello":
			_, _ = io.WriteString(os.Stdout, "hello")
			os.Exit(0)
		case "printf fail-out; exit 7":
			_, _ = io.WriteString(os.Stdout, "fail-out")
			os.Exit(7)
		default:
			os.Exit(2)
		}
	}
	appendToArgFile := func(path, text string) {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
		if err != nil {
			os.Exit(2)
		}
		_, wErr := io.WriteString(f, text)
		cErr := f.Close()
		if wErr != nil || cErr != nil {
			os.Exit(2)
		}
	}
	name := strings.TrimSuffix(strings.ToLower(filepath.Base(os.Args[0])), ".exe")
	switch name {
	case "prepare-commit-msg":
		if len(os.Args) < 2 {
			os.Exit(2)
		}
		appendToArgFile(os.Args[1], "\nPrepared-by: hook\n")
		os.Exit(0)
	case "commit-msg":
		if len(os.Args) < 2 {
			os.Exit(2)
		}
		data, err := os.ReadFile(os.Args[1])
		if err != nil || !strings.Contains(string(data), "Prepared-by: hook") {
			os.Exit(1)
		}
		os.Exit(0)
	case "post-rewrite":
		in, err := io.ReadAll(os.Stdin)
		if err != nil {
			os.Exit(2)
		}
		outPath := os.Getenv("GITGO_TEST_MERGE_REWRITE_OUT")
		if outPath == "" || os.WriteFile(outPath, in, 0o600) != nil {
			os.Exit(2)
		}
		os.Exit(0)
	case "applypatch-msg":
		if len(os.Args) < 2 || filepath.Base(os.Args[1]) != "final-commit" {
			os.Exit(1)
		}
		appendToArgFile(os.Args[1], "Acked-by: Hook\n")
		os.Exit(0)
	case "pre-applypatch":
		if len(os.Args) != 1 {
			os.Exit(1)
		}
		_, _ = io.WriteString(os.Stdout, "pre-ok")
		os.Exit(0)
	case "post-applypatch":
		if len(os.Args) != 1 {
			os.Exit(1)
		}
		_, _ = io.WriteString(os.Stdout, "post-ok")
		os.Exit(0)
	default:
		os.Exit(2)
	}
}

func TestExternalHookAdaptersAndShellExecRunner(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-merge-commit-programs",
		"REQ-merge-commit-post-permission",
		"REQ-merge-commit-own-hooks",
		"REQ-merge-sequence-exec",
	)

	ctx := context.Background()
	store := newTestObjStore(object.SHA1)
	base := buildTestCommit(t, ctx, store, map[string]string{"f.txt": "v1\n"}, nil, "v1\n")
	baseTree, err := base.Tree(ctx)
	if err != nil {
		t.Fatal(err)
	}

	hooksDir := t.TempDir()
	var testExe string
	if runtime.GOOS == "windows" {
		testExe, err = os.Executable()
		if err != nil {
			t.Fatalf("os.Executable: %v", err)
		}
	}
	writeScript := func(name, body string) string {
		if runtime.GOOS == "windows" {
			p := filepath.Join(hooksDir, name+".exe")
			if lErr := os.Link(testExe, p); lErr != nil {
				data, rErr := os.ReadFile(testExe)
				if rErr != nil {
					t.Fatal(rErr)
				}
				if wErr := os.WriteFile(p, data, 0o755); wErr != nil {
					t.Fatal(wErr)
				}
			}
			return p
		}
		p := filepath.Join(hooksDir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}

	prepScript := writeScript("prepare-commit-msg", `printf "\nPrepared-by: hook\n" >> "$1"`)
	msgScript := writeScript("commit-msg", `grep -q "Prepared-by: hook" "$1"`)
	rewriteOut := filepath.Join(hooksDir, "rewritten.log")
	postRewriteScript := writeScript("post-rewrite", `cat > "`+rewriteOut+`"`)

	// 1. Denied permission refuses PrepareCommit before running external hook script.
	deniedOpts := repo.MergeHookAdapterOptions{
		Authorizer: host.DenyAllPrograms(),
		Runner:     host.ExecProgramRunner(),
		TempDir:    hooksDir,
	}
	prepReq := merge.DefaultPrepareCommitRequest()
	prepReq.Format = object.SHA1
	prepReq.Tree = baseTree
	prepReq.Author = &merge.Actor{Name: "A", Email: "a@example.com", When: &object.RecordedTime{Seconds: 1700000000}}
	prepReq.Committer = prepReq.Author
	prepReq.Message = []byte("initial subject\n")
	prepReq.AllowEmpty = true
	prepReq.ProgramPermission = repo.NewMergeProgramPermissionChecker(host.DenyAllPrograms(), config.Origin{})
	prepReq.Hooks.PrepareCommitMsg = repo.NewPrepareCommitMsgHook(prepScript, deniedOpts)
	if _, err := merge.PrepareCommit(ctx, nil, prepReq); !errors.Is(err, merge.ErrProgramRefused) {
		t.Fatalf("expected ErrProgramRefused on denied external hook, got %v", err)
	}

	// 2. Allowed hooks edit message and validate it cleanly.
	allowAuth := host.AllowProgramRoles(host.RoleHook)
	allowedOpts := repo.MergeHookAdapterOptions{
		Authorizer: allowAuth,
		Runner:     host.ExecProgramRunner(),
		TempDir:    hooksDir,
	}
	if runtime.GOOS == "windows" {
		allowedOpts.Env = append(os.Environ(),
			mergeHookHelperEnv+"=1",
			"GITGO_TEST_MERGE_REWRITE_OUT="+rewriteOut,
		)
	}
	prepReq.ProgramPermission = repo.NewMergeProgramPermissionChecker(allowAuth, config.Origin{})
	prepReq.Hooks.PrepareCommitMsg = repo.NewPrepareCommitMsgHook(prepScript, allowedOpts)
	prepReq.Hooks.CommitMsg = repo.NewCommitMsgHook(msgScript, allowedOpts)
	prepared, err := merge.PrepareCommit(ctx, nil, prepReq)
	if err != nil {
		t.Fatalf("PrepareCommit with allowed external hooks: %v", err)
	}
	if string(prepared.FinalMessage) != "initial subject\n\nPrepared-by: hook\n" {
		t.Fatalf("FinalMessage = %q", string(prepared.FinalMessage))
	}

	// 3. PostRewrite hook feeds `<old> <new>\n` on stdin.
	prHook := repo.NewPostRewriteHook(postRewriteScript, allowedOpts)
	if _, err := prHook.RunPostRewrite(ctx, "amend", []merge.RewritePair{{
		OldID: base.ID(),
		NewID: prepared.Commit.ID(),
	}}); err != nil {
		t.Fatalf("RunPostRewrite: %v", err)
	}
	logged, err := os.ReadFile(rewriteOut)
	if err != nil {
		t.Fatal(err)
	}
	wantLog := base.ID().String() + " " + prepared.Commit.ID().String() + "\n"
	if string(logged) != wantLog {
		t.Fatalf("post-rewrite stdin = %q, want %q", string(logged), wantLog)
	}

	// 4. ShellExecRunner runs sh -c <cmd> and maps non-zero exit to SequenceFuncFailedError.
	shellOpts := repo.ShellExecOptions{
		Authorizer: allowAuth,
		Runner:     host.ExecProgramRunner(),
	}
	if runtime.GOOS == "windows" {
		shellOpts.ShellProgram = testExe
		shellOpts.Env = append(os.Environ(), mergeHookHelperEnv+"=sh")
	}
	execRunner := repo.NewShellExecRunner(shellOpts)
	okExec, err := execRunner.RunExec(ctx, merge.ExecRequest{
		Position:   0,
		Command:    []byte("printf hello"),
		CurrentTip: base,
		Objects:    store,
	})
	if err != nil || string(okExec.Output) != "hello" {
		t.Fatalf("RunExec(ok) = (%+v, %v)", okExec, err)
	}
	_, err = execRunner.RunExec(ctx, merge.ExecRequest{
		Position:   2,
		Command:    []byte("printf fail-out; exit 7"),
		CurrentTip: base,
		Objects:    store,
	})
	var seqFnErr *merge.SequenceFuncFailedError
	if !errors.Is(err, merge.ErrSequenceFuncFailed) || !errors.As(err, &seqFnErr) || seqFnErr.Position != 2 || string(seqFnErr.Output) != "fail-out" {
		t.Fatalf("RunExec(fail) = %v (%+v), want SequenceFuncFailedError at pos 2", err, seqFnErr)
	}

	// 5. ApplypatchMsgHook (`final-commit` filename arg), PreApplypatchHook (0 args), PostApplypatchHook (0 args).
	applyMsgScript := writeScript("applypatch-msg", `test "$(basename "$1")" = "final-commit" && printf "Acked-by: Hook\n" >> "$1"`)
	preApplyScript := writeScript("pre-applypatch", `test "$#" -eq 0 && printf "pre-ok"`)
	postApplyScript := writeScript("post-applypatch", `test "$#" -eq 0 && printf "post-ok"`)

	amMsgHook := repo.NewApplypatchMsgHook(applyMsgScript, "", allowedOpts)
	updatedMsg, _, err := amMsgHook.RunApplypatchMsg(ctx, merge.AMHookContext{Ordinal: 1}, []byte("subj\n\n"))
	if err != nil || string(updatedMsg) != "subj\n\nAcked-by: Hook\n" {
		t.Fatalf("RunApplypatchMsg = (%q, %v)", updatedMsg, err)
	}
	preHook := repo.NewPreApplypatchHook(preApplyScript, allowedOpts)
	if out, err := preHook.RunPreApplypatch(ctx, merge.AMHookContext{Ordinal: 1}); err != nil || string(out) != "pre-ok" {
		t.Fatalf("RunPreApplypatch = (%q, %v)", out, err)
	}
	postHook := repo.NewPostApplypatchHook(postApplyScript, allowedOpts)
	if out, err := postHook.RunPostApplypatch(ctx, merge.AMHookContext{Ordinal: 1}, base.ID()); err != nil || string(out) != "post-ok" {
		t.Fatalf("RunPostApplypatch = (%q, %v)", out, err)
	}
}
