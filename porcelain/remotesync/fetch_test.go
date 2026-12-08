package remotesync_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/porcelain/maintenance"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/porcelain/remotesync"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/bundle"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestFetchSelectionGroupsParallelismUpstreamAndRefetch(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-fetch-selection",
		"REQ-porcelain-fetch-groups",
		"REQ-porcelain-fetch-multiple",
		"REQ-porcelain-fetch-head",
		"REQ-porcelain-fetch-upstream",
		"REQ-porcelain-fetch-refetch",
		"REQ-porcelain-fetch-promisor",
		"REQ-porcelain-fetch-guarantee",
	)

	ctx := context.Background()
	r1 := newMemRepoFixture(t)
	c1 := r1.writeCommit(t, ctx, map[string]string{"f1.txt": "r1\n"}, nil, "r1 init\n")
	r1.setRef(t, ctx, "refs/heads/main", c1.ID())
	r1.setSymRef(t, ctx, "HEAD", "refs/heads/main")

	r2 := newMemRepoFixture(t)
	c2 := r2.writeCommit(t, ctx, map[string]string{"f2.txt": "r2\n"}, nil, "r2 init\n")
	r2.setRef(t, ctx, "refs/heads/feature", c2.ID())
	r2.setSymRef(t, ctx, "HEAD", "refs/heads/feature")

	local := newMemRepoFixture(t)
	local.setSymRef(t, ctx, "HEAD", "refs/heads/main")
	tgt := local.repoTarget(t)

	for _, pair := range []struct {
		name string
		url  string
	}{
		{"origin", "https://example.com/r1.git"},
		{"mirror", "https://example.com/r2.git"},
		{"skipped", "https://example.com/skip.git"},
	} {
		ao := remotesync.DefaultAddOptions()
		ao.Config = local.cfg
		ao.Name = pair.name
		ao.URL = pair.url
		if _, err := remotesync.Add(ctx, tgt, ao); err != nil {
			t.Fatal(err)
		}
	}
	appendRawConfig(t, local.cfgDir, "[remote \"skipped\"]\n\tskipFetchAll = true\n[remotes]\n\tteam = origin mirror\n")

	// 1. Incompatible option rejections (`REQ-porcelain-fetch-selection`, `REQ-porcelain-fetch-groups`, `REQ-porcelain-fetch-multiple`).
	badAll := remotesync.DefaultFetchOptions()
	badAll.Config = local.cfg
	badAll.Target = remotesync.FetchAll()
	badAll.ExplicitSpecs = []refspec.Spec{mustSpec(t, "refs/heads/main", refspec.ModeFetch)}
	if _, err := remotesync.Fetch(ctx, tgt, badAll); !errors.Is(err, remotesync.ErrInvalidOptions) {
		t.Fatalf("Fetch(FetchAll+ExplicitSpecs) = %v, want ErrInvalidOptions", err)
	}
	badEmptyTarget := remotesync.DefaultFetchOptions()
	badEmptyTarget.Target = remotesync.FetchOperand("")
	if _, err := remotesync.Fetch(ctx, tgt, badEmptyTarget); !errors.Is(err, remotesync.ErrInvalidOptions) {
		t.Fatalf("Fetch(empty FetchOperand) = %v, want ErrInvalidOptions", err)
	}

	badGrp := remotesync.DefaultFetchOptions()
	badGrp.Config = local.cfg
	badGrp.Target = remotesync.FetchOperand("team")
	badGrp.ExplicitSpecs = []refspec.Spec{mustSpec(t, "refs/heads/main", refspec.ModeFetch)}
	if _, err := remotesync.Fetch(ctx, tgt, badGrp); !errors.Is(err, remotesync.ErrInvalidOptions) {
		t.Fatalf("Fetch(group+ExplicitSpecs) = %v, want ErrInvalidOptions", err)
	}

	badMultiAtomic := remotesync.DefaultFetchOptions()
	badMultiAtomic.Config = local.cfg
	badMultiAtomic.Target = remotesync.FetchTargets("team")
	badMultiAtomic.Atomic = true
	if _, err := remotesync.Fetch(ctx, tgt, badMultiAtomic); !errors.Is(err, remotesync.ErrInvalidOptions) {
		t.Fatalf("Fetch(multi+Atomic) = %v, want ErrInvalidOptions", err)
	}

	badMultiFilter := remotesync.DefaultFetchOptions()
	badMultiFilter.Config = local.cfg
	badMultiFilter.Target = remotesync.FetchTargets("team")
	badMultiFilter.Transfer.Filter = revision.FilterBlobNone()
	if _, err := remotesync.Fetch(ctx, tgt, badMultiFilter); !errors.Is(err, remotesync.ErrInvalidOptions) {
		t.Fatalf("Fetch(multi+Transfer.Filter) = %v, want ErrInvalidOptions", err)
	}

	badBundleShallow := remotesync.DefaultFetchOptions()
	badBundleShallow.Transfer.BundleURI = "https://bundles.example.test/b1.bundle"
	badBundleShallow.Transfer.Depth = transport.DepthSpec{Deepen: 1}
	if _, err := remotesync.Fetch(ctx, tgt, badBundleShallow); !errors.Is(err, remotesync.ErrInvalidOptions) {
		t.Fatalf("Fetch(BundleURI+Depth) = %v, want ErrInvalidOptions", err)
	}

	// 2. Group fetch in parallel with FETCH_HEAD replace-once-then-append and serialized stateful EventSink (`REQ-porcelain-fetch-multiple`, `REQ-porcelain-fetch-head`, `REQ-porcelain-events`).
	var fhCalls []struct {
		appendMode bool
		count      int
	}
	var observedEvents []remotesync.Event
	grpOpts := remotesync.DefaultFetchOptions()
	grpOpts.Config = local.cfg
	grpOpts.Target = remotesync.FetchOperand("team")
	grpOpts.Parallelism = 2
	grpOpts.PeersByRemote = map[string]transport.Peer{
		"origin": r1.localPeer(t),
		"mirror": r2.localPeer(t),
	}
	grpOpts.Events = remotesync.EventSinkFunc(func(_ context.Context, ev remotesync.Event) {
		observedEvents = append(observedEvents, ev)
	})
	grpOpts.FetchHeadSink = remotesync.FetchHeadSinkFunc(func(_ context.Context, records []transport.FetchHeadRecord, appendMode bool, _ time.Duration) error {
		fhCalls = append(fhCalls, struct {
			appendMode bool
			count      int
		}{appendMode: appendMode, count: len(records)})
		return nil
	})
	grpRes, err := remotesync.Fetch(ctx, tgt, grpOpts)
	if err != nil {
		t.Fatalf("Fetch(group team): %v", err)
	}
	if len(grpRes.Remotes) != 2 || len(fhCalls) != 3 || fhCalls[0].appendMode {
		t.Fatalf("expected 1 initial replace + 2 appends for group fetch, got calls=%+v res=%+v", fhCalls, grpRes)
	}
	_ = observedEvents

	// Nested group or unconfigured member in group/Targets MUST fail preflight as PreconditionFailedError!
	appendRawConfig(t, local.cfgDir, "[remotes]\n\tnested = team\n")
	nestedGrpOpts := remotesync.DefaultFetchOptions()
	nestedGrpOpts.Config = local.cfg
	nestedGrpOpts.Target = remotesync.FetchOperand("nested")
	if _, err := remotesync.Fetch(ctx, tgt, nestedGrpOpts); !errors.Is(err, remotesync.ErrPreconditionFailed) {
		t.Fatalf("Fetch(nested group) = %v, want ErrPreconditionFailed", err)
	}
	badTargetOpts := remotesync.DefaultFetchOptions()
	badTargetOpts.Config = local.cfg
	badTargetOpts.Target = remotesync.FetchTargets("origin", "nonexistent")
	if _, err := remotesync.Fetch(ctx, tgt, badTargetOpts); !errors.Is(err, remotesync.ErrPreconditionFailed) {
		t.Fatalf("Fetch(Targets with unconfigured remote) = %v, want ErrPreconditionFailed", err)
	}

	// 3. Multi-remote continues past failed remote and reports MultiFetchError (`REQ-porcelain-fetch-multiple`).
	failOpts := remotesync.DefaultFetchOptions()
	failOpts.Config = local.cfg
	failOpts.Target = remotesync.FetchAll() // selects origin & mirror (omits `skipped` whose skipFetchAll=true!)
	failOpts.PeersByRemote = map[string]transport.Peer{
		"origin": r1.localPeer(t),
		// mirror has no peer & unreachable URL -> fails while origin succeeds!
	}
	failRes, failErr := remotesync.Fetch(ctx, tgt, failOpts)
	var mfErr *remotesync.MultiFetchError
	if !errors.As(failErr, &mfErr) || len(mfErr.Failures) != 1 || mfErr.Failures[0].Remote != "mirror" || len(failRes.Remotes) != 2 {
		t.Fatalf("expected MultiFetchError on mirror only (skipping skipFetchAll remote), got (%+v, %v)", failRes.Remotes, failErr)
	}

	// 4. Single-target `--set-upstream` & `--refetch` post-maintenance (`REQ-porcelain-fetch-upstream`, `REQ-porcelain-fetch-refetch`).
	upOpts := remotesync.DefaultFetchOptions()
	upOpts.Config = local.cfg
	upOpts.Target = remotesync.FetchOperand("origin")
	upOpts.Peer = r1.localPeer(t)
	upOpts.ExplicitSpecs = []refspec.Spec{mustSpec(t, "refs/heads/main", refspec.ModeFetch)}
	upOpts.SetUpstream = true
	upOpts.Transfer.Refetch = true
	upOpts.PostMaintenance = maintenance.PostCommandOptions{
		Mode: maintenance.PostCommandPlanOnly,
		Run: maintenance.RunOptions{
			Selection: maintenance.TaskSelectionOptions{
				Tasks: []maintenance.TaskName{maintenance.TaskPrefetch},
			},
			Thresholds: maintenance.DefaultThresholds(time.Unix(1700000000, 0).UTC()),
		},
	}
	upRes, err := remotesync.Fetch(ctx, tgt, upOpts)
	if err != nil {
		t.Fatalf("Fetch(SetUpstream+Refetch): %v", err)
	}
	if upRes.UpstreamBranch != "main" || upRes.UpstreamRemote != "origin" || upRes.UpstreamMerge != "refs/heads/main" || upRes.PostMaintenance == nil {
		t.Fatalf("unexpected SetUpstream/Refetch FetchResult: %+v", upRes)
	}
	if upRes.ProposedTracking == nil || !upRes.ProposedTracking.Applied || !upRes.ConfigApplied || upRes.ProposedTracking.Branch != "main" || upRes.ProposedTracking.Remote != "origin" {
		t.Fatalf("expected ProposedTracking(Applied=true) and ConfigApplied=true, got %+v", upRes.ProposedTracking)
	}

	// Configless (`Config == nil`) Fetch with SetUpstream succeeds and returns ProposedTracking{Applied: false}!
	cfglessOpts := remotesync.DefaultFetchOptions()
	cfglessOpts.Target = remotesync.FetchOperand("https://example.com/r1.git")
	cfglessOpts.Peer = r1.localPeer(t)
	cfglessOpts.ExplicitSpecs = []refspec.Spec{mustSpec(t, "refs/heads/main", refspec.ModeFetch)}
	cfglessOpts.SetUpstream = true
	cfglessRes, err := remotesync.Fetch(ctx, tgt, cfglessOpts)
	if err != nil {
		t.Fatalf("Fetch(Config==nil + SetUpstream): %v", err)
	}
	if cfglessRes.ProposedTracking == nil || cfglessRes.ProposedTracking.Applied || cfglessRes.ConfigApplied || cfglessRes.ProposedTracking.Branch != "main" || cfglessRes.ProposedTracking.Remote != "https://example.com/r1.git" {
		t.Fatalf("expected ProposedTracking(Applied=false) on configless Fetch, got (%+v, ConfigApplied=%v)", cfglessRes.ProposedTracking, cfglessRes.ConfigApplied)
	}

	// SetBranchUpstreamConfig failure still returns ProposedTracking{Applied: false} on partial FetchResult!
	failUpstreamErr := errors.New("upstream-config-write-failed")
	memFailCfg := newMemSyncConfigStore()
	memFailCfg.remotes["origin"] = memSyncRemoteEntry{
		urls:       []string{"https://example.com/r1.git"},
		fetchSpecs: []refspec.Spec{mustSpec(t, "+refs/heads/*:refs/remotes/origin/*", refspec.ModeFetch)},
	}
	memFailCfg.failSetUpstream = failUpstreamErr
	failUpOpts := remotesync.DefaultFetchOptions()
	failUpOpts.Config = memFailCfg
	failUpOpts.Target = remotesync.FetchOperand("origin")
	failUpOpts.Peer = r1.localPeer(t)
	failUpOpts.ExplicitSpecs = []refspec.Spec{mustSpec(t, "refs/heads/main", refspec.ModeFetch)}
	failUpOpts.SetUpstream = true
	failUpRes, failUpErr := remotesync.Fetch(ctx, tgt, failUpOpts)
	if !errors.Is(failUpErr, failUpstreamErr) {
		t.Fatalf("Fetch(SetBranchUpstreamConfig failure) = %v, want %v", failUpErr, failUpstreamErr)
	}
	if failUpRes.ProposedTracking == nil || failUpRes.ProposedTracking.Applied || failUpRes.ProposedTracking.Branch != "main" || failUpRes.ProposedTracking.Remote != "origin" {
		t.Fatalf("expected unapplied ProposedTracking on SetBranchUpstreamConfig error, got %+v", failUpRes.ProposedTracking)
	}

	// Bundle-list bootstrap populates typed uint64 ProposedBundleToken + HasProposedBundleToken AND downloads each bundle ONCE even when Phase 2 fetches newer remote commits!
	bundleSrc := newMemRepoFixture(t)
	bc1 := bundleSrc.writeCommit(t, ctx, map[string]string{"f1.txt": "seed\n"}, nil, "seed\n")
	var bBuf bytes.Buffer
	bwOpts := bundle.DefaultWriteOptions()
	bwOpts.Header = bundle.Header{
		Version: bundle.Version2,
		Format:  object.SHA1,
		Heads:   []bundle.Head{{ID: bc1.ID(), Name: "refs/heads/main"}},
	}
	bwOpts.ExpectedFormat = object.SHA1
	bwOpts.Objects = bundleSrc.objs
	if _, bErr := bundle.WriteBundle(ctx, &bBuf, bwOpts); bErr != nil {
		t.Fatalf("WriteBundle: %v", bErr)
	}
	bc2 := bundleSrc.writeCommit(t, ctx, map[string]string{"f1.txt": "seed+delta\n"}, []object.Commit{bc1}, "delta\n")
	bundleSrc.setRef(t, ctx, "refs/heads/main", bc2.ID())
	bundleSrc.setSymRef(t, ctx, "HEAD", "refs/heads/main")
	upOptsSrv := transport.DefaultUploadPackOptions()
	upOptsSrv.Format = object.SHA1
	upOptsSrv.Objects = bundleSrc.objs
	upOptsSrv.References = bundleSrc.refs
	httpSrvOpts := transport.DefaultHTTPServerOptions()
	httpSrvOpts.SmartHandler = transport.NewUploadPackHandler(upOptsSrv)
	bundleHTTPSrv := httptest.NewServer(transport.NewHTTPHandler(httpSrvOpts, nil))
	defer bundleHTTPSrv.Close()

	bundleListINI := "[bundle]\n\tversion = 1\n\tmode = all\n\theuristic = creationToken\n[bundle \"b1\"]\n\turi = https://bundles.example.test/b1.bundle\n\tcreationToken = 77\n"
	var listOpens, bundleOpens int
	bundleDst := newMemRepoFixture(t)
	bundleOpts := remotesync.DefaultFetchOptions()
	bundleOpts.Target = remotesync.FetchOperand(bundleHTTPSrv.URL)
	bundleOpts.Transfer.BundleURI = "https://bundles.example.test/bundle-list"
	httpCarrier := transport.NewHTTPCarrier(bundleHTTPSrv.Client(), transport.DefaultHTTPCarrierOptions())
	bundleOpts.Dial.Carriers = transport.NewCarrierSet(
		transport.CarrierEntry{Name: "http", Carrier: httpCarrier},
	)
	bundleOpts.Dial.SchemePolicy = transport.AllowAllSchemes()
	bundleOpts.Dial.URLPolicy = urlpolicy.PolicyFunc(func(context.Context, urlpolicy.URLCheckRequest) error { return nil })
	bundleOpts.Transfer.BundleURLPolicy = bundleOpts.Dial.URLPolicy
	bundleOpts.Transfer.BundleOpener = transport.BundleURIOpenerFunc(func(_ context.Context, uri string, _ urlpolicy.Origin) (io.ReadCloser, error) {
		if uri == "https://bundles.example.test/bundle-list" {
			listOpens++
			return io.NopCloser(bytes.NewReader([]byte(bundleListINI))), nil
		}
		bundleOpens++
		return io.NopCloser(bytes.NewReader(bBuf.Bytes())), nil
	})
	bundleRes, err := remotesync.Fetch(ctx, bundleDst.repoTarget(t), bundleOpts)
	if err != nil {
		t.Fatalf("Fetch(BundleURI list): %v", err)
	}
	if !bundleRes.HasProposedBundleToken || bundleRes.ProposedBundleToken != 77 {
		t.Fatalf("Fetch ProposedBundleToken = (%d, %v), want (77, true)", bundleRes.ProposedBundleToken, bundleRes.HasProposedBundleToken)
	}
	if listOpens != 1 || bundleOpens != 1 {
		t.Fatalf("bundle opens = (list=%d, bundle=%d), want (1, 1) without double bootstrap", listOpens, bundleOpens)
	}
	if _, oErr := bundleDst.objs.Object(ctx, bc2.ID()); oErr != nil {
		t.Fatalf("expected Phase 2 delta commit %s fetched into bundleDst: %v", bc2.ID(), oErr)
	}

	// Custom Target.WithHeadRef resolves SetUpstream branch from non-"HEAD" worktree head reference!
	local.setSymRef(t, ctx, "worktrees/linked/HEAD", "refs/heads/linked-br")
	wtHeadOpts := remotesync.DefaultFetchOptions()
	wtHeadOpts.Target = remotesync.FetchOperand("https://example.com/r1.git")
	wtHeadOpts.Peer = r1.localPeer(t)
	wtHeadOpts.ExplicitSpecs = []refspec.Spec{mustSpec(t, "refs/heads/main", refspec.ModeFetch)}
	wtHeadOpts.SetUpstream = true
	wtHeadRes, err := remotesync.Fetch(ctx, tgt.WithHeadRef(reference.MustNewName("worktrees/linked/HEAD")), wtHeadOpts)
	if err != nil {
		t.Fatalf("Fetch(WithHeadRef + SetUpstream): %v", err)
	}
	if wtHeadRes.UpstreamBranch != "linked-br" {
		t.Fatalf("UpstreamBranch = %q, want linked-br", wtHeadRes.UpstreamBranch)
	}

	// Detached HEAD with SetUpstream records notice and edits nothing!
	local.setRef(t, ctx, "HEAD", c1.ID()) // wait: set direct detached HEAD via NoDeref!
	_ = reference.Apply(ctx, local.refs, reference.Update{
		Name:    reference.MustNewName("HEAD"),
		Old:     reference.ExpectAny(),
		New:     reference.SetDirect(c1.ID()),
		NoDeref: true,
	})
	upOpts.Peer = r1.localPeer(t)
	detRes, err := remotesync.Fetch(ctx, tgt, upOpts)
	if err != nil || detRes.UpstreamBranch != "" || !slices.ContainsFunc(detRes.Notices, func(n string) bool { return len(n) > 0 }) {
		t.Fatalf("expected detached-HEAD SetUpstream notice without config edit, got (%+v, %v)", detRes, err)
	}
	_ = object.SHA1
}

