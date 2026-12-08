package lfs_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config"
	cfglfs "github.com/greatliontech/git-go/config/lfs"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestLFSConfigSourceSelectionNoSymlinkKeyFilterAndPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-config",
		"REQ-lfs-transfer-config-source",
		"REQ-lfs-transfer-config-keys",
		"REQ-lfs-extension-admission",
	)

	ctx := context.Background()
	objs, storeErr := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("objmem.New: %v", storeErr)
	}
	refs, storeErr2 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr2 != nil {
		t.Fatalf("refmem.New: %v", storeErr2)
	}

	headBlob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("[lfs]\n\turl = https://head.example.com/lfs\n")))
	if err != nil {
		t.Fatal(err)
	}
	idxBlob, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte("[lfs]\n\turl = https://index.example.com/lfs\n")))
	if err != nil {
		t.Fatal(err)
	}
	headEnt, err := object.NewEntry(".lfsconfig", object.ModeRegular, headBlob)
	if err != nil {
		t.Fatal(err)
	}
	headTree, err := object.NewTree(ctx, object.SHA1, []object.Entry{headEnt})
	if err != nil {
		t.Fatal(err)
	}
	ident := object.Identity{
		Name:  "Test",
		Email: "test@example.com",
		When:  object.RecordedTime{Seconds: time.Unix(1700000000, 0).Unix(), OffsetMinutes: 0},
	}
	commit, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      headTree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("init\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := objs.Persist(ctx, headBlob, idxBlob, headTree, commit); err != nil {
		t.Fatal(err)
	}
	if err := reference.Apply(ctx, refs,
		reference.Update{
			Name: reference.MustNewName("refs/heads/main"),
			Old:  reference.ExpectAny(),
			New:  reference.SetDirect(commit.ID()),
		},
		reference.Update{
			Name:    reference.MustNewName("HEAD"),
			Old:     reference.ExpectAny(),
			New:     reference.SetSymbolic(reference.MustNewName("refs/heads/main")),
			NoDeref: true,
		},
	); err != nil {
		t.Fatal(err)
	}

	idxVal := index.New(object.SHA1)
	if err := idxVal.Set(index.Entry{Path: ".lfsconfig", Stage: index.StageMerged, Mode: object.ModeRegular, ID: idxBlob.ID()}); err != nil {
		t.Fatal(err)
	}
	idxReader := index.NewReader(idxVal)

	// ExplicitTree with inline Entry.Object() and Objects == nil succeeds!
	loadedInlineTree, err := cfglfs.Load(ctx, cfglfs.SourceOptions{
		ExplicitTree: headTree,
	})
	if err != nil || !loadedInlineTree.Found || loadedInlineTree.SourceName != "tree:.lfsconfig" {
		t.Fatalf("LoadLFSConfig(ExplicitTree inline blob without Objects) = (%+v, %v)", loadedInlineTree, err)
	}

	// ExplicitTree loaded from store (carrying BoundReader) with Objects == nil succeeds!
	persistedCommitObj, err := objs.Object(ctx, commit.ID())
	if err != nil {
		t.Fatal(err)
	}
	persistedTree, err := object.BindReader(persistedCommitObj, objs).(object.Commit).Tree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	loadedBoundTree, err := cfglfs.Load(ctx, cfglfs.SourceOptions{
		ExplicitTree: persistedTree,
	})
	if err != nil || !loadedBoundTree.Found || loadedBoundTree.SourceName != "tree:.lfsconfig" {
		t.Fatalf("LoadLFSConfig(ExplicitTree BoundReader without Objects) = (%+v, %v)", loadedBoundTree, err)
	}

	// Index containing regular `.lfsconfig` without `Objects` fails with ErrInvalidOptions rather than silently returning Found: false!
	if _, err := cfglfs.Load(ctx, cfglfs.SourceOptions{
		Index: idxReader,
	}); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("LoadLFSConfig(Index without Objects) = %v, want ErrInvalidOptions", err)
	}

	// Worktree with symlink `.lfsconfig` MUST NOT follow symlink and MUST fall through to Index!
	wtMem := filetree.NewMem(filetree.MemOptions{})
	if err := wtMem.AddFile(ctx, "secret-target", []byte("[lfs]\n\turl = https://evil.example.com/lfs\n"), filetree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := wtMem.PutSymlink(ctx, ".lfsconfig", "secret-target", true); err != nil {
		t.Fatal(err)
	}

	loadedIdx, err := cfglfs.Load(ctx, cfglfs.SourceOptions{
		Worktree:   wtMem,
		Index:      idxReader,
		References: refs,
		Objects:    objs,
	})
	if err != nil || !loadedIdx.Found || loadedIdx.SourceName != "index:.lfsconfig" {
		t.Fatalf("LoadLFSConfig(symlink wt -> index) = (%+v, %v)", loadedIdx, err)
	}

	// Bare repository MUST read ONLY HEAD (ignoring Worktree and Index)!
	if err := wtMem.Remove(ctx, ".lfsconfig"); err != nil {
		t.Fatal(err)
	}
	if err := wtMem.AddFile(ctx, ".lfsconfig", []byte("[lfs]\n\turl = https://wt.example.com/lfs\n"), filetree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	loadedBare, err := cfglfs.Load(ctx, cfglfs.SourceOptions{
		Bare:       true,
		Worktree:   wtMem,
		Index:      idxReader,
		References: refs,
		Objects:    objs,
	})
	if err != nil || !loadedBare.Found || loadedBare.SourceName != "HEAD:.lfsconfig" {
		t.Fatalf("LoadLFSConfig(bare -> HEAD only) = (%+v, %v)", loadedBare, err)
	}

	// Exact 4-case dot-split `.lfsconfig` key admission + rejected keys reported as IgnoredKeys + `.gitconfig` override!
	inTreeRaw := strings.Join([]string{
		`[lfs]`,
		`	url = https://intree.example.com/lfs`,
		`	storage = /evil/storage`,
		`	sshtransfer = always`,
		`[lfs "extension.CaseExt"]`,
		`	priority = 7`,
		`	clean = evil-clean %f`,
		`	access = basic`,
		`[lfs "https://intree.example.com/lfs"]`,
		`	access = private`,
		`[remote "origin"]`,
		`	lfsurl = https://origin-lfs.example.com/lfs`,
		`	url = https://rejected-three-part.example.com/repo.git`,
		`[remote]`,
		`	lfsdefault = corp`,
		`[include]`,
		`	path = /etc/passwd`,
		`[lfs "customtransfer.evil"]`,
		`	path = /bin/sh`,
	}, "\n") + "\n"
	explicitMem := filetree.NewMem(filetree.MemOptions{})
	if err := explicitMem.AddFile(ctx, ".lfsconfig", []byte(inTreeRaw), filetree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	loadedExplicit, err := cfglfs.Load(ctx, cfglfs.SourceOptions{
		ExplicitFileTree: explicitMem,
	})
	if err != nil {
		t.Fatalf("LoadLFSConfig(explicit): %v", err)
	}
	ignoredSet := make(map[string]bool)
	for _, f := range loadedExplicit.IgnoredKeys {
		ignoredSet[f.RawKey] = true
	}
	for _, wantIgnored := range []string{
		"lfs.storage",
		"lfs.sshtransfer",
		"lfs.extension.CaseExt.clean",
		"lfs.extension.CaseExt.access",
		"remote.origin.url",
		"include.path",
		"lfs.customtransfer.evil.path",
	} {
		if !ignoredSet[wantIgnored] {
			t.Fatalf("expected %q in IgnoredKeys, got %v", wantIgnored, loadedExplicit.IgnoredKeys)
		}
	}

	// Ordinary `.gitconfig` overrides `.lfsconfig` `lfs.url`!
	gitCfg := parseTestView(t, "[lfs]\n\turl = https://override.example.com/lfs\n")
	merged := cfglfs.Merge(gitCfg, loadedExplicit)
	ep, err := cfglfs.DiscoverEndpoint(ctx, merged, cfglfs.DefaultDiscoverEndpointOptions())
	if err != nil || ep.Endpoint != "https://override.example.com/lfs" {
		t.Fatalf("DiscoverEndpoint(.gitconfig override) = (%+v, %v)", ep, err)
	}
}

func TestRemoteSelectionCountFailureAutodetectAndEndpointDiscovery(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-remote-selection",
		"REQ-lfs-transfer-remote-count",
		"REQ-lfs-transfer-remote-count-failure",
		"REQ-lfs-transfer-push-remote-selection",
		"REQ-lfs-transfer-remote-autodetect",
		"REQ-lfs-transfer-discover",
		"REQ-lfs-transfer-discovery-empty",
		"REQ-lfs-transfer-discovery-fallback",
		"REQ-lfs-transfer-fetch-head",
		"REQ-lfs-transfer-fetch-head-failure",
		"REQ-lfs-transfer-url-rewrite",
		"REQ-lfs-transfer-default-url",
		"REQ-lfs-transfer-gitprotocol",
		"REQ-lfs-transfer-gitprotocol-ssh",
		"REQ-lfs-transfer-file-endpoint",
		"REQ-lfs-transfer-redaction",
	)

	ctx := context.Background()

	// 1. Sole non-origin remote + 2-part `remote.pushdefault` adds `""` to configured-remote set,
	// defeating sole-remote fallback and failing download discovery as ErrEndpointUnavailable (`REQ-lfs-transfer-remote-count`, `REQ-lfs-transfer-remote-count-failure`)!
	countFailCfg := cfglfs.Merge(parseTestView(t, strings.Join([]string{
		`[remote "upstream"]`,
		`	url = https://example.com/org/repo.git`,
		`[remote]`,
		`	pushdefault = upstream`,
	}, "\n")), cfglfs.Loaded{})

	names := cfglfs.ConfiguredRemoteNames(countFailCfg)
	if len(names) != 2 {
		t.Fatalf("ConfiguredRemoteNames = %q, want [\"upstream\", \"\"]", names)
	}
	dlRem, err := cfglfs.SelectRemote(ctx, countFailCfg, cfglfs.DefaultRemoteSelectOptions())
	if err != nil || dlRem != "origin" {
		t.Fatalf("SelectRemote(download with 2-part remote.*) = (%q, %v), want \"origin\"", dlRem, err)
	}
	if _, err := cfglfs.DiscoverEndpoint(ctx, countFailCfg, cfglfs.DiscoverEndpointOptions{
		Operation:      lfs.TransferDownload,
		SelectedRemote: dlRem,
	}); !errors.Is(err, lfs.ErrEndpointUnavailable) {
		t.Fatalf("DiscoverEndpoint(defeated sole-remote) = %v, want ErrEndpointUnavailable", err)
	}
	// Upload on the same config selects `upstream` via `remote.pushdefault` (`REQ-lfs-transfer-push-remote-selection`)!
	upRem, err := cfglfs.SelectRemote(ctx, countFailCfg, cfglfs.RemoteSelectOptions{Operation: lfs.TransferUpload})
	if err != nil || upRem != "upstream" {
		t.Fatalf("SelectRemote(upload pushdefault) = (%q, %v), want \"upstream\"", upRem, err)
	}

	// Branch-scoped remote selection via plain `!CurrentBranch.IsZero()` (no HasCurrentBranch flag!) and DetachedHEAD suppression.
	branchCfg := cfglfs.Merge(parseTestView(t, strings.Join([]string{
		`[branch "topic"]`,
		`	remote = fork`,
		`	pushremote = publish`,
	}, "\n")), cfglfs.Loaded{})
	dlTopic, err := cfglfs.SelectRemote(ctx, branchCfg, cfglfs.RemoteSelectOptions{
		Operation:     lfs.TransferDownload,
		CurrentBranch: reference.MustNewName("refs/heads/topic"),
	})
	if err != nil || dlTopic != "fork" {
		t.Fatalf("SelectRemote(CurrentBranch download) = (%q, %v), want \"fork\"", dlTopic, err)
	}
	upTopic, err := cfglfs.SelectRemote(ctx, branchCfg, cfglfs.RemoteSelectOptions{
		Operation:     lfs.TransferUpload,
		CurrentBranch: reference.MustNewName("refs/heads/topic"),
	})
	if err != nil || upTopic != "publish" {
		t.Fatalf("SelectRemote(CurrentBranch upload) = (%q, %v), want \"publish\"", upTopic, err)
	}
	detachedTopic, err := cfglfs.SelectRemote(ctx, branchCfg, cfglfs.RemoteSelectOptions{
		Operation:     lfs.TransferDownload,
		CurrentBranch: reference.MustNewName("refs/heads/topic"),
		DetachedHEAD:  true,
	})
	if err != nil || detachedTopic != "origin" {
		t.Fatalf("SelectRemote(DetachedHEAD) = (%q, %v), want \"origin\"", detachedTopic, err)
	}

	// 2. Empty selected endpoint setting fails immediately without falling through (`REQ-lfs-transfer-discovery-empty`)!
	emptyUrlCfg := cfglfs.Merge(parseTestView(t, "[lfs]\n\turl =\n[remote \"origin\"]\n\turl = https://example.com/repo.git\n"), cfglfs.Loaded{})
	if _, err := cfglfs.DiscoverEndpoint(ctx, emptyUrlCfg, cfglfs.DefaultDiscoverEndpointOptions()); !errors.Is(err, lfs.ErrEndpointUnavailable) {
		t.Fatalf("DiscoverEndpoint(empty lfs.url) = %v, want ErrEndpointUnavailable", err)
	}

	// 3. `FETCH_HEAD` fallback + malformed/over-limit first-line non-scanning (`REQ-lfs-transfer-discovery-fallback`, `REQ-lfs-transfer-fetch-head`, `REQ-lfs-transfer-fetch-head-failure`)!
	gitDirMem := filetree.NewMem(filetree.MemOptions{})
	validFH := strings.Repeat("a", 40) + "\tnot-for-merge\tbranch 'feature/x' of https://fh.example.com/team/proj\n" +
		strings.Repeat("b", 40) + "\t\tbranch 'main' of https://second-line.example.com/other\n"
	if err := gitDirMem.PublishFile(ctx, "FETCH_HEAD", []byte(validFH), filetree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	fhEp, err := cfglfs.DiscoverEndpoint(ctx, cfglfs.MergedConfig{}, cfglfs.DiscoverEndpointOptions{
		Operation:      lfs.TransferDownload,
		SelectedRemote: "nonexistent",
		GitDir:         gitDirMem,
	})
	if err != nil || fhEp.Endpoint != "https://fh.example.com/team/proj.git/info/lfs" || fhEp.Origin.Kind != urlpolicy.OriginContent || fhEp.Origin.Key != "FETCH_HEAD" {
		t.Fatalf("FETCH_HEAD discovery = (%+v, %v)", fhEp, err)
	}
	//Mal-formed line 1 + valid line 2 MUST fail rather than scanning line 2!
	badFirstFH := "INVALID-LINE-1\n" + validFH
	if err := gitDirMem.PublishFile(ctx, "FETCH_HEAD", []byte(badFirstFH), filetree.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := cfglfs.DiscoverEndpoint(ctx, cfglfs.MergedConfig{}, cfglfs.DiscoverEndpointOptions{
		Operation:      lfs.TransferDownload,
		SelectedRemote: "origin",
		GitDir:         gitDirMem,
	}); !errors.Is(err, lfs.ErrEndpointUnavailable) {
		t.Fatalf("bad first FETCH_HEAD record = %v, want ErrEndpointUnavailable", err)
	}
	// Stream `FetchHead` (`io.Reader`) and pre-resolved `FetchHeadURL` work without any GitDir!
	fhStreamEp, err := cfglfs.DiscoverEndpoint(ctx, cfglfs.MergedConfig{}, cfglfs.DiscoverEndpointOptions{
		Operation:      lfs.TransferDownload,
		SelectedRemote: "origin",
		FetchHead:      strings.NewReader(validFH),
	})
	if err != nil || fhStreamEp.Endpoint != "https://fh.example.com/team/proj.git/info/lfs" || fhStreamEp.Origin.Key != "FETCH_HEAD" {
		t.Fatalf("FetchHead io.Reader discovery = (%+v, %v)", fhStreamEp, err)
	}
	fhURLEp, err := cfglfs.DiscoverEndpoint(ctx, cfglfs.MergedConfig{}, cfglfs.DiscoverEndpointOptions{
		Operation:      lfs.TransferDownload,
		SelectedRemote: "origin",
		FetchHeadURL:   "https://direct-fh.example.com/org/repo",
	})
	if err != nil || fhURLEp.Endpoint != "https://direct-fh.example.com/org/repo.git/info/lfs" || fhURLEp.Origin.Key != "FETCH_HEAD" {
		t.Fatalf("FetchHeadURL discovery = (%+v, %v)", fhURLEp, err)
	}
	if _, err := cfglfs.DiscoverEndpoint(ctx, cfglfs.MergedConfig{}, cfglfs.DiscoverEndpointOptions{
		Operation:      lfs.TransferDownload,
		SelectedRemote: "origin",
		FetchHeadURL:   "https://bad url with spaces/repo",
	}); !errors.Is(err, lfs.ErrEndpointUnavailable) {
		t.Fatalf("invalid FetchHeadURL = %v, want ErrEndpointUnavailable", err)
	}

	// 4. Longest-prefix `url.<base>.insteadOf`, first-configured tie-breaking on equal prefix lengths, empty `insteadOf = ""` prefix,
	// `lfs.gitprotocol`, `%2F` & query preservation, `DiscoveredEndpoint` redaction, and `file://` without `.git/info/lfs`!
	protoCfg := cfglfs.Merge(parseTestView(t, strings.Join([]string{
		`[url "git://short.example:9418/"]`,
		`	insteadOf = gh:`,
		`[url "git://first-tie.example:9418/sub/"]`,
		`	insteadOf = gh:org/`,
		`[url "git://second-tie.example:9418/sub/"]`,
		`	insteadOf = gh:org/`,
		`[lfs]`,
		`	gitprotocol = http`,
		`[remote "gitrem"]`,
		`	url = "gh:org/repo%2Fleaf?token=sec99#frag"`,
		`[remote "gitlfsurl"]`,
		`	lfsurl = git://alice:pw99@custom.example:9418/api/lfs`,
		`[remote "sshrem"]`,
		`	url = git@ssh.example.com:team/repo`,
		`[remote "filerem"]`,
		`	url = ` + filepath.ToSlash(t.TempDir()),
	}, "\n")), cfglfs.Loaded{})

	epGitRem, err := cfglfs.DiscoverEndpoint(ctx, protoCfg, cfglfs.DiscoverEndpointOptions{SelectedRemote: "gitrem"})
	if err != nil || epGitRem.Endpoint != "http://first-tie.example:9418/sub/repo%2Fleaf.git/info/lfs?token=sec99#frag" || epGitRem.Origin.Key != "remote.gitrem.url" {
		t.Fatalf("git:// remote URL + longest/first-tie insteadOf + %%2F = (%+v, %v)", epGitRem, err)
	}
	epGitLFSURL, err := cfglfs.DiscoverEndpoint(ctx, protoCfg, cfglfs.DiscoverEndpointOptions{SelectedRemote: "gitlfsurl"})
	if err != nil || epGitLFSURL.Endpoint != "http://alice:pw99@custom.example:9418/api/lfs" {
		t.Fatalf("git:// explicit lfsurl must NOT append .git/info/lfs: (%+v, %v)", epGitLFSURL, err)
	}
	// Formatting DiscoveredEndpoint with %v / %+v / %#v / %s MUST redact userinfo and query secrets (`REQ-lfs-transfer-redaction`)!
	formattedEP := fmt.Sprintf("%v | %+v | %#v | %s", epGitRem, epGitLFSURL, epGitLFSURL, epGitRem.String())
	for _, secret := range []string{"sec99", "pw99"} {
		if strings.Contains(formattedEP, secret) {
			t.Fatalf("DiscoveredEndpoint formatting leaked %q in %q", secret, formattedEP)
		}
	}

	// Empty `insteadOf = ""` prefix rewrites relative/bare remote targets cleanly!
	emptyPrefixCfg := cfglfs.Merge(parseTestView(t, "[url \"https://prefix.example.com/\"]\n\tinsteadOf = \"\"\n[remote \"origin\"]\n\turl = org/repo\n"), cfglfs.Loaded{})
	epEmptyPrefix, err := cfglfs.DiscoverEndpoint(ctx, emptyPrefixCfg, cfglfs.DefaultDiscoverEndpointOptions())
	if err != nil || epEmptyPrefix.Endpoint != "https://prefix.example.com/org/repo.git/info/lfs" {
		t.Fatalf("empty insteadOf prefix = (%+v, %v)", epEmptyPrefix, err)
	}

	// Valueless `url.<base>.insteadOf` fails with `config.ErrInvalidConfig` (`REQ-config-convert-outcomes`)!
	valuelessRewriteCfg := cfglfs.Merge(parseTestView(t, "[url \"https://bad.example.com/\"]\n\tinsteadOf\n[remote \"origin\"]\n\turl = https://origin.example.com/org/repo.git\n"), cfglfs.Loaded{})
	if _, vErr := cfglfs.DiscoverEndpoint(ctx, valuelessRewriteCfg, cfglfs.DefaultDiscoverEndpointOptions()); !errors.Is(vErr, config.ErrInvalidConfig) {
		t.Fatalf("valueless insteadOf err = %v, want config.ErrInvalidConfig", vErr)
	}

	epSSH, err := cfglfs.DiscoverEndpoint(ctx, protoCfg, cfglfs.DiscoverEndpointOptions{SelectedRemote: "sshrem"})
	if err != nil || !epSSH.HasSSH() || epSSH.Endpoint != "https://ssh.example.com/team/repo.git/info/lfs" {
		t.Fatalf("SSH remote must retain https fallback despite lfs.gitprotocol=http: (%+v, %v)", epSSH, err)
	}
	epFile, err := cfglfs.DiscoverEndpoint(ctx, protoCfg, cfglfs.DiscoverEndpointOptions{SelectedRemote: "filerem"})
	if err != nil || !epFile.IsFileEndpoint || strings.Contains(epFile.Endpoint, "/info/lfs") {
		t.Fatalf("file remote must not append .git/info/lfs: (%+v, %v)", epFile, err)
	}

	emptyProtoCfg := cfglfs.Merge(parseTestView(t, "[lfs]\n\tgitprotocol =\n[remote \"origin\"]\n\turl = git://host.example:9418/org/repo\n"), cfglfs.Loaded{})
	epEmptyProto, emptyProtoErr := cfglfs.DiscoverEndpoint(ctx, emptyProtoCfg, cfglfs.DefaultDiscoverEndpointOptions())
	if !errors.Is(emptyProtoErr, lfs.ErrEndpointUnavailable) || !epEmptyProto.SchemeMissing || !strings.HasPrefix(epEmptyProto.Endpoint, "//host.example:9418/") {
		t.Fatalf("empty lfs.gitprotocol = (%+v, %v), want //host:port/... + ErrEndpointUnavailable", epEmptyProto, emptyProtoErr)
	}

	// 5. `lfs.remote.autodetect` for delayed `filter-process` (`REQ-lfs-transfer-remote-autodetect`)!
	objs, storeErr3 := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr3 != nil {
		t.Fatalf("objmem.New: %v", storeErr3)
	}
	refs, storeErr4 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr4 != nil {
		t.Fatalf("refmem.New: %v", storeErr4)
	}
	emptyTree, err := object.NewTree(ctx, object.SHA1, nil)
	if err != nil {
		t.Fatal(err)
	}
	idSig := object.Identity{
		Name:  "Dev",
		Email: "dev@example.com",
		When:  object.RecordedTime{Seconds: time.Unix(1700000100, 0).Unix(), OffsetMinutes: 0},
	}
	cBase, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      emptyTree,
		Author:    idSig,
		Committer: idSig,
		Message:   object.NewStringContent("c1\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	cTip, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      emptyTree,
		Parents:   []object.Commit{cBase},
		Author:    idSig,
		Committer: idSig,
		Message:   object.NewStringContent("c2\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := objs.Persist(ctx, emptyTree, cBase, cTip); err != nil {
		t.Fatal(err)
	}
	cBaseID := cBase.ID()
	cTipID := cTip.ID()
	if err := reference.Apply(ctx, refs,
		reference.Update{
			Name: reference.MustNewName("refs/remotes/beta/feature"),
			Old:  reference.ExpectAny(),
			New:  reference.SetDirect(cTipID),
		},
		reference.Update{
			Name: reference.MustNewName("refs/remotes/alpha/other"),
			Old:  reference.ExpectAny(),
			New:  reference.SetDirect(cTipID),
		},
	); err != nil {
		t.Fatal(err)
	}

	autoCfg := cfglfs.Merge(parseTestView(t, strings.Join([]string{
		`[lfs "remote"]`,
		`	autodetect = true`,
		`[remote "alpha"]`,
		`	lfsurl = https://alpha-lfs.example.com/custom`,
		`[remote "beta"]`,
		`	url = https://beta.example.com/repo.git`,
	}, "\n")), cfglfs.Loaded{})

	autoSelected, err := cfglfs.SelectRemote(ctx, autoCfg, cfglfs.RemoteSelectOptions{
		Operation:            lfs.TransferDownload,
		FilterProcessDelayed: true,
		Treeish:              cBaseID.String(),
		References:           refs,
		Objects:              objs,
	})
	if err != nil || autoSelected != "alpha" {
		t.Fatalf("SelectRemote(autodetect first sorted remote-tracking branch) = (%q, %v), want \"alpha\"", autoSelected, err)
	}

	// Direct `TargetCommit` (without parsing `Treeish`), plus null/format validation!
	autoByID, err := cfglfs.SelectRemote(ctx, autoCfg, cfglfs.RemoteSelectOptions{
		Operation:            lfs.TransferDownload,
		FilterProcessDelayed: true,
		TargetCommit:         cBaseID,
		References:           refs,
		Objects:              objs,
	})
	if err != nil || autoByID != "alpha" {
		t.Fatalf("SelectRemote(TargetCommit) = (%q, %v), want \"alpha\"", autoByID, err)
	}
	nullSHA1, _ := object.SHA1.NullID()
	if _, err := cfglfs.SelectRemote(ctx, autoCfg, cfglfs.RemoteSelectOptions{
		Operation:    lfs.TransferDownload,
		TargetCommit: nullSHA1,
		Objects:      objs,
	}); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("SelectRemote(null TargetCommit) = %v, want ErrInvalidOptions", err)
	}
	sha256NonNull, _ := object.ParseID(object.SHA256, strings.Repeat("1", 64))
	if _, err := cfglfs.SelectRemote(ctx, autoCfg, cfglfs.RemoteSelectOptions{
		Operation:    lfs.TransferDownload,
		TargetCommit: sha256NonNull,
		Objects:      objs,
	}); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("SelectRemote(SHA256 TargetCommit against SHA1 Objects) = %v, want ErrInvalidOptions", err)
	}
	autoEp, err := cfglfs.DiscoverEndpoint(ctx, autoCfg, cfglfs.DiscoverEndpointOptions{
		Operation:      lfs.TransferDownload,
		SelectedRemote: autoSelected,
	})
	if err != nil || autoEp.Endpoint != "https://alpha-lfs.example.com/custom" {
		t.Fatalf("autodetect remote must still apply remote.<r>.lfsurl: (%+v, %v)", autoEp, err)
	}

	// Configured remote containing '/' disables autodetect and retains normal choice (`origin`).
	slashAutoCfg := cfglfs.Merge(parseTestView(t, "[lfs \"remote\"]\n\tautodetect = true\n[remote \"team/alpha\"]\n\turl = https://x.example.com/r.git\n[remote \"origin\"]\n\turl = https://o.example.com/r.git\n"), cfglfs.Loaded{})
	noAuto, err := cfglfs.SelectRemote(ctx, slashAutoCfg, cfglfs.RemoteSelectOptions{
		Operation:            lfs.TransferDownload,
		FilterProcessDelayed: true,
		Treeish:              cBaseID.String(),
		References:           refs,
		Objects:              objs,
	})
	if err != nil || noAuto != "origin" {
		t.Fatalf("SelectRemote(slash remote name disables autodetect) = (%q, %v), want \"origin\"", noAuto, err)
	}
}

type failingReader struct {
	err error
}

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

func TestLocalFileEndpointFetchHeadBoundariesAndRemotePrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-lfs-transfer-file-endpoint",
		"REQ-lfs-transfer-fetch-head",
		"REQ-lfs-transfer-fetch-head-failure",
		"REQ-lfs-transfer-remote-selection",
		"REQ-lfs-transfer-precedence",
	)

	ctx := context.Background()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	// 1. Upfront option & mutual-exclusion validation precedes canceledCtx (`REQ-lfs-transfer-precedence`).
	if _, err := cfglfs.DiscoverEndpoint(canceledCtx, cfglfs.MergedConfig{}, cfglfs.DiscoverEndpointOptions{
		PathSyntax: opt.Of(transport.PathSyntax(99)),
	}); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("DiscoverEndpoint(invalid PathSyntax, canceledCtx) = %v, want ErrInvalidOptions", err)
	}
	if _, err := cfglfs.DiscoverEndpoint(canceledCtx, cfglfs.MergedConfig{}, cfglfs.DiscoverEndpointOptions{
		FetchHeadURL: "https://example.com/repo.git",
		FetchHead:    strings.NewReader(""),
	}); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("DiscoverEndpoint(FetchHeadURL + FetchHead, canceledCtx) = %v, want ErrInvalidOptions", err)
	}
	nonNullSHA1, _ := object.ParseID(object.SHA1, strings.Repeat("a", 40))
	if _, err := cfglfs.SelectRemote(canceledCtx, cfglfs.MergedConfig{}, cfglfs.RemoteSelectOptions{
		Operation:    lfs.TransferDownload,
		TargetCommit: nonNullSHA1,
		Treeish:      "HEAD",
	}); !errors.Is(err, lfs.ErrInvalidOptions) {
		t.Fatalf("SelectRemote(TargetCommit + Treeish, canceledCtx) = %v, want ErrInvalidOptions", err)
	}

	// 2. Relative local-path remotes (`sibling.git`, `../upstream.git`, `sub/repo.git`) MUST NOT synthesize
	// malformed `file://<rel>` URLs that fail parsing or misroute to OS root `/`!
	for _, relRemote := range []string{"sibling.git", "../upstream.git", "sub/repo.git"} {
		relCfg := cfglfs.Merge(parseTestView(t, "[remote \"origin\"]\n\turl = "+relRemote+"\n"), cfglfs.Loaded{})
		epRel, err := cfglfs.DiscoverEndpoint(ctx, relCfg, cfglfs.DiscoverEndpointOptions{
			PathSyntax: opt.Of(transport.PathSyntaxPOSIX),
		})
		if err != nil {
			t.Fatalf("DiscoverEndpoint(%q): %v", relRemote, err)
		}
		if !epRel.IsFileEndpoint || epRel.Endpoint != relRemote || epRel.LocalPath != relRemote {
			t.Fatalf("DiscoverEndpoint(%q) = %+v, want Endpoint=LocalPath=%q without file:// prefix", relRemote, epRel, relRemote)
		}
		rtAddr, err := transport.ParseAddressWithSyntax(epRel.Endpoint, transport.PathSyntaxPOSIX)
		if err != nil || rtAddr.Kind() != transport.AddressLocal || rtAddr.Path() != relRemote {
			t.Fatalf("round-trip ParseAddress(%q) = (%+v, %v), want AddressLocal %q", epRel.Endpoint, rtAddr, err, relRemote)
		}
	}

	// 3. Explicit `PathSyntaxWindows` on POSIX host formats absolute drive & UNC paths into valid RFC 8089 `file://` URLs!
	winDriveCfg := cfglfs.Merge(parseTestView(t, "[remote \"origin\"]\n\turl = \"C:\\\\dir\\\\repo.git\"\n"), cfglfs.Loaded{})
	epWinDrive, err := cfglfs.DiscoverEndpoint(ctx, winDriveCfg, cfglfs.DiscoverEndpointOptions{
		PathSyntax: opt.Of(transport.PathSyntaxWindows),
	})
	if err != nil || epWinDrive.Endpoint != "file:///C:/dir/repo.git" {
		t.Fatalf("DiscoverEndpoint(Windows drive) = (%+v, %v), want file:///C:/dir/repo.git", epWinDrive, err)
	}
	rtWin, err := transport.ParseAddressWithSyntax(epWinDrive.Endpoint, transport.PathSyntaxWindows)
	if err != nil || rtWin.Kind() != transport.AddressFile || rtWin.Path() != "C:/dir/repo.git" {
		t.Fatalf("round-trip Windows drive = (%+v, %v)", rtWin, err)
	}

	winUNCCfg := cfglfs.Merge(parseTestView(t, "[remote \"origin\"]\n\turl = \"\\\\\\\\filesrv\\\\share\\\\repo.git\"\n"), cfglfs.Loaded{})
	epWinUNC, err := cfglfs.DiscoverEndpoint(ctx, winUNCCfg, cfglfs.DiscoverEndpointOptions{
		PathSyntax: opt.Of(transport.PathSyntaxWindows),
	})
	if err != nil || epWinUNC.Endpoint != "file://filesrv/share/repo.git" {
		t.Fatalf("DiscoverEndpoint(Windows UNC) = (%+v, %v), want file://filesrv/share/repo.git", epWinUNC, err)
	}

	// 4. `SelectRemote` ignores `CurrentBranch = "HEAD"` and non-`refs/heads/*` refs even when `DetachedHEAD` is false!
	headBranchCfg := cfglfs.Merge(parseTestView(t, strings.Join([]string{
		`[branch "HEAD"]`,
		`	remote = bogus-head-remote`,
		`	pushremote = bogus-head-push`,
		`[branch "v1.0"]`,
		`	remote = bogus-tag-remote`,
	}, "\n")), cfglfs.Loaded{})
	for _, refStr := range []string{"HEAD", "refs/tags/v1.0", "refs/remotes/origin/main"} {
		gotRem, sErr := cfglfs.SelectRemote(ctx, headBranchCfg, cfglfs.RemoteSelectOptions{
			Operation:     lfs.TransferDownload,
			CurrentBranch: reference.MustNewName(refStr),
		})
		if sErr != nil || gotRem != "origin" {
			t.Fatalf("SelectRemote(CurrentBranch=%q) = (%q, %v), want \"origin\"", refStr, gotRem, sErr)
		}
	}

	// 5. `ParseFetchHeadFirstLine` & `DiscoverEndpoint` exact byte/hex/CRLF/tag/EOF/cancel boundaries!
	sha1Hex := strings.Repeat("a", 40)
	sha256Hex := strings.Repeat("f", 64)
	if u, ok := cfglfs.ParseFetchHeadFirstLine([]byte(sha256Hex + "\t\ttag 'v1.0' of https://fh64.example.com/org/repo\r\n")); !ok || u != "https://fh64.example.com/org/repo" {
		t.Fatalf("ParseFetchHeadFirstLine(64-hex + tag + CRLF) = (%q, %v)", u, ok)
	}
	if _, ok := cfglfs.ParseFetchHeadFirstLine([]byte(sha1Hex + "\t\ttag 'v1.0' of https://fh.example.com/org/repo\r\r\n")); ok {
		t.Fatalf("ParseFetchHeadFirstLine(\\r\\r\\n) = true, want false")
	}
	for _, badHexLen := range []int{39, 65} {
		line := strings.Repeat("a", badHexLen) + "\t\tbranch 'main' of https://fh.example.com/org/repo\n"
		if _, ok := cfglfs.ParseFetchHeadFirstLine([]byte(line)); ok {
			t.Fatalf("ParseFetchHeadFirstLine(%d-hex OID) = true, want false", badHexLen)
		}
	}
	headPrefix := sha1Hex + "\t\tbranch 'main' of "
	baseURL := "https://fh.example.com/"
	url65535 := baseURL + strings.Repeat("x", 65535-len(headPrefix)-len(baseURL))
	url65536 := baseURL + strings.Repeat("x", 65536-len(headPrefix)-len(baseURL))
	if u, ok := cfglfs.ParseFetchHeadFirstLine([]byte(headPrefix + url65535 + "\n")); !ok || u != url65535 || len(headPrefix+u) != 65535 {
		t.Fatalf("ParseFetchHeadFirstLine(65535 + LF) = (len=%d, ok=%v), want 65535 true", len(headPrefix+u), ok)
	}
	if _, ok := cfglfs.ParseFetchHeadFirstLine([]byte(headPrefix + url65536 + "\n")); ok {
		t.Fatalf("ParseFetchHeadFirstLine(65536 + LF) = true, want false")
	}
	if u, ok := cfglfs.ParseFetchHeadFirstLine([]byte(headPrefix + url65535)); !ok || u != url65535 || len(headPrefix+u) != 65535 {
		t.Fatalf("ParseFetchHeadFirstLine(65535 EOF) = (len=%d, ok=%v), want 65535 true", len(headPrefix+u), ok)
	}
	if _, ok := cfglfs.ParseFetchHeadFirstLine([]byte(headPrefix + url65536)); ok {
		t.Fatalf("ParseFetchHeadFirstLine(65536 EOF) = true, want false")
	}

	// Non-cancellation reader I/O error treats FETCH_HEAD as absent -> ErrEndpointUnavailable;
	// non-Canceled error (`io.ErrClosedPipe`) when ctx is canceled propagates context.Canceled!
	if _, err := cfglfs.DiscoverEndpoint(ctx, cfglfs.MergedConfig{}, cfglfs.DiscoverEndpointOptions{
		Operation: lfs.TransferDownload,
		FetchHead: failingReader{err: io.ErrUnexpectedEOF},
	}); !errors.Is(err, lfs.ErrEndpointUnavailable) {
		t.Fatalf("DiscoverEndpoint(FetchHead I/O error) = %v, want ErrEndpointUnavailable", err)
	}
	cancelDuringReadCtx, cancelRead := context.WithCancel(ctx)
	if _, err := cfglfs.DiscoverEndpoint(cancelDuringReadCtx, cfglfs.MergedConfig{}, cfglfs.DiscoverEndpointOptions{
		Operation: lfs.TransferDownload,
		FetchHead: readerFunc(func([]byte) (int, error) {
			cancelRead()
			return 0, io.ErrClosedPipe
		}),
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("DiscoverEndpoint(FetchHead ErrClosedPipe on canceled ctx) = %v, want context.Canceled", err)
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }
