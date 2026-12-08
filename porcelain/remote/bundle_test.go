package remote_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/bundle"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
)

func buildTestBundleBytes(
	t *testing.T,
	ctx context.Context,
	store *testMemObjectStore,
	heads []bundle.Head,
	prereqs []bundle.Prerequisite,
) []byte {
	t.Helper()
	var buf bytes.Buffer
	wOpts := bundle.DefaultWriteOptions()
	wOpts.Objects = store
	wOpts.Header = bundle.Header{
		Version:       bundle.VersionAuto,
		Format:        store.Format(),
		Prerequisites: prereqs,
		Heads:         heads,
	}
	if _, err := bundle.WriteBundle(ctx, &buf, wOpts); err != nil {
		t.Fatalf("bundle.WriteBundle: %v", err)
	}
	return buf.Bytes()
}

func TestExecuteFetchAndMultiRemoteBundleBootstrapOnceAndPhaseGuarantees(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-transport-client-bundle-fetch",
		"REQ-transport-client-bundle-fetch-guarantee",
	)

	ctx := context.Background()
	committer := object.Identity{
		Name:  "Test User",
		Email: "test@example.com",
		When:  object.RecordedTime{Seconds: 1700020000},
	}

	// Build a 3-commit chain on upstream: c0 -> c1 -> c2 (bundle covers up to c1; remote holds c2).
	upstream := newTestMemObjectStore(object.SHA1)
	b0 := upstream.putBlob(ctx, "v0\n")
	tr0 := upstream.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "a.txt", id: b0})
	c0 := upstream.putCommit(ctx, tr0, nil, 1700020001, "c0\n")

	b1 := upstream.putBlob(ctx, "v1\n")
	tr1 := upstream.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "a.txt", id: b1})
	c1 := upstream.putCommit(ctx, tr1, []object.ID{c0}, 1700020010, "c1\n")

	b2 := upstream.putBlob(ctx, "v2\n")
	tr2 := upstream.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "a.txt", id: b2})
	c2 := upstream.putCommit(ctx, tr2, []object.ID{c1}, 1700020020, "c2\n")

	bundle0 := buildTestBundleBytes(t, ctx, upstream, []bundle.Head{
		{ID: c0, Name: "HEAD"},
		{ID: c0, Name: "refs/heads/main"},
	}, nil)
	bundle1 := buildTestBundleBytes(t, ctx, upstream, []bundle.Head{
		{ID: c1, Name: "refs/heads/main"},
	}, []bundle.Prerequisite{{ID: c0}})

	iniList := []byte(`
[bundle]
	version = 1
	mode = all
	heuristic = creationToken
[bundle "b0"]
	uri = https://cdn.example/b0.bundle
	creationToken = 100
[bundle "b1"]
	uri = https://cdn.example/b1.bundle
	creationToken = 200
`)

	var listOpens atomic.Int32
	opener := transport.BundleURIOpenerFunc(func(_ context.Context, uri string, _ urlpolicy.Origin) (io.ReadCloser, error) {
		switch uri {
		case "https://cdn.example/bundles.list":
			listOpens.Add(1)
			return io.NopCloser(bytes.NewReader(iniList)), nil
		case "https://cdn.example/b0.bundle":
			return io.NopCloser(bytes.NewReader(bundle0)), nil
		case "https://cdn.example/b1.bundle":
			return io.NopCloser(bytes.NewReader(bundle1)), nil
		default:
			return nil, transport.NewCarrierFailureError("https", transport.ConversationStateless, "get", uri, "404 Not Found", nil)
		}
	})

	makeServerPeer := func(tip object.ID) transport.Peer {
		srvRefs := newTestMemRefStore()
		srvRefs.putDirect("refs/heads/main", tip)
		upOpts := transport.DefaultUploadPackOptions()
		upOpts.Format = object.SHA1
		upOpts.Objects = upstream
		upOpts.References = srvRefs
		imOpts := transport.DefaultInMemoryDialerOptions()
		imOpts.Format = object.SHA1
		imOpts.UploadPack = upOpts
		p, err := transport.InMemoryDialer(ctx, imOpts)
		if err != nil {
			t.Fatalf("InMemoryDialer: %v", err)
		}
		return p
	}

	// 1. Single-remote ExecuteFetch with BundleBootstrap: installs refs/bundles/heads/main
	// (skipping non-refs/ HEAD), logs "fetched bundle", edits config, and uses c1 in negotiation!
	localObjs := newTestMemObjectStore(object.SHA1)
	localRefs := newTestMemRefStore()
	var appliedCfg remote.BundleConfigUpdate

	peer1 := makeServerPeer(c2)
	defer peer1.Close()

	bootCfg := remote.DefaultBundleBootstrapConfig()
	bootCfg.URI = "https://cdn.example/bundles.list"
	bootCfg.Opener = opener
	bootCfg.URLPolicy = urlpolicy.AllowAll()
	bootCfg.ConfigEditor = remote.BundleConfigEditorFunc(func(_ context.Context, update remote.BundleConfigUpdate) error {
		appliedCfg = update
		return nil
	})

	remDef := remote.Default()
	remDef.Name = "origin"
	remDef.FetchSpecs = []refspec.Spec{
		mustParseSpec(t, "+refs/heads/*:refs/remotes/origin/*", refspec.ModeFetch, object.SHA1),
	}
	// Restrict local negotiation refs to `refs/heads/*` (which is empty!) so ONLY the
	// newly installed bundle tip `refs/bundles/heads/main` can supply `c1` as a `have`!
	remDef.NegotiationRestrict = []string{"refs/heads/*"}

	fOpts := remote.DefaultFetchOptions()
	fOpts.Format = object.SHA1
	fOpts.Remote = remDef
	fOpts.Peer = peer1
	fOpts.BundleBootstrap = opt.Of(bootCfg)
	fOpts.Objects = localObjs
	fOpts.Persister = localObjs
	fOpts.Publisher = localObjs
	fOpts.LocalReferences = localRefs
	fOpts.Updater = localRefs
	fOpts.GlobCompiler = testWildmatchCompiler()
	fOpts.Committer = committer

	fRes, err := remote.ExecuteFetch(ctx, fOpts)
	if err != nil {
		t.Fatalf("ExecuteFetch with BundleBootstrap: %v", err)
	}
	if fRes.BundleBootstrap == nil {
		t.Fatalf("expected non-nil BundleBootstrap result")
	}
	for i, wantPhase := range []string{"bundle-packs", "bundle-refs", "bundle-config", "remote-fetch"} {
		st := fRes.BundleBootstrap.Steps[i]
		if st.Phase != wantPhase || st.State != remote.BundleStepApplied {
			t.Fatalf("step[%d] = %+v, want %s/applied", i, st, wantPhase)
		}
	}

	// Verify `refs/bundles/heads/main` points to `c1`, `refs/bundles/HEAD` was NOT created, and reflog message is "fetched bundle".
	bRefVal, err := localRefs.Lookup(ctx, reference.MustNewName("refs/bundles/heads/main"))
	if err != nil || bRefVal.TargetID() != c1 {
		t.Fatalf("refs/bundles/heads/main = %v, %v; want %s", bRefVal, err, c1)
	}
	if _, err := localRefs.Lookup(ctx, reference.MustNewName("refs/bundles/HEAD")); !errors.Is(err, reference.ErrNotExist) {
		t.Fatalf("expected non-refs/ HEAD to be excluded from refs/bundles/*, got err=%v", err)
	}
	logs := localRefs.logs["refs/bundles/heads/main"]
	if len(logs) != 1 || logs[0].Message != "fetched bundle" {
		t.Fatalf("unexpected reflog for refs/bundles/heads/main: %+v", logs)
	}

	// Verify config update carried both CreationToken=200 and BundleURI.
	if !appliedCfg.HasCreationToken || appliedCfg.CreationToken != 200 || appliedCfg.BundleURI == "" {
		t.Fatalf("expected CreationToken=200 and non-empty BundleURI, got %+v", appliedCfg)
	}

	// Verify installed tip `c1` was used in negotiation (`SentHaves` contains `c1`)!
	if !slices.Contains(fRes.Plan.Transfer.SentHaves, c1) {
		t.Fatalf("expected installed bundle tip %s in SentHaves, got %v", c1, fRes.Plan.Transfer.SentHaves)
	}

	// 2. Multi-remote `ExecuteFetchMultiple` & `Prefetch`: runs `BundleBootstrap` AT MOST ONCE across 3 remotes!
	listOpens.Store(0)
	multiObjs := newTestMemObjectStore(object.SHA1)
	multiRefs := newTestMemRefStore()

	b2B := upstream.putBlob(ctx, "v2-remB\n")
	tr2B := upstream.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "a.txt", id: b2B})
	c2B := upstream.putCommit(ctx, tr2B, []object.ID{c1}, 1700020030, "c2B\n")

	pA := makeServerPeer(c2)
	defer pA.Close()
	pB := makeServerPeer(c2B)
	defer pB.Close()

	remA := remote.Default()
	remA.Name = "remA"
	remA.FetchSpecs = []refspec.Spec{mustParseSpec(t, "+refs/heads/*:refs/remotes/remA/*", refspec.ModeFetch, object.SHA1)}
	remSkip := remote.Default()
	remSkip.Name = "remSkip"
	remSkip.SkipFetchAll = true
	remSkip.FetchSpecs = []refspec.Spec{mustParseSpec(t, "+refs/heads/*:refs/remotes/remSkip/*", refspec.ModeFetch, object.SHA1)}
	remB := remote.Default()
	remB.Name = "remB"
	remB.FetchSpecs = []refspec.Spec{mustParseSpec(t, "+refs/heads/*:refs/remotes/remB/*", refspec.ModeFetch, object.SHA1)}

	mOpts := remote.DefaultFetchMultipleOptions()
	mOpts.Format = object.SHA1
	mOpts.Remotes = []remote.Remote{remA, remSkip, remB}
	mOpts.HonorSkipFetchAll = true
	mOpts.Peers = map[string]transport.Peer{"remA": pA, "remB": pB}
	mOpts.BundleBootstrap = opt.Of(bootCfg)
	mOpts.Objects = multiObjs
	mOpts.Persister = multiObjs
	mOpts.Publisher = multiObjs
	mOpts.LocalReferences = multiRefs
	mOpts.Updater = multiRefs
	mOpts.Committer = committer

	mRes, err := remote.ExecuteFetchMultiple(ctx, mOpts)
	if err != nil {
		t.Fatalf("ExecuteFetchMultiple: %v", err)
	}
	if got := listOpens.Load(); got != 1 {
		t.Fatalf("BundleBootstrap list opened %d times across multi-remote fetch, want 1", got)
	}
	if !slices.Equal(mRes.CompletedRemotes, []string{"remA", "remB"}) || !slices.Equal(mRes.SkippedRemotes, []string{"remSkip"}) {
		t.Fatalf("unexpected multi-remote summary: %+v", mRes)
	}
	for _, rName := range []string{"remA", "remB"} {
		if !slices.Contains(mRes.RemoteResults[rName].Plan.Transfer.SentHaves, c1) {
			t.Fatalf("remote %s missing bundle negotiation tip %s: %v", rName, c1, mRes.RemoteResults[rName].Plan.Transfer.SentHaves)
		}
	}

	// Also verify `Prefetch` runs `BundleBootstrap` at most once across multiple remotes!
	listOpens.Store(0)
	pfObjs := newTestMemObjectStore(object.SHA1)
	pfRefs := newTestMemRefStore()
	pPA := makeServerPeer(c2)
	defer pPA.Close()
	pPB := makeServerPeer(c2)
	defer pPB.Close()

	pfOpts := remote.DefaultPrefetchOptions()
	pfOpts.Format = object.SHA1
	pfOpts.Remotes = []remote.Remote{remA, remB}
	pfOpts.Peers = map[string]transport.Peer{"remA": pPA, "remB": pPB}
	pfOpts.BundleBootstrap = opt.Of(bootCfg)
	pfOpts.Objects = pfObjs
	pfOpts.Persister = pfObjs
	pfOpts.Publisher = pfObjs
	pfOpts.LocalReferences = pfRefs
	pfOpts.Updater = pfRefs
	pfOpts.Committer = committer

	pfRes, err := remote.Prefetch(ctx, pfOpts)
	if err != nil {
		t.Fatalf("Prefetch: %v", err)
	}
	if got := listOpens.Load(); got != 1 || pfRes.BundleBootstrap == nil {
		t.Fatalf("Prefetch BundleBootstrap list opens=%d, boot=%+v; want 1", got, pfRes.BundleBootstrap)
	}

	// 3. Phase failure guarantees (`REQ-transport-client-bundle-fetch-guarantee` & fallback retention):
	// Case A: `"bundle-refs"` failure (`Updater == nil`) retains `"bundle-packs"` objects and leaves `"bundle-config"` & `"remote-fetch"` unattempted!
	noUpdObjs := newTestMemObjectStore(object.SHA1)
	noUpdOpts := fOpts
	noUpdOpts.Objects = noUpdObjs
	noUpdOpts.Persister = noUpdObjs
	noUpdOpts.Publisher = noUpdObjs
	noUpdOpts.Updater = nil
	noUpdRes, err := remote.ExecuteFetch(ctx, noUpdOpts)
	if !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("expected ErrCapabilityUnavailable when Updater is nil, got %v", err)
	}
	if ok, _ := noUpdObjs.Has(ctx, c1); !ok {
		t.Fatalf("bundle pack objects must remain published when bundle-refs fails")
	}
	if noUpdRes.BundleBootstrap.Steps[0].State != remote.BundleStepApplied ||
		noUpdRes.BundleBootstrap.Steps[1].State != remote.BundleStepFailed ||
		noUpdRes.BundleBootstrap.Steps[2].State != remote.BundleStepUnattempted ||
		noUpdRes.BundleBootstrap.Steps[3].State != remote.BundleStepUnattempted {
		t.Fatalf("unexpected phase states on bundle-refs failure: %+v", noUpdRes.BundleBootstrap.Steps)
	}

	// Case B: `"bundle-config"` failure retains `"bundle-packs"` AND `"bundle-refs"`, leaving `"remote-fetch"` unattempted!
	cfgErrSentinel := errors.New("simulated atomic config lock failure")
	cfgFailObjs := newTestMemObjectStore(object.SHA1)
	cfgFailRefs := newTestMemRefStore()
	cfgFailBoot := bootCfg
	cfgFailBoot.ConfigEditor = remote.BundleConfigEditorFunc(func(_ context.Context, _ remote.BundleConfigUpdate) error {
		return cfgErrSentinel
	})
	cfgFailOpts := fOpts
	cfgFailOpts.Objects = cfgFailObjs
	cfgFailOpts.Persister = cfgFailObjs
	cfgFailOpts.Publisher = cfgFailObjs
	cfgFailOpts.LocalReferences = cfgFailRefs
	cfgFailOpts.Updater = cfgFailRefs
	cfgFailOpts.BundleBootstrap = opt.Of(cfgFailBoot)
	cfgFailRes, err := remote.ExecuteFetch(ctx, cfgFailOpts)
	if !errors.Is(err, cfgErrSentinel) {
		t.Fatalf("expected simulated config failure, got %v", err)
	}
	if v, lErr := cfgFailRefs.Lookup(ctx, reference.MustNewName("refs/bundles/heads/main")); lErr != nil || v.TargetID() != c1 {
		t.Fatalf("refs/bundles/heads/main must remain installed after bundle-config failure: %v, %v", v, lErr)
	}
	if cfgFailRes.BundleBootstrap.Steps[2].State != remote.BundleStepFailed ||
		cfgFailRes.BundleBootstrap.Steps[3].State != remote.BundleStepUnattempted {
		t.Fatalf("unexpected phase states on bundle-config failure: %+v", cfgFailRes.BundleBootstrap.Steps)
	}

	// Case C: `"remote-fetch"` failure retains fallback notices, bundle packs, `refs/bundles/*`, and config edits!
	mixedList := []byte(`
[bundle]
	version = 1
	mode = all
[bundle "good"]
	uri = https://cdn.example/b0.bundle
[bundle "missing"]
	uri = https://cdn.example/missing.bundle
`)
	mixedOpener := transport.BundleURIOpenerFunc(func(ctx context.Context, uri string, orig urlpolicy.Origin) (io.ReadCloser, error) {
		if uri == "https://cdn.example/mixed.list" {
			return io.NopCloser(bytes.NewReader(mixedList)), nil
		}
		return opener.OpenBundleURI(ctx, uri, orig)
	})
	rfFailObjs := newTestMemObjectStore(object.SHA1)
	rfFailRefs := newTestMemRefStore()
	rfFailBoot := remote.DefaultBundleBootstrapConfig()
	rfFailBoot.URI = "https://cdn.example/mixed.list"
	rfFailBoot.Opener = mixedOpener
	rfFailBoot.URLPolicy = urlpolicy.AllowAll()

	brokenPeer := transport.CarrierFunc(func(_ context.Context, req transport.ServiceRequest) (transport.Conversation, error) {
		return nil, transport.NewCarrierFailureError("https", transport.ConversationStateless, "open", req.Address.Raw(), "502 Bad Gateway", nil)
	})
	rfFailOpts := remote.DefaultFetchOptions()
	rfFailOpts.Format = object.SHA1
	rfFailOpts.Remote = remDef
	rfFailOpts.RemoteURL = "https://git.example/repo.git"
	rfFailOpts.Dial = transport.DefaultDialOptions()
	rfFailOpts.Dial.UserInitiated = true
	rfFailOpts.Dial.Carriers = transport.NewCarrierSet(transport.CarrierEntry{Name: "https", Carrier: brokenPeer})
	rfFailOpts.BundleBootstrap = opt.Of(rfFailBoot)
	rfFailOpts.Objects = rfFailObjs
	rfFailOpts.Persister = rfFailObjs
	rfFailOpts.Publisher = rfFailObjs
	rfFailOpts.LocalReferences = rfFailRefs
	rfFailOpts.Updater = rfFailRefs
	rfFailOpts.GlobCompiler = testWildmatchCompiler()
	rfFailOpts.Committer = committer

	rfFailRes, err := remote.ExecuteFetch(ctx, rfFailOpts)
	if !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("expected ErrCarrierFailure from broken remote peer, got %v", err)
	}
	if ok, _ := rfFailObjs.Has(ctx, c0); !ok {
		t.Fatalf("installed bundle objects must not roll back when remote fetch fails")
	}
	if v, lErr := rfFailRefs.Lookup(ctx, reference.MustNewName("refs/bundles/heads/main")); lErr != nil || v.TargetID() != c0 {
		t.Fatalf("installed refs/bundles/heads/main must not roll back when remote fetch fails: %v, %v", v, lErr)
	}
	if len(rfFailRes.Plan.Notices) == 0 || rfFailRes.BundleBootstrap.Steps[3].State != remote.BundleStepFailed {
		t.Fatalf("expected fallback notice and failed remote-fetch step, got notices=%v steps=%+v", rfFailRes.Plan.Notices, rfFailRes.BundleBootstrap.Steps)
	}

	// 4. Nil-func adapter & enum method checks + missing ConfigEditor failure + DryRun PlanFetch isolation + Prefetch preflight ordering!
	noCfgObjs := newTestMemObjectStore(object.SHA1)
	noCfgRefs := newTestMemRefStore()
	noCfgBoot := bootCfg
	noCfgBoot.ConfigEditor = nil
	noCfgExec := remote.DefaultBundleBootstrapExecutionOptions()
	noCfgExec.Format = object.SHA1
	noCfgExec.Bootstrap = noCfgBoot
	noCfgExec.Objects = noCfgObjs
	noCfgExec.Persister = noCfgObjs
	noCfgExec.Publisher = noCfgObjs
	noCfgExec.LocalReferences = noCfgRefs
	noCfgExec.Updater = noCfgRefs
	noCfgRes, err := remote.ExecuteBundleBootstrap(ctx, noCfgExec)
	if !errors.Is(err, object.ErrCapabilityUnavailable) || noCfgRes.Steps[2].State != remote.BundleStepFailed {
		t.Fatalf("missing ConfigEditor with ProposedEdits = (%+v, %v), want ErrCapabilityUnavailable & failed step[2]", noCfgRes.Steps, err)
	}

	// PlanFetch with DryRun: true must NOT run EnableBundleURI / BundleURI bootstrap into live stores!
	listOpens.Store(0)
	dryPlanObjs := newTestMemObjectStore(object.SHA1)
	dryPlanOpts := fOpts
	dryPlanOpts.DryRun = true
	dryPlanOpts.Objects = dryPlanObjs
	dryPlanOpts.Persister = dryPlanObjs
	dryPlanOpts.Publisher = dryPlanObjs
	dryPlanOpts.Transfer.EnableBundleURI = true
	dryPlanOpts.Transfer.BundleURI = "https://cdn.example/bundles.list"
	dryPlanOpts.Transfer.BundleOpener = opener
	dryPlanOpts.Transfer.BundleURLPolicy = urlpolicy.AllowAll()
	if _, err := remote.PlanFetch(ctx, dryPlanOpts); err != nil {
		t.Fatalf("PlanFetch(DryRun): %v", err)
	}
	if listOpens.Load() != 0 {
		t.Fatalf("DryRun PlanFetch opened bundle URI %d times, want 0", listOpens.Load())
	}

	// Prefetch with invalid Format fails BEFORE touching BundleBootstrap!
	listOpens.Store(0)
	badPfOpts := pfOpts
	badPfOpts.Format = object.Format(99)
	if _, err := remote.Prefetch(ctx, badPfOpts); err == nil || listOpens.Load() != 0 {
		t.Fatalf("Prefetch(invalid Format) = %v, opens=%d; want error with 0 bundle opens", err, listOpens.Load())
	}

	// Explicit MaxBundles: 0 on BundleBootstrapConfig is preserved (not overwritten with 64)!
	zeroBundlesBoot := bootCfg
	zeroBundlesBoot.MaxBundles = 0
	zeroExec := noCfgExec
	zeroExec.Bootstrap = zeroBundlesBoot
	if _, err := remote.ExecuteBundleBootstrap(ctx, zeroExec); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("MaxBundles=0 = %v, want ErrCarrierFailure", err)
	}

	// DefaultFetchOptions().Transfer.BundleSchemePolicy enables https:// bundle bootstrap out of the box!
	defBundleObjs := newTestMemObjectStore(object.SHA1)
	defBundleRefs := newTestMemRefStore()
	defPeer := makeServerPeer(c2)
	defer defPeer.Close()
	defFetchOpts := remote.DefaultFetchOptions()
	defFetchOpts.Format = object.SHA1
	defFetchOpts.Remote = remDef
	defFetchOpts.Peer = defPeer
	defFetchOpts.Objects = defBundleObjs
	defFetchOpts.Persister = defBundleObjs
	defFetchOpts.Publisher = defBundleObjs
	defFetchOpts.LocalReferences = defBundleRefs
	defFetchOpts.Updater = defBundleRefs
	defFetchOpts.GlobCompiler = testWildmatchCompiler()
	defFetchOpts.Committer = committer
	defFetchOpts.Transfer.BundleURI = "https://cdn.example/b0.bundle"
	defFetchOpts.Transfer.BundleOpener = opener
	defFetchOpts.Transfer.BundleURLPolicy = urlpolicy.AllowAll()
	if _, err := remote.ExecuteFetch(ctx, defFetchOpts); err != nil {
		t.Fatalf("ExecuteFetch with DefaultFetchOptions() + Transfer.BundleURI failed: %v", err)
	}

	// EnableObjectCheck on FetchOptions runs arrived-object check on BundleBootstrap packs!
	chkFailBoot := bootCfg
	chkFailExec := remote.DefaultBundleBootstrapExecutionOptions()
	chkFailExec.Format = object.SHA1
	chkFailExec.Bootstrap = chkFailBoot
	chkFailExec.Objects = newTestMemObjectStore(object.SHA1)
	chkFailExec.Persister = chkFailExec.Objects.(object.Persister)
	chkFailExec.EnableObjectCheck = true
	chkFailExec.ObjectCheck = transport.ArrivedObjectCheckOptions{
		LargeBlobThreshold: opt.Of[int64](-1),
	}
	if _, err := remote.ExecuteBundleBootstrap(ctx, chkFailExec); !errors.Is(err, transport.ErrInvalidClientRequest) {
		t.Fatalf("ExecuteBundleBootstrap invalid ObjectCheck = %v, want ErrInvalidClientRequest", err)
	}

	// ExecuteFetchMultiple preflight rejects invalid Format BEFORE checking cancelled ctx!
	cancelledCtx, cancelNow := context.WithCancel(ctx)
	cancelNow()
	badMultiOpts := remote.DefaultFetchMultipleOptions()
	badMultiOpts.Format = object.Format(99)
	if _, err := remote.ExecuteFetchMultiple(cancelledCtx, badMultiOpts); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
		t.Fatalf("ExecuteFetchMultiple(cancelled + invalid Format) = %v, want ErrInvalidRemotePlan", err)
	}

	var nilEd remote.BundleConfigEditorFunc
	if err := nilEd.ApplyBundleConfigUpdate(ctx, remote.BundleConfigUpdate{}); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
		t.Fatalf("nil BundleConfigEditorFunc err = %v, want ErrInvalidRemotePlan", err)
	}
	if remote.BundleStepApplied.String() != "applied" || !remote.BundleStepApplied.Valid() || remote.BundleFetchStepState(99).Valid() {
		t.Fatalf("unexpected BundleFetchStepState behavior")
	}
}

func TestSavedCreationTokenWithoutHasFlagAndFetchMultipleTagOverride(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-transport-client-bundle-fetch",
		"REQ-remote-tag-selection",
	)

	ctx := context.Background()
	upstream := newTestRepo(object.SHA1)
	b := upstream.objs.putBlob(ctx, "payload\n")
	tr := upstream.objs.putTreeEntries(ctx, treeEntrySpec{mode: object.ModeRegular, name: "p.txt", id: b})
	c := upstream.objs.putCommit(ctx, tr, nil, 1700010000, "c1\n")
	tagID := upstream.objs.putAnnotatedTag(ctx, c, object.KindCommit, "v1")
	upstream.refs.putDirect("refs/heads/main", c)
	upstream.refs.putDirect("refs/tags/v1", tagID)
	upstream.refs.putSymbolic("HEAD", "refs/heads/main")

	bundleBytes := buildTestBundleBytes(t, ctx, upstream.objs, []bundle.Head{{ID: c, Name: "refs/heads/main"}}, nil)
	listINI := "[bundle]\n\tversion = 1\n\tmode = all\n\theuristic = creationToken\n[bundle \"old\"]\n\turi = https://bundles.example.test/old.bundle\n\tcreationToken = 50\n"
	var bundleDownloads atomic.Int32
	opener := transport.BundleURIOpenerFunc(func(_ context.Context, uri string, _ urlpolicy.Origin) (io.ReadCloser, error) {
		if uri == "https://bundles.example.test/list" {
			return io.NopCloser(bytes.NewReader([]byte(listINI))), nil
		}
		bundleDownloads.Add(1)
		return io.NopCloser(bytes.NewReader(bundleBytes)), nil
	})

	// 1. BundleBootstrapConfig.SavedCreationToken = opt.Of[uint64](100) skips older bundles!
	bootExec := remote.DefaultBundleBootstrapExecutionOptions()
	bootExec.Format = object.SHA1
	bootExec.Bootstrap.URI = "https://bundles.example.test/list"
	bootExec.Bootstrap.Opener = opener
	bootExec.Bootstrap.SavedCreationToken = opt.Of[uint64](100)
	bootExec.Bootstrap.URLPolicy = urlpolicy.PolicyFunc(func(context.Context, urlpolicy.URLCheckRequest) error { return nil })
	bootExec.Bootstrap.SchemePolicy = transport.AllowAllSchemes()
	bootExec.Objects = newTestMemObjectStore(object.SHA1)
	bootExec.Persister = bootExec.Objects.(object.Persister)
	if _, err := remote.ExecuteBundleBootstrap(ctx, bootExec); err != nil {
		t.Fatalf("ExecuteBundleBootstrap(SavedCreationToken=100): %v", err)
	}
	if got := bundleDownloads.Load(); got != 0 {
		t.Fatalf("expected SavedCreationToken=100 to skip token=50 bundle, downloaded=%d", got)
	}

	// 2. FetchTransferOptions.SavedBundleCreationToken = opt.Of[uint64](100) skips older bundles,
	//    and FetchMultipleOptions.TagMode=TagOverrideAuto overrides Remote.TagMode=TagsNone!
	rawURL, dialOpts := newInMemUploadAndReceivePeer(t, upstream, transport.ProtocolV2)
	rem := remote.Default()
	rem.Name = "origin"
	rem.FetchURLs = []string{rawURL}
	rem.FetchSpecs = []refspec.Spec{mustParseSpec(t, "+refs/heads/*:refs/remotes/origin/*", refspec.ModeFetch, object.SHA1)}
	rem.TagMode = settings.TagsNone

	loc := newTestRepo(object.SHA1)
	mOpts := remote.DefaultFetchMultipleOptions()
	mOpts.Format = object.SHA1
	mOpts.Remotes = []remote.Remote{rem}
	mOpts.Dial = dialOpts
	mOpts.TagMode = remote.TagOverrideAuto
	mOpts.Transfer.EnableBundleURI = true
	mOpts.Transfer.BundleURI = "https://bundles.example.test/list"
	mOpts.Transfer.BundleOpener = opener
	mOpts.Transfer.SavedBundleCreationToken = opt.Of[uint64](100)
	mOpts.Transfer.BundleURLPolicy = bootExec.Bootstrap.URLPolicy
	mOpts.Transfer.BundleSchemePolicy = transport.AllowAllSchemes()
	mOpts.Objects = loc.objs
	mOpts.Persister = loc.objs
	mOpts.LocalReferences = loc.refs
	mOpts.Updater = loc.refs
	if _, err := remote.ExecuteFetchMultiple(ctx, mOpts); err != nil {
		t.Fatalf("ExecuteFetchMultiple(TagOverrideAuto + SavedBundleCreationToken): %v", err)
	}
	if got := bundleDownloads.Load(); got != 0 {
		t.Fatalf("expected FetchTransferOptions.SavedBundleCreationToken=100 to skip token=50 bundle, downloaded=%d", got)
	}
	if _, err := loc.refs.Lookup(ctx, reference.MustNewName("refs/tags/v1")); err != nil {
		t.Fatalf("expected FetchMultipleOptions.TagMode=TagOverrideAuto to fetch refs/tags/v1: %v", err)
	}

	badMultiTag := mOpts
	badMultiTag.TagMode = remote.TagOverrideMode(99)
	if _, err := remote.ExecuteFetchMultiple(ctx, badMultiTag); !errors.Is(err, refspec.ErrInvalidRemotePlan) {
		t.Fatalf("ExecuteFetchMultiple(invalid TagOverrideMode) = %v, want ErrInvalidRemotePlan", err)
	}
}
