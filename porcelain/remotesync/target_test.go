package remotesync_test

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	cfgremote "github.com/greatliontech/git-go/config/remote"
	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/porcelain/remote"
	"github.com/greatliontech/git-go/porcelain/remotesync"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/stores/index/mem"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/worktree"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestTargetConstructorsAdaptersAndCapabilitySatisfaction(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-inputs",
		"REQ-porcelain-events",
	)

	// Compile-time proof that *cfgremote.RepositoryConfigStore satisfies ConfigStore implicitly.
	var _ remotesync.ConfigStore = (*cfgremote.RepositoryConfigStore)(nil)

	ctx := context.Background()
	if _, err := remotesync.ForRepository(nil); !errors.Is(err, remotesync.ErrInvalidOptions) {
		t.Fatalf("ForRepository(nil) = %v, want ErrInvalidOptions", err)
	}
	if _, err := remotesync.ForWorktree(nil); !errors.Is(err, remotesync.ErrInvalidOptions) {
		t.Fatalf("ForWorktree(nil) = %v, want ErrInvalidOptions", err)
	}
	if _, err := remotesync.ForStores(nil, nil, object.SHA1); !errors.Is(err, remotesync.ErrInvalidOptions) {
		t.Fatalf("ForStores(nil, nil, SHA1) = %v, want ErrInvalidOptions", err)
	}
	if _, err := remotesync.ForConfig(nil, object.SHA1); !errors.Is(err, remotesync.ErrInvalidOptions) {
		t.Fatalf("ForConfig(nil, SHA1) = %v, want ErrInvalidOptions", err)
	}
	if _, err := remotesync.ForConfig(newMemSyncConfigStore(), object.FormatUnset); !errors.Is(err, remotesync.ErrInvalidOptions) {
		t.Fatalf("ForConfig(cfg, FormatUnset) = %v, want ErrInvalidOptions", err)
	}

	objs1, storeErr := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("objmem.New: %v", storeErr)
	}
	refs256, storeErr2 := refmem.New(object.SHA256, refmem.DefaultOptions())
	if storeErr2 != nil {
		t.Fatalf("refmem.New: %v", storeErr2)
	}
	if _, err := remotesync.ForStores(objs1, refs256, object.FormatUnset); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("ForStores(format mismatch) = %v, want ErrFormatMismatch", err)
	}
	refs1Probe, err := refmem.New(object.SHA1, refmem.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := remotesync.ForStores(objs1, refs1Probe, object.SHA256); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("ForStores(explicit format mismatch) = %v, want ErrFormatMismatch", err)
	}

	refs1, storeErr3 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr3 != nil {
		t.Fatalf("refmem.New: %v", storeErr3)
	}
	stTarget, err := remotesync.ForStores(objs1, refs1, object.FormatUnset)
	if err != nil || !stTarget.Valid() || stTarget.Format() != object.SHA1 {
		t.Fatalf("unexpected ForStores(inferred format) target: %+v (%v)", stTarget, err)
	}
	cfgTarget, err := remotesync.ForConfig(newMemSyncConfigStore(), object.SHA1)
	if err != nil || !cfgTarget.Valid() || cfgTarget.Format() != object.SHA1 || cfgTarget.Objects() != nil || cfgTarget.References() != nil || cfgTarget.Config() == nil {
		t.Fatalf("unexpected ForConfig target: %+v (%v)", cfgTarget, err)
	}
	repo, err := repository.New(objs1, refs1, repository.Options{})
	if err != nil {
		t.Fatal(err)
	}
	rt, err := remotesync.ForRepository(repo)
	if err != nil || !rt.Valid() || rt.Format() != object.SHA1 || rt.Repository() != repo || rt.Worktree() != nil {
		t.Fatalf("unexpected ForRepository target: %+v (%v)", rt, err)
	}

	ws, err := worktree.NewTreeWorkspace(object.SHA1, nil, objs1)
	if err != nil {
		t.Fatal(err)
	}
	wtIdx, err := idxmem.New(object.SHA1, idxmem.Options{})
	if err != nil {
		t.Fatal(err)
	}
	wt, err := worktree.Open(objs1, refs1, ws, wtIdx)
	if err != nil {
		t.Fatal(err)
	}
	wtTarget, err := remotesync.ForWorktree(wt)
	if err != nil || !wtTarget.Valid() || wtTarget.Worktree() != wt {
		t.Fatalf("unexpected ForWorktree target: %+v (%v)", wtTarget, err)
	}
	wtTarget = wtTarget.WithRepository(repo)
	if wtTarget.Repository() != repo {
		t.Fatalf("expected WithRepository to attach repo")
	}
	if wtTarget.HeadRef().String() != "HEAD" {
		t.Fatalf("default wtTarget.HeadRef() = %q, want HEAD", wtTarget.HeadRef())
	}
	customHead := reference.MustNewName("worktrees/linked/HEAD")
	wtTarget = wtTarget.WithHeadRef(customHead)
	if wtTarget.HeadRef() != customHead {
		t.Fatalf("WithHeadRef HeadRef() = %q, want %q", wtTarget.HeadRef(), customHead)
	}

	// Typed-nil Func adapters must be safe no-ops without reflect.
	var nilFH remotesync.FetchHeadSinkFunc
	if err := nilFH.WriteFetchHead(ctx, nil, false, time.Second); err != nil {
		t.Fatalf("nil FetchHeadSinkFunc error: %v", err)
	}
	var nilHook remotesync.PrePushHookFunc
	if ok, _, err := nilHook.RunPrePush(ctx, remotesync.PrePushInput{}); err != nil || !ok {
		t.Fatalf("nil PrePushHookFunc = (%v, %v), want (true, nil)", ok, err)
	}
	var nilEvents remotesync.EventSinkFunc
	nilEvents.OnEvent(ctx, remotesync.Event{Kind: remotesync.EventNotice, Message: "ok"})

	nullID, _ := object.SHA1.NullID()
	ppIn := remotesync.PrePushInput{
		RemoteName: "origin",
		RemoteURL:  "https://example.com/repo.git",
		Format:     object.SHA1,
		Updates: []remotesync.PrePushLine{
			{
				LocalRef:  "refs/heads/main",
				LocalID:   nullID,
				RemoteRef: reference.MustNewName("refs/heads/main"),
				RemoteID:  nullID,
			},
		},
	}
	if !strings.HasPrefix(string(ppIn.StdinBytes()), "refs/heads/main 0000000000000000000000000000000000000000 refs/heads/main ") {
		t.Fatalf("unexpected PrePushInput.StdinBytes(): %q", string(ppIn.StdinBytes()))
	}

	// Nil context MUST panic on all *Func adapters even when typed-nil!
	assertPanics := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Fatalf("expected nil-ctx panic in %s", name)
			}
		}()
		fn()
	}
	var nilCtx context.Context
	assertPanics("FetchHeadSinkFunc", func() { _ = nilFH.WriteFetchHead(nilCtx, nil, false, 0) })
	assertPanics("PrePushHookFunc", func() { _, _, _ = nilHook.RunPrePush(nilCtx, remotesync.PrePushInput{}) })
	assertPanics("EventSinkFunc", func() { nilEvents.OnEvent(nilCtx, remotesync.Event{}) })
	var nilSubF remotesync.SubmoduleFetcherFunc
	assertPanics("SubmoduleFetcherFunc", func() { _, _ = nilSubF.FetchSubmodules(nilCtx, remotesync.SubmoduleFetchInput{}) })
	var nilSubU remotesync.SubmodulePullUpdaterFunc
	assertPanics("SubmodulePullUpdaterFunc", func() { _, _ = nilSubU.UpdateSubmodulesAfterPull(nilCtx, false) })
	var nilSubP remotesync.SubmodulePusherFunc
	assertPanics("SubmodulePusherFunc", func() { _, _ = nilSubP.PushSubmodules(nilCtx, remotesync.SubmodulePushInput{}) })
	_ = transport.EventNotice
}

