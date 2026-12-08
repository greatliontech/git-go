package remote_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/file"
	"github.com/greatliontech/git-go/config/remote"
	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/stores/reference/mem"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestRemoteConfigStanzasURLsRewritesVCSAndCredentialsInURL(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-remote-config",
		"REQ-remote-urls",
		"REQ-remote-rewrite",
		"REQ-remote-vcs",
		"REQ-remote-credentials-in-url",
	)

	ctx := context.Background()
	view := mustSingleView(t, config.ScopeLocal, `
[url "https://mirror.example.com/"]
	insteadOf = gh:
[url "https://corp-mirror.example.com/team/"]
	insteadOf = gh:team/
[url "ssh://git@push.example.com/"]
	pushInsteadOf = gh:
[remote "origin"]
	url = https://stale.example.com/ignored.git
	url = ""
	url = gh:team/app.git
	url = https://backup.example.com/app.git
	pushurl = gh:push-only.git
	fetch = +refs/heads/*:refs/remotes/origin/*
	fetch = ""
	fetch = +refs/heads/main:refs/remotes/origin/main
	push = refs/heads/main:refs/heads/deployed
	tagOpt = --no-tags
	prune = true
	pruneTags = true
	promisor = true
	partialclonefilter = blob:none
	mirror = false
	serverOption = trace=1
	negotiationTip = refs/heads/main
	skipFetchAll = true
	followRemoteHEAD = warn-if-not-main
	vcs = myvcs
	proxy = http://proxy.internal:8080
	proxyAuthMethod = basic
	advertisedAs = central-promisor
	token = tok-non-secret
	uploadpack = /custom/git-upload-pack
	receivepack = /custom/git-receive-pack
`)

	rems, err := remote.TranslateRemotes(ctx, view, remote.DefaultResolveOptions())
	if err != nil {
		t.Fatalf("TranslateRemotes: %v", err)
	}
	if len(rems) != 1 {
		t.Fatalf("len(rems) = %d, want 1", len(rems))
	}
	r := rems[0]
	if r.Name != "origin" || r.Source != settings.OperandConfiguredRemote {
		t.Fatalf("remote header = (%q, %s)", r.Name, r.Source)
	}

	// Empty url cleared earlier entries; longest insteadOf prefix ("gh:team/") won for fetch!
	effFetch, ok := r.EffectiveFetchURL()
	if !ok || effFetch.Effective != "https://corp-mirror.example.com/team/app.git" || effFetch.Raw != "gh:team/app.git" {
		t.Fatalf("EffectiveFetchURL = (%+v, %v)", effFetch, ok)
	}
	if effFetch.URLOrigin.Kind != urlpolicy.OriginRemoteConfig {
		t.Fatalf("Fetch URLOrigin = %+v, want OriginRemoteConfig", effFetch.URLOrigin)
	}
	if len(r.FetchURLs) != 2 || r.FetchURLs[1].Effective != "https://backup.example.com/app.git" {
		t.Fatalf("FetchURLs = %+v", r.FetchURLs)
	}

	// Explicit pushurl overrides fetch URLs and applies insteadOf (whereas pushInsteadOf applies only to fetch URLs used for push)!
	pushURLs := r.EffectivePushURLs()
	if len(pushURLs) != 1 || pushURLs[0].Effective != "https://mirror.example.com/push-only.git" {
		t.Fatalf("EffectivePushURLs = %+v", pushURLs)
	}

	// VCS wraps addresses without explicit `helper::` prefix, preserving explicit `helper::` intact!
	if got := r.EffectiveAddressForCarrier(effFetch); got != "myvcs::https://corp-mirror.example.com/team/app.git" {
		t.Fatalf("EffectiveAddressForCarrier = %q", got)
	}
	if got := r.EffectiveAddressForCarrier(remote.URL{Effective: "other::https://example.com/x"}); got != "other::https://example.com/x" {
		t.Fatalf("EffectiveAddressForCarrier(explicit helper) = %q", got)
	}

	// Empty fetch refspec cleared earlier fetch refspecs!
	if len(r.FetchSpecs) != 1 || r.FetchSpecs[0].Destination() != "refs/remotes/origin/main" {
		t.Fatalf("FetchSpecs = %+v", r.FetchSpecs)
	}
	if r.TagMode != settings.TagsNone || !r.HasTagMode {
		t.Fatalf("TagMode = (%s, %v)", r.TagMode, r.HasTagMode)
	}
	if !r.Prune || !r.PruneTags || !r.Promisor || r.PartialCloneFilter != "blob:none" || !r.SkipFetchAll {
		t.Fatalf("flags = %+v", r)
	}
	if r.FollowRemoteHEAD.Mode != settings.FollowRemoteHeadWarn || r.FollowRemoteHEAD.WarnExemptedBranch != "main" {
		t.Fatalf("FollowRemoteHEAD = %+v", r.FollowRemoteHEAD)
	}

	// When no explicit pushurl exists, EffectivePushURLs falls back to FetchURLs with pushInsteadOf preferred over insteadOf!
	viewNoPushURL := mustSingleView(t, config.ScopeLocal, `
[url "https://fetch-mirror.example.com/"]
	insteadOf = gh:
[url "ssh://git@push-mirror.example.com/"]
	pushInsteadOf = gh:
[remote "up"]
	url = gh:org/repo.git
`)
	upRem, err := remote.ResolveOperand(ctx, viewNoPushURL, "up", remote.DefaultResolveOptions())
	if err != nil {
		t.Fatalf("ResolveRemoteOperand(up): %v", err)
	}
	if fu, _ := upRem.EffectiveFetchURL(); fu.Effective != "https://fetch-mirror.example.com/org/repo.git" {
		t.Fatalf("fetch URL = %q", fu.Effective)
	}
	if pu := upRem.EffectivePushURLs(); len(pu) != 1 || pu[0].Effective != "ssh://git@push-mirror.example.com/org/repo.git" {
		t.Fatalf("push URLs = %+v", pu)
	}

	// transfer.credentialsInUrl: warn emits redacted notice, die refuses with redacted error!
	events := &eventCollector{}
	warnView := mustSingleView(t, config.ScopeLocal, `
[transfer]
	credentialsInUrl = warn
[remote "sec"]
	url = https://bob:supersecret123@example.com/private.git
`)
	if _, err := remote.ResolveOperand(ctx, warnView, "sec", remote.ResolveOptions{Events: events}); err != nil {
		t.Fatalf("credentialsInUrl=warn should succeed: %v", err)
	}
	evs := events.Snapshot()
	if len(evs) == 0 || strings.Contains(string(evs[0].Message), "supersecret123") {
		t.Fatalf("warn events = %+v (must exist and redact password)", evs)
	}

	dieView := mustSingleView(t, config.ScopeLocal, `
[transfer]
	credentialsInUrl = die
[remote "sec"]
	url = https://bob:supersecret123@example.com/private.git
`)
	_, dieErr := remote.ResolveOperand(ctx, dieView, "sec", remote.DefaultResolveOptions())
	if !errors.Is(dieErr, remote.ErrInvalidConfig) || strings.Contains(dieErr.Error(), "supersecret123") {
		t.Fatalf("credentialsInUrl=die err = %v", dieErr)
	}
}

