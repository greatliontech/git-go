package remote_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	idxmem "github.com/greatliontech/git-go/stores/index/mem"
	refmem "github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/git-go/worktree"
)

func TestPopulateHelpersFilterSpecDialTargetHeadAliasPolicyPeelGuessAndCheckout(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. EffectiveFilterSpec & IsMutuallyExclusiveFilterSpec.
	bothTr := remote.FetchTransferOptions{
		Filter:     revision.FilterBlobNone(),
		FilterSpec: "blob:none",
	}
	if _, err := bothTr.EffectiveFilterSpec(); !remote.IsMutuallyExclusiveFilterSpec(err) {
		t.Fatalf("EffectiveFilterSpec(both) = %v, want IsMutuallyExclusiveFilterSpec", err)
	}
	onlyStructured := remote.FetchTransferOptions{Filter: revision.FilterBlobNone()}
	if spec, err := onlyStructured.EffectiveFilterSpec(); err != nil || spec != "blob:none" {
		t.Fatalf("EffectiveFilterSpec(FilterBlobNone) = (%q, %v), want blob:none", spec, err)
	}
	onlyRaw := remote.FetchTransferOptions{FilterSpec: "tree:0"}
	if spec, err := onlyRaw.EffectiveFilterSpec(); err != nil || spec != "tree:0" {
		t.Fatalf("EffectiveFilterSpec(raw) = (%q, %v), want tree:0", spec, err)
	}

	// 2. LocalDirDialTarget preserves absolute/relative/drive paths and prefixes bare colon relative paths.
	for _, tc := range []struct {
		in, want string
	}{
		{"", ""},
		{".", "."},
		{"..", ".."},
		{"/srv/repo:v1", "/srv/repo:v1"},
		{"./repo:v1", "./repo:v1"},
		{"../repo:v1", "../repo:v1"},
		{`C:\repos\a`, `C:\repos\a`},
		{"dir:with:colon", "./dir:with:colon"},
		{"plain/dir", "plain/dir"},
	} {
		if got := remote.LocalDirDialTarget(tc.in); got != tc.want {
			t.Fatalf("LocalDirDialTarget(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// 3. HeadAliasedReferenceSource aliases custom headRef as HEAD across Lookup, Each, and EachPeeled.
	repo := newTestRepo(object.SHA1)
	b1 := repo.objs.putBlob(ctx, "root-file\n")
	subBlob := repo.objs.putBlob(ctx, "nested-file\n")
	subTr := repo.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "sub.txt", id: subBlob})
	rootTr := repo.objs.putTreeEntries(ctx,
		treeEntrySpec{mode: object.ModeRegular, name: "root.txt", id: b1},
		treeEntrySpec{mode: object.ModeDir, name: "dir", id: subTr},
	)
	c1 := repo.objs.putCommit(ctx, rootTr, nil, 1700000100, "c1\n")
	tagInner := repo.objs.putAnnotatedTag(ctx, c1, object.KindCommit, "inner")
	tagOuter := repo.objs.putAnnotatedTag(ctx, tagInner, object.KindTag, "outer")

	customHead := reference.MustNewName("refs/heads/worktree-topic")
	repo.refs.putDirect(customHead.String(), c1)
	repo.refs.putDirect("HEAD", tagOuter)

	if remote.HeadAliasedReferenceSource(nil, customHead) != nil {
		t.Fatalf("HeadAliasedReferenceSource(nil) must return nil")
	}
	if remote.HeadAliasedReferenceSource(repo.refs, reference.MustNewName("HEAD")) != repo.refs {
		t.Fatalf("HeadAliasedReferenceSource(HEAD) must return base unchanged")
	}
	aliased := remote.HeadAliasedReferenceSource(repo.refs, customHead)
	hv, err := aliased.Lookup(ctx, reference.MustNewName("HEAD"))
	if err != nil || hv.TargetID() != c1 {
		t.Fatalf("aliased.Lookup(HEAD) = (%v, %v), want %s", hv, err, c1)
	}
	var seenNames []string
	if err := aliased.Each(ctx, "", func(r reference.Ref) error {
		seenNames = append(seenNames, r.Name)
		if r.Name == "HEAD" && r.Value.TargetID() != c1 {
			t.Fatalf("aliased Each HEAD = %s, want %s", r.Value.TargetID(), c1)
		}
		return nil
	}); err != nil || !slices.Contains(seenNames, "HEAD") {
		t.Fatalf("aliased.Each = (%v, %v)", seenNames, err)
	}
	unwrappedSrc, hasSrc := reference.UnwrapAs[reference.Source](aliased)
	if !hasSrc || unwrappedSrc.Format() != object.SHA1 {
		t.Fatalf("UnwrapAs[reference.Source](aliased) = (%v, %v), want SHA1 Source", unwrappedSrc, hasSrc)
	}
	if uv, uErr := unwrappedSrc.Lookup(ctx, reference.MustNewName("HEAD")); uErr != nil || uv.TargetID() != c1 {
		t.Fatalf("unwrappedSrc.Lookup(HEAD) = (%v, %v), want aliased %s", uv, uErr, c1)
	}
	if _, hasMutStore := reference.UnwrapAs[reference.Store](aliased); hasMutStore {
		t.Fatal("HeadAliasedReferenceSource must not unwrap mutating reference.Store")
	}
	if _, hasUpdater := reference.UnwrapAs[reference.Updater](aliased); hasUpdater {
		t.Fatal("HeadAliasedReferenceSource must not unwrap mutating reference.Updater")
	}
	rmStore, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, hasBaseObjIdx := reference.UnwrapAs[reference.ObjectIndexReader](rmStore); !hasBaseObjIdx {
		t.Fatal("expected refmem.Store to implement ObjectIndexReader")
	}
	aliasedMem := remote.HeadAliasedReferenceSource(rmStore, customHead)
	if _, hasObjIdx := reference.UnwrapAs[reference.ObjectIndexReader](aliasedMem); hasObjIdx {
		t.Fatal("HeadAliasedReferenceSource must not unwrap unaliased reference.ObjectIndexReader")
	}

	// 4. CheckLocalRepoDialPolicy & NewPureGoNetworkCarriers.
	carriers := remote.NewPureGoNetworkCarriers()
	for _, wantScheme := range []string{"http", "https", "ftp", "ftps", "git"} {
		if _, ok := carriers.Lookup(wantScheme); !ok {
			t.Fatalf("NewPureGoNetworkCarriers missing %q", wantScheme)
		}
	}
	dial := transport.DefaultDialOptions()
	dial.Carriers = carriers
	dial.UserInitiated = true
	if err := remote.CheckLocalRepoDialPolicy(ctx, "/tmp/r", dial, true); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("CheckLocalRepoDialPolicy(requireFileCarrier without file) = %v, want ErrCarrierFailure", err)
	}
	dialNonUser := dial
	dialNonUser.UserInitiated = false
	if err := remote.CheckLocalRepoDialPolicy(ctx, "/tmp/r", dialNonUser, false); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("CheckLocalRepoDialPolicy(UserInitiated=false under DefaultGitSchemePolicy) = %v, want ErrCarrierFailure", err)
	}
	dialSubmodOrigin := dial
	dialSubmodOrigin.Origin = urlpolicy.Origin{Kind: urlpolicy.OriginSubmodule}
	dialSubmodOrigin.URLPolicy = urlpolicy.AllowAll()
	if err := remote.CheckLocalRepoDialPolicy(ctx, "/tmp/r", dialSubmodOrigin, false); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("CheckLocalRepoDialPolicy(OriginSubmodule with UserInitiated=true) = %v, want ErrCarrierFailure", err)
	}
	if err := remote.CheckLocalRepoDialPolicy(ctx, "/tmp/r", dial, false); err != nil {
		t.Fatalf("CheckLocalRepoDialPolicy(UserInitiated=true, requireFileCarrier=false): %v", err)
	}

	// 5. PeelCommitInStore peels chained annotated tags and rejects blobs.
	peeled, err := remote.PeelCommitInStore(ctx, repo.objs, tagOuter)
	if err != nil || peeled.ID() != c1 {
		t.Fatalf("PeelCommitInStore(tagOuter) = (%v, %v), want %s", peeled, err, c1)
	}
	if _, err := remote.PeelCommitInStore(ctx, repo.objs, b1); !errors.Is(err, object.ErrUnexpectedObjectType) {
		t.Fatalf("PeelCommitInStore(blob) = %v, want ErrUnexpectedObjectType", err)
	}

	// 6. GuessRemoteDefaultBranch tie-breaking: initialBranch > master > wire order.
	adv := []transport.ServedRef{
		{Name: reference.MustNewName("refs/heads/alpha"), ID: c1},
		{Name: reference.MustNewName("refs/heads/master"), ID: c1},
		{Name: reference.MustNewName("refs/heads/trunk"), ID: c1},
	}
	if got := remote.GuessRemoteDefaultBranch(adv, c1, reference.MustNewName("refs/heads/trunk")); got.String() != "refs/heads/trunk" {
		t.Fatalf("GuessRemoteDefaultBranch(initialBranch=trunk) = %s, want refs/heads/trunk", got)
	}
	if got := remote.GuessRemoteDefaultBranch(adv, c1, reference.MustNewName("refs/heads/main")); got.String() != "refs/heads/master" {
		t.Fatalf("GuessRemoteDefaultBranch(fallback master) = %s, want refs/heads/master", got)
	}
	advNoMaster := []transport.ServedRef{
		{Name: reference.MustNewName("refs/heads/zeta"), ID: c1},
		{Name: reference.MustNewName("refs/heads/alpha"), ID: c1},
	}
	if got := remote.GuessRemoteDefaultBranch(advNoMaster, c1, reference.Name{}); got.String() != "refs/heads/zeta" {
		t.Fatalf("GuessRemoteDefaultBranch(wire order) = %s, want refs/heads/zeta", got)
	}

	// 7. CheckoutInitialCloneWorktree peels tag HEAD and supports sparseCone top-level-only materialization.
	idxStore, err := idxmem.New(object.SHA1, idxmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	ws, err := worktree.NewTreeWorkspace(object.SHA1, nil, repo.objs)
	if err != nil {
		t.Fatal(err)
	}
	wt, err := worktree.Open(repo.objs, repo.refs, ws, idxStore)
	if err != nil {
		t.Fatal(err)
	}
	chkOpts := remote.DefaultInitialCheckoutOptions()
	chkOpts.TargetHeadRef = reference.MustNewName("HEAD")
	chkOpts.SparseCone = true
	chkOpts.AllowOverwriteAll = true
	if _, err := remote.CheckoutInitialCloneWorktree(ctx, repo.objs, repo.refs, wt, chkOpts); err != nil {
		t.Fatalf("CheckoutInitialCloneWorktree(sparseCone=true): %v", err)
	}
	if _, err := ws.ReadFile(ctx, "root.txt"); err != nil {
		t.Fatalf("expected root.txt materialized in sparse cone: %v", err)
	}
	if _, err := ws.Lstat(ctx, "dir/sub.txt"); err == nil {
		t.Fatalf("expected nested dir/sub.txt excluded in top-level sparse cone")
	}
}