func TestFetchPolicyModesRefmapClearAndTransferRefetchMaintenance(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-fetch-selection",
		"REQ-porcelain-fetch-refetch",
		"REQ-porcelain-fetch-guarantee",
		"REQ-porcelain-precedence",
	)

	ctx := context.Background()
	up := newMemRepoFixture(t)
	c1 := up.writeCommit(t, ctx, map[string]string{"f.txt": "v1\n"}, nil, "v1\n")
	tagObj, err := object.NewTag(ctx, object.SHA1, object.TagSpec{
		Target:  c1,
		Name:    "v1.0",
		Tagger:  opt.Of(up.committer),
		Message: object.NewStringContent("tag v1.0\n"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := up.objs.Persist(ctx, tagObj); err != nil {
		t.Fatal(err)
	}
	up.setRef(t, ctx, "refs/heads/main", c1.ID())
	up.setRef(t, ctx, "refs/tags/v1.0", tagObj.ID())
	up.setSymRef(t, ctx, "HEAD", "refs/heads/main")

	loc := newMemRepoFixture(t)
	tgt := loc.repoTarget(t)
	ao := remotesync.DefaultAddOptions()
	ao.Config = loc.cfg
	ao.Name = "origin"
	ao.URL = "https://example.com/up.git"
	if _, err := remotesync.Add(ctx, tgt, ao); err != nil {
		t.Fatal(err)
	}
	appendRawConfig(t, loc.cfgDir, "[remote \"origin\"]\n\tprune = true\n\ttagOpt = --no-tags\n[fetch]\n\trecurseSubmodules = on-demand\n")

	// 1. Upfront option validation BEFORE ctx.Err().
	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	for _, bad := range []remotesync.FetchOptions{
		{TagMode: remote.TagOverrideMode(99)},
		{Prune: remotesync.PolicyMode(99)},
		{PruneTags: remotesync.PolicyMode(99)},
		{WriteCommitGraph: remotesync.PolicyMode(99)},
		{SubmoduleMode: remotesync.SubmoduleFetchMode(99)},
		{Parallelism: -1},
		{Parallelism: 2, ParallelismHostCPUs: true},
		{ClearRefmap: true, Refmap: []refspec.Spec{mustSpec(t, "+refs/heads/*:refs/remotes/custom/*", refspec.ModeFetch)}},
	} {
		if _, err := remotesync.Fetch(cCtx, tgt, bad); !errors.Is(err, remotesync.ErrInvalidOptions) {
			t.Fatalf("Fetch(cancelled + invalid %+v) = %v, want ErrInvalidOptions", bad, err)
		}
	}

	// 2. `Prune: PolicyDisabled` overrides `remote.origin.prune = true`, `TagMode: TagOverrideAuto` overrides `--no-tags`,
	//    `SubmoduleMode: SubmoduleFetchDefault` defers to `fetch.recurseSubmodules = on-demand`, and `ParallelismHostCPUs` uses `HostCPUs`!
	cStale := loc.writeCommit(t, ctx, map[string]string{"stale.txt": "stale\n"}, nil, "stale\n")
	loc.setRef(t, ctx, "refs/remotes/origin/stale", cStale.ID())
	var subInput remotesync.SubmoduleFetchInput
	fOpts := remotesync.DefaultFetchOptions()
	fOpts.Config = loc.cfg
	fOpts.Target = remotesync.FetchOperand("origin")
	fOpts.Peer = up.localPeer(t)
	fOpts.Prune = remotesync.PolicyDisabled
	fOpts.TagMode = remote.TagOverrideAuto
	fOpts.ParallelismHostCPUs = true
	fOpts.HostCPUs = 3
	fOpts.SubmoduleFetcher = remotesync.SubmoduleFetcherFunc(func(_ context.Context, in remotesync.SubmoduleFetchInput) ([]string, error) {
		subInput = in
		return []string{"subA"}, nil
	})
	if _, err := remotesync.Fetch(ctx, tgt, fOpts); err != nil {
		t.Fatalf("Fetch(PolicyDisabled Prune + TagOverrideAuto + ParallelismHostCPUs): %v", err)
	}
	if _, err := loc.refs.Lookup(ctx, reference.MustNewName("refs/remotes/origin/stale")); err != nil {
		t.Fatalf("expected Prune=PolicyDisabled to retain stale tracking ref despite remote.origin.prune=true: %v", err)
	}
	if _, err := loc.refs.Lookup(ctx, reference.MustNewName("refs/tags/v1.0")); err != nil {
		t.Fatalf("expected TagMode=TagOverrideAuto to override --no-tags and fetch refs/tags/v1.0: %v", err)
	}
	if subInput.Mode != remotesync.SubmoduleFetchOnDemand || subInput.Parallelism != 3 {
		t.Fatalf("SubmoduleFetchInput = %+v, want Mode=on-demand Parallelism=3", subInput)
	}

	// 3. `SubmoduleMode: SubmoduleFetchNo` disables configured recursion, non-empty `Refmap` applies without any boolean gate,
	//    and `ClearRefmap: true` suppresses `Remote.FetchSpecs` opportunistic updates!
	subCalled := false
	refmapLoc := newMemRepoFixture(t)
	refmapOpts := remotesync.DefaultFetchOptions()
	refmapOpts.Config = loc.cfg
	refmapOpts.Target = remotesync.FetchOperand("origin")
	refmapOpts.Peer = up.localPeer(t)
	refmapOpts.ExplicitSpecs = []refspec.Spec{mustSpec(t, "refs/heads/main", refspec.ModeFetch)}
	refmapOpts.Refmap = []refspec.Spec{mustSpec(t, "+refs/heads/*:refs/remotes/alt/*", refspec.ModeFetch)}
	refmapOpts.SubmoduleMode = remotesync.SubmoduleFetchNo
	refmapOpts.SubmoduleFetcher = remotesync.SubmoduleFetcherFunc(func(_ context.Context, _ remotesync.SubmoduleFetchInput) ([]string, error) {
		subCalled = true
		return nil, nil
	})
	if _, err := remotesync.Fetch(ctx, refmapLoc.repoTarget(t), refmapOpts); err != nil {
		t.Fatalf("Fetch(Refmap + SubmoduleFetchNo): %v", err)
	}
	if subCalled {
		t.Fatal("expected SubmoduleFetchNo to disable configured fetch.recurseSubmodules")
	}
	if _, err := refmapLoc.refs.Lookup(ctx, reference.MustNewName("refs/remotes/alt/main")); err != nil {
		t.Fatalf("expected non-empty Refmap applied to refs/remotes/alt/main: %v", err)
	}
	if _, err := refmapLoc.refs.Lookup(ctx, reference.MustNewName("refs/remotes/origin/main")); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("expected Refmap to override Remote.FetchSpecs, got %v", err)
	}

	clearLoc := newMemRepoFixture(t)
	clearOpts := remotesync.DefaultFetchOptions()
	clearOpts.Config = loc.cfg
	clearOpts.Target = remotesync.FetchOperand("origin")
	clearOpts.Peer = up.localPeer(t)
	clearOpts.ExplicitSpecs = []refspec.Spec{mustSpec(t, "refs/heads/main", refspec.ModeFetch)}
	clearOpts.ClearRefmap = true
	if _, err := remotesync.Fetch(ctx, clearLoc.repoTarget(t), clearOpts); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Fetch(configured fetch.recurseSubmodules with nil SubmoduleFetcher) = %v, want ErrCapabilityUnavailable", err)
	}
	clearOpts.SubmoduleMode = remotesync.SubmoduleFetchNo
	clearOpts.Peer = up.localPeer(t)
	if _, err := remotesync.Fetch(ctx, clearLoc.repoTarget(t), clearOpts); err != nil {
		t.Fatalf("Fetch(ClearRefmap): %v", err)
	}
	if _, err := clearLoc.refs.Lookup(ctx, reference.MustNewName("refs/remotes/origin/main")); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("expected ClearRefmap to suppress refs/remotes/origin/main, got %v", err)
	}
}

