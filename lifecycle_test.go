package git_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go"
	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/file"
	cfgremote "github.com/greatliontech/git-go/config/remote"
	cfgstores "github.com/greatliontech/git-go/config/stores"
	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/quote"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/porcelain/maintenance"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/porcelain/submodule"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	objmem "github.com/greatliontech/git-go/stores/object/mem"
	refmem "github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/syntax/gitdate"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/git-go/worktree"
)

func TestMain(m *testing.M) {
	switch mode := os.Getenv("GITGO_LIFECYCLE_CRED_HELPER_MODE"); mode {
	case "early-exit-0", "early-exit-1":
		if len(os.Args) > 1 && os.Args[len(os.Args)-1] == "get" {
			var prefix [256]byte
			n, _ := io.ReadFull(os.Stdin, prefix[:])
			if !strings.Contains(string(prefix[:n]), `wwwauth[]=Basic realm="git-go"`) {
				_, _ = fmt.Fprintf(os.Stderr, "missing wwwauth challenge in stdin prefix (%d bytes): %q\n", n, string(prefix[:n]))
				os.Exit(2)
			}
		}
		// Close stdin immediately while >520 KiB of WWW-Authenticate lines remain unread in the pipe.
		_ = os.Stdin.Close()
		if mode == "early-exit-0" {
			_, _ = io.WriteString(os.Stdout, "username=alice\npassword=s3cr3t-pass\n")
			os.Exit(0)
		}
		_, _ = io.WriteString(os.Stderr, "fatal: helper refused https://alice:s3cr3t-pass@example.invalid/vault\n")
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func quoteGitINIValue(raw string) string {
	esc := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(raw)
	return `"` + esc + `"`
}

func parseSingleConfigView(t *testing.T, rawINI string) *config.View {
	t.Helper()
	src, err := config.Parse([]byte(rawINI), config.Origin{
		Scope: config.ScopeLocal,
		Kind:  config.OriginKindFile,
		Name:  "lifecycle.gitconfig",
	})
	if err != nil {
		t.Fatalf("config.Parse: %v", err)
	}
	v, err := config.NewView(src)
	if err != nil {
		t.Fatalf("config.NewView: %v", err)
	}
	return &v
}

func startLargeChallengeAuthHTTPServer(t *testing.T, bareDir, wantUser, wantPass string) *httptest.Server {
	t.Helper()
	ctx := context.Background()
	repo, err := git.Open(ctx, bareDir, git.DefaultOpenOptions())
	if err != nil {
		t.Fatalf("git.Open(bareDir): %v", err)
	}
	t.Cleanup(func() { _ = gitdir.Close(repo) })

	upOpts := transport.DefaultUploadPackOptions()
	upOpts.Format = repo.Format()
	upOpts.Objects = repo.Objects()
	upOpts.References = repo.References()
	upOpts.IDPolicy = transport.IDPolicyAnythingInStore

	srvOpts := transport.DefaultHTTPServerOptions()
	srvOpts.SmartHandler = transport.ServiceHandlerFunc(func(sCtx context.Context, req transport.ServiceServerRequest, streams *transport.ServiceStreams) error {
		return transport.NewUploadPackHandler(upOpts).ServeGitService(sCtx, req, streams)
	})
	gitHandler := transport.NewHTTPHandler(srvOpts, nil)

	largeChallenge := `Basic realm="git-go", opaque="` + strings.Repeat("c", 32768) + `"`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != wantUser || p != wantPass {
			for range 16 {
				w.Header().Add("WWW-Authenticate", largeChallenge)
			}
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		gitHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestCrossTierAuthenticatedCloneAndCopyWithEarlyExitAndRefusingHelpers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()

	bareDir := filepath.Join(root, "auth-origin.git")
	seedCommitID := seedBareRootRepo(t, bareDir)
	authSrv := startLargeChallengeAuthHTTPServer(t, bareDir, "alice", "s3cr3t-pass")

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	helperCmd := "!" + quote.SQQuote(exe)
	cfgView := parseSingleConfigView(t, "[credential]\n\thelper = "+quoteGitINIValue(helperCmd)+"\n")

	buildDialWithHelper := func(t *testing.T, procOpts cfgremote.HelperProcessOptions) transport.DialOptions {
		t.Helper()
		credSrc, cErr := cfgremote.NewConfiguredHelperSource(cfgView, procOpts)
		if cErr != nil {
			t.Fatalf("NewConfiguredHelperSource: %v", cErr)
		}
		httpSettings := transport.DefaultHTTPClientSettings()
		httpSettings.AllowCleartextCreds = true
		httpCarrier, hErr := transport.NewHTTPCarrierFromSettings(httpSettings, transport.DefaultHTTPCarrierOptions())
		if hErr != nil {
			t.Fatalf("NewHTTPCarrierFromSettings: %v", hErr)
		}
		dial := git.DefaultCloneOptions().Dial
		dial.Bounds.MaxHeaderBytes = 1 << 20
		dial.Carriers = transport.NewCarrierSet(
			transport.CarrierEntry{Name: "http", Carrier: httpCarrier},
			transport.CarrierEntry{Name: "https", Carrier: httpCarrier},
		)
		dial.Credentials = []credential.Source{credSrc}
		return dial
	}

	// 1. Subprocess helper closing stdin immediately and exiting 0 under >512 KiB WWW-Authenticate challenge
	//    authenticates end-to-end across host -> config/remote -> credential -> transport -> gitdir -> git.Clone,
	//    then closes and removes cleanly via os.RemoveAll.
	okProcOpts := cfgremote.DefaultHelperProcessOptions()
	okProcOpts.Authorizer = host.AllowProgramRoles(host.RoleCredentialHelper)
	okProcOpts.Streamer = host.ExecProgramStreamer()
	okProcOpts.Env = append(os.Environ(), "GITGO_LIFECYCLE_CRED_HELPER_MODE=early-exit-0")

	okCloneDir := filepath.Join(root, "cloned-ok")
	okCloneOpts := git.DefaultCloneOptions()
	okCloneOpts.Dial = buildDialWithHelper(t, okProcOpts)
	okRes, err := git.Clone(ctx, authSrv.URL, okCloneDir, okCloneOpts)
	if err != nil {
		t.Fatalf("git.Clone(early-exit-0 helper over >512 KiB challenge): %v", err)
	}
	t.Cleanup(func() { _ = gitdir.Close(okRes.Repository) })
	headVal, err := okRes.Repository.References().Lookup(ctx, reference.MustNewName("refs/heads/main"))
	if err != nil || headVal.TargetID() != seedCommitID {
		t.Fatalf("cloned refs/heads/main = (%v, %v), want %s", headVal, err, seedCommitID)
	}
	if err := gitdir.Close(okRes.Repository); err != nil {
		t.Fatalf("gitdir.Close(cloned repo): %v", err)
	}
	if err := os.RemoveAll(okCloneDir); err != nil {
		t.Fatalf("os.RemoveAll(okCloneDir): %v", err)
	}

	// 2. Subprocess helper closing stdin immediately and exiting 1 under >512 KiB WWW-Authenticate challenge
	//    never deadlocks on broken pipe, unwraps *credential.SourceFailedError across both git.Clone and git.Copy,
	//    redacts embedded stderr secrets in errors and Events, and rolls back destination directory under ProfileAtomic.
	var (
		evMu       sync.Mutex
		evMessages []string
	)
	recordEvent := transport.EventSinkFunc(func(ev transport.Event) {
		evMu.Lock()
		evMessages = append(evMessages, string(ev.Message))
		evMu.Unlock()
	})
	failProcOpts := okProcOpts
	failProcOpts.Env = append(os.Environ(), "GITGO_LIFECYCLE_CRED_HELPER_MODE=early-exit-1")
	failProcOpts.Events = recordEvent
	failDial := buildDialWithHelper(t, failProcOpts)
	failDial.Events = recordEvent

	failCloneDir := filepath.Join(root, "cloned-fail-exit1")
	failCloneOpts := git.DefaultCloneOptions()
	failCloneOpts.Dial = failDial
	_, err = git.Clone(ctx, authSrv.URL, failCloneDir, failCloneOpts)
	var srcFailed *credential.SourceFailedError
	if !errors.Is(err, credential.ErrSourceFailed) || !errors.As(err, &srcFailed) {
		t.Fatalf("git.Clone(early-exit-1 helper) = %v, want *credential.SourceFailedError", err)
	}
	if strings.Contains(err.Error(), "s3cr3t-pass") {
		t.Fatalf("git.Clone error leaked helper stderr secret: %v", err)
	}
	if _, stErr := os.Lstat(failCloneDir); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("failed git.Clone left destination %s on disk: %v", failCloneDir, stErr)
	}

	dstObjs, _ := objmem.New(object.SHA1, objmem.DefaultOptions())
	dstRefs, _ := refmem.New(object.SHA1, refmem.DefaultOptions())
	cpFailOpts := git.DefaultCopyOptions()
	cpFailOpts.Dial = failDial
	_, err = git.Copy(ctx, remote.FromURL(authSrv.URL), remote.ToStores(dstObjs, dstRefs), cpFailOpts)
	srcFailed = nil
	if !errors.Is(err, credential.ErrSourceFailed) || !errors.As(err, &srcFailed) {
		t.Fatalf("git.Copy(early-exit-1 helper) = %v, want *credential.SourceFailedError", err)
	}
	if strings.Contains(err.Error(), "s3cr3t-pass") {
		t.Fatalf("git.Copy error leaked helper stderr secret: %v", err)
	}
	evMu.Lock()
	capturedEvents := slices.Clone(evMessages)
	evMu.Unlock()
	for _, msg := range capturedEvents {
		if strings.Contains(msg, "s3cr3t-pass") {
			t.Fatalf("emitted EventSink message leaked helper stderr secret: %q", msg)
		}
	}

	// 3. Denied external program execution (host.DenyAllPrograms) unwraps BOTH credential.ErrProgramRefused
	//    and transport.ErrProgramRefused end-to-end across git.Clone and git.Copy.
	refuseProcOpts := cfgremote.DefaultHelperProcessOptions()
	refuseProcOpts.Authorizer = host.DenyAllPrograms()
	refuseProcOpts.Streamer = host.ExecProgramStreamer()
	refuseDial := buildDialWithHelper(t, refuseProcOpts)

	refuseCloneDir := filepath.Join(root, "cloned-refused")
	refuseCloneOpts := git.DefaultCloneOptions()
	refuseCloneOpts.Dial = refuseDial
	_, err = git.Clone(ctx, authSrv.URL, refuseCloneDir, refuseCloneOpts)
	if !errors.Is(err, credential.ErrProgramRefused) || !errors.Is(err, transport.ErrProgramRefused) {
		t.Fatalf("git.Clone(DenyAllPrograms) = %v, want both credential.ErrProgramRefused and transport.ErrProgramRefused", err)
	}
	if _, stErr := os.Lstat(refuseCloneDir); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("refused git.Clone left destination %s on disk: %v", refuseCloneDir, stErr)
	}

	cpRefuseOpts := git.DefaultCopyOptions()
	cpRefuseOpts.Dial = refuseDial
	_, err = git.Copy(ctx, remote.FromURL(authSrv.URL), remote.ToStores(dstObjs, dstRefs), cpRefuseOpts)
	if !errors.Is(err, credential.ErrProgramRefused) || !errors.Is(err, transport.ErrProgramRefused) {
		t.Fatalf("git.Copy(DenyAllPrograms) = %v, want both credential.ErrProgramRefused and transport.ErrProgramRefused", err)
	}
}

func TestCrossTierHermeticEnvironmentIsolationUnderHostileProcessEnv(t *testing.T) {
	ctx := context.Background()
	root := realTempDir(t)

	bareDir := filepath.Join(root, "hermetic-origin.git")
	seedID := seedBareRootRepo(t, bareDir)
	httpSrv := startSmartHTTPRepoServer(t, bareDir)

	poisonCfg := filepath.Join(root, "poison.gitconfig")
	poisonBody := strings.Join([]string{
		`[user]`,
		`	name = PoisonedAmbientUser`,
		`[url "https://127.0.0.1:1/blocked/"]`,
		`	insteadOf = http://`,
		`	insteadOf = https://`,
		`[http]`,
		`	proxy = http://127.0.0.1:1`,
		`[credential]`,
		`	helper = !false`,
		"",
	}, "\n")
	if err := os.MkdirAll(filepath.Join(root, "git"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, cfgPath := range []string{
		poisonCfg,
		filepath.Join(root, ".gitconfig"),
		filepath.Join(root, "git", "config"),
	} {
		if err := os.WriteFile(cfgPath, []byte(poisonBody), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("XDG_CONFIG_HOME", root)
	t.Setenv("GIT_CONFIG_GLOBAL", poisonCfg)
	t.Setenv("GIT_CONFIG_SYSTEM", poisonCfg)
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("ALL_PROXY", "socks5://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")
	t.Setenv("GIT_DIR", filepath.Join(root, "nonexistent-git-dir"))
	t.Setenv("GIT_WORK_TREE", filepath.Join(root, "nonexistent-wt"))
	t.Setenv("GIT_OBJECT_DIRECTORY", filepath.Join(root, "nonexistent-objs"))
	t.Setenv("GIT_ALTERNATE_OBJECT_DIRECTORIES", filepath.Join(root, "nonexistent-alts"))
	t.Setenv("PATH", "")

	// Zero-value host.Environment and file.IsolatedProfile never read ambient OS env or home config paths!
	var zeroEnv host.Environment
	if gotEnv := zeroEnv.Environ(); len(gotEnv) != 0 {
		t.Fatalf("zero host.Environment.Environ() = %v, want empty", gotEnv)
	}
	isoProf := file.IsolatedProfile(file.IsolatedOptions{})
	isoView, err := file.LoadProtectedView(ctx, isoProf)
	if err != nil {
		t.Fatalf("LoadProtectedView(IsolatedProfile): %v", err)
	}
	if entries, _ := isoView.Entries(); len(entries) != 0 {
		t.Fatalf("IsolatedProfile leaked ambient entries: %+v", entries)
	}
	ambSources, err := file.LoadAmbientSources(ctx, zeroEnv, "")
	if err != nil || len(ambSources) != 0 {
		t.Fatalf("LoadAmbientSources(zeroEnv) under poisoned env = (%v, %v), want empty", ambSources, err)
	}

	// DefaultCloneOptions, DefaultOpenOptions, DefaultDiscoverOptions, and DefaultCopyOptions
	// ignore HTTP_PROXY / GIT_CONFIG_GLOBAL / GIT_DIR / PATH completely!
	cloneDir := filepath.Join(root, "hermetic-clone")
	clRes, err := git.Clone(ctx, httpSrv.URL, cloneDir, git.DefaultCloneOptions())
	if err != nil {
		t.Fatalf("git.Clone under hostile process env: %v", err)
	}
	t.Cleanup(func() { _ = gitdir.Close(clRes.Repository) })
	if err := gitdir.Close(clRes.Repository); err != nil {
		t.Fatal(err)
	}

	lay, err := git.Discover(ctx, cloneDir, git.DefaultDiscoverOptions())
	if err != nil || lay.WorktreeRoot != cloneDir {
		t.Fatalf("git.Discover under hostile GIT_DIR = (%+v, %v), want WorktreeRoot %q", lay, err, cloneDir)
	}
	reopened, err := git.Open(ctx, lay.GitDir, git.DefaultOpenOptions())
	if err != nil {
		t.Fatalf("git.Open under hostile GIT_OBJECT_DIRECTORY: %v", err)
	}
	t.Cleanup(func() { _ = gitdir.Close(reopened) })
	headVal, err := reopened.References().Lookup(ctx, reference.MustNewName("refs/heads/main"))
	if err != nil || headVal.TargetID() != seedID {
		t.Fatalf("reopened refs/heads/main = (%v, %v), want %s", headVal, err, seedID)
	}
	if err := gitdir.Close(reopened); err != nil {
		t.Fatal(err)
	}

	dstObjs, _ := objmem.New(object.SHA1, objmem.DefaultOptions())
	dstRefs, _ := refmem.New(object.SHA1, refmem.DefaultOptions())
	if _, err := git.Copy(ctx, remote.FromURL(httpSrv.URL), remote.ToStores(dstObjs, dstRefs), git.DefaultCopyOptions()); err != nil {
		t.Fatalf("git.Copy under hostile HTTP_PROXY: %v", err)
	}
	if err := os.RemoveAll(cloneDir); err != nil {
		t.Fatalf("os.RemoveAll(cloneDir): %v", err)
	}
}

func TestCrossTierConcurrentReadersAcrossRepackCompactionGCAndAlternates(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	actor := object.Identity{Name: "Maint", Email: "maint@example.com", When: object.RecordedTime{Seconds: 1700000500}}

	persistCommitWithBlob := func(repoObjs object.Store, content string, parents []object.Commit) (object.ID, object.Commit) {
		b, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent(content))
		if err != nil {
			t.Fatal(err)
		}
		if err := repoObjs.Persist(ctx, b); err != nil {
			t.Fatal(err)
		}
		ent, err := object.NewEntry("payload.txt", object.ModeRegular, b)
		if err != nil {
			t.Fatal(err)
		}
		tr, err := object.NewTree(ctx, object.SHA1, []object.Entry{ent})
		if err != nil {
			t.Fatal(err)
		}
		if err := repoObjs.Persist(ctx, tr); err != nil {
			t.Fatal(err)
		}
		cm, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
			Tree:      tr,
			Parents:   parents,
			Author:    actor,
			Committer: actor,
			Message:   object.NewStringContent(content),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := repoObjs.Persist(ctx, cm); err != nil {
			t.Fatal(err)
		}
		return b.ID(), cm
	}

	// Primary alternate holding base history + secondary alternate added mid-flight via EditAlternates.
	alt1Dir := filepath.Join(root, "alt1.git")
	alt1Init := git.DefaultInitOptions()
	alt1Init.Bare = true
	alt1Repo, err := git.Init(ctx, alt1Dir, alt1Init)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gitdir.Close(alt1Repo) })
	alt1BlobID, alt1Commit := persistCommitWithBlob(alt1Repo.Objects(), "from-alt-1\n", nil)
	alt1Lay, _ := gitdir.LayoutOf(alt1Repo)

	alt2Dir := filepath.Join(root, "alt2.git")
	alt2Repo, err := git.Init(ctx, alt2Dir, alt1Init)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gitdir.Close(alt2Repo) })
	alt2BlobID, _ := persistCommitWithBlob(alt2Repo.Objects(), "from-alt-2\n", nil)
	alt2Lay, _ := gitdir.LayoutOf(alt2Repo)

	// Main repository using reftable references + initial alternate pointing to alt1.
	mainDir := filepath.Join(root, "main-repo")
	mainInit := git.DefaultInitOptions()
	mainInit.RefBackend = gitdir.RefBackendReftable
	mainInit.InitialBranch = reference.MustNewName("refs/heads/main")
	mainInit.Alternates = []string{alt1Lay.ObjectsDir}
	mainRepo, err := git.Init(ctx, mainDir, mainInit)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gitdir.Close(mainRepo) })

	var localBlobIDs []object.ID
	curParent := alt1Commit
	for i := range 6 {
		bID, cm := persistCommitWithBlob(mainRepo.Objects(), fmt.Sprintf("local-commit-%d\n", i), []object.Commit{curParent})
		localBlobIDs = append(localBlobIDs, bID)
		curParent = cm
		brName := reference.MustNewName(fmt.Sprintf("refs/heads/b-%d", i))
		if err := reference.Apply(ctx, mainRepo.References(), reference.Update{
			Name: brName,
			Old:  reference.ExpectAny(),
			New:  reference.SetDirect(cm.ID()),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := reference.Apply(reference.WithAllowCheckedOut(ctx), mainRepo.References(), reference.Update{
		Name: reference.MustNewName("refs/heads/main"),
		Old:  reference.ExpectAny(),
		New:  reference.SetDirect(curParent.ID()),
	}); err != nil {
		t.Fatal(err)
	}
	danglingBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("unreachable-loose-blob\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := mainRepo.Objects().Persist(ctx, danglingBlob); err != nil {
		t.Fatal(err)
	}

	rawObjStore, ok := object.UnwrapAs[*gitdir.ObjectStore](mainRepo.RawObjects())
	if !ok || rawObjStore == nil {
		t.Fatal("expected *gitdir.ObjectStore under mainRepo.RawObjects()")
	}
	maintTgt, err := maintenance.ForRepository(mainRepo)
	if err != nil {
		t.Fatal(err)
	}

	mustStayReadable := append(slices.Clone(localBlobIDs), alt1BlobID)
	var (
		alt2Mu         sync.RWMutex
		alt2Active     bool
		alt2Once       sync.Once
		alt2ObservedCh = make(chan struct{})
		readCount      atomic.Int64
		errOnce        sync.Once
		errCh          = make(chan struct{})
		firstErr       error
	)
	recordErr := func(e error) {
		if e != nil {
			errOnce.Do(func() {
				firstErr = e
				close(errCh)
			})
		}
	}

	stopCh := make(chan struct{})
	readyCh := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for worker := range 4 {
		wIdx := worker
		wg.Add(1)
		go func() {
			defer wg.Done()
			readyCh <- struct{}{}
			for iter := 0; ; iter++ {
				select {
				case <-stopCh:
					return
				default:
				}
				targetID := mustStayReadable[(wIdx+iter)%len(mustStayReadable)]
				has, hErr := mainRepo.Objects().Has(ctx, targetID)
				if hErr != nil || !has {
					recordErr(fmt.Errorf("Objects().Has(%s) = (%v, %v)", targetID, has, hErr))
					return
				}
				obj, oErr := mainRepo.Objects().Object(ctx, targetID)
				if oErr != nil {
					recordErr(fmt.Errorf("Objects().Object(%s): %w", targetID, oErr))
					return
				}
				bl, ok := obj.(object.Blob)
				if !ok {
					recordErr(fmt.Errorf("expected Blob for %s, got %T", targetID, obj))
					return
				}
				rc, cErr := bl.Open(ctx)
				if cErr != nil {
					recordErr(cErr)
					return
				}
				data, rErr := io.ReadAll(rc)
				_ = rc.Close()
				if rErr != nil || len(data) == 0 {
					recordErr(fmt.Errorf("stream read %s: len=%d err=%v", targetID, len(data), rErr))
					return
				}
				alt2Mu.RLock()
				if alt2Active {
					has2, h2Err := mainRepo.Objects().Has(ctx, alt2BlobID)
					alt2Mu.RUnlock()
					if h2Err != nil || !has2 {
						recordErr(fmt.Errorf("alt2Blob Has = (%v, %v)", has2, h2Err))
						return
					}
					alt2Once.Do(func() { close(alt2ObservedCh) })
				} else {
					alt2Mu.RUnlock()
				}
				v, lErr := mainRepo.References().Lookup(ctx, reference.MustNewName("refs/heads/main"))
				if lErr != nil || v.TargetID() != curParent.ID() {
					recordErr(fmt.Errorf("Lookup(refs/heads/main) = (%v, %v)", v, lErr))
					return
				}
				seenBranches := 0
				if eErr := mainRepo.References().Each(ctx, "refs/heads/", func(reference.Ref) error {
					seenBranches++
					return nil
				}); eErr != nil || seenBranches < 7 {
					recordErr(fmt.Errorf("Each(refs/heads/) = (count=%d, err=%v)", seenBranches, eErr))
					return
				}
				readCount.Add(1)
			}
		}()
	}
	for range 4 {
		<-readyCh
	}

	// Race writer lifecycle operations against the 4 live reader goroutines:
	// 1. Repack loose objects + write MIDX.
	repOpts := maintenance.DefaultRepackOptions()
	repOpts.Mode = maintenance.RewriteModeAllIntoOne
	repOpts.WriteMIDX = maintenance.WriteMIDXSingle
	if _, err := maintenance.Repack(ctx, maintTgt, repOpts); err != nil {
		close(stopCh)
		wg.Wait()
		t.Fatalf("maintenance.Repack under concurrent reads: %v", err)
	}

	// 2. Compact reftable stack via PackRefs.
	packRefsOpts := maintenance.DefaultPackRefsTaskOptions()
	packRefsOpts.All = true
	if _, err := maintenance.PackRefs(ctx, maintTgt, packRefsOpts); err != nil {
		close(stopCh)
		wg.Wait()
		t.Fatalf("maintenance.PackRefs (reftable compaction) under concurrent reads: %v", err)
	}

	// 3. Dynamically add alt2 via EditAlternates, verify live visibility, then remove alt2 before Dissociate.
	if _, err := rawObjStore.EditAlternates(
		ctx,
		rawObjStore.Alternates(),
		[]gitdir.AlternateEdit{{Op: gitdir.AlternateAdd, Path: alt2Lay.ObjectsDir}},
		10*time.Second,
		10*time.Second,
	); err != nil {
		close(stopCh)
		wg.Wait()
		t.Fatalf("EditAlternates(add alt2): %v", err)
	}
	alt2Mu.Lock()
	alt2Active = true
	alt2Mu.Unlock()
	if _, err := mainRepo.Objects().Object(ctx, alt2BlobID); err != nil {
		close(stopCh)
		wg.Wait()
		t.Fatalf("expected alt2BlobID readable after EditAlternates: %v", err)
	}
	select {
	case <-alt2ObservedCh:
	case <-errCh:
		close(stopCh)
		wg.Wait()
		t.Fatalf("concurrent reader failed before observing alt2BlobID: %v", firstErr)
	}
	alt2Mu.Lock()
	alt2Active = false
	alt2Mu.Unlock()
	if _, err := rawObjStore.EditAlternates(
		ctx,
		rawObjStore.Alternates(),
		[]gitdir.AlternateEdit{{Op: gitdir.AlternateRemove, Path: alt2Lay.ObjectsDir}},
		10*time.Second,
		10*time.Second,
	); err != nil {
		close(stopCh)
		wg.Wait()
		t.Fatalf("EditAlternates(remove alt2): %v", err)
	}

	// 4. Dissociate alt1 so all reachable objects are imported locally while readers continue!
	dissocOpts := gitdir.DefaultDissociateOptions()
	dissocOpts.RootSources = []gc.RootSource{mainRepo.RootSource()}
	if _, err := rawObjStore.Dissociate(ctx, dissocOpts); err != nil {
		close(stopCh)
		wg.Wait()
		t.Fatalf("Dissociate under concurrent reads: %v", err)
	}

	// 5. Run full GC with PruneExpire="now" while live readers stream reachable blobs!
	evalNow := time.Now().UTC().Add(time.Hour)
	gcOpts := maintenance.DefaultGCOptions(evalNow)
	gcOpts.CruftPacks = false
	nowCutoff, err := gitdate.ParseExpiryDate("now", evalNow)
	if err != nil {
		close(stopCh)
		wg.Wait()
		t.Fatal(err)
	}
	gcOpts.PruneExpire = nowCutoff
	if _, err := maintenance.GC(ctx, maintTgt, gcOpts); err != nil {
		close(stopCh)
		wg.Wait()
		t.Fatalf("maintenance.GC under concurrent reads: %v", err)
	}

	close(stopCh)
	wg.Wait()

	if firstErr != nil {
		t.Fatalf("concurrent reader failed during repack/compaction/alternates/GC: %v", firstErr)
	}
	if readCount.Load() == 0 {
		t.Fatal("expected concurrent reader iterations > 0")
	}
	// Live reader pins held during Repack, Dissociate (RetainAll), or GC defer physical
	// pack unlinking; draining deferred packs conservatively re-homes uncovered entries
	// from RetainAll-deferred packs before the next unpinned GC pass prunes them.
	for pass := 0; pass < 2; pass++ {
		hasDangling, hErr := mainRepo.Objects().Has(ctx, danglingBlob.ID())
		if hErr != nil {
			t.Fatalf("Objects().Has(danglingBlob): %v", hErr)
		}
		if !hasDangling {
			break
		}
		if _, err := maintenance.GC(ctx, maintTgt, gcOpts); err != nil {
			t.Fatalf("post-drain maintenance.GC pass %d: %v", pass+1, err)
		}
	}
	if hasDangling, err := mainRepo.Objects().Has(ctx, danglingBlob.ID()); err != nil || hasDangling {
		t.Fatalf("expected danglingBlob pruned by GC after reader drain, got has=%v err=%v", hasDangling, err)
	}

	// Close and delete alt1 first to prove Dissociate severed all alternate dependencies, then close and delete mainRepo & alt2!
	for _, pair := range []struct {
		name string
		repo *repository.Repository
		dir  string
	}{
		{"alt1", alt1Repo, alt1Dir},
		{"alt2", alt2Repo, alt2Dir},
	} {
		if err := gitdir.Close(pair.repo); err != nil {
			t.Fatalf("Close(%s): %v", pair.name, err)
		}
		if err := os.RemoveAll(pair.dir); err != nil {
			t.Fatalf("RemoveAll(%s): %v", pair.name, err)
		}
	}
	if hasAlt1AfterDelete, err := mainRepo.Objects().Has(ctx, alt1BlobID); err != nil || !hasAlt1AfterDelete {
		t.Fatalf("expected dissociated alt1BlobID still readable after deleting alt1Dir: has=%v err=%v", hasAlt1AfterDelete, err)
	}
	if err := gitdir.Close(mainRepo); err != nil {
		t.Fatalf("Close(mainRepo): %v", err)
	}
	if err := os.RemoveAll(mainDir); err != nil {
		t.Fatalf("RemoveAll(mainDir): %v", err)
	}
}

func TestCrossTierReadOnlyFilesLinkedWorktreesSubmodulesCloseAndRemoveAll(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	actor := object.Identity{Name: "SubUser", Email: "sub@example.com", When: object.RecordedTime{Seconds: 1700000900}}

	// 1. Seed a local submodule origin repository.
	subOriginDir := filepath.Join(root, "sub-origin")
	subOriginInit := git.DefaultInitOptions()
	subOriginInit.InitialBranch = reference.MustNewName("refs/heads/main")
	subOriginRepo, err := git.Init(ctx, subOriginDir, subOriginInit)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gitdir.Close(subOriginRepo) })
	subBlob, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("submodule-v1\n"))
	_ = subOriginRepo.Objects().Persist(ctx, subBlob)
	subEnt, _ := object.NewEntry("sub.txt", object.ModeRegular, subBlob)
	subTree, _ := object.NewTree(ctx, object.SHA1, []object.Entry{subEnt})
	_ = subOriginRepo.Objects().Persist(ctx, subTree)
	subCommit, _ := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      subTree,
		Author:    actor,
		Committer: actor,
		Message:   object.NewStringContent("sub init\n"),
	})
	_ = subOriginRepo.Objects().Persist(ctx, subCommit)
	_ = reference.Apply(reference.WithAllowCheckedOut(ctx), subOriginRepo.References(), reference.Update{
		Name: reference.MustNewName("refs/heads/main"),
		Old:  reference.ExpectAny(),
		New:  reference.SetDirect(subCommit.ID()),
	})
	_ = gitdir.Close(subOriginRepo)

	// 2. Initialize superproject, commit initial file, add child submodule, and attach a linked worktree!
	superDir := filepath.Join(root, "super")
	superInit := git.DefaultInitOptions()
	superInit.InitialBranch = reference.MustNewName("refs/heads/main")
	superRepo, err := git.Init(ctx, superDir, superInit)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gitdir.Close(superRepo) })
	superWT, err := superRepo.Worktree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := superWT.Workspace().WriteFile(ctx, "README.md", strings.NewReader("super\n"), worktree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	addOpts := worktree.DefaultAddOptions()
	addOpts.All = true
	if _, err := superWT.Add(ctx, addOpts); err != nil {
		t.Fatal(err)
	}
	cmActor := merge.ActorFromIdentity(actor)
	cmOpts := worktree.DefaultCommitOptions()
	cmOpts.Prepare.Author = cmActor
	cmOpts.Prepare.Committer = cmActor
	cmOpts.Prepare.Message = []byte("super init\n")
	superC1, err := superWT.Commit(ctx, cmOpts)
	if err != nil {
		t.Fatal(err)
	}

	superLay, _ := gitdir.LayoutOf(superRepo)
	cfgStore := cfgstores.NewSubmoduleConfigStore(cfgstores.SubmoduleConfigStoreOptions{
		CommonDir: superLay.CommonDir,
		GitDir:    superLay.GitDir,
	})

	allowAllSchemes := transport.SchemePolicyFunc(func(transport.SchemeCheckRequest) bool { return true })
	drOpts := submodule.DefaultDirectoryResolverOptions()
	drOpts.ParentGitDir = superLay.GitDir
	drOpts.ParentCommonDir = superLay.CommonDir
	drOpts.ParentWorktreeRoot = superDir
	drOpts.URLPolicy = urlpolicy.AllowAll()
	drOpts.ChildConfig = submodule.ChildConfigOpenerFunc(func(cCommon, cGit string) submodule.ConfigReader {
		return cfgStore.OpenChildStore(cCommon, cGit)
	})
	clOpts := submodule.DefaultTransportClonerOptions()
	clOpts.Dial.URLPolicy = urlpolicy.AllowAll()
	clOpts.Dial.SchemePolicy = allowAllSchemes
	clOpts.ChildConfig = drOpts.ChildConfig
	clOpts.Committer = actor

	subTgt, err := submodule.ForWorktree(superWT)
	if err != nil {
		t.Fatal(err)
	}
	subTgt = subTgt.
		WithConfig(cfgStore).
		WithResolver(submodule.NewDirectoryResolver(drOpts)).
		WithCloner(submodule.NewTransportCloner(clOpts)).
		WithURLPolicy(urlpolicy.AllowAll()).
		WithSchemePolicy(allowAllSchemes)

	subAdd := submodule.DefaultAddOptions()
	subAdd.URL = subOriginDir
	subAdd.Path = "vendor/sub"
	if _, err := submodule.Add(ctx, subTgt, subAdd); err != nil {
		t.Fatalf("submodule.Add: %v", err)
	}

	wtMgr, err := superRepo.RequireWorktreeManager("lifecycle-test")
	if err != nil {
		t.Fatal(err)
	}
	linkedBranch := reference.MustNewName("refs/heads/linked-topic")
	if err := reference.Apply(ctx, superRepo.References(), reference.Update{
		Name: linkedBranch,
		Old:  reference.ExpectNoRef(),
		New:  reference.SetDirect(superC1.Prepared.Commit.ID()),
	}); err != nil {
		t.Fatal(err)
	}
	linkedDir := filepath.Join(root, "linked-wt")
	linkedWT, _, err := wtMgr.AddWorktree(ctx, worktree.AddWorktreeOptions{
		Path:   linkedDir,
		ID:     "wt-two",
		Branch: linkedBranch,
	})
	if err != nil || linkedWT == nil {
		t.Fatalf("AddWorktree: (%v, %v)", linkedWT, err)
	}

	// 3. Create a simulated stale 0o444 quarantine directory + 0o444 loose/pack objects,
	//    verify read-only cleanup and GC retirement, then immediately Close() and os.RemoveAll(root)!
	staleQuar := filepath.Join(superLay.ObjectsDir, "incoming-stale-quarantine", "pack")
	if err := os.MkdirAll(staleQuar, 0o755); err != nil {
		t.Fatal(err)
	}
	roQuarPack := filepath.Join(staleQuar, "pack-ro.pack")
	if err := os.WriteFile(roQuarPack, []byte("stale-quarantine"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(staleQuar, 0o555); err != nil {
		t.Fatal(err)
	}
	if err := fsio.RemoveTreeNoFollow(ctx, filepath.Join(superLay.ObjectsDir, "incoming-stale-quarantine"), nil); err != nil {
		t.Fatalf("RemoveTreeNoFollow(0o444 quarantine): %v", err)
	}

	roGarbage, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("readonly-garbage-loose\n"))
	if err := superRepo.Objects().Persist(ctx, roGarbage); err != nil {
		t.Fatal(err)
	}
	hexID := roGarbage.ID().String()
	loosePath := filepath.Join(superLay.ObjectsDir, hexID[:2], hexID[2:])
	if err := os.Chmod(loosePath, 0o444); err != nil {
		t.Fatalf("Chmod(0o444 loose object): %v", err)
	}

	evalNow := time.Now().UTC().Add(time.Hour)
	maintSuper, err := maintenance.ForRepository(superRepo)
	if err != nil {
		t.Fatal(err)
	}
	gcOpts := maintenance.DefaultGCOptions(evalNow)
	gcOpts.CruftPacks = false
	nowCut, _ := gitdate.ParseExpiryDate("now", evalNow)
	gcOpts.PruneExpire = nowCut
	if _, err := maintenance.GC(ctx, maintSuper, gcOpts); err != nil {
		t.Fatalf("maintenance.GC over 0o444 loose object + linked worktree: %v", err)
	}
	if _, stErr := os.Lstat(loosePath); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("expected 0o444 unreachable loose object unlinked by GC, got %v", stErr)
	}
	// Mark generated packfiles 0o444 across both superproject and absorbed child submodule
	// (matching read-only pack permissions on disk) before gitdir.Close + stdlib os.RemoveAll!
	superPackCount := 0
	for _, packDir := range []string{
		filepath.Join(superLay.ObjectsDir, "pack"),
		filepath.Join(superLay.CommonDir, "modules", "vendor", "sub", "objects", "pack"),
	} {
		packEntries, rErr := os.ReadDir(packDir)
		if rErr != nil {
			t.Fatalf("ReadDir(%s): %v", packDir, rErr)
		}
		for _, pe := range packEntries {
			if pe.IsDir() {
				continue
			}
			fullPath := filepath.Join(packDir, pe.Name())
			if cErr := os.Chmod(fullPath, 0o444); cErr != nil {
				t.Fatalf("Chmod(0o444, %s): %v", fullPath, cErr)
			}
			if packDir == filepath.Join(superLay.ObjectsDir, "pack") && strings.HasSuffix(pe.Name(), ".pack") {
				superPackCount++
			}
		}
	}
	if superPackCount == 0 {
		t.Fatal("expected at least one .pack file in superproject objects/pack marked 0o444")
	}

	if err := gitdir.Close(superRepo); err != nil {
		t.Fatalf("gitdir.Close(superRepo): %v", err)
	}
	if err := os.RemoveAll(root); err != nil {
		t.Fatalf("os.RemoveAll(root) immediately after gitdir.Close across superproject + linked worktree + submodule: %v", err)
	}
	if _, stErr := os.Lstat(root); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("expected root completely removed after Close + os.RemoveAll, got %v", stErr)
	}
}