type memSyncRemoteEntry struct {
	urls       []string
	pushURLs   []string
	fetchSpecs []refspec.Spec
	pushMirror bool
	tagMode    settings.TagFollowMode
	hasTagMode bool
}

type memSyncConfigStore struct {
	remotes         map[string]memSyncRemoteEntry
	groups          map[string][]string
	brRemote        map[string]string
	brMerge         map[string]reference.Name
	brRebase        map[string]settings.PullRebaseMode
	autoSetupRemote bool
	failNext        error
	failSetUpstream error
}

func newMemSyncConfigStore() *memSyncConfigStore {
	return &memSyncConfigStore{
		remotes:  make(map[string]memSyncRemoteEntry),
		groups:   make(map[string][]string),
		brRemote: make(map[string]string),
		brMerge:  make(map[string]reference.Name),
	}
}

func (m *memSyncConfigStore) check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.failNext != nil {
		err := m.failNext
		m.failNext = nil
		return err
	}
	return nil
}

func (m *memSyncConfigStore) ListRemotes(ctx context.Context, _ object.Format) ([]settings.RemoteSummary, error) {
	if err := m.check(ctx); err != nil {
		return nil, err
	}
	names := slices.Collect(maps.Keys(m.remotes))
	slices.Sort(names)
	out := make([]settings.RemoteSummary, 0, len(names))
	for _, n := range names {
		ent := m.remotes[n]
		pURLs := ent.pushURLs
		if len(pURLs) == 0 {
			pURLs = ent.urls
		}
		out = append(out, settings.RemoteSummary{
			Name:      n,
			FetchURLs: slices.Clone(ent.urls),
			PushURLs:  slices.Clone(pURLs),
		})
	}
	return out, nil
}

