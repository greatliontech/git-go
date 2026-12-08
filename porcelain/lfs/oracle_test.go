//go:build gitgo_oracle

package lfs_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config"
	cfglfs "github.com/greatliontech/git-go/config/lfs"
	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/lfs"
	lfshttp "github.com/greatliontech/git-go/lfs/http"
	"github.com/greatliontech/git-go/lib/filetree"
	plfs "github.com/greatliontech/git-go/porcelain/lfs"
	"github.com/greatliontech/git-go/stores/lfs/fs"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestOracleNativeGitFetchHeadAndPorcelainLFSInterop(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-native",
		"REQ-lfs-transfer-native",
		"REQ-lfs-transfer-fetch-head",
		"REQ-lfs-transfer-url-rewrite",
		"REQ-lfs-storage-setting",
		"REQ-lfs-filter-config",
		"REQ-lfs-transfer-fetch-separate",
	)

	h := testoracle.NewHarness(t)
	ctx := context.Background()
	root := t.TempDir()

	// 1. Create an upstream Git repo with `.lfsconfig` and an LFS pointer blob using pinned native `git`.
	upstreamDir := filepath.Join(root, "upstream")
	if err := os.MkdirAll(upstreamDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"config", "user.name", "Oracle User"},
		{"config", "user.email", "oracle@example.com"},
	} {
		if _, stderr, err := h.Execute(ctx, testoracle.RunRequest{Dir: upstreamDir, Args: args}); err != nil {
			t.Fatalf("git %v failed (%v): %s", args, err, stderr)
		}
	}

	srvLFSDir := filepath.Join(root, "srv-lfs")
	srvStore, err := lfsfs.Open(context.Background(), srvLFSDir, lfsfs.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srvStore.Close() }()

	payloadContent := []byte("native-git-oracle-interoperation-lfs-payload-content\n")
	srvPut, err := srvStore.PutPayload(ctx, bytes.NewReader(payloadContent), lfs.PutPayloadOptions{
		Bounds:             lfs.DefaultIOBounds(),
		Repo:               lfs.NewRepositoryID("oracle-repo"),
		Uploader:           lfs.NewPrincipalID("oracle-user"),
		RecordAvailability: true,
		Now:                time.Date(2026, 5, 4, 18, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	httpSrv := httptest.NewUnstartedServer(mux)
	httpSrv.Start()
	defer httpSrv.Close()

	lfsServer, err := lfshttp.NewServer(lfshttp.ServerOptions{
		Repo:     lfs.NewRepositoryID("oracle-repo"),
		BaseURL:  httpSrv.URL + "/oracle.git/info/lfs",
		Payloads: srvStore,
		Bounds:   lfshttp.DefaultBounds(),
		MaxTTL:   5 * time.Minute,
		Authorizer: lfs.ServerAuthorizerFunc(func(context.Context, lfs.ServerAuthRequest) (bool, error) {
			return true, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	mux.Handle("/", lfsServer)

	ptrBytes, err := lfs.EncodePointer(srvPut.Pair.OID, srvPut.Pair.Size, nil)
	if err != nil {
		t.Fatal(err)
	}
	lfsCfgContent := "[lfs]\n\tfetchinclude = assets/**\n"
	if err := os.WriteFile(filepath.Join(upstreamDir, ".lfsconfig"), []byte(lfsCfgContent), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(upstreamDir, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(upstreamDir, "assets", "data.bin"), ptrBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"add", ".lfsconfig", "assets/data.bin"},
		{"commit", "-m", "add lfsconfig and pointer"},
	} {
		if _, stderr, err := h.Execute(ctx, testoracle.RunRequest{Dir: upstreamDir, Args: args}); err != nil {
			t.Fatalf("git %v failed (%v): %s", args, err, stderr)
		}
	}

	// 2. Initialize a second local Git repository with NO configured remotes and run native
	// `git fetch <upstreamDir> main` so pinned native `git` writes a real `FETCH_HEAD` file.
	clientDir := filepath.Join(root, "client")
	if err := os.MkdirAll(clientDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"-c", "protocol.file.allow=always", "fetch", filepath.ToSlash(upstreamDir), "main"},
		{"checkout", "-f", "FETCH_HEAD"},
	} {
		if _, stderr, err := h.Execute(ctx, testoracle.RunRequest{Dir: clientDir, Args: args}); err != nil {
			t.Fatalf("git %v failed (%v): %s", args, err, stderr)
		}
	}

	clientCfgRaw := "[url \"" + httpSrv.URL + "/oracle\"]\n\tinsteadOf = " + filepath.ToSlash(upstreamDir) + "\n"
	cfgSrc, err := config.Parse([]byte(clientCfgRaw), config.Origin{Scope: config.ScopeLocal, Name: ".git/config"})
	if err != nil {
		t.Fatal(err)
	}
	cfgVw, err := config.NewView(cfgSrc)
	if err != nil {
		t.Fatal(err)
	}

	wtTree, err := filetree.OpenOS(clientDir, filetree.OSOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wtTree.Close() }()

	gitDirTree, err := filetree.OpenOS(filepath.Join(clientDir, ".git"), filetree.OSOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gitDirTree.Close() }()

	loadedLFSCfg, err := cfglfs.Load(ctx, cfglfs.SourceOptions{Worktree: wtTree})
	if err != nil || !loadedLFSCfg.Found {
		t.Fatalf("Load from native git checkout = (%+v, %v)", loadedLFSCfg, err)
	}
	merged := cfglfs.Merge(&cfgVw, loadedLFSCfg)

	ep, err := cfglfs.DiscoverEndpoint(ctx, merged, cfglfs.DiscoverEndpointOptions{
		Operation: lfs.TransferDownload,
		GitDir:    gitDirTree,
	})
	if err != nil {
		t.Fatalf("DiscoverEndpoint from native git FETCH_HEAD: %v", err)
	}
	if ep.Endpoint != httpSrv.URL+"/oracle.git/info/lfs" || ep.Origin.Key != "FETCH_HEAD" {
		t.Fatalf("discovered endpoint = %+v, want %s/oracle.git/info/lfs with FETCH_HEAD origin", ep, httpSrv.URL)
	}

	// 3. Resolve client LFS storage root via `gitdir.ResolveStorageDir` + `cfglfs.NewStorageRootResolver()`,
	// open via `lfsfs.Open`, fetch payload via `plfs.FetchPayloads`, and smudge the checked-out pointer blob!
	layout, err := gitdir.Resolve(ctx, filepath.Join(clientDir, ".git"), gitdir.DefaultResolveOptions())
	if err != nil {
		t.Fatal(err)
	}
	clientLFSDir, err := gitdir.ResolveStorageDir(ctx, layout, lfsfs.DefaultGitSubdir, cfglfs.NewStorageRootResolver())
	if err != nil {
		t.Fatal(err)
	}
	clientLFSStore, err := lfsfs.Open(ctx, clientLFSDir, lfsfs.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = clientLFSStore.Close() }()

	cOpts := lfshttp.DefaultClientOptions()
	cOpts.Exchange.Endpoint = ep.Endpoint
	cOpts.Exchange.Origin = ep.Origin
	cOpts.Exchange.AllowCleartext = true
	httpCli, err := lfshttp.NewClient(cOpts)
	if err != nil {
		t.Fatal(err)
	}

	checkedOutPtr, err := os.ReadFile(filepath.Join(clientDir, "assets", "data.bin"))
	if err != nil {
		t.Fatal(err)
	}
	parsedPtr, err := lfs.ParsePointer(checkedOutPtr)
	if err != nil {
		t.Fatalf("ParsePointer: %v", err)
	}

	fpOpts := plfs.DefaultFetchPayloadsOptions()
	fpOpts.Selection = cfglfs.TranslatePathSelection(merged)
	fpOpts.Endpoint = ep
	fpOpts.HTTPClient = httpCli

	// Without explicit URLPolicy consent, indirect FETCH_HEAD endpoint MUST be refused (`REQ-lfs-transfer-indirect-url`)!
	if _, err := plfs.FetchPayloads(
		ctx,
		clientLFSStore,
		[]lfs.PointerCandidate{{Path: "assets/data.bin", Pair: parsedPtr.Pair()}},
		fpOpts,
	); !errors.Is(err, urlpolicy.ErrURLRefused) {
		t.Fatalf("FetchPayloads(indirect FETCH_HEAD endpoint with nil URLPolicy) = %v, want ErrURLRefused", err)
	}

	fpOpts.URLPolicy = urlpolicy.AllowAll()
	if _, err := plfs.FetchPayloads(
		ctx,
		clientLFSStore,
		[]lfs.PointerCandidate{{Path: "assets/data.bin", Pair: parsedPtr.Pair()}},
		fpOpts,
	); err != nil {
		t.Fatalf("FetchPayloads: %v", err)
	}

	fOpts := lfs.DefaultFilterOptions()
	fOpts.Store = clientLFSStore
	fOpts.Selection = fpOpts.Selection
	var smudged bytes.Buffer
	smudgeRes, err := lfs.Smudge(ctx, "assets/data.bin", bytes.NewReader(checkedOutPtr), &smudged, fOpts)
	if err != nil || smudgeRes.Passthrough || smudgeRes.Excluded || smudgeRes.UsedFallback || !bytes.Equal(smudged.Bytes(), payloadContent) {
		t.Fatalf("Smudge = (%+v, %v, %q)", smudgeRes, err, strings.TrimSpace(smudged.String()))
	}
}