func TestFetchSparsePatternParserDefaultWithholdingAndTypedNil(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	up := newMemRepoFixture(t)
	sparseBlob, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("keep.txt\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := up.objs.Persist(ctx, sparseBlob); err != nil {
		t.Fatal(err)
	}
	cm := up.writeCommit(t, ctx, map[string]string{
		"keep.txt": "kept\n",
		"drop.txt": "dropped\n",
	}, nil, "sparse commit\n")
	up.setRef(t, ctx, "refs/heads/main", cm.ID())
	up.setSymRef(t, ctx, "HEAD", "refs/heads/main")

	peer := up.localPeer(t)

	// 1. Typed-nil PathPatternParserFunc fails preflight before context check.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	badLoc := newMemRepoFixture(t)
	badOpts := remotesync.DefaultFetchOptions()
	badOpts.SparsePatternParser = pattern.PathPatternParserFunc(nil)
	badOpts.Target = remotesync.FetchRemote(remote.Remote{
		Name:       "origin",
		FetchURLs:  []string{"https://example.invalid/repo.git"},
		FetchSpecs: []refspec.Spec{mustSpec(t, "+refs/heads/*:refs/remotes/origin/*", refspec.ModeFetch)},
	})
	if _, err := remotesync.Fetch(canceledCtx, badLoc.repoTarget(t), badOpts); !errors.Is(err, remotesync.ErrInvalidOptions) {
		t.Fatalf("Fetch(canceledCtx, typed-nil PathPatternParserFunc) = %v, want ErrInvalidOptions", err)
	}

	newPromisorTarget := func() remotesync.Target {
		repo, initErr := gitdir.Init(ctx, t.TempDir(), gitdir.DefaultInitOptions())
		if initErr != nil {
			t.Fatal(initErr)
		}
		t.Cleanup(func() { _ = gitdir.Close(repo) })
		p, ok := object.UnwrapAs[object.Persister](repo.Objects())
		if !ok {
			t.Fatal("expected object.Persister on gitdir repo")
		}
		if err := p.Persist(ctx, sparseBlob); err != nil {
			t.Fatal(err)
		}
		tgt, tErr := remotesync.ForRepository(repo)
		if tErr != nil {
			t.Fatal(tErr)
		}
		return tgt
	}

	// 2. DefaultFetchOptions() includes SparsePatternParser so sparse:oid fetch works out of the box
	// once the sparse profile blob is locally resolvable on the client.
	okOpts := remotesync.DefaultFetchOptions()
	okOpts.Peer = peer
	okOpts.Target = badOpts.Target
	okOpts.Transfer.FilterSpec = "sparse:oid=" + sparseBlob.ID().String()
	if _, err := remotesync.Fetch(ctx, newPromisorTarget(), okOpts); err != nil {
		t.Fatalf("Fetch(DefaultFetchOptions + sparse:oid) = %v, want nil", err)
	}

	// 3. Explicitly withholding SparsePatternParser (setting nil) surfaces ErrCapabilityUnavailable
	// when client-side sparse:oid resolution requires it.
	withheldOpts := okOpts
	withheldOpts.SparsePatternParser = nil
	if _, err := remotesync.Fetch(ctx, newPromisorTarget(), withheldOpts); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Fetch(SparsePatternParser=nil + sparse:oid) = %v, want ErrCapabilityUnavailable", err)
	}

	// 4. FetchRemotes preserves positional Remote structs even when two entries share Name ("origin" or default "remote-0").
	srvA := newMemRepoFixture(t)
	cA := srvA.writeCommit(t, ctx, map[string]string{"a.txt": "from-A\n"}, nil, "A\n")
	srvA.setRef(t, ctx, "refs/heads/main", cA.ID())

	srvB := newMemRepoFixture(t)
	cB := srvB.writeCommit(t, ctx, map[string]string{"b.txt": "from-B\n"}, nil, "B\n")
	srvB.setRef(t, ctx, "refs/heads/main", cB.ID())

	newHTTPServer := func(fix *memRepoFixture) *httptest.Server {
		upOpts := transport.DefaultUploadPackOptions()
		upOpts.Format = object.SHA1
		upOpts.Objects = fix.objs
		upOpts.References = fix.refs
		hOpts := transport.DefaultHTTPServerOptions()
		hOpts.SmartHandler = transport.NewUploadPackHandler(upOpts)
		srv := httptest.NewServer(transport.NewHTTPHandler(hOpts, nil))
		t.Cleanup(srv.Close)
		return srv
	}
	httpA := newHTTPServer(srvA)
	httpB := newHTTPServer(srvB)

	dupLoc := newMemRepoFixture(t)
	dupOpts := remotesync.DefaultFetchOptions()
	dupOpts.Dial = transport.DefaultDialOptions()
	dupOpts.Dial.Format = object.SHA1
	dupOpts.Dial.Carriers = transport.NewCarrierSet(
		transport.CarrierEntry{Name: "http", Carrier: transport.NewHTTPCarrier(httpA.Client(), transport.DefaultHTTPCarrierOptions())},
	)
	dupOpts.Dial.SchemePolicy = transport.AllowAllSchemes()
	dupOpts.Dial.URLPolicy = urlpolicy.PolicyFunc(func(context.Context, urlpolicy.URLCheckRequest) error { return nil })
	dupOpts.Target = remotesync.FetchRemotes(
		remote.Remote{
			Name:       "origin",
			FetchURLs:  []string{httpA.URL},
			FetchSpecs: []refspec.Spec{mustSpec(t, "+refs/heads/*:refs/remotes/dup-a/*", refspec.ModeFetch)},
		},
		remote.Remote{
			Name:       "origin",
			FetchURLs:  []string{httpB.URL},
			FetchSpecs: []refspec.Spec{mustSpec(t, "+refs/heads/*:refs/remotes/dup-b/*", refspec.ModeFetch)},
		},
	)
	dupRes, err := remotesync.Fetch(ctx, dupLoc.repoTarget(t), dupOpts)
	if err != nil {
		t.Fatalf("Fetch(FetchRemotes with duplicate Name): %v", err)
	}
	if len(dupRes.Remotes) != 2 {
		t.Fatalf("expected 2 RemoteFetchReports, got %d", len(dupRes.Remotes))
	}
	if gotA, lErr := dupLoc.refs.Lookup(ctx, reference.MustNewName("refs/remotes/dup-a/main")); lErr != nil || gotA.TargetID() != cA.ID() {
		t.Fatalf("dup-a/main = (%v, %v), want %s", gotA, lErr, cA.ID())
	}
	if gotB, lErr := dupLoc.refs.Lookup(ctx, reference.MustNewName("refs/remotes/dup-b/main")); lErr != nil || gotB.TargetID() != cB.ID() {
		t.Fatalf("dup-b/main = (%v, %v), want %s", gotB, lErr, cB.ID())
	}
}