func (m *memSyncConfigStore) HasConfiguredRemote(ctx context.Context, name string, _ object.Format) (bool, bool, error) {
	if err := m.check(ctx); err != nil {
		return false, false, err
	}
	_, ok := m.remotes[name]
	return ok, false, nil
}

func (m *memSyncConfigStore) LookupRemoteGroup(ctx context.Context, group string) ([]string, bool, error) {
	if err := m.check(ctx); err != nil {
		return nil, false, err
	}
	g, ok := m.groups[group]
	return slices.Clone(g), ok, nil
}

func (m *memSyncConfigStore) SelectDefaultRemote(ctx context.Context, currentBranch string, _ bool) (string, error) {
	if err := m.check(ctx); err != nil {
		return "", err
	}
	if r, ok := m.brRemote[currentBranch]; ok && r != "" {
		return r, nil
	}
	return "origin", nil
}

func (m *memSyncConfigStore) ResolveOperand(ctx context.Context, operand string, format object.Format) (settings.ResolvedRemoteOperand, error) {
	if err := m.check(ctx); err != nil {
		return settings.ResolvedRemoteOperand{}, err
	}
	_ = cmp.Or(format, object.SHA1)
	ent, ok := m.remotes[operand]
	if !ok {
		return settings.ResolvedRemoteOperand{
			Name:               operand,
			SourceKind:         settings.OperandDirectURL,
			RawFetchURLs:       []string{operand},
			EffectiveFetchURLs: []string{operand},
			EffectivePushURLs:  []string{operand},
		}, nil
	}
	effPush := ent.pushURLs
	if len(effPush) == 0 {
		effPush = ent.urls
	}
	return settings.ResolvedRemoteOperand{
		Name:               operand,
		SourceKind:         settings.OperandConfiguredRemote,
		RawFetchURLs:       slices.Clone(ent.urls),
		EffectiveFetchURLs: slices.Clone(ent.urls),
		EffectivePushURLs:  slices.Clone(effPush),
		FetchSpecs:         slices.Clone(ent.fetchSpecs),
		TagMode:            ent.tagMode,
		HasTagMode:         ent.hasTagMode,
		Mirror:             ent.pushMirror,
	}, nil
}

func (m *memSyncConfigStore) ResolveFetchConfig(ctx context.Context, _ object.Format, _ transport.EventSink) (settings.FetchConfigSnapshot, error) {
	return settings.FetchConfigSnapshot{
		PromisorAccept: transport.DefaultPromisorAcceptOptions(),
	}, m.check(ctx)
}

func (m *memSyncConfigStore) ResolveFetchTransferConfig(ctx context.Context, _ object.Format, _ transport.EventSink) (settings.FetchTransferConfigSnapshot, error) {
	return settings.FetchTransferConfigSnapshot{}, m.check(ctx)
}

func (m *memSyncConfigStore) ResolvePullConfig(ctx context.Context, _ string) (settings.PullConfigSnapshot, error) {
	return settings.PullConfigSnapshot{}, m.check(ctx)
}

func (m *memSyncConfigStore) ResolvePushConfig(ctx context.Context, _ string, _ object.Format) (settings.PushConfigSnapshot, error) {
	return settings.PushConfigSnapshot{
		PushDefault:     settings.PushDefaultSimple,
		UseBitmaps:      true,
		AutoSetupRemote: m.autoSetupRemote,
	}, m.check(ctx)
}

func (m *memSyncConfigStore) ResolveBranchTracking(ctx context.Context) (settings.BranchTrackingMapSnapshot, error) {
	if err := m.check(ctx); err != nil {
		return settings.BranchTrackingMapSnapshot{}, err
	}
	merges := make(map[string][]reference.Name, len(m.brMerge))
	for b, mr := range m.brMerge {
		merges[b] = []reference.Name{mr}
	}
	return settings.BranchTrackingMapSnapshot{
		BranchRemote: maps.Clone(m.brRemote),
		BranchMerge:  merges,
		BranchRebase: maps.Clone(m.brRebase),
	}, nil
}

