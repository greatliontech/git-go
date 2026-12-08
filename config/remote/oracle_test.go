//go:build gitgo_oracle

package remote_test

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/remote"
	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestOracleNativeCredentialStoreAndHelperInteroperation(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-credential-native",
		"REQ-credential-helper-selection",
		"REQ-credential-store-files",
	)

	h := testoracle.NewHarness(t)
	ctx := context.Background()
	tmpDir := t.TempDir()
	storeFile := filepath.Join(tmpDir, ".git-credentials")

	// 1. Write a credential via `OpenCredentialFileStore` and verify native `git credential-store --file=... get` reads it identically!
	hostEnv := host.NewEnvironment(host.EnvironmentOptions{
		WorkingDir: tmpDir,
		HomeDir:    opt.Of(tmpDir),
	})
	store, err := remote.OpenCredentialFileStore(nil, hostEnv, storeFile)
	if err != nil {
		t.Fatalf("OpenCredentialFileStore: %v", err)
	}
	dest, err := credential.NewDestination("https", "oracle.example.com", "org/repo.git")
	if err != nil {
		t.Fatal(err)
	}
	cred, err := credential.NewBasic(dest, "oracle-alice", "oracle-secret-42", credential.BasicOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ReportOutcome(ctx, credential.Outcome{
		Kind:        credential.OutcomeApproved,
		Destination: dest,
		Credential:  cred,
		Now:         time.Unix(1700000000, 0),
	}); err != nil {
		t.Fatalf("store.ReportOutcome: %v", err)
	}

	stdout, stderr, err := h.Execute(ctx, testoracle.RunRequest{
		Dir:   tmpDir,
		Args:  []string{"credential-store", "--file=" + storeFile, "get"},
		Stdin: []byte("protocol=https\nhost=oracle.example.com\n\n"),
	})
	if err != nil {
		t.Fatalf("git credential-store get failed (%v): %s", err, stderr)
	}
	outStr := string(stdout)
	if !strings.Contains(outStr, "username=oracle-alice\n") || !strings.Contains(outStr, "password=oracle-secret-42\n") {
		t.Fatalf("native git credential-store output = %q", outStr)
	}

	// 2. Invoke native `git credential-store --file=...` THROUGH `remote.NewConfiguredHelperSource` + `host`!
	gitBin := h.Binary()
	cfgView := mustSingleView(t, config.ScopeLocal, "[credential]\n\thelper = !"+gitBin+" credential-store --file="+storeFile+"\n")
	osStreamer := host.ExecProgramStreamer()

	hOpts := remote.DefaultHelperProcessOptions()
	hOpts.WorkingDir = tmpDir
	hOpts.Env = []string{"HOME=" + tmpDir, "PATH=" + filepath.Dir(gitBin) + ":/usr/bin:/bin"}
	hOpts.Authorizer = host.ProgramAuthorizerFunc(func(_ context.Context, req host.ProgramRequest) (bool, error) {
		return req.Role == host.RoleCredentialHelper, nil
	})
	hOpts.Streamer = osStreamer

	helperSrc, err := remote.NewConfiguredHelperSource(cfgView, hOpts)
	if err != nil {
		t.Fatalf("NewConfiguredHelperSource: %v", err)
	}
	gotCred, ok, err := helperSrc.Get(ctx, credential.Request{Destination: dest})
	if err != nil || !ok || gotCred.Username() != "oracle-alice" || gotCred.Password() != "oracle-secret-42" {
		t.Fatalf("helperSrc.Get via native git credential-store = (%+v, %v, %v)", gotCred, ok, err)
	}
}