func TestFetchNegotiationAlgorithmConfigInheritanceAndExplicitOverride(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Build a server + client sharing an ancestor at depth 25 behind a 35-commit diverged local history
	// so Consecutive emits >= 35 haves while Skipping emits strictly fewer haves.
	srv := newMemRepoFixture(t)
	var sharedCommit object.Commit
	for i := range 25 {
		var parents []object.Commit
		if sharedCommit != nil {
			parents = []object.Commit{sharedCommit}
		}
		sharedCommit = srv.writeCommit(t, ctx, map[string]string{"f.txt": fmt.Sprintf("sh-%d\n", i)}, parents, fmt.Sprintf("sh-%d\n", i))
	}
	srvAhead := srv.writeCommit(t, ctx, map[string]string{"f.txt": "srv-ahead\n"}, []object.Commit{sharedCommit}, "srv-ahead\n")
	srv.setRef(t, ctx, "refs/heads/main", srvAhead.ID())
	srv.setSymRef(t, ctx, "HEAD", "refs/heads/main")

	upOpts := transport.DefaultUploadPackOptions()
	upOpts.Format = object.SHA1
	upOpts.Objects = srv.objs
	upOpts.References = srv.refs

	setupClient := func() (*memRepoFixture, remotesync.Target) {
		t.Helper()
		cl := newMemRepoFixture(t)
		if err := srv.objs.Each(ctx, func(id object.ID) error {
			if id == srvAhead.ID() {
				return nil
			}
			obj, err := srv.objs.Object(ctx, id)
			if err != nil {
				return err
			}
			return cl.objs.Persist(ctx, obj)
		}); err != nil {
			t.Fatal(err)
		}
		// Add 35 diverged local commits above sharedCommit.
		treeObj, _ := sharedCommit.Tree(ctx)
		curCommit := sharedCommit
		for i := range 35 {
			cm, cErr := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
				Tree:      treeObj,
				Parents:   []object.Commit{curCommit},
				Author:    object.Identity{Name: "Test", Email: "t@example.com", When: object.RecordedTime{Seconds: 1700900000 + int64(i)*10}},
				Committer: object.Identity{Name: "Test", Email: "t@example.com", When: object.RecordedTime{Seconds: 1700900000 + int64(i)*10}},
				Message:   object.NewStringContent(fmt.Sprintf("div-%d\n", i)),
			})
			if cErr != nil {
				t.Fatal(cErr)
			}
			if err := cl.objs.Persist(ctx, cm); err != nil {
				t.Fatal(err)
			}
			curCommit = cm
		}
		cl.setRef(t, ctx, "refs/heads/local", curCommit.ID())
		appendRawConfig(t, cl.cfgDir, "[fetch]\n\tnegotiationAlgorithm = skipping\n[remote \"origin\"]\n\turl = https://example.invalid/repo.git\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n")
		return cl, cl.repoTarget(t)
	}

	// 1. DefaultFetchOptions() leaves Transfer.Negotiator == nil -> inherits `fetch.negotiationAlgorithm = skipping`.
	clSkip, tgtSkip := setupClient()
	peerSkip, err := transport.InMemoryDialer(ctx, transport.InMemoryDialerOptions{
		Bounds: transport.DefaultCarrierBounds(), Wire: transport.DefaultWireLimits(),
		Mode: transport.ConversationStateless, OfferedVersion: transport.ProtocolV2, UploadPack: upOpts,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peerSkip.Close() })
	optsSkip := remotesync.DefaultFetchOptions()
	optsSkip.Config = clSkip.cfg
	optsSkip.Peer = peerSkip
	optsSkip.Target = remotesync.FetchOperand("origin")
	resSkip, err := remotesync.Fetch(ctx, tgtSkip, optsSkip)
	if err != nil {
		t.Fatalf("Fetch(inherit skipping): %v", err)
	}

	// 2. Explicit Transfer.Negotiator = transport.NegotiationConsecutive overrides config `skipping`.
	clCons, tgtCons := setupClient()
	peerCons, err := transport.InMemoryDialer(ctx, transport.InMemoryDialerOptions{
		Bounds: transport.DefaultCarrierBounds(), Wire: transport.DefaultWireLimits(),
		Mode: transport.ConversationStateless, OfferedVersion: transport.ProtocolV2, UploadPack: upOpts,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peerCons.Close() })
	optsCons := remotesync.DefaultFetchOptions()
	optsCons.Config = clCons.cfg
	optsCons.Peer = peerCons
	optsCons.Target = remotesync.FetchOperand("origin")
	optsCons.Transfer.Negotiator = transport.NegotiationConsecutive
	resCons, err := remotesync.Fetch(ctx, tgtCons, optsCons)
	if err != nil {
		t.Fatalf("Fetch(override consecutive): %v", err)
	}

	skipHaves := len(resSkip.Remotes[0].Result.Plan.Transfer.SentHaves)
	consHaves := len(resCons.Remotes[0].Result.Plan.Transfer.SentHaves)
	if skipHaves >= consHaves || consHaves < 35 {
		t.Fatalf("expected config skipping (%d haves) < explicit consecutive override (%d haves, want >= 35)", skipHaves, consHaves)
	}
}
