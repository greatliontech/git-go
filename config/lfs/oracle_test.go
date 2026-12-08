//go:build gitgo_oracle

package lfs_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/greatliontech/git-go/config"
	cfglfs "github.com/greatliontech/git-go/config/lfs"
	"github.com/greatliontech/git-go/internal/testoracle"
	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestOracleNativeGitFetchHeadAndConfigLFSInterop(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-native",
		"REQ-lfs-transfer-native",
		"REQ-lfs-transfer-fetch-head",
		"REQ-lfs-transfer-url-rewrite",
		"REQ-lfs-storage-setting",
		"REQ-lfs-filter-config",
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

	payloadContent := []byte("native-git-oracle-interoperation-lfs-payload-content\n")
	pair, err := lfs.HashBytes(payloadContent)
	if err != nil {
		t.Fatal(err)
	}
	ptrBytes, err := lfs.EncodePointer(pair.OID, pair.Size, nil)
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

	// 2. Initialize a second local Git repository with NO configured remotes, configure custom `lfs.storage`,
	// and run native `git fetch <upstreamDir> main` so pinned native `git` writes a real `FETCH_HEAD` file.
	clientDir := filepath.Join(root, "client")
	if err := os.MkdirAll(clientDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"config", "lfs.storage", "custom-media"},
		{"-c", "protocol.file.allow=always", "fetch", filepath.ToSlash(upstreamDir), "main"},
		{"checkout", "-f", "FETCH_HEAD"},
	} {
		if _, stderr, err := h.Execute(ctx, testoracle.RunRequest{Dir: clientDir, Args: args}); err != nil {
			t.Fatalf("git %v failed (%v): %s", args, err, stderr)
		}
	}

	clientCfgRaw := "[url \"https://lfs-mirror.example.com/oracle\"]\n\tinsteadOf = " + filepath.ToSlash(upstreamDir) + "\n"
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

	gitDirPath := filepath.Join(clientDir, ".git")
	gitDirTree, err := filetree.OpenOS(gitDirPath, filetree.OSOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gitDirTree.Close() }()

	loadedLFSCfg, err := cfglfs.Load(ctx, cfglfs.SourceOptions{Worktree: wtTree})
	if err != nil || !loadedLFSCfg.Found {
		t.Fatalf("Load from native git checkout = (%+v, %v)", loadedLFSCfg, err)
	}
	merged := cfglfs.Merge(&cfgVw, loadedLFSCfg)

	// Verify `DiscoverEndpoint` parses native `git`'s `FETCH_HEAD` via BOTH `GitDir` AND `FetchHead` (`io.Reader`).
	ep, err := cfglfs.DiscoverEndpoint(ctx, merged, cfglfs.DiscoverEndpointOptions{
		Operation: lfs.TransferDownload,
		GitDir:    gitDirTree,
	})
	if err != nil {
		t.Fatalf("DiscoverEndpoint from native git FETCH_HEAD: %v", err)
	}
	if ep.Endpoint != "https://lfs-mirror.example.com/oracle.git/info/lfs" || ep.Origin.Key != "FETCH_HEAD" {
		t.Fatalf("discovered endpoint = %+v", ep)
	}

	rawFH, err := os.ReadFile(filepath.Join(gitDirPath, "FETCH_HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	epStream, err := cfglfs.DiscoverEndpoint(ctx, merged, cfglfs.DiscoverEndpointOptions{
		Operation: lfs.TransferDownload,
		FetchHead: bytes.NewReader(rawFH),
	})
	if err != nil || epStream.Endpoint != ep.Endpoint {
		t.Fatalf("DiscoverEndpoint(FetchHead stream) = (%+v, %v), want %q", epStream, err, ep.Endpoint)
	}

	// Verify `StorageRootResolver` resolves `lfs.storage` written by native `git config`!
	resolvedRoot, resolvedOrig, err := cfglfs.NewStorageRootResolver().ResolveStorageRoot(ctx, gitDirTree, gitDirPath)
	if err != nil || resolvedRoot != filepath.Join(gitDirPath, "custom-media") || resolvedOrig.Key != "lfs.storage" {
		t.Fatalf("ResolveStorageRoot = (%q, %+v, %v), want %q", resolvedRoot, resolvedOrig, err, filepath.Join(gitDirPath, "custom-media"))
	}

	// Verify `TranslatePathSelection` selects `assets/data.bin` and excludes non-matching paths.
	sel := cfglfs.TranslatePathSelection(merged)
	if !sel.Selects("assets/data.bin") || sel.Selects("docs/other.bin") {
		t.Fatalf("TranslatePathSelection mismatch on native .lfsconfig")
	}
}