func TestOracleNamespacedServingAndReceiveHooksWithNativeGitClient(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-upload-pack-like-git",
		"REQ-upload-pack-namespace",
		"REQ-receive-pack-like-git",
		"REQ-receive-pack-namespace",
		"REQ-receive-pack-hooks",
		"REQ-receive-pack-directory-quarantine",
	)

	h := testoracle.NewHarness(t)
	ctx := context.Background()
	tmpDir := t.TempDir()

	// Create a bare server repository via gitdir.Init with a real `pre-receive` hook that verifies quarantine object access using native `git cat-file -e`!
	srvDir := filepath.Join(tmpDir, "srv.git")
	srvRepo, _ := mustInitLocalGitDirRepo(t, srvDir, true, object.SHA1)
	defer func() { _ = gitdir.Close(srvRepo) }()

	hooksDir := filepath.Join(srvDir, "hooks")
	if err := os.MkdirAll(hooksDir, 0o700); err != nil {
		t.Fatal(err)
	}
	markerPath := filepath.Join(tmpDir, "hook-verified.txt")
	hookScript := "#!/bin/sh\nset -eu\nwhile read old new ref; do\n  \"" + h.Binary() + "\" cat-file -e \"$new\"\n  printf '%s %s\\n' \"$ref\" \"${GIT_QUARANTINE_PATH:-missing}\" >> \"" + markerPath + "\"\ndone\n"
	if err := os.WriteFile(filepath.Join(hooksDir, "pre-receive"), []byte(hookScript), 0o700); err != nil {
		t.Fatal(err)
	}

	srvView := mustSingleView(t, config.ScopeLocal, `
[core]
	hooksPath = `+hooksDir+`
[receive]
	hideRefs = refs/hidden
`)
	srvEnv := host.NewEnvironment(host.EnvironmentOptions{
		WorkingDir: srvDir,
		HomeDir:    opt.Of(tmpDir),
		Env: map[string]string{
			"GIT_NAMESPACE": "acme",
			"PATH":          filepath.Dir(h.Binary()) + ":/usr/bin:/bin",
		},
	})
	osStreamer := host.ExecProgramStreamer()
	allowHooks := host.ProgramAuthorizerFunc(func(_ context.Context, _ host.ProgramRequest) (bool, error) {
		return true, nil
	})
	mat := remote.NewDirectoryHookMaterializer(remote.DirectoryHookMaterializerOptions{
		GitDir:    srvDir,
		CommonDir: srvDir,
		Format:    object.SHA1,
	})

	rpIn := remote.DefaultTranslateReceivePackInputs()
	rpIn.View = srvView
	rpIn.Environment = srvEnv
	rpIn.Format = object.SHA1
	rpIn.Objects = srvRepo.Objects()
	rpIn.Persister = srvRepo.Objects()
	rpIn.References = srvRepo.References()
	rpIn.GitDir = srvDir
	rpIn.CommonDir = srvDir
	rpIn.WorkingDir = srvDir
	rpIn.Authorizer = allowHooks
	rpIn.Streamer = osStreamer
	rpIn.HookMaterializer = mat
	rpOpts, err := remote.TranslateReceivePackOptions(ctx, rpIn)
	if err != nil {
		t.Fatalf("TranslateReceivePackOptions: %v", err)
	}
	upOpts, err := remote.TranslateUploadPackOptions(ctx, remote.TranslateUploadPackInputs{
		View:            srvView,
		Environment:     srvEnv,
		Format:          object.SHA1,
		Objects:         srvRepo.Objects(),
		References:      srvRepo.References(),
		ProtocolVersion: transport.ProtocolV2,
		Kind:            transport.ConversationStream,
	})
	if err != nil {
		t.Fatalf("TranslateUploadPackOptions: %v", err)
	}

	upHandler := transport.NewUploadPackHandler(upOpts)
	rpHandler := transport.NewReceivePackHandler(rpOpts)
	muxHandler := transport.ServiceHandlerFunc(func(sCtx context.Context, req transport.ServiceServerRequest, streams *transport.ServiceStreams) error {
		if req.Service == transport.ServiceReceivePack {
			return rpHandler.ServeGitService(sCtx, req, streams)
		}
		return upHandler.ServeGitService(sCtx, req, streams)
	})
	tcpOpts := transport.DefaultDaemonOptions()
	tcpOpts.ExportAll = true
	tcpOpts.Services.ReceivePack.Enabled = true
	tcpOpts.Opener = transport.DaemonRepositoryOpenerFunc(func(_ context.Context, candidatePath string) (*transport.DaemonRepository, bool, error) {
		return &transport.DaemonRepository{
			ResolvedPath: candidatePath,
			ExportOK:     true,
			Handler:      muxHandler,
		}, true, nil
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		for {
			conn, aErr := ln.Accept()
			if aErr != nil {
				if errors.Is(aErr, net.ErrClosed) {
					return
				}
				return
			}
			_, _ = transport.ServeGitTCP(ctx, conn, conn, tcpOpts, nil)
			_ = conn.Close()
		}
	}()
	defer func() {
		_ = ln.Close()
		<-srvDone
	}()
	gitURL := "git://" + ln.Addr().String() + "/srv.git"

	// Seed a client repo using native Git CLI and push to our git:// server under `GIT_NAMESPACE=acme`!
	clientDir := filepath.Join(tmpDir, "client")
	h.Run(ctx, tmpDir, "init", "--initial-branch=main", clientDir)
	if err := os.WriteFile(filepath.Join(clientDir, "hello.txt"), []byte("pushed from native git\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.Run(ctx, clientDir, "add", "hello.txt")
	h.Run(ctx, clientDir, "commit", "-m", "push commit")
	if _, stderr, pErr := h.Execute(ctx, testoracle.RunRequest{
		Dir:     clientDir,
		Args:    []string{"push", gitURL, "HEAD:refs/heads/feature"},
		Configs: map[string]string{"protocol.git.allow": "always"},
	}); pErr != nil {
		t.Fatalf("git push failed: %v (%s)", pErr, stderr)
	}

	// Verify hook executed with real `GIT_QUARANTINE_PATH` AND reference landed inside `refs/namespaces/acme/refs/heads/feature`!
	markerBytes, err := os.ReadFile(markerPath)
	if err != nil || !bytes.Contains(markerBytes, []byte("refs/heads/feature ")) || bytes.Contains(markerBytes, []byte("missing")) {
		t.Fatalf("hook marker = %q (%v)", markerBytes, err)
	}
	val, err := srvRepo.References().Lookup(ctx, reference.MustNewName("refs/namespaces/acme/refs/heads/feature"))
	if err != nil || !val.IsDirect() {
		t.Fatalf("namespaced ref Lookup = (%+v, %v)", val, err)
	}

	// Clone back via native `git clone` from the namespaced upload-pack server!
	cloneDir := filepath.Join(tmpDir, "cloned")
	if _, stderr, cErr := h.Execute(ctx, testoracle.RunRequest{
		Dir:     tmpDir,
		Args:    []string{"clone", "--branch", "feature", gitURL, cloneDir},
		Configs: map[string]string{"protocol.git.allow": "always"},
	}); cErr != nil {
		t.Fatalf("git clone failed: %v (%s)", cErr, stderr)
	}
	clonedPayload, err := os.ReadFile(filepath.Join(cloneDir, "hello.txt"))
	if err != nil || string(clonedPayload) != "pushed from native git\n" {
		t.Fatalf("cloned hello.txt = %q (%v)", clonedPayload, err)
	}
}