func TestRemoteLookupOrderLegacyFilesSelectionAndTracking(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-remote-lookup-order",
		"REQ-remote-remotes-file",
		"REQ-remote-branches-file",
		"REQ-remote-select",
		"REQ-remote-tracking",
	)

	ctx := context.Background()
	gitDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(gitDir, "remotes"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(gitDir, "branches"), 0o700); err != nil {
		t.Fatal(err)
	}

	remotesData := []byte("URL: https://legacy.example.com/one.git\nPull: refs/heads/main:refs/heads/origin\nPush: refs/heads/main:refs/heads/main\n")
	if err := os.WriteFile(filepath.Join(gitDir, "remotes", "legrem"), remotesData, 0o600); err != nil {
		t.Fatal(err)
	}
	branchesData := []byte("https://branches.example.com/two.git#develop\n")
	if err := os.WriteFile(filepath.Join(gitDir, "branches", "legbr"), branchesData, 0o600); err != nil {
		t.Fatal(err)
	}
	// Traversal attempt must never open outside remotes/ or branches/.
	events := &eventCollector{}
	resOpts := remote.ResolveOptions{
		Format:        object.SHA1,
		GitDir:        gitDir,
		HasRepository: true,
		DefaultBranch: "trunk",
		Events:        events,
	}

	// 1. Config stanza wins over remotes/<name> and branches/<name>.
	cfgWins := mustSingleView(t, config.ScopeLocal, `
[remote "legrem"]
	url = https://config.example.com/wins.git
`)
	gotCfg, err := remote.ResolveOperand(ctx, cfgWins, "legrem", resOpts)
	if err != nil || gotCfg.Source != settings.OperandConfiguredRemote {
		t.Fatalf("config precedence = (%+v, %v)", gotCfg, err)
	}

	// 2. Legacy remotes/<name> file with deprecation notice.
	gotRemFile, err := remote.ResolveOperand(ctx, nil, "legrem", resOpts)
	if err != nil || gotRemFile.Source != settings.OperandLegacyRemotesFile {
		t.Fatalf("remotes-file = (%+v, %v)", gotRemFile, err)
	}
	if u, _ := gotRemFile.EffectiveFetchURL(); u.Effective != "https://legacy.example.com/one.git" {
		t.Fatalf("remotes-file URL = %q", u.Effective)
	}
	if len(gotRemFile.FetchSpecs) != 1 || len(gotRemFile.PushSpecs) != 1 {
		t.Fatalf("remotes-file specs = (%+v, %+v)", gotRemFile.FetchSpecs, gotRemFile.PushSpecs)
	}

	// 3. Legacy branches/<name> file with fragment branch.
	gotBrFile, err := remote.ResolveOperand(ctx, nil, "legbr", resOpts)
	if err != nil || gotBrFile.Source != settings.OperandLegacyBranchesFile {
		t.Fatalf("branches-file = (%+v, %v)", gotBrFile, err)
	}
	if gotBrFile.FetchSpecs[0].Source() != "refs/heads/develop" || gotBrFile.FetchSpecs[0].Destination() != "refs/heads/legbr" {
		t.Fatalf("branches-file fetch spec = %+v", gotBrFile.FetchSpecs[0])
	}
	if gotBrFile.PushSpecs[0].Source() != "HEAD" || gotBrFile.PushSpecs[0].Destination() != "refs/heads/develop" {
		t.Fatalf("branches-file push spec = %+v", gotBrFile.PushSpecs[0])
	}
	if len(events.Snapshot()) < 2 {
		t.Fatalf("expected legacy deprecation notices, got %d", len(events.Snapshot()))
	}

	// 4. Without a local repository (`HasRepository: false`), legacy files are ignored and operand becomes anonymous URL.
	noRepoOpts := remote.DefaultResolveOptions()
	noRepoOpts.GitDir = gitDir
	noRepoOpts.HasRepository = false
	anonRem, err := remote.ResolveOperand(ctx, nil, "legrem", noRepoOpts)
	if err != nil || anonRem.Source != settings.OperandDirectURL {
		t.Fatalf("without HasRepository = (%+v, %v)", anonRem, err)
	}

	// 5. SelectRemoteName fetch vs push precedence + sole-remote fallback + "." local repository.
	selView := mustSingleView(t, config.ScopeLocal, `
[remote "upstream"]
	url = https://upstream.example.com/r.git
[remote "fork"]
	url = https://fork.example.com/r.git
[remote]
	pushDefault = fork
[branch "topic"]
	remote = upstream
	pushRemote = personal
[branch "main"]
	remote = .
`)
	if got, err := remote.SelectRemoteName(selView, remote.SelectRemoteOptions{ExplicitRemote: "custom"}); err != nil || got != "custom" {
		t.Fatalf("SelectRemoteName(explicit) = (%q, %v)", got, err)
	}
	if got, err := remote.SelectRemoteName(selView, remote.SelectRemoteOptions{CurrentBranch: "topic", ForPush: false}); err != nil || got != "upstream" {
		t.Fatalf("SelectRemoteName(fetch topic) = (%q, %v)", got, err)
	}
	if got, err := remote.SelectRemoteName(selView, remote.SelectRemoteOptions{CurrentBranch: "topic", ForPush: true}); err != nil || got != "personal" {
		t.Fatalf("SelectRemoteName(push topic) = (%q, %v)", got, err)
	}
	if got, err := remote.SelectRemoteName(selView, remote.SelectRemoteOptions{CurrentBranch: "other", ForPush: true}); err != nil || got != "fork" {
		t.Fatalf("SelectRemoteName(pushDefault) = (%q, %v)", got, err)
	}
	if got, err := remote.SelectRemoteName(selView, remote.SelectRemoteOptions{CurrentBranch: "main", ForPush: false}); err != nil || got != "." {
		t.Fatalf("SelectRemoteName(local '.') = (%q, %v)", got, err)
	}
	soleView := mustSingleView(t, config.ScopeLocal, `
[remote "onlyone"]
	url = https://only.example.com/r.git
`)
	if got, err := remote.SelectRemoteName(soleView, remote.DefaultSelectRemoteOptions()); err != nil || got != "onlyone" {
		t.Fatalf("SelectRemoteName(sole) = (%q, %v)", got, err)
	}

	// 6. TranslateTracking single source of truth.
	refs, storeErr := refmem.New(object.SHA1, refmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("refmem.New: %v", storeErr)
	}
	trackView := mustSingleView(t, config.ScopeLocal, `
[push]
	default = current
[remote "origin"]
	url = https://example.com/r.git
	fetch = +refs/heads/*:refs/remotes/origin/*
[branch "main"]
	remote = origin
	merge = refs/heads/main
`)
	ts, pushDef, err := remote.TranslateTracking(ctx, trackView, refs, object.SHA1)
	if err != nil {
		t.Fatalf("TranslateTracking: %v", err)
	}
	if pushDef != settings.PushDefaultCurrent {
		t.Fatalf("pushDef = %v, want current", pushDef)
	}
	bt, ok := ts.LookupBranchTracking("main")
	if !ok || bt.Upstream.String() != "refs/remotes/origin/main" {
		t.Fatalf("LookupBranchTracking(main) = (%+v, %v)", bt, ok)
	}
}