func (m *memSyncConfigStore) ReadRawRemoteURLs(ctx context.Context, remoteName string, pushMode bool) ([]string, error) {
	if err := m.check(ctx); err != nil {
		return nil, err
	}
	ent := m.remotes[remoteName]
	if pushMode {
		return slices.Clone(ent.pushURLs), nil
	}
	return slices.Clone(ent.urls), nil
}

func (m *memSyncConfigStore) WriteRawRemoteURLs(ctx context.Context, req settings.WriteRemoteURLsRequest) error {
	if err := m.check(ctx); err != nil {
		return err
	}
	ent := m.remotes[req.RemoteName]
	if req.PushMode {
		if req.ReplaceAll {
			ent.pushURLs = slices.Clone(req.URLs)
		} else {
			ent.pushURLs = append(ent.pushURLs, req.URLs...)
		}
	} else {
		if req.ReplaceAll {
			ent.urls = slices.Clone(req.URLs)
		} else {
			ent.urls = append(ent.urls, req.URLs...)
		}
	}
	m.remotes[req.RemoteName] = ent
	return nil
}

func (m *memSyncConfigStore) AddRemoteConfig(ctx context.Context, req settings.AddRemoteConfigRequest) error {
	if err := m.check(ctx); err != nil {
		return err
	}
	tagMode, hasTagMode := req.TagMode.Get()
	m.remotes[req.Name] = memSyncRemoteEntry{
		urls:       []string{req.URL},
		fetchSpecs: slices.Clone(req.FetchSpecs),
		pushMirror: req.PushMirror,
		tagMode:    tagMode,
		hasTagMode: hasTagMode,
	}
	return nil
}

func (m *memSyncConfigStore) RenameRemoteConfig(ctx context.Context, req settings.RenameRemoteConfigRequest) error {
	if err := m.check(ctx); err != nil {
		return err
	}
	ent := m.remotes[req.OldName]
	delete(m.remotes, req.OldName)
	if req.ReplaceFetch {
		ent.fetchSpecs = slices.Clone(req.RewrittenFetchSpecs)
	}
	m.remotes[req.NewName] = ent
	for _, br := range req.UpdatedBranchRemotes {
		m.brRemote[br] = req.NewName
	}
	return nil
}

func (m *memSyncConfigStore) RemoveRemoteConfig(ctx context.Context, req settings.RemoveRemoteConfigRequest) error {
	if err := m.check(ctx); err != nil {
		return err
	}
	delete(m.remotes, req.Name)
	for _, br := range req.ClearBranchRemotes {
		delete(m.brRemote, br)
		delete(m.brMerge, br)
	}
	return nil
}

func (m *memSyncConfigStore) DowngradeFollowRemoteHEAD(ctx context.Context, _ string, _ time.Duration) (bool, error) {
	return false, m.check(ctx)
}

func (m *memSyncConfigStore) SetRemoteBranchesConfig(ctx context.Context, req settings.SetRemoteBranchesRequest) error {
	if err := m.check(ctx); err != nil {
		return err
	}
	ent := m.remotes[req.RemoteName]
	if req.AppendMode {
		ent.fetchSpecs = append(ent.fetchSpecs, req.Specs...)
	} else {
		ent.fetchSpecs = slices.Clone(req.Specs)
	}
	m.remotes[req.RemoteName] = ent
	return nil
}

func (m *memSyncConfigStore) SetBranchUpstreamConfig(ctx context.Context, req settings.SetBranchUpstreamRequest) error {
	if err := m.check(ctx); err != nil {
		return err
	}
	if m.failSetUpstream != nil {
		err := m.failSetUpstream
		m.failSetUpstream = nil
		return err
	}
	m.brRemote[req.Branch] = req.RemoteName
	m.brMerge[req.Branch] = req.MergeRef
	return nil
}

func (m *memSyncConfigStore) ApplyPromisorAndBundleEdits(ctx context.Context, _ settings.PromisorAndBundleEditRequest) ([]string, error) {
	return nil, m.check(ctx)
}

