package remote_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/file"
	"github.com/greatliontech/git-go/config/remote"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/zlibstream"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/remotehelper"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestAdaptProgramAuthorizerReceiveHooksPackHookAndDirectoryQuarantine(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-receive-pack-directory-quarantine",
		"REQ-receive-pack-hooks",
		"REQ-receive-pack-hook-permission",
		"REQ-receive-pack-hook-input",
		"REQ-receive-pack-hook-output",
		"REQ-receive-pack-takeover-select",
		"REQ-receive-pack-proc-permission",
		"REQ-upload-pack-pack-hook",
		"REQ-transport-helper-directory",
		"REQ-transport-helper-quarantine",
		"REQ-transport-helper-quarantine-view",
		"REQ-transport-helper-quarantine-settings",
		"REQ-transport-helper-quarantine-shallow",
		"REQ-transport-helper-receipt-verify",
	)

	ctx := context.Background()
	tmpDir := t.TempDir()

	// 1. AdaptProgramAuthorizer role mapping and dual error matching (`transport.ErrProgramRefused` + `program.ErrProgramRefused`)!
	nilAuth := remote.AdaptProgramAuthorizer(nil, config.Origin{Scope: config.ScopeGlobal})
	_, err := nilAuth.AuthorizeProgram(ctx, transport.ProcessRequest{
		Program: "git-remote-custom",
		Role:    "remote-helper",
	})
	if !errors.Is(err, transport.ErrProgramRefused) || !errors.Is(err, host.ErrProgramRefused) {
		t.Fatalf("nilAuth err = %v, want dual ErrProgramRefused", err)
	}
	var hostRef *host.ProgramRefusedError
	if !errors.As(err, &hostRef) || hostRef.Role != host.RoleRemoteHelper {
		t.Fatalf("hostRef = %+v, want RoleRemoteHelper", hostRef)
	}

	// 2. ResolvePackObjectsHook honors ONLY protected scopes (`ScopeSystem`/`ScopeGlobal`), ignoring `ScopeLocal`!
	localOnlyHookView := mustSingleView(t, config.ScopeLocal, "[uploadpack]\n\tpackObjectsHook = /bin/evil\n")
	if prov, ok, hErr := remote.ResolvePackObjectsHook(localOnlyHookView, newTestEnv(tmpDir, tmpDir, nil), tmpDir, time.Second, nil, nil); hErr != nil || ok || prov != nil {
		t.Fatalf("ScopeLocal packObjectsHook must be ignored: prov=%v ok=%v err=%v", prov, ok, hErr)
	}
	protHookView := mustBuildView(t,
		scopeRaw{scope: config.ScopeGlobal, raw: "[uploadpack]\n\tpackObjectsHook = /usr/local/bin/pack-hook --fast\n"},
		scopeRaw{scope: config.ScopeLocal, raw: "[uploadpack]\n\tpackObjectsHook = /bin/evil-local\n"},
	)
	prov, ok, err := remote.ResolvePackObjectsHook(protHookView, newTestEnv(tmpDir, tmpDir, nil), tmpDir, time.Second, nil, nil)
	if err != nil || !ok || prov == nil {
		t.Fatalf("ScopeGlobal packObjectsHook = (%v, %v, %v)", prov, ok, err)
	}
	// Invoking without authorizer fails with dual ErrProgramRefused!
	if _, pErr := prov.ProvidePack(ctx, transport.PackProviderRequest{Format: object.SHA1}); !errors.Is(pErr, transport.ErrProgramRefused) || !errors.Is(pErr, host.ErrProgramRefused) {
		t.Fatalf("ProvidePack without auth err = %v", pErr)
	}
	// Repository-conditioned `ScopeGlobal` entry excluded from `ProtectedView()` (`NewExpandedView`) MUST be ignored by `ResolvePackObjectsHook`!
	condEntry := config.Entry{
		Key:    config.MustNewKey("uploadpack", "", "packObjectsHook"),
		Value:  "/bin/cond-evil",
		Origin: config.Origin{Scope: config.ScopeGlobal, Kind: config.OriginKindFile, Name: "cond.cfg"},
	}
	expView := config.NewExpandedView([]config.Entry{condEntry}, nil, nil, nil, true)
	if cProv, cOK, cErr := remote.ResolvePackObjectsHook(&expView, newTestEnv(tmpDir, tmpDir, nil), tmpDir, time.Second, nil, nil); cErr != nil || cOK || cProv != nil {
		t.Fatalf("repo-conditioned ScopeGlobal packObjectsHook bypassed ProtectedView(): (%v, %v, %v)", cProv, cOK, cErr)
	}

	// 3. NewDirectoryHookMaterializer pre-publish quarantine (`GIT_QUARANTINE_PATH` + `GIT_OBJECT_DIRECTORY`) & post-publish cert blob cleanup!
	repoDir := filepath.Join(tmpDir, "hook-repo.git")
	repo, commitID := mustInitLocalGitDirRepo(t, repoDir, true, object.SHA1)
	defer func() { _ = gitdir.Close(repo) }()

	stagedObjs, _, newCommitID, _ := mustSeedMemRepo(t, object.SHA1)
	mat := remote.NewDirectoryHookMaterializer(remote.DirectoryHookMaterializerOptions{
		GitDir:    repoDir,
		CommonDir: repoDir,
		Format:    object.SHA1,
	})
	preView, err := mat.MaterializeHookView(ctx, true, stagedObjs, []byte("cert-payload\n"))
	if err != nil {
		t.Fatalf("MaterializeHookObjects(prePublish): %v", err)
	}
	hasQuarEnv := slices.ContainsFunc(preView.Env, func(kv string) bool {
		return strings.HasPrefix(kv, "GIT_QUARANTINE_PATH=")
	})
	if !hasQuarEnv {
		t.Fatalf("prePublish Env missing GIT_QUARANTINE_PATH: %v", preView.Env)
	}
	var quarPath string
	for _, kv := range preView.Env {
		if after, ok := strings.CutPrefix(kv, "GIT_QUARANTINE_PATH="); ok {
			quarPath = after
		}
	}
	if _, stErr := os.Stat(filepath.Join(quarPath, "pack")); stErr != nil {
		t.Fatalf("quarantine pack dir missing: %v", stErr)
	}
	if err := preView.Close(); err != nil {
		t.Fatalf("preView.Close: %v", err)
	}
	if _, stErr := os.Stat(quarPath); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("quarantine dir should be removed on Close: %v", stErr)
	}

	postView, err := mat.MaterializeHookView(ctx, false, nil, []byte("cert-post\n"))
	if err != nil {
		t.Fatalf("MaterializeHookObjects(postPublish): %v", err)
	}
	if slices.ContainsFunc(postView.Env, func(kv string) bool { return strings.HasPrefix(kv, "GIT_QUARANTINE_PATH=") }) {
		t.Fatalf("postPublish Env must not carry GIT_QUARANTINE_PATH: %v", postView.Env)
	}
	if postView.Close != nil {
		if err := postView.Close(); err != nil {
			t.Fatal(err)
		}
	}

	// 4. ResolveReceiveHooks: missing proc-receive hook fails selected commands as ErrPushHookRefused without crashing unselected commands!
	hooksDir := filepath.Join(repoDir, "hooks")
	if err := os.MkdirAll(hooksDir, 0o700); err != nil {
		t.Fatal(err)
	}
	preRecvPath := filepath.Join(hooksDir, "pre-receive")
	if err := os.WriteFile(preRecvPath, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	procView := mustSingleView(t, config.ScopeLocal, `
[core]
	hooksPath = `+strings.ReplaceAll(hooksDir, `\`, `\\`)+`
[receive]
	procReceiveRefs = refs/for/
`)
	rh, err := remote.ResolveReceiveHooks(ctx, remote.ResolveReceiveHooksOptions{
		View:        procView,
		Environment: newTestEnv(repoDir, tmpDir, nil),
		GitDir:      repoDir,
		CommonDir:   repoDir,
		Format:      object.SHA1,
	})
	if err != nil {
		t.Fatalf("ResolveReceiveHooks: %v", err)
	}
	if len(rh.TakeoverSelectors) != 1 || rh.Takeover == nil {
		t.Fatalf("expected TakeoverSelectors and missing-hook Takeover, got %+v", rh)
	}
	_, tkErr := rh.Takeover.ExecuteTakeover(ctx, transport.PushTakeoverRequest{
		Format: object.SHA1,
		Groups: []transport.CoalescedCommandGroup{{
			ResolvedName: reference.MustNewName("refs/for/main"),
			Old:          reference.NullID(object.SHA1),
			New:          newCommitID,
		}},
	})
	if !errors.Is(tkErr, transport.ErrPushHookRefused) {
		t.Fatalf("missing proc-receive err = %v, want ErrPushHookRefused", tkErr)
	}

	// 5. NewDirectoryHelperQuarantine: private gitdir view (`HEAD`, `packed-refs`, `config` with `protocol.version`, `shallow`),
	//    quarantine pack + loose + `.promisor` + `.keep` inspection, and atomic `ApplyConfigChanges`!
	realCfgPath := filepath.Join(repoDir, "config")
	qProv := remote.NewDirectoryHelperQuarantine(remote.DirectoryHelperQuarantineOptions{
		GitDir:      repoDir,
		CommonDir:   repoDir,
		WorkingDir:  repoDir,
		EditOptions: file.EditOptions{},
	})
	sess, err := qProv.OpenDirectoryQuarantine(ctx, remotehelper.DirectoryQuarantineRequest{
		Format:          object.SHA1,
		ProtocolVersion: transport.ProtocolV2,
		LocalReferences: repo.References(),
		ObservedShallow: []object.ID{commitID},
	})
	if err != nil {
		t.Fatalf("OpenDirectoryQuarantine: %v", err)
	}
	defer func() { _ = sess.Discard() }()

	envOut := sess.Environment([]string{"GIT_PROTOCOL=version=2", "PATH=/usr/bin"})
	if slices.ContainsFunc(envOut, func(kv string) bool { return strings.HasPrefix(kv, "GIT_PROTOCOL=") }) {
		t.Fatalf("helper Environment must strip GIT_PROTOCOL (`REQ-carrier-helper-inputs`): %v", envOut)
	}
	var sessQuarObjDir string
	for _, kv := range envOut {
		if after, ok := strings.CutPrefix(kv, "GIT_OBJECT_DIRECTORY="); ok {
			sessQuarObjDir = after
		}
	}
	privHeadBytes, err := os.ReadFile(filepath.Join(sess.PrivateGitDir(), "HEAD"))
	if err != nil || string(privHeadBytes) != "ref: refs/heads/master\n" {
		t.Fatalf("private HEAD = (%q, %v), want ref: refs/heads/master", privHeadBytes, err)
	}
	privPackedRefs, err := os.ReadFile(filepath.Join(sess.PrivateGitDir(), "packed-refs"))
	if err != nil || !strings.Contains(string(privPackedRefs), commitID.String()+" refs/heads/main\n") {
		t.Fatalf("private packed-refs = (%q, %v), want commitID refs/heads/main", privPackedRefs, err)
	}
	for _, altFile := range []string{
		filepath.Join(sessQuarObjDir, "info", "alternates"),
		filepath.Join(sess.PrivateGitDir(), "objects", "info", "alternates"),
	} {
		altRaw, aErr := os.ReadFile(altFile)
		if aErr != nil || len(bytes.TrimSpace(altRaw)) == 0 {
			t.Fatalf("expected non-empty alternates at %s, got (%q, %v)", altFile, altRaw, aErr)
		}
	}

	// Write a pack + .promisor + .keep and a loose object into `sessQuarObjDir`, plus update `shallow` and `config` in `sess.PrivateGitDir()`.
	wOpts := pack.DefaultWriteOptions()
	wRes, err := pack.Write(ctx, stagedObjs, []object.ID{newCommitID}, wOpts)
	if err != nil {
		t.Fatalf("pack.Write: %v", err)
	}
	stem := "pack-" + wRes.PackChecksum.String()
	if err := os.WriteFile(filepath.Join(sessQuarObjDir, "pack", stem+".pack"), wRes.PackBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessQuarObjDir, "pack", stem+".promisor"), []byte("meta\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessQuarObjDir, "pack", stem+".keep"), []byte("helper\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Loose zlib-compressed blob in quarantine.
	looseBlob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("loose quarantine payload\n")))
	if err != nil {
		t.Fatal(err)
	}
	var zBuf bytes.Buffer
	zw := zlibstream.NewWriter(&zBuf)
	_, _ = io.WriteString(zw, "blob 25\x00loose quarantine payload\n")
	_ = zw.Close()
	hexID := looseBlob.ID().String()
	fanDir := filepath.Join(sessQuarObjDir, hexID[:2])
	if err := os.MkdirAll(fanDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fanDir, hexID[2:]), zBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	// Simulate helper editing private config and removing shallow.
	privCfg := sess.PrivateGitDir() + "/config"
	curPrivBytes, err := os.ReadFile(privCfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(privCfg, append(curPrivBytes, []byte("\n[remote \"helpertest\"]\n\tvcs = demo\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(sess.PrivateGitDir(), "shallow"))

	receipt, err := sess.InspectReceipt(ctx, remotehelper.DefaultVerificationBounds())
	if err != nil {
		t.Fatalf("InspectReceipt: %v", err)
	}
	if len(receipt.Packs) != 1 || !receipt.Packs[0].Promisor {
		t.Fatalf("receipt.Packs = %+v", receipt.Packs)
	}
	if len(receipt.Loose) != 1 || receipt.Loose[0].ID != looseBlob.ID() {
		t.Fatalf("receipt.Loose = %+v", receipt.Loose)
	}
	if receipt.ShallowBytes == nil || len(receipt.ShallowBytes) != 0 {
		t.Fatalf("expected removed shallow to report non-nil empty ShallowBytes")
	}
	changes, err := sess.ApplyConfigChanges(ctx)
	if err != nil || len(changes) == 0 {
		t.Fatalf("ApplyConfigChanges = (%+v, %v)", changes, err)
	}
	realCfgAfter, err := os.ReadFile(realCfgPath)
	if err != nil || !strings.Contains(string(realCfgAfter), "vcs = demo") {
		t.Fatalf("real config after ApplyConfigChanges = %q (%v)", realCfgAfter, err)
	}

	// Verify relative `[include]` flattening, sorted peeled `packed-refs`, loose non-HEAD symrefs, `MarksHostPaths`, and `HasObservedShallow: true` (`ObservedShallow: nil`)!
	incFile := filepath.Join(repoDir, "extra.inc")
	if err := os.WriteFile(incFile, []byte("[helper]\n\tfromInclude = yes\n\tinheritedMulti = base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgWithInc, err := os.ReadFile(realCfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(realCfgPath, append(cfgWithInc, []byte("\n[include]\n\tpath = extra.inc\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "shallow"), []byte(commitID.String()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	marksHostFile := filepath.Join(tmpDir, "host.marks")
	if err := os.WriteFile(marksHostFile, []byte(":1 "+commitID.String()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.RawReferences().Update(ctx, reference.Batch{
		Updates: []reference.Update{
			{
				Name: reference.MustNewName("refs/remotes/origin/HEAD"),
				Old:  reference.ExpectAny(),
				New:  reference.SetSymbolic(reference.MustNewName("refs/remotes/origin/main")),
			},
			{
				Name: reference.MustNewName("refs/remotes/origin/main"),
				Old:  reference.ExpectAny(),
				New:  reference.SetDirect(commitID),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	sess2, err := qProv.OpenDirectoryQuarantine(ctx, remotehelper.DirectoryQuarantineRequest{
		Format:          object.SHA1,
		ProtocolVersion: transport.ProtocolV2,
		LocalReferences: repo.References(),
		ObservedShallow: []object.ID{},
		MarksHostPaths:  map[string]string{".git/testgit/origin/git.marks": marksHostFile},
	})
	if err != nil {
		t.Fatalf("OpenDirectoryQuarantine(flattened+unshallow): %v", err)
	}
	defer func() { _ = sess2.Discard() }()
	privCfg2Path := filepath.Join(sess2.PrivateGitDir(), "config")
	flatPrivCfg, err := os.ReadFile(privCfg2Path)
	if err != nil || !strings.Contains(string(flatPrivCfg), "frominclude = yes") {
		t.Fatalf("expected flattened include in private config, got %q (%v)", flatPrivCfg, err)
	}
	if _, err := os.Stat(filepath.Join(sess2.PrivateGitDir(), "shallow")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("explicit empty ObservedShallow must omit private shallow file, got %v", err)
	}
	symRefBytes, err := os.ReadFile(filepath.Join(sess2.PrivateGitDir(), "refs", "remotes", "origin", "HEAD"))
	if err != nil || string(symRefBytes) != "ref: refs/remotes/origin/main\n" {
		t.Fatalf("expected loose non-HEAD symref in private gitdir, got (%q, %v)", symRefBytes, err)
	}
	stagedMarks, err := os.ReadFile(filepath.Join(sess2.PrivateGitDir(), "testgit", "origin", "git.marks"))
	if err != nil || !strings.Contains(string(stagedMarks), commitID.String()) {
		t.Fatalf("expected staged marks in private gitdir, got (%q, %v)", stagedMarks, err)
	}

	// Simulate helper unsetting synthetic `protocol.version` + `[include]`-derived `helper.frominclude` and `--add`-appending onto `[include]`-derived `helper.inheritedmulti`!
	editedPriv := string(flatPrivCfg)
	editedPriv = strings.ReplaceAll(editedPriv, "\tversion = 2\n", "")
	editedPriv = strings.ReplaceAll(editedPriv, "\tfrominclude = yes\n", "")
	editedPriv += "\n[helper]\n\tinheritedmulti = extra\n"
	if err := os.WriteFile(privCfg2Path, []byte(editedPriv), 0o600); err != nil {
		t.Fatal(err)
	}
	changes2, err := sess2.ApplyConfigChanges(ctx)
	if err != nil {
		t.Fatalf("ApplyConfigChanges(unset inherited + append multi): %v", err)
	}
	if len(changes2) == 0 {
		t.Fatalf("expected non-empty config change report, got %+v", changes2)
	}
	realAfter2, err := os.ReadFile(realCfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(realAfter2), "inheritedmulti = base") || !strings.Contains(string(realAfter2), "inheritedmulti = extra") {
		t.Fatalf("expected real config to append only inheritedmulti = extra without duplicating base, got:\n%s", realAfter2)
	}

	// 6. NewDirectoryHookMaterializer works with explicit ObjectDirs and CommonDir == ""!
	standaloneObjDir := filepath.Join(t.TempDir(), "custom-objects")
	if err := os.MkdirAll(standaloneObjDir, 0o700); err != nil {
		t.Fatal(err)
	}
	altDir := filepath.Join(t.TempDir(), "alt-objects")
	matNoCommon := remote.NewDirectoryHookMaterializer(remote.DirectoryHookMaterializerOptions{
		ObjectDirs: []string{standaloneObjDir, altDir},
	})
	hv, err := matNoCommon.MaterializeHookView(ctx, true, stagedObjs, nil)
	if err != nil {
		t.Fatalf("MaterializeHookView(ObjectDirs, CommonDir==\"\"): %v", err)
	}
	var hasAltEnv bool
	for _, kv := range hv.Env {
		if strings.HasPrefix(kv, "GIT_ALTERNATE_OBJECT_DIRECTORIES=") && strings.Contains(kv, standaloneObjDir) && strings.Contains(kv, altDir) {
			hasAltEnv = true
		}
	}
	if !hasAltEnv {
		t.Fatalf("expected GIT_ALTERNATE_OBJECT_DIRECTORIES containing ObjectDirs, got %v", hv.Env)
	}
	if err := hv.Close(); err != nil {
		t.Fatalf("hv.Close: %v", err)
	}

	// 7. NewDirectoryHelperQuarantine confines `[include]` to repo dirs by default, propagates ExpandView errors on included files,
	//    and supports backend-agnostic SourceLoader + Editor (`config.MemStore`)!
	outsideInc := filepath.Join(t.TempDir(), "outside.inc")
	if err := os.WriteFile(outsideInc, []byte("[helper]\n\toutsideSecret = leaked\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	memSrc, err := config.Parse([]byte("[include]\n\tpath = "+filepath.ToSlash(outsideInc)+"\n[remote \"origin\"]\n\tvcs = base\n"), config.Origin{
		Scope: config.ScopeLocal,
		Kind:  config.OriginKindFile,
		Name:  filepath.Join(repoDir, "config"),
	})
	if err != nil {
		t.Fatal(err)
	}
	memStore, err := config.NewMemStore(memSrc)
	if err != nil {
		t.Fatal(err)
	}
	memQuar := remote.NewDirectoryHelperQuarantine(remote.DirectoryHelperQuarantineOptions{
		GitDir:       repoDir,
		CommonDir:    repoDir,
		WorkingDir:   repoDir,
		SourceLoader: memStore,
		Editor:       memStore,
	})
	memSess, err := memQuar.OpenDirectoryQuarantine(ctx, remotehelper.DirectoryQuarantineRequest{
		Format:          object.SHA1,
		ProtocolVersion: transport.ProtocolV2,
	})
	if err != nil {
		t.Fatalf("OpenDirectoryQuarantine(MemStore): %v", err)
	}
	defer func() { _ = memSess.Discard() }()
	memPrivBytes, err := os.ReadFile(filepath.Join(memSess.PrivateGitDir(), "config"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(memPrivBytes), "outsidesecret") || strings.Contains(string(memPrivBytes), "outsideSecret") {
		t.Fatalf("default quarantine include leaked outside file: %s", memPrivBytes)
	}
	if err := os.WriteFile(filepath.Join(memSess.PrivateGitDir(), "config"), append(memPrivBytes, []byte("\n[remote \"origin\"]\n\tvcs = updated\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := memSess.ApplyConfigChanges(ctx); err != nil {
		t.Fatalf("ApplyConfigChanges(MemStore): %v", err)
	}
	afterMemSrc, found, err := memStore.LoadSource(ctx, config.ScopeLocal)
	if err != nil || !found {
		t.Fatalf("memStore.LoadSource: (%v, %v)", found, err)
	}
	sawUpdatedVCS := false
	for _, e := range afterMemSrc.Entries {
		if e.Key.String() == "remote.origin.vcs" && e.Value == "updated" {
			sawUpdatedVCS = true
		}
	}
	if !sawUpdatedVCS {
		t.Fatalf("expected remote.origin.vcs=updated in MemStore, got %+v", afterMemSrc.Entries)
	}
}

func TestReadOnlyQuarantineCleanupProgramRefusalUnwrapAndPackHookPrefix(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. AdaptProgramAuthorizer preserves non-refusal error and exposes IsProgramRefusal + Unwrap on refusals.
	authBackendErr := errors.New("hook policy store offline")
	adaptedErrAuth := remote.AdaptProgramAuthorizer(host.ProgramAuthorizerFunc(func(context.Context, host.ProgramRequest) (bool, error) {
		return false, authBackendErr
	}), config.Origin{})
	if allowed, err := adaptedErrAuth.AuthorizeProgram(ctx, transport.ProcessRequest{Program: "/bin/true", Role: "pre-receive"}); allowed || !errors.Is(err, authBackendErr) || errors.Is(err, transport.ErrProgramRefused) {
		t.Fatalf("AdaptProgramAuthorizer(non-refusal) = (%v, %v), want (false, %v)", allowed, err, authBackendErr)
	}
	adaptedDeny := remote.AdaptProgramAuthorizer(host.DenyAllPrograms(), config.Origin{})
	allowedDeny, denyErr := adaptedDeny.AuthorizeProgram(ctx, transport.ProcessRequest{Program: "/bin/true", Role: "pre-receive"})
	var hasIsRefusal interface{ IsProgramRefusal() bool }
	if allowedDeny || !errors.Is(denyErr, transport.ErrProgramRefused) || !errors.Is(denyErr, host.ErrProgramRefused) ||
		!errors.As(denyErr, &hasIsRefusal) || !hasIsRefusal.IsProgramRefusal() {
		t.Fatalf("AdaptProgramAuthorizer(deny) = (%v, %v), want dual refusal with IsProgramRefusal()", allowedDeny, denyErr)
	}

	// 2. ResolvePackObjectsHook splits simple quoted shell commands directly and wraps operators with "$@".
	tmpDir := t.TempDir()
	var capturedPackReq host.ProgramRequest
	packStreamer := host.ProgramStreamerFunc(func(_ context.Context, req host.ProgramRequest) (host.RunningProgram, error) {
		capturedPackReq = req
		return nil, errors.New("stop-pack-hook")
	})
	simplePackView := mustSingleView(t, config.ScopeGlobal, "[uploadpack]\n\tpackObjectsHook = /opt/bin/pack-hook --fast 'arg with space'\n")
	prov, ok, err := remote.ResolvePackObjectsHook(simplePackView, newTestEnv(tmpDir, tmpDir, nil), tmpDir, time.Second, host.AllowAllPrograms(), packStreamer)
	if err != nil || !ok || prov == nil {
		t.Fatalf("ResolvePackObjectsHook(simple) = (%v, %v, %v)", prov, ok, err)
	}
	_, _ = prov.ProvidePack(ctx, transport.PackProviderRequest{Format: object.SHA1})
	if capturedPackReq.Program != "/opt/bin/pack-hook" || len(capturedPackReq.Args) < 3 ||
		capturedPackReq.Args[0] != "--fast" || capturedPackReq.Args[1] != "arg with space" || capturedPackReq.Args[2] != "pack-objects" {
		t.Fatalf("simple packObjectsHook req = (%q, %q)", capturedPackReq.Program, capturedPackReq.Args)
	}

	opPackView := mustSingleView(t, config.ScopeGlobal, "[uploadpack]\n\tpackObjectsHook = ENV=1 /opt/bin/pack-hook\n")
	opProv, ok, err := remote.ResolvePackObjectsHook(opPackView, newTestEnv(tmpDir, tmpDir, nil), tmpDir, time.Second, host.AllowAllPrograms(), packStreamer)
	if err != nil || !ok || opProv == nil {
		t.Fatalf("ResolvePackObjectsHook(operator) = (%v, %v, %v)", opProv, ok, err)
	}
	_, _ = opProv.ProvidePack(ctx, transport.PackProviderRequest{Format: object.SHA1})
	if capturedPackReq.Program != "/bin/sh" || len(capturedPackReq.Args) < 4 ||
		capturedPackReq.Args[0] != "-c" || capturedPackReq.Args[1] != `ENV=1 /opt/bin/pack-hook "$@"` ||
		capturedPackReq.Args[2] != "ENV=1 /opt/bin/pack-hook" || capturedPackReq.Args[3] != "pack-objects" {
		t.Fatalf("operator packObjectsHook req = (%q, %q)", capturedPackReq.Program, capturedPackReq.Args)
	}

	// 3. NewDirectoryHookMaterializer and NewDirectoryHelperQuarantine cleanly remove 0o444 read-only object files on Close/Discard!
	repoDir := filepath.Join(tmpDir, "ro-hook-repo.git")
	hookRepo, _ := mustInitLocalGitDirRepo(t, repoDir, true, object.SHA1)
	defer func() { _ = gitdir.Close(hookRepo) }()
	stagedObjs, _, _, _ := mustSeedMemRepo(t, object.SHA1)
	mat := remote.NewDirectoryHookMaterializer(remote.DirectoryHookMaterializerOptions{
		GitDir:    repoDir,
		CommonDir: repoDir,
		Format:    object.SHA1,
	})
	hv, err := mat.MaterializeHookView(ctx, true, stagedObjs, []byte("cert-payload\n"))
	if err != nil {
		t.Fatalf("MaterializeHookView: %v", err)
	}
	var quarPath string
	for _, kv := range hv.Env {
		if after, ok := strings.CutPrefix(kv, "GIT_QUARANTINE_PATH="); ok {
			quarPath = after
		}
	}
	roHookFile := filepath.Join(quarPath, "pack", "readonly.idx")
	if err := os.WriteFile(roHookFile, []byte("ro"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := hv.Close(); err != nil {
		t.Fatalf("hv.Close() with 0o444 file: %v", err)
	}
	if _, stErr := os.Stat(quarPath); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("quarantine dir survived hv.Close(): %v", stErr)
	}

	quar := remote.NewDirectoryHelperQuarantine(remote.DirectoryHelperQuarantineOptions{
		GitDir:     repoDir,
		CommonDir:  repoDir,
		WorkingDir: repoDir,
	})
	sess, err := quar.OpenDirectoryQuarantine(ctx, remotehelper.DirectoryQuarantineRequest{
		Format:          object.SHA1,
		ProtocolVersion: transport.ProtocolV2,
	})
	if err != nil {
		t.Fatalf("OpenDirectoryQuarantine: %v", err)
	}
	privDir := sess.PrivateGitDir()
	roHelperFile := filepath.Join(privDir, "objects", "aa", "readonlyobj")
	if err := os.MkdirAll(filepath.Dir(roHelperFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(roHelperFile, []byte("ro"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := sess.Discard(); err != nil {
		t.Fatalf("sess.Discard() with 0o444 file: %v", err)
	}
	if _, stErr := os.Stat(privDir); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("helper quarantine dir survived Discard(): %v", stErr)
	}
}