func TestTranslateFetchPushAndPromisorSettings(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-remote-options",
		"REQ-remote-negotiation-default",
		"REQ-remote-server-options",
		"REQ-remote-negotiation-options",
		"REQ-remote-tag-selection",
		"REQ-remote-follow-head-mode",
		"REQ-remote-fetch-storage",
		"REQ-remote-forced-updates-setting",
		"REQ-remote-fetch-object-check-settings",
		"REQ-remote-history-prefix",
		"REQ-remote-push-negotiation",
		"REQ-remote-push-settings",
		"REQ-remote-promisor-settings",
		"REQ-remote-promisor-edits",
		"REQ-remote-partial-register",
		"REQ-transport-client-promisor-policy",
		"REQ-transport-client-promisor-url-list",
	)

	ctx := context.Background()
	tmpDir := t.TempDir()
	skipFile := filepath.Join(tmpDir, "skiplist.txt")
	skipOID := "1111111111111111111111111111111111111111"
	if err := os.WriteFile(skipFile, []byte("# comment\n"+skipOID+" # inline comment\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	view := mustSingleView(t, config.ScopeLocal, `
[feature]
	experimental = true
[transfer]
	unpackLimit = 250
	fsckObjects = true
	bundleURI = true
[fetch]
	prune = true
	pruneTags = false
	negotiationAlgorithm = default
	followRemoteHEAD = always
	unpackLimit = 42
	showForcedUpdates = false
	bundleURI = https://bundles.example.com/list
	bundleCreationToken = 98765
[fetch "fsck"]
	badTimezone = ignore
	skipList = `+strings.ReplaceAll(skipFile, `\`, `\\`)+`
[push]
	default = upstream
	followTags = true
	gpgSign = if-asked
	pushOption = ci.skip
	useForceIfIncludes = true
	useBitmaps = false
	recurseSubmodules = on-demand
	negotiate = true
	autoSetupRemote = true
[promisor]
	acceptFromServer = knownUrl
	checkFields = partialCloneFilter, token
	storeFields = partialCloneFilter, unknownField
	acceptFromServerUrl = custom-prom=https://*.example.com/objects/*
	acceptFromServerUrl = bad..name=https://example.com/x
[remote "origin"]
	url = https://origin.example.com/repo.git
	promisor = true
	partialclonefilter = blob:none
	token = secret-tok
	serverOption = from-remote
	negotiationTip = refs/remotes/origin/*
`)

	rems, err := remote.TranslateRemotes(ctx, view, remote.DefaultResolveOptions())
	if err != nil || len(rems) != 1 {
		t.Fatalf("TranslateRemotes = (%+v, %v)", rems, err)
	}
	orig := rems[0]
	events := &eventCollector{}
	e := newTestEnv(tmpDir, tmpDir, map[string]string{"GIT_REFLOG_ACTION": "pull --rebase"})

	fs, err := remote.TranslateFetchSettings(ctx, view, e, &orig, remote.FetchRequestOverrides{
		HostFiles: file.NewHostFileReader(file.AllowAnyPath()),
	}, object.SHA1, events)
	if err != nil {
		t.Fatalf("TranslateFetchSettings: %v", err)
	}
	if !fs.Prune || fs.PruneTags {
		t.Fatalf("Prune/PruneTags = (%v, %v)", fs.Prune, fs.PruneTags)
	}
	// experimental=true + negotiationAlgorithm=default -> skipping!
	if fs.Negotiation != transport.NegotiationSkipping {
		t.Fatalf("Negotiation = %v, want skipping", fs.Negotiation)
	}
	if fs.UnpackLimit != 42 || fs.ShowForcedUpdates || !fs.EnableObjectCheck || !fs.AdvertiseBundleURI {
		t.Fatalf("fetch settings = %+v", fs)
	}
	if fs.ConfiguredBundleURI != "https://bundles.example.com/list" || !fs.HasSavedBundleCreationToken || fs.SavedBundleCreationToken != 98765 {
		t.Fatalf("bundle settings = (%q, %v, %d)", fs.ConfiguredBundleURI, fs.HasSavedBundleCreationToken, fs.SavedBundleCreationToken)
	}
	if fs.ReflogActionPrefix != "pull --rebase" {
		t.Fatalf("ReflogActionPrefix = %q, want 'pull --rebase'", fs.ReflogActionPrefix)
	}
	parsedSkipID, _ := object.ParseID(object.SHA1, skipOID)
	if !fs.ObjectCheck.SkipIDs[parsedSkipID] {
		t.Fatalf("SkipIDs missing %s", skipOID)
	}

	// Zero-value FetchRequestOverrides{HostFiles: nil} refuses host skipList reads without touching the OS!
	if _, err := remote.TranslateFetchSettings(ctx, view, e, &orig, remote.FetchRequestOverrides{}, object.SHA1, nil); !errors.Is(err, object.ErrCapabilityUnavailable) {
		t.Fatalf("TranslateFetchSettings(HostFiles=nil) err = %v, want object.ErrCapabilityUnavailable", err)
	}

	// Explicit overrides win over remote & config!
	fsOver, err := remote.TranslateFetchSettings(ctx, view, e, &orig, remote.FetchRequestOverrides{
		Prune:              opt.ToggleFalse,
		Negotiation:        opt.Of(transport.NegotiationNoop),
		ServerOptions:      []string{"explicit-opt"},
		ReflogActionPrefix: "clone",
		HostFiles:          file.NewHostFileReader(file.AllowAnyPath()),
	}, object.SHA1, nil)
	if err != nil {
		t.Fatalf("TranslateFetchSettings(overrides): %v", err)
	}
	if fsOver.Prune || fsOver.Negotiation != transport.NegotiationNoop || !slices.Equal(fsOver.ServerOptions, []string{"explicit-opt"}) || fsOver.ReflogActionPrefix != "clone" {
		t.Fatalf("fsOver = %+v", fsOver)
	}

	// Push settings translation & invalid value refusal before peer contact.
	ps, err := remote.TranslatePushSettings(ctx, view, &orig, remote.DefaultPushRequestOverrides())
	if err != nil {
		t.Fatalf("TranslatePushSettings: %v", err)
	}
	if ps.PushDefault != settings.PushDefaultUpstream || !ps.FollowTags || ps.SignMode != remote.PushSignIfAsked ||
		!slices.Equal(ps.PushOptions, []string{"ci.skip"}) || !ps.ForceIfIncludes || ps.UseBitmaps ||
		ps.SubmoduleMode != settings.SubmodulePushOnDemand || !ps.Negotiate || !ps.AutoSetupRemote {
		t.Fatalf("TranslatedPushSettings = %+v", ps)
	}

	badPushView := mustSingleView(t, config.ScopeLocal, "[push]\n\tgpgSign = bogus-mode\n")
	if _, err := remote.TranslatePushSettings(ctx, badPushView, nil, remote.DefaultPushRequestOverrides()); !errors.Is(err, remote.ErrInvalidConfig) {
		t.Fatalf("invalid push.gpgSign err = %v, want ErrInvalidConfig", err)
	}

	// Promisor settings, wildmatch URL rules, atomic config write, and partial-clone registration.
	prom, err := remote.TranslatePromisorSettings(ctx, view, object.SHA1, events)
	if err != nil {
		t.Fatalf("TranslatePromisorSettings: %v", err)
	}
	if prom.AcceptOptions.Policy != transport.PromisorAcceptKnownURL || len(prom.AcceptOptions.AllowURLs) != 1 {
		t.Fatalf("Promisor AcceptOptions = %+v", prom.AcceptOptions)
	}
	evalRes := transport.EvaluatePromisorAcceptance([]transport.PromisorRemoteInfo{
		{Name: "cdn", URL: "https://eu.example.com/objects/store.git", PartialCloneFilter: "blob:none", Token: "secret-tok"},
	}, prom.ConfiguredRemotes, prom.AcceptOptions)
	if len(evalRes.Accepted) != 1 || evalRes.Accepted[0].LocalName != "custom-prom" {
		t.Fatalf("EvaluatePromisorAcceptance = %+v", evalRes)
	}

	cfgPath := filepath.Join(tmpDir, "config")
	if err := os.WriteFile(cfgPath, []byte("[core]\n\trepositoryformatversion = 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := remote.ApplyProposedPromisorEdits(ctx, cfgPath, evalRes.ProposedEdits, file.EditOptions{}); err != nil {
		t.Fatalf("ApplyProposedPromisorEdits: %v", err)
	}
	afterCfg, err := os.ReadFile(cfgPath)
	if err != nil || !strings.Contains(string(afterCfg), `[remote "custom-prom"]`) {
		t.Fatalf("afterCfg = %q, err = %v", afterCfg, err)
	}

	reg := remote.ProposePartialCloneRegistration(remote.Config{Name: "origin"}, "auto")
	if len(reg.Edits) != 4 {
		t.Fatalf("ProposePartialCloneRegistration edits = %+v, want 4 ops", reg.Edits)
	}
	if !settings.OperandLegacyBranchesFile.Valid() || settings.OperandSourceKind(99).Valid() {
		t.Fatalf("OperandSourceKind.Valid() boundary mismatch")
	}

	// Legacy `.git/remotes/<name>` applies `pushInsteadOf` to push URLs, anonymous `pushInsteadOf` records URLOrigin,
	// and `transfer.credentialsInUrl` strips secret query/fragment tokens from notices and errors!
	remRewriteView := mustSingleView(t, config.ScopeLocal, `
[url "ssh://git@push.example.com/"]
	pushInsteadOf = https://ro.example.com/
`)
	legacyDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(legacyDir, "remotes"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyDir, "remotes", "leg"), []byte("URL: https://ro.example.com/org/repo.git\nPull: refs/heads/*:refs/remotes/leg/*\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	legResolved, err := remote.ResolveOperand(ctx, remRewriteView, "leg", remote.ResolveOptions{
		Format:        object.SHA1,
		CommonDir:     legacyDir,
		HasRepository: true,
	})
	if err != nil {
		t.Fatalf("ResolveRemoteOperand(legacy remotes + pushInsteadOf): %v", err)
	}
	legPush := legResolved.EffectivePushURLs()
	if len(legPush) != 1 || legPush[0].Effective != "ssh://git@push.example.com/org/repo.git" {
		t.Fatalf("legacy remotes pushInsteadOf = %+v", legPush)
	}
	anonResolved, err := remote.ResolveOperand(ctx, remRewriteView, "https://ro.example.com/org/anon.git", remote.DefaultResolveOptions())
	if err != nil {
		t.Fatalf("ResolveRemoteOperand(anon pushInsteadOf): %v", err)
	}
	anonPush := anonResolved.EffectivePushURLs()
	if len(anonPush) != 1 || anonPush[0].Effective != "ssh://git@push.example.com/org/anon.git" || anonPush[0].URLOrigin.Kind == "" {
		t.Fatalf("anonymous pushInsteadOf missing URLOrigin: %+v", anonPush)
	}

	warnEvents := &eventCollector{}
	warnCredView := mustSingleView(t, config.ScopeLocal, "[transfer]\n\tcredentialsInUrl = warn\n")
	if _, err := remote.ResolveOperand(ctx, warnCredView, "https://alice:pw99@example.com/repo.git?token=QUERYSECRET#fragsec", remote.ResolveOptions{
		Format: object.SHA1,
		Events: warnEvents,
	}); err != nil {
		t.Fatalf("credentialsInUrl=warn: %v", err)
	}
	for _, ev := range warnEvents.Snapshot() {
		msg := string(ev.Message)
		if strings.Contains(msg, "pw99") || strings.Contains(msg, "QUERYSECRET") || strings.Contains(msg, "fragsec") {
			t.Fatalf("credentialsInUrl=warn leaked secret: %q", msg)
		}
	}
	dieCredView := mustSingleView(t, config.ScopeLocal, "[transfer]\n\tcredentialsInUrl = die\n")
	_, dieErr := remote.ResolveOperand(ctx, dieCredView, "https://alice:pw99@example.com/repo.git?token=QUERYSECRET#fragsec", remote.DefaultResolveOptions())
	if !errors.Is(dieErr, remote.ErrInvalidConfig) || strings.Contains(dieErr.Error(), "QUERYSECRET") || strings.Contains(dieErr.Error(), "pw99") {
		t.Fatalf("credentialsInUrl=die err = %v", dieErr)
	}
}

func TestPromisorOrderAndLongestRewriteProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-remote-rewrite", "REQ-remote-promisor-settings")

	ctx := context.Background()
	rapid.Check(t, func(rt *rapid.T) {
		names := rapid.SliceOfN(rapid.StringMatching(`[a-z]{3,8}`), 1, 6).Draw(rt, "names")
		seen := make(map[string]bool)
		var configured []transport.ConfiguredPromisorRemote
		for _, n := range names {
			if !seen[n] {
				seen[n] = true
				configured = append(configured, transport.ConfiguredPromisorRemote{Name: n, URL: "https://example.com/" + n, Promisor: true})
			}
		}
		var accepted []string
		for _, c := range configured {
			if rapid.Bool().Draw(rt, "accept_"+c.Name) {
				accepted = append(accepted, c.Name)
			}
		}
		ordered := remote.OrderPromisorRemotesForRetrieval(configured, accepted)
		if len(ordered) != len(configured) {
			rt.Fatalf("len(ordered) = %d, want %d", len(ordered), len(configured))
		}
		accSet := make(map[string]bool)
		for _, a := range accepted {
			accSet[a] = true
		}
		seenNonAccepted := false
		for _, item := range ordered {
			if accSet[item.Name] && seenNonAccepted {
				rt.Fatalf("accepted remote %q appeared after non-accepted remote in %+v", item.Name, ordered)
			}
			if !accSet[item.Name] {
				seenNonAccepted = true
			}
		}

		// Longest-prefix `insteadOf` vs `pushInsteadOf` and single-pass non-chaining rewrite property (`REQ-remote-rewrite`)!
		seg1 := rapid.StringMatching(`[a-z]{2,5}`).Draw(rt, "seg1")
		seg2 := rapid.StringMatching(`[a-z]{2,5}`).Draw(rt, "seg2")
		leaf := rapid.StringMatching(`[a-z]{2,5}`).Draw(rt, "leaf")
		shortPfx := "https://orig.example/" + seg1 + "/"
		longPfx := shortPfx + seg2 + "/"
		rawURL := longPfx + leaf + ".git"

		// Include a potential chaining rule (`https://chained.example/` insteadOf `https://long-fetch.example/`) to prove single-pass non-chaining!
		cfgRaw := "[url \"https://short-fetch.example/\"]\n\tinsteadOf = " + shortPfx + "\n" +
			"[url \"https://long-fetch.example/\"]\n\tinsteadOf = " + longPfx + "\n" +
			"[url \"https://chained.example/\"]\n\tinsteadOf = https://long-fetch.example/\n" +
			"[url \"ssh://short-push.example/\"]\n\tpushInsteadOf = " + shortPfx + "\n" +
			"[url \"ssh://long-push.example/\"]\n\tpushInsteadOf = " + longPfx + "\n" +
			"[remote \"origin\"]\n\turl = " + rawURL + "\n"
		v := mustSingleView(t, config.ScopeLocal, cfgRaw)
		rems, err := remote.TranslateRemotes(ctx, v, remote.DefaultResolveOptions())
		if err != nil || len(rems) != 1 {
			rt.Fatalf("TranslateRemotes: (%+v, %v)", rems, err)
		}
		gotFetch, ok := rems[0].EffectiveFetchURL()
		if !ok || gotFetch.Effective != "https://long-fetch.example/"+leaf+".git" {
			rt.Fatalf("longest non-chaining fetch rewrite = %q, want %q", gotFetch.Effective, "https://long-fetch.example/"+leaf+".git")
		}
		gotPush := rems[0].EffectivePushURLs()
		if len(gotPush) != 1 || gotPush[0].Effective != "ssh://long-push.example/"+leaf+".git" {
			rt.Fatalf("longest pushInsteadOf rewrite = %+v", gotPush)
		}
	})
}

func TestFetchFsckUnifiedCatalogMetadataInspectorAndFatalNonDemotion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmpDir := t.TempDir()
	e := newTestEnv(tmpDir, tmpDir, nil)

	// Demoting fatal `nulInHeader` under `fetch.fsck.nulInHeader = warn` must fail.
	fatalView := mustSingleView(t, config.ScopeLocal, "[transfer]\n\tfsckObjects = true\n[fetch \"fsck\"]\n\tnulInHeader = warn\n")
	if _, err := remote.TranslateFetchSettings(ctx, fatalView, e, nil, remote.FetchRequestOverrides{}, object.SHA1, nil); !errors.Is(err, remote.ErrInvalidConfig) {
		t.Fatalf("demoting fatal nulInHeader = %v, want ErrInvalidRemoteConfig", err)
	}

	// Metadata and reference check IDs (`gitmodulesUpdate`, `gitattributesLineLength`, `refMissingNewline`) resolve cleanly without breaking CheckRawObject or NewArrivedObjectCheckerVerdict.
	okView := mustSingleView(t, config.ScopeLocal, `
[transfer]
	fsckObjects = true
[fetch "fsck"]
	gitmodulesUpdate = warn
	gitattributesLineLength = ignore
	refMissingNewline = ignore
	nulInHeader = error
`)
	settings, err := remote.TranslateFetchSettings(ctx, okView, e, nil, remote.FetchRequestOverrides{}, object.SHA1, nil)
	if err != nil {
		t.Fatalf("TranslateFetchSettings error: %v", err)
	}
	if _, err := transport.NewArrivedObjectCheckerVerdict(settings.ObjectCheck); err != nil {
		t.Fatalf("NewArrivedObjectCheckerVerdict error: %v", err)
	}
	if settings.ObjectCheck.MetadataInspector == nil {
		t.Fatal("expected MetadataInspector to be wired")
	}
	blobID, _ := object.ParseID(object.SHA1, "1111111111111111111111111111111111111111")
	mFindings, err := settings.ObjectCheck.MetadataInspector.InspectMetadataBlob(ctx, ".gitmodules", blobID, []byte("[submodule \"a\"]\n\tupdate = !echo bad\n"))
	if err != nil || len(mFindings) != 1 || string(mFindings[0].Check) != "gitmodulesUpdate" {
		t.Fatalf("InspectMetadataBlob = (%+v, %v), want gitmodulesUpdate", mFindings, err)
	}

	// `HostFileReaderFunc(nil)` acts as an empty hermetic reader without probing live OS files,
	// and `:(optional)` skip-list entries probe `HostFiles` rather than the live OS CWD!
	osRealSkip := filepath.Join(tmpDir, "real-on-disk.skip")
	if err := os.WriteFile(osRealSkip, []byte("1111111111111111111111111111111111111111\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	optDiskView := mustSingleView(t, config.ScopeLocal, "[transfer]\n\tfsckObjects = true\n[fetch \"fsck\"]\n\tskipList = :(optional)real-on-disk.skip\n")
	nilFnSettings, err := remote.TranslateFetchSettings(ctx, optDiskView, e, nil, remote.FetchRequestOverrides{
		HostFiles: config.HostFileReaderFunc(nil),
	}, object.SHA1, nil)
	if err != nil || len(nilFnSettings.ObjectCheck.SkipIDs) != 0 {
		t.Fatalf("HostFileReaderFunc(nil) read live OS skipList! settings=%+v, err=%v", nilFnSettings.ObjectCheck.SkipIDs, err)
	}

	vSkipView := mustSingleView(t, config.ScopeLocal, "[transfer]\n\tfsckObjects = true\n[fetch \"fsck\"]\n\tskipList = :(optional)virtual-only.skip\n")
	vSkipSettings, err := remote.TranslateFetchSettings(ctx, vSkipView, e, nil, remote.FetchRequestOverrides{
		HostFiles: config.HostFileReaderFunc(func(_ context.Context, p string) ([]byte, bool, error) {
			if p == filepath.Join(tmpDir, "virtual-only.skip") {
				return []byte("1111111111111111111111111111111111111111\n"), true, nil
			}
			return nil, false, nil
		}),
	}, object.SHA1, nil)
	if err != nil || !vSkipSettings.ObjectCheck.SkipIDs[blobID] {
		t.Fatalf("virtual :(optional) skipList = (%+v, %v), want %s present", vSkipSettings.ObjectCheck.SkipIDs, err, blobID)
	}
}