func TestCustomInMemoryConfigStoreAndDirectRemoteSubstitution(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-config",
	)

	ctx := context.Background()
	upstream := newMemRepoFixture(t)
	c1 := upstream.writeCommit(t, ctx, map[string]string{"x.txt": "1\n"}, nil, "init\n")
	upstream.setRef(t, ctx, "refs/heads/main", c1.ID())
	upstream.setSymRef(t, ctx, "HEAD", "refs/heads/main")

	local := newMemRepoFixture(t)
	local.setSymRef(t, ctx, "HEAD", "refs/heads/main")
	tgt := local.repoTarget(t)

	// 1. Direct `Config == nil` `Fetch` and `Push` using pure typed `remote.Remote` values (`REQ-architecture-direct`).
	directRem := remote.Default()
	directRem.Name = "mem-origin"
	directRem.FetchURLs = []string{"inmem://upstream"}
	directRem.FetchSpecs = []refspec.Spec{mustSpec(t, "+refs/heads/*:refs/remotes/mem-origin/*", refspec.ModeFetch)}

	dfOpts := remotesync.DefaultFetchOptions()
	dfOpts.Target = remotesync.FetchRemote(directRem)
	dfOpts.Peer = upstream.localPeer(t)
	if _, err := remotesync.Fetch(ctx, tgt, dfOpts); err != nil {
		t.Fatalf("Fetch(Config==nil, direct Remote): %v", err)
	}
	if got, lErr := local.refs.Lookup(ctx, reference.MustNewName("refs/remotes/mem-origin/main")); lErr != nil || got.TargetID() != c1.ID() {
		t.Fatalf("direct Remote tracking ref = (%v, %v), want %s", got, lErr, c1.ID())
	}

	// 2. Non-.gitconfig custom `memSyncConfigStore` substitution, including error & cancellation propagation (`REQ-architecture-substitution-evidence`).
	memCfg := newMemSyncConfigStore()
	ao := remotesync.DefaultAddOptions()
	ao.Config = memCfg
	ao.Name = "origin"
	ao.URL = "inmem://upstream"
	ao.ImmediateFetch = true
	ao.Peer = upstream.localPeer(t)
	if _, err := remotesync.Add(ctx, tgt, ao); err != nil {
		t.Fatalf("Add(memSyncConfigStore): %v", err)
	}

	sentinel := errors.New("custom-db-unavailable")
	memCfg.failNext = sentinel
	if _, err := remotesync.List(ctx, tgt, remotesync.ListOptions{Config: memCfg}); !errors.Is(err, sentinel) {
		t.Fatalf("List(custom error propagation) = %v, want %v", err, sentinel)
	}

	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := remotesync.List(cCtx, tgt, remotesync.ListOptions{Config: memCfg}); !errors.Is(err, context.Canceled) {
		t.Fatalf("List(cancelled) = %v, want context.Canceled", err)
	}

	// 3. Read-only ConfigReader (`struct{ remotesync.ConfigReader }`) works for read-only Update/Fetch (including `Remotes` + `Config`)
	// and fails deterministically with `*object.CapabilityUnavailableError` when config mutations (`SetUpstream` / `AutoSetupRemote`) are requested!
	type roConfigWrapper struct {
		remotesync.ConfigReader
	}
	roCfg := roConfigWrapper{ConfigReader: memCfg}
	updWithRem := remotesync.DefaultUpdateOptions()
	updWithRem.Config = roCfg
	updWithRem.Remotes = []remote.Remote{directRem}
	updWithRem.Targets = []string{"mem-origin"}
	updWithRem.PeersByRemote = map[string]transport.Peer{"mem-origin": upstream.localPeer(t)}
	if _, err := remotesync.Update(ctx, tgt, updWithRem); err != nil {
		t.Fatalf("Update(read-only ConfigReader + Remotes): %v", err)
	}

	pushAuto := remotesync.DefaultPushOptions()
	pushAuto.Config = roCfg
	pushAuto.AutoSetupRemote = remotesync.PolicyEnabled
	if _, err := remotesync.Push(ctx, tgt, pushAuto); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Push(read-only ConfigReader + AutoSetupRemote) = %v, want ErrCapabilityUnavailable", err)
	}

	wtTgt := local.worktreeTarget(t)
	pullUp := remotesync.DefaultPullOptions()
	pullUp.Config = roCfg
	pullUp.SetUpstream = true
	if _, err := remotesync.Pull(ctx, wtTgt, pullUp); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Pull(read-only ConfigReader + SetUpstream) = %v, want ErrCapabilityUnavailable", err)
	}
}

type onlyObjReader struct {
	inner object.Reader
}

func (r onlyObjReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return r.inner.Object(ctx, id)
}

type appendOnlyObjStore struct {
	reader    object.Reader
	persister object.Persister
}

func (s appendOnlyObjStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return s.reader.Object(ctx, id)
}

func (s appendOnlyObjStore) Persist(ctx context.Context, objs ...object.Object) error {
	return s.persister.Persist(ctx, objs...)
}

type onlyRefSource struct {
	reader  reference.Reader
	scanner reference.Scanner
}

func (s onlyRefSource) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return s.reader.Lookup(ctx, name)
}

func (s onlyRefSource) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return s.scanner.Each(ctx, prefix, fn)
}

func TestNarrowForConfigReadOnlyAndAppendOnlyTargets(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-inputs",
		"REQ-porcelain-readonly",
		"REQ-porcelain-config",
		"REQ-architecture-substitution",
	)

	ctx := context.Background()

	// 1. ForConfig works for List, GetURL, SetBranches, and SetURL with zero object/reference stores.
	memCfg := newMemSyncConfigStore()
	if err := memCfg.AddRemoteConfig(ctx, settings.AddRemoteConfigRequest{
		Name:       "origin",
		URL:        "https://example.com/a.git",
		FetchSpecs: []refspec.Spec{mustSpec(t, "+refs/heads/*:refs/remotes/origin/*", refspec.ModeFetch)},
	}); err != nil {
		t.Fatal(err)
	}
	cfgTgt, err := remotesync.ForConfig(memCfg, object.SHA1)
	if err != nil {
		t.Fatalf("ForConfig: %v", err)
	}

	listed, err := remotesync.List(ctx, cfgTgt, remotesync.DefaultListOptions())
	if err != nil || len(listed) != 1 || listed[0].Name != "origin" {
		t.Fatalf("List(ForConfig) = (%+v, %v)", listed, err)
	}
	urls, err := remotesync.GetURL(ctx, cfgTgt, remotesync.GetURLOptions{Name: "origin"})
	if err != nil || !slices.Equal(urls, []string{"https://example.com/a.git"}) {
		t.Fatalf("GetURL(ForConfig) = (%v, %v)", urls, err)
	}
	if _, err := remotesync.SetBranches(ctx, cfgTgt, remotesync.SetBranchesOptions{
		Name:     "origin",
		Branches: []string{"main", "dev"},
	}); err != nil {
		t.Fatalf("SetBranches(ForConfig): %v", err)
	}
	if err := remotesync.SetURL(ctx, cfgTgt, remotesync.SetURLOptions{
		Name: "origin",
		Mode: remotesync.SetURLAdd,
		URL:  "https://example.com/b.git",
	}); err != nil {
		t.Fatalf("SetURL(ForConfig): %v", err)
	}
	// Read-only ConfigReader bound via ForConfig rejects SetURL with ErrCapabilityUnavailable.
	roCfgTgt, err := remotesync.ForConfig(struct{ remotesync.ConfigReader }{ConfigReader: memCfg}, object.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	if err := remotesync.SetURL(ctx, roCfgTgt, remotesync.SetURLOptions{
		Name: "origin",
		Mode: remotesync.SetURLAdd,
		URL:  "https://example.com/c.git",
	}); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("SetURL(read-only ForConfig) = %v, want ErrCapabilityUnavailable", err)
	}

	// 2. Read-only ForStores (`onlyObjReader` + `onlyRefSource`) supports Show, Prune(DryRun), Fetch(DryRun), and Push (plus configless Push ProposedTracking)!
	upstream := newMemRepoFixture(t)
	c1 := upstream.writeCommit(t, ctx, map[string]string{"a.txt": "1\n"}, nil, "c1\n")
	upstream.setRef(t, ctx, "refs/heads/main", c1.ID())
	upstream.setSymRef(t, ctx, "HEAD", "refs/heads/main")

	local := newMemRepoFixture(t)
	cLoc := local.writeCommit(t, ctx, map[string]string{"a.txt": "local\n"}, nil, "local\n")
	local.setRef(t, ctx, "refs/heads/main", cLoc.ID())
	local.setRef(t, ctx, "refs/remotes/origin/stale", cLoc.ID())
	local.setSymRef(t, ctx, "HEAD", "refs/heads/main")

	roStoresTgt, err := remotesync.ForStores(
		onlyObjReader{inner: local.objs},
		onlyRefSource{reader: local.refs, scanner: local.refs},
		object.SHA1,
	)
	if err != nil {
		t.Fatalf("ForStores(read-only): %v", err)
	}
	roStoresTgt = roStoresTgt.WithConfig(memCfg)

	if _, err := remotesync.SetBranches(ctx, cfgTgt, remotesync.SetBranchesOptions{
		Name:     "origin",
		Branches: []string{"*"},
	}); err != nil {
		t.Fatal(err)
	}
	if rep, err := remotesync.Show(ctx, roStoresTgt, remotesync.ShowOptions{Peer: upstream.localPeer(t)}); err != nil || len(rep) != 1 {
		t.Fatalf("Show(read-only ForStores) = (%+v, %v)", rep, err)
	}
	if pr, err := remotesync.Prune(ctx, roStoresTgt, remotesync.PruneOptions{
		Name:   "origin",
		DryRun: true,
		Peer:   upstream.localPeer(t),
	}); err != nil || len(pr.Pruned) != 1 {
		t.Fatalf("Prune(DryRun, read-only ForStores) = (%+v, %v)", pr, err)
	}
	// Non-dry-run Prune on read-only refs fails with reference.ErrCapabilityUnavailable.
	if _, err := remotesync.Prune(ctx, roStoresTgt, remotesync.PruneOptions{
		Name: "origin",
		Peer: upstream.localPeer(t),
	}); !errors.Is(err, reference.ErrCapabilityUnavailable) {
		t.Fatalf("Prune(live, read-only refs) = %v, want reference.ErrCapabilityUnavailable", err)
	}

	dryFetch := remotesync.DefaultFetchOptions()
	dryFetch.Target = remotesync.FetchOperand("origin")
	dryFetch.DryRun = true
	dryFetch.Peer = upstream.localPeer(t)
	if _, err := remotesync.Fetch(ctx, roStoresTgt, dryFetch); err != nil {
		t.Fatalf("Fetch(DryRun, read-only ForStores): %v", err)
	}
	// Non-dry-run Fetch on read-only objects fails with object.ErrCapabilityUnavailable.
	liveFetchOnRO := dryFetch
	liveFetchOnRO.DryRun = false
	if _, err := remotesync.Fetch(ctx, roStoresTgt, liveFetchOnRO); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("Fetch(live, read-only objs) = %v, want object.ErrCapabilityUnavailable", err)
	}

	// Configless Push on read-only local stores succeeds and populates ProposedTracking{Applied: false}!
	pushDest := newMemRepoFixture(t)
	roConfiglessTgt, err := remotesync.ForStores(
		onlyObjReader{inner: local.objs},
		onlyRefSource{reader: local.refs, scanner: local.refs},
		object.SHA1,
	)
	if err != nil {
		t.Fatal(err)
	}
	roPush := remotesync.DefaultPushOptions()
	roPush.Target = remotesync.PushOperand("inmem://push-dest")
	roPush.Peer = pushDest.localPeer(t)
	roPush.ExplicitSpecs = []refspec.Spec{mustSpec(t, "refs/heads/main:refs/heads/main", refspec.ModePush)}
	roPush.SetUpstream = true
	pushRes, err := remotesync.Push(ctx, roConfiglessTgt, roPush)
	if err != nil {
		t.Fatalf("Push(read-only stores + Config==nil + SetUpstream): %v", err)
	}
	if len(pushRes.ProposedTracking) != 1 || pushRes.ProposedTracking[0].Applied || pushRes.ProposedTracking[0].Branch != "main" {
		t.Fatalf("expected ProposedTracking(Applied=false) on configless Push, got %+v", pushRes.ProposedTracking)
	}

	// 3. Append-only ForStores (`object.Reader` + `object.Persister`, zero `object.Store`/Deleter/Scanner) runs live Fetch cleanly!
	appendObjs, storeErr4 := objmem.New(object.SHA1, objmem.DefaultOptions())
	if storeErr4 != nil {
		t.Fatalf("objmem.New: %v", storeErr4)
	}
	appendRefs, storeErr5 := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr5 != nil {
		t.Fatalf("refmem.New: %v", storeErr5)
	}
	appendTgt, err := remotesync.ForStores(
		appendOnlyObjStore{reader: appendObjs, persister: appendObjs},
		appendRefs,
		object.SHA1,
	)
	if err != nil {
		t.Fatalf("ForStores(append-only): %v", err)
	}
	appendFetch := remotesync.DefaultFetchOptions()
	appendFetch.Config = memCfg
	appendFetch.Target = remotesync.FetchOperand("origin")
	appendFetch.Peer = upstream.localPeer(t)
	if _, err := remotesync.Fetch(ctx, appendTgt, appendFetch); err != nil {
		t.Fatalf("Fetch(append-only object.Reader+Persister): %v", err)
	}
	if got, lErr := appendRefs.Lookup(ctx, reference.MustNewName("refs/remotes/origin/main")); lErr != nil || got.TargetID() != c1.ID() {
		t.Fatalf("append-only Fetch tracking ref = (%v, %v), want %s", got, lErr, c1.ID())
	}

	// 4. Reference-only ForStores (`objs == nil`) supports Rename, SetHead, Show, and Remove without object reader.
	refOnlyTgt, err := remotesync.ForStores(nil, appendRefs, object.SHA1)
	if err != nil {
		t.Fatalf("ForStores(nil, refs, SHA1): %v", err)
	}
	if _, err := remotesync.SetHead(ctx, refOnlyTgt, remotesync.SetHeadOptions{
		Config: memCfg,
		Name:   "origin",
		Mode:   remotesync.SetHeadExplicit,
		Branch: "main",
	}); err != nil {
		t.Fatalf("SetHead(objs==nil): %v", err)
	}
	if _, err := remotesync.Show(ctx, refOnlyTgt, remotesync.ShowOptions{
		Config: memCfg,
		Peer:   upstream.localPeer(t),
	}); err != nil {
		t.Fatalf("Show(objs==nil): %v", err)
	}
	if _, err := remotesync.Rename(ctx, refOnlyTgt, remotesync.RenameOptions{
		Config:  memCfg,
		OldName: "origin",
		NewName: "renamed",
	}); err != nil {
		t.Fatalf("Rename(objs==nil): %v", err)
	}
	if _, err := remotesync.Remove(ctx, refOnlyTgt, remotesync.RemoveOptions{
		Config: memCfg,
		Name:   "renamed",
	}); err != nil {
		t.Fatalf("Remove(objs==nil): %v", err)
	}

	// 5. `ForWorktree(wt).WithHeadRef(...)` normalizes zero to `"HEAD"` and detaches `Worktree()` when headRef differs from `wt.HeadRef()`!
	customFix := newMemRepoFixture(t)
	wtCustomHead := reference.MustNewName("worktrees/wt1/HEAD")
	customWT, err := worktree.OpenWithOptions(customFix.objs, customFix.refs, customFix.ws, customFix.idx, worktree.Options{
		ID:      "wt1",
		HeadRef: wtCustomHead,
	})
	if err != nil {
		t.Fatal(err)
	}
	wtTgt, err := remotesync.ForWorktree(customWT)
	if err != nil {
		t.Fatal(err)
	}
	if wtTgt.Worktree() != customWT || wtTgt.HeadRef() != wtCustomHead {
		t.Fatalf("ForWorktree initial = (wt=%v, head=%q), want (%v, %q)", wtTgt.Worktree(), wtTgt.HeadRef(), customWT, wtCustomHead)
	}
	// Same HeadRef retains Worktree().
	sameTgt := wtTgt.WithHeadRef(wtCustomHead)
	if sameTgt.Worktree() != customWT || sameTgt.HeadRef() != wtCustomHead {
		t.Fatalf("WithHeadRef(same) = (wt=%v, head=%q)", sameTgt.Worktree(), sameTgt.HeadRef())
	}
	// Zero HeadRef normalizes to `"HEAD"` and detaches Worktree() because `"HEAD" != "worktrees/wt1/HEAD"`.
	zeroResetTgt := wtTgt.WithHeadRef(reference.Name{})
	if zeroResetTgt.HeadRef().String() != "HEAD" || zeroResetTgt.Worktree() != nil {
		t.Fatalf("WithHeadRef(zero on custom wt) = (wt=%v, head=%q), want (nil, HEAD)", zeroResetTgt.Worktree(), zeroResetTgt.HeadRef())
	}
	// Different HeadRef detaches Worktree(), and `Pull` rejects the detached target cleanly as ErrInvalidOptions.
	otherTgt := wtTgt.WithHeadRef(reference.MustNewName("worktrees/other/HEAD"))
	if otherTgt.HeadRef().String() != "worktrees/other/HEAD" || otherTgt.Worktree() != nil {
		t.Fatalf("WithHeadRef(other) = (wt=%v, head=%q), want (nil, worktrees/other/HEAD)", otherTgt.Worktree(), otherTgt.HeadRef())
	}
	if _, err := remotesync.Pull(ctx, otherTgt, remotesync.DefaultPullOptions()); !errors.Is(err, remotesync.ErrInvalidOptions) {
		t.Fatalf("Pull(detached WithHeadRef target) = %v, want ErrInvalidOptions", err)
	}
}
