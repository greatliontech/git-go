package repo_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

type stubTrackingRefReader struct {
	refs map[reference.Name]reference.Value
	err  error
}

func (s stubTrackingRefReader) Lookup(_ context.Context, name reference.Name) (reference.Value, error) {
	if s.err != nil {
		return reference.Value{}, s.err
	}
	v, ok := s.refs[name]
	if !ok {
		return reference.Value{}, &reference.NotExistError{Name: name}
	}
	return v, nil
}

func mustSHA1ID(t *testing.T, hexByte byte) object.ID {
	t.Helper()
	id, err := object.ParseID(object.SHA1, strings.Repeat(string(hexByte), 40))
	if err != nil {
		t.Fatalf("ParseID: %v", err)
	}
	return id
}

func TestPushDefaultMode(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-revision-tracking-compose")

	var zero settings.PushDefaultMode
	if zero != settings.PushDefaultSimple || !zero.Valid() || zero.String() != "simple" {
		t.Fatalf("zero PushDefaultMode = %v (%q, valid=%v)", zero, zero.String(), zero.Valid())
	}

	modes := []struct {
		mode settings.PushDefaultMode
		str  string
	}{
		{mode: settings.PushDefaultSimple, str: "simple"},
		{mode: settings.PushDefaultNothing, str: "nothing"},
		{mode: settings.PushDefaultMatching, str: "matching"},
		{mode: settings.PushDefaultCurrent, str: "current"},
		{mode: settings.PushDefaultUpstream, str: "upstream"},
	}
	for i, tc := range modes {
		if int(tc.mode) != i {
			t.Fatalf("%s = %d, want %d", tc.str, tc.mode, i)
		}
		if !tc.mode.Valid() || tc.mode.String() != tc.str {
			t.Fatalf("mode %d: Valid=%v String=%q, want %q", i, tc.mode.Valid(), tc.mode.String(), tc.str)
		}
	}

	for _, raw := range []uint8{uint8(settings.PushDefaultUpstream) + 1, 99, 255} {
		m := settings.PushDefaultMode(raw)
		if m.Valid() || m.String() != fmt.Sprintf("PushDefaultMode(%d)", raw) {
			t.Fatalf("PushDefaultMode(%d): Valid=%v String=%q", raw, m.Valid(), m.String())
		}
	}
}

func TestTranslateTrackingValidationAndLifecycle(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-revision-tracking-compose")

	// 1. Nil context panics.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on nil context")
			}
		}()
		//nolint:staticcheck // Deliberate nil context check.
		_, _ = repo.TranslateTracking(nil, nil, repo.DefaultTranslateTrackingOptions())
	}()

	// 2. Invalid non-unset object.Format fails with *object.InvalidIDError.
	_, err := repo.TranslateTracking(context.Background(), nil, repo.TranslateTrackingOptions{
		Format: object.Format(99),
	})
	var invalidIDErr *object.InvalidIDError
	if !errors.Is(err, object.ErrInvalidID) || !errors.As(err, &invalidIDErr) || invalidIDErr.Format != object.Format(99) {
		t.Fatalf("TranslateTracking(Format(99)) err = %v, want *object.InvalidIDError", err)
	}

	// 3. Cancelled context fails with context.Canceled.
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := repo.TranslateTracking(cancelCtx, nil, repo.DefaultTranslateTrackingOptions()); !errors.Is(err, context.Canceled) {
		t.Fatalf("TranslateTracking(cancelled) err = %v, want context.Canceled", err)
	}

	// 4. Nil *TrackingConfig receiver safety and nil *config.View defaults.
	var nilCfg *repo.TrackingConfig
	if nilCfg.PushDefault() != settings.PushDefaultSimple {
		t.Fatalf("nilCfg.PushDefault() = %v", nilCfg.PushDefault())
	}
	if nilCfg.ConfiguredBranches() != nil {
		t.Fatalf("nilCfg.ConfiguredBranches() = %v", nilCfg.ConfiguredBranches())
	}
	if bt, ok := nilCfg.LookupBranchTracking("main"); ok || bt != (revision.BranchTracking{}) {
		t.Fatalf("nilCfg.LookupBranchTracking(main) = (%+v, %v)", bt, ok)
	}
	if em := nilCfg.ExportMap("main"); len(em) != 0 {
		t.Fatalf("nilCfg.ExportMap = %+v", em)
	}

	nilViewCfg, err := repo.TranslateBranchTracking(nil)
	if err != nil || nilViewCfg.PushDefault() != settings.PushDefaultSimple || len(nilViewCfg.ConfiguredBranches()) != 0 {
		t.Fatalf("TranslateBranchTracking(nil) = (%+v, %v)", nilViewCfg, err)
	}
	if bt, ok := nilViewCfg.LookupBranchTracking(""); ok || bt != (revision.BranchTracking{}) {
		t.Fatalf("LookupBranchTracking(\"\") = (%+v, %v)", bt, ok)
	}
	if bt, ok := nilViewCfg.LookupBranchTracking("main"); ok || bt != (revision.BranchTracking{}) {
		t.Fatalf("LookupBranchTracking(main) on empty = (%+v, %v)", bt, ok)
	}
}

func TestTranslateTrackingUpstreamAndPushModes(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-revision-tracking",
		"REQ-revision-tracking-input",
		"REQ-revision-tracking-compose",
		"REQ-config-core",
		"REQ-config-typed-options",
	)

	// 1. Standard clone + triangular push modes (simple, nothing, matching, current, upstream, tracking).
	baseCfg := `
[remote "origin"]
	url = https://example.com/origin.git
	fetch = +refs/heads/*:refs/remotes/origin/*
[remote "fork"]
	url = https://example.com/fork.git
	fetch = +refs/heads/*:refs/remotes/fork/*
[branch "main"]
	remote = origin
	merge = refs/heads/main
	merge = refs/heads/secondary
[branch "topic"]
	remote = origin
	merge = refs/heads/main
[branch "forked"]
	remote = origin
	pushRemote = fork
	merge = refs/heads/forked
[branch "no-merge"]
	remote = origin
[branch "unfetched"]
	remote = origin
	merge = refs/custom/unmapped
`
	modeExpectations := []struct {
		rawMode string
		mode    settings.PushDefaultMode
		branch  string
		wantUp  string
		wantPsh string
	}{
		// simple (and unset): main matches cur==up; topic (merge=main != topic) and forked (fork != origin) have no Push.
		{rawMode: "", mode: settings.PushDefaultSimple, branch: "main", wantUp: "refs/remotes/origin/main", wantPsh: "refs/remotes/origin/main"},
		{rawMode: "simple", mode: settings.PushDefaultSimple, branch: "topic", wantUp: "refs/remotes/origin/main", wantPsh: ""},
		{rawMode: "simple", mode: settings.PushDefaultSimple, branch: "forked", wantUp: "refs/remotes/origin/forked", wantPsh: ""},
		{rawMode: "simple", mode: settings.PushDefaultSimple, branch: "no-merge", wantUp: "", wantPsh: ""},
		{rawMode: "simple", mode: settings.PushDefaultSimple, branch: "unfetched", wantUp: "", wantPsh: ""},
		// nothing: Upstream preserved, Push always absent (unless remote.<r>.push or mirror overrides).
		{rawMode: "nothing", mode: settings.PushDefaultNothing, branch: "main", wantUp: "refs/remotes/origin/main", wantPsh: ""},
		{rawMode: "nothing", mode: settings.PushDefaultNothing, branch: "forked", wantUp: "refs/remotes/origin/forked", wantPsh: ""},
		// current & matching: Push maps refs/heads/<branch> through pushRemote's fetch refspecs even for unconfigured branches!
		{rawMode: "current", mode: settings.PushDefaultCurrent, branch: "topic", wantUp: "refs/remotes/origin/main", wantPsh: "refs/remotes/origin/topic"},
		{rawMode: "current", mode: settings.PushDefaultCurrent, branch: "forked", wantUp: "refs/remotes/origin/forked", wantPsh: "refs/remotes/fork/forked"},
		{rawMode: "current", mode: settings.PushDefaultCurrent, branch: "unconfigured-branch", wantUp: "", wantPsh: "refs/remotes/origin/unconfigured-branch"},
		{rawMode: "matching", mode: settings.PushDefaultMatching, branch: "topic", wantUp: "refs/remotes/origin/main", wantPsh: "refs/remotes/origin/topic"},
		{rawMode: "matching", mode: settings.PushDefaultMatching, branch: "forked", wantUp: "refs/remotes/origin/forked", wantPsh: "refs/remotes/fork/forked"},
		// upstream & deprecated alias tracking: Push equals Upstream.
		{rawMode: "upstream", mode: settings.PushDefaultUpstream, branch: "topic", wantUp: "refs/remotes/origin/main", wantPsh: "refs/remotes/origin/main"},
		{rawMode: "tracking", mode: settings.PushDefaultUpstream, branch: "topic", wantUp: "refs/remotes/origin/main", wantPsh: "refs/remotes/origin/main"},
		{rawMode: "upstream", mode: settings.PushDefaultUpstream, branch: "no-merge", wantUp: "", wantPsh: ""},
	}

	for _, tc := range modeExpectations {
		cfgText := baseCfg
		if tc.rawMode != "" {
			cfgText += fmt.Sprintf("[push]\n\tdefault = %s\n", tc.rawMode)
		}
		view := mustParseConfigView(t, config.ScopeLocal, cfgText)
		tcOut, err := repo.TranslateBranchTracking(view)
		if err != nil {
			t.Fatalf("mode=%q: TranslateBranchTracking: %v", tc.rawMode, err)
		}
		if tcOut.PushDefault() != tc.mode {
			t.Fatalf("mode=%q: PushDefault() = %v, want %v", tc.rawMode, tcOut.PushDefault(), tc.mode)
		}
		bt, ok := tcOut.LookupBranchTracking(tc.branch)
		wantOK := tc.wantUp != "" || tc.wantPsh != ""
		if ok != wantOK || bt.Upstream.String() != tc.wantUp || bt.Push.String() != tc.wantPsh {
			t.Fatalf("mode=%q branch=%q: got (%+v, %v), want Up=%q Push=%q ok=%v",
				tc.rawMode, tc.branch, bt, ok, tc.wantUp, tc.wantPsh, wantOK)
		}
	}

	// Verify ConfiguredBranches sorting, defensive slice copy, and ExportMap.
	curView := mustParseConfigView(t, config.ScopeLocal, baseCfg+"[push]\n\tdefault = current\n")
	curCfg, err := repo.TranslateBranchTracking(curView)
	if err != nil {
		t.Fatalf("TranslateBranchTracking: %v", err)
	}
	wantBranches := []string{"forked", "main", "no-merge", "topic", "unfetched"}
	gotBranches := curCfg.ConfiguredBranches()
	if !slices.Equal(gotBranches, wantBranches) {
		t.Fatalf("ConfiguredBranches() = %v, want %v", gotBranches, wantBranches)
	}
	gotBranches[0] = "mutated"
	if !slices.Equal(curCfg.ConfiguredBranches(), wantBranches) {
		t.Fatalf("ConfiguredBranches() did not clone backing slice")
	}
	exported := curCfg.ExportMap("extra", "main")
	if bt, ok := exported.LookupBranchTracking("extra"); !ok || bt.Push.String() != "refs/remotes/origin/extra" {
		t.Fatalf("ExportMap[extra] = (%+v, %v)", bt, ok)
	}
	if bt, ok := exported.LookupBranchTracking("forked"); !ok || bt.Upstream.String() != "refs/remotes/origin/forked" || bt.Push.String() != "refs/remotes/fork/forked" {
		t.Fatalf("ExportMap[forked] = (%+v, %v)", bt, ok)
	}

	// Concurrent LookupBranchTracking safety.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				bName := fmt.Sprintf("worker-%d-%d", id, i)
				bt, ok := curCfg.LookupBranchTracking(bName)
				if !ok || bt.Push.String() != "refs/remotes/origin/"+bName {
					t.Errorf("concurrent LookupBranchTracking(%q) = (%+v, %v)", bName, bt, ok)
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestTranslateTrackingPushRefspecsMirrorSingleRemoteAndURLRewrites(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-revision-tracking-compose")

	// 1. Explicit remote.<r>.push overrides push.default=nothing;remote.pushDefault precedes branch.remote;
	//    branch.pushRemote precedes remote.pushDefault; single configured remote becomes default when unnamed.
	pushSpecView := mustParseConfigView(t, config.ScopeLocal, `
[remote "sole"]
	url = https://example.com/sole.git
	fetch = +refs/heads/*:refs/remotes/sole/*
	push = refs/heads/*:refs/heads/published/*
[push]
	default = nothing
`)
	pushSpecCfg, err := repo.TranslateBranchTracking(pushSpecView)
	if err != nil {
		t.Fatalf("TranslateBranchTracking(sole): %v", err)
	}
	if bt, ok := pushSpecCfg.LookupBranchTracking("feature"); !ok || bt.Push.String() != "refs/remotes/sole/published/feature" {
		t.Fatalf("sole push refspec = (%+v, %v)", bt, ok)
	}

	// Push refspec with negative exclusion (^refs/heads/private/*) and colonless push refspec.
	negPushView := mustParseConfigView(t, config.ScopeLocal, `
[remote "origin"]
	fetch = +refs/heads/*:refs/remotes/origin/*
	push = +:
	push = refs/heads/colonless
	push = refs/heads/*:refs/heads/*
	push = ^refs/heads/private/*
[remote "mirror-rem"]
	url = https://example.com/mirror.git
	fetch = +refs/heads/*:refs/remotes/mirror-rem/*
	mirror = true
[remote]
	pushDefault = mirror-rem
[branch "pub"]
	pushRemote = origin
[branch "private/x"]
	pushRemote = origin
[push]
	default = nothing
`)
	negPushCfg, err := repo.TranslateBranchTracking(negPushView)
	if err != nil {
		t.Fatalf("TranslateBranchTracking(negPush): %v", err)
	}
	if bt, ok := negPushCfg.LookupBranchTracking("pub"); !ok || bt.Push.String() != "refs/remotes/origin/pub" {
		t.Fatalf("pub = (%+v, %v), want refs/remotes/origin/pub", bt, ok)
	}
	// private/x matches ^refs/heads/private/* via reverse expansion -> no Push!
	if bt, ok := negPushCfg.LookupBranchTracking("private/x"); ok || !bt.Push.IsZero() {
		t.Fatalf("private/x = (%+v, %v), want absent Push", bt, ok)
	}
	// Default pushDefault=mirror-rem with mirror=true maps unconfigured branch even with push.default=nothing!
	if bt, ok := negPushCfg.LookupBranchTracking("mirrored"); !ok || bt.Push.String() != "refs/remotes/mirror-rem/mirrored" {
		t.Fatalf("mirrored = (%+v, %v), want refs/remotes/mirror-rem/mirrored", bt, ok)
	}

	// 2. Fetch refspec with empty RHS ("do not store": refs/heads/ephemeral:) stops before wildcard.
	doNotStoreView := mustParseConfigView(t, config.ScopeLocal, `
[remote "origin"]
	url = https://example.com/origin.git
	fetch = refs/heads/ephemeral:
	fetch = +refs/heads/*:refs/remotes/origin/*
	fetch = @:refs/remotes/origin/HEAD
	fetch = 0123456789abcdef0123456789abcdef01234567:refs/remotes/origin/pinned
[branch "ephemeral"]
	remote = origin
	merge = refs/heads/ephemeral
[branch "head-track"]
	remote = origin
	merge = HEAD
`)
	dnsCfg, err := repo.TranslateBranchTracking(doNotStoreView)
	if err != nil {
		t.Fatalf("TranslateBranchTracking(doNotStore): %v", err)
	}
	if bt, ok := dnsCfg.LookupBranchTracking("ephemeral"); ok || !bt.Upstream.IsZero() {
		t.Fatalf("ephemeral = (%+v, %v), want no tracking", bt, ok)
	}
	if bt, ok := dnsCfg.LookupBranchTracking("head-track"); !ok || bt.Upstream.String() != "refs/remotes/origin/HEAD" {
		t.Fatalf("head-track = (%+v, %v), want refs/remotes/origin/HEAD", bt, ok)
	}

	// 3. URL-valued pushRemote + longest-prefix url.<base>.insteadOf + url.<base>.pushInsteadOf + empty URL clearing + duplicate ambiguity.
	urlAliasView := mustParseConfigView(t, config.ScopeLocal, `
[url "https://public.example.com/"]
	insteadOf = gh:
[url "https://internal.example.com/team/"]
	insteadOf = gh:corp/
[url "file:///srv/fork.git"]
	pushInsteadOf = fork:
[remote "/slash-ignored"]
	url = file:///srv/fork.git
	fetch = +refs/heads/*:refs/remotes/slash/*
[remote "origin"]
	url = https://obsolete.example.com/repo.git
	url =
	url = gh:corp/repo.git
	fetch = :
	fetch = +refs/heads/*:refs/remotes/origin/*
[remote "fork-remote"]
	url = https://readonly.example.com/fork.git
	pushurl = https://obsolete.example.com/fork.git
	pushurl =
	pushurl = file:///srv/fork.git
	fetch = +refs/heads/*:refs/remotes/fork-remote/*
[remote "pushurl-rewritten"]
	url = https://readonly.example.com/other.git
	pushurl = gh:corp/other.git
	fetch = +refs/heads/*:refs/remotes/pushurl-rewritten/*
[branch "longest-prefix"]
	pushRemote = https://internal.example.com/team/repo.git
[branch "shorter-prefix-miss"]
	pushRemote = https://public.example.com/corp/repo.git
[branch "via-pushurl-instead"]
	pushRemote = https://internal.example.com/team/other.git
[branch "via-push-instead"]
	pushRemote = fork:
[branch "empty-pushremote"]
	pushRemote =
[push]
	default = current
`)
	urlCfg, err := repo.TranslateBranchTracking(urlAliasView)
	if err != nil {
		t.Fatalf("TranslateBranchTracking(urlAlias): %v", err)
	}
	if bt, ok := urlCfg.LookupBranchTracking("longest-prefix"); !ok || bt.Push.String() != "refs/remotes/origin/longest-prefix" {
		t.Fatalf("longest-prefix = (%+v, %v), want refs/remotes/origin/longest-prefix", bt, ok)
	}
	if bt, ok := urlCfg.LookupBranchTracking("shorter-prefix-miss"); ok || !bt.Push.IsZero() {
		t.Fatalf("shorter-prefix-miss = (%+v, %v), want absent Push", bt, ok)
	}
	if bt, ok := urlCfg.LookupBranchTracking("via-pushurl-instead"); !ok || bt.Push.String() != "refs/remotes/pushurl-rewritten/via-pushurl-instead" {
		t.Fatalf("via-pushurl-instead = (%+v, %v), want refs/remotes/pushurl-rewritten/via-pushurl-instead", bt, ok)
	}
	if bt, ok := urlCfg.LookupBranchTracking("via-push-instead"); !ok || bt.Push.String() != "refs/remotes/fork-remote/via-push-instead" {
		t.Fatalf("via-push-instead = (%+v, %v), want refs/remotes/fork-remote/via-push-instead", bt, ok)
	}
	if bt, ok := urlCfg.LookupBranchTracking("empty-pushremote"); ok || !bt.Push.IsZero() {
		t.Fatalf("empty-pushremote = (%+v, %v), want absent Push", bt, ok)
	}

	// Duplicate push URL across two configured remotes makes URL-valued pushRemote ambiguous -> absent Push.
	ambigURLView := mustParseConfigView(t, config.ScopeLocal, `
[remote "r1"]
	url = file:///srv/shared.git
	fetch = +refs/heads/*:refs/remotes/r1/*
[remote "r2"]
	url = file:///srv/shared.git
	fetch = +refs/heads/*:refs/remotes/r2/*
[branch "topic"]
	pushRemote = file:///srv/shared.git
[push]
	default = current
`)
	ambigCfg, err := repo.TranslateBranchTracking(ambigURLView)
	if err != nil {
		t.Fatalf("TranslateBranchTracking(ambigURL): %v", err)
	}
	if bt, ok := ambigCfg.LookupBranchTracking("topic"); ok || !bt.Push.IsZero() {
		t.Fatalf("ambiguous URL pushRemote = (%+v, %v), want absent Push", bt, ok)
	}

	// Unique pushInsteadOf derived from remote.<r>.url when remote.<r>.pushurl was initially empty.
	derivedPushURLView := mustParseConfigView(t, config.ScopeLocal, `
[url "ssh://push.example.com/"]
	pushInsteadOf = https://fetch.example.com/
[remote "origin"]
	url = https://fetch.example.com/repo.git
	fetch = +refs/heads/*:refs/remotes/origin/*
[branch "topic"]
	pushRemote = ssh://push.example.com/repo.git
[push]
	default = current
`)
	derivedCfg, err := repo.TranslateBranchTracking(derivedPushURLView)
	if err != nil {
		t.Fatalf("TranslateBranchTracking(derivedPushURL): %v", err)
	}
	if bt, ok := derivedCfg.LookupBranchTracking("topic"); !ok || bt.Push.String() != "refs/remotes/origin/topic" {
		t.Fatalf("derivedPushURL topic = (%+v, %v), want refs/remotes/origin/topic", bt, ok)
	}

	// Empty-base [url ""] subsections strip matching prefixes from remote URLs.
	emptyBaseURLView := mustParseConfigView(t, config.ScopeLocal, `
[url ""]
	insteadOf = pfx:
	pushInsteadOf = pushpfx:
[remote "origin"]
	url = pfx:https://example.com/repo.git
	fetch = +refs/heads/*:refs/remotes/origin/*
[remote "pushrem"]
	url = pushpfx:ssh://example.com/pushrepo.git
	fetch = +refs/heads/*:refs/remotes/pushrem/*
[branch "stripped"]
	pushRemote = https://example.com/repo.git
[branch "push-stripped"]
	pushRemote = ssh://example.com/pushrepo.git
[push]
	default = current
`)
	emptyBaseCfg, err := repo.TranslateBranchTracking(emptyBaseURLView)
	if err != nil {
		t.Fatalf("TranslateBranchTracking(emptyBaseURL): %v", err)
	}
	if bt, ok := emptyBaseCfg.LookupBranchTracking("stripped"); !ok || bt.Push.String() != "refs/remotes/origin/stripped" {
		t.Fatalf("stripped = (%+v, %v), want refs/remotes/origin/stripped", bt, ok)
	}
	if bt, ok := emptyBaseCfg.LookupBranchTracking("push-stripped"); !ok || bt.Push.String() != "refs/remotes/pushrem/push-stripped" {
		t.Fatalf("push-stripped = (%+v, %v), want refs/remotes/pushrem/push-stripped", bt, ok)
	}
}

func TestTranslateTrackingLocalDotRemoteReferenceExpansion(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-revision-tracking",
		"REQ-revision-tracking-compose",
	)

	oid := mustSHA1ID(t, 'a')
	refs := stubTrackingRefReader{
		refs: map[reference.Name]reference.Value{
			reference.MustNewName("refs/heads/main"):          reference.MustDirect(oid),
			reference.MustNewName("refs/heads/dup"):           reference.MustDirect(oid),
			reference.MustNewName("refs/tags/dup"):            reference.MustDirect(oid),
			reference.MustNewName("refs/remotes/origin/HEAD"): reference.MustSymbolic(reference.MustNewName("refs/remotes/origin/main")),
			reference.MustNewName("refs/remotes/origin/main"): reference.MustDirect(oid),
			reference.MustNewName("refs/heads/unborn-sym"):    reference.MustSymbolic(reference.MustNewName("refs/heads/missing")),
			reference.MustNewName("refs/heads/cycle-a"):       reference.MustSymbolic(reference.MustNewName("refs/heads/cycle-b")),
			reference.MustNewName("refs/heads/cycle-b"):       reference.MustSymbolic(reference.MustNewName("refs/heads/cycle-a")),
		},
	}

	raw := `
[branch "shorthand-unique"]
	remote = .
	merge = main
[branch "symref-remote"]
	remote = .
	merge = origin
[branch "shorthand-ambiguous"]
	remote = .
	merge = dup
[branch "gone-local"]
	remote = .
	merge = refs/heads/deleted
[branch "unborn-local"]
	remote = .
	merge = unborn-sym
[branch "dangling-or-cycle"]
	remote = .
	merge = cycle-a
`
	view := mustParseConfigView(t, config.ScopeLocal, raw)

	// With References supplied: unique 6-rule match expands to resolved reference Name;
	// ambiguous (2 matches) and missing/unborn/cycle (0 matches) preserve merge[0] verbatim.
	withRefs, err := repo.TranslateTracking(context.Background(), view, repo.TranslateTrackingOptions{
		References: refs,
		Format:     object.SHA1,
	})
	if err != nil {
		t.Fatalf("TranslateTracking(withRefs): %v", err)
	}
	for _, tc := range []struct {
		branch string
		wantUp string
	}{
		{branch: "shorthand-unique", wantUp: "refs/heads/main"},
		{branch: "symref-remote", wantUp: "refs/remotes/origin/main"},
		{branch: "shorthand-ambiguous", wantUp: "dup"},
		{branch: "gone-local", wantUp: "refs/heads/deleted"},
		{branch: "unborn-local", wantUp: "unborn-sym"},
		{branch: "dangling-or-cycle", wantUp: "cycle-a"},
	} {
		bt, ok := withRefs.LookupBranchTracking(tc.branch)
		if !ok || bt.Upstream.String() != tc.wantUp {
			t.Fatalf("withRefs[%s] = (%+v, %v), want Up=%q", tc.branch, bt, ok, tc.wantUp)
		}
	}

	// Without References (nil): merge[0] is preserved verbatim.
	noRefs, err := repo.TranslateBranchTracking(view)
	if err != nil {
		t.Fatalf("TranslateBranchTracking(noRefs): %v", err)
	}
	if bt, ok := noRefs.LookupBranchTracking("shorthand-unique"); !ok || bt.Upstream.String() != "main" {
		t.Fatalf("noRefs[shorthand-unique] = (%+v, %v), want Up=\"main\"", bt, ok)
	}

	// Storage error from References propagates out of TranslateTracking.
	boom := errors.New("disk read error")
	_, err = repo.TranslateTracking(context.Background(), view, repo.TranslateTrackingOptions{
		References: stubTrackingRefReader{err: boom},
	})
	if !errors.Is(err, boom) {
		t.Fatalf("expected storage error propagation, got %v", err)
	}
}

func TestTranslateTrackingInvalidConfigsAndSHA256Refspecs(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-revision-tracking-compose")

	sha1Hex := strings.Repeat("b", 40)
	sha256Hex := strings.Repeat("c", 64)

	// SHA-256 exact OID allowed in fetch refspec and rejected in negative refspec under Format: SHA256.
	sha256FetchView := mustParseConfigView(t, config.ScopeLocal, fmt.Sprintf("[remote \"origin\"]\n\tfetch = %s:refs/remotes/origin/pinned\n", sha256Hex))
	if _, err := repo.TranslateTracking(context.Background(), sha256FetchView, repo.TranslateTrackingOptions{Format: object.SHA256}); err != nil {
		t.Fatalf("SHA-256 exact OID fetch refspec failed: %v", err)
	}
	sha256NegView := mustParseConfigView(t, config.ScopeLocal, fmt.Sprintf("[remote \"origin\"]\n\tfetch = ^%s\n", sha256Hex))
	if _, err := repo.TranslateTracking(context.Background(), sha256NegView, repo.TranslateTrackingOptions{Format: object.SHA256}); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("SHA-256 negative exact OID refspec expected ErrInvalidConfig, got %v", err)
	}

	badConfigs := []string{
		"[branch \"\"]\n\tremote = origin\n",
		"[branch \"main\"]\n\tremote\n",
		"[branch \"main\"]\n\tpushRemote\n",
		"[branch \"main\"]\n\tmerge\n",
		"[remote]\n\tpushDefault\n",
		"[push]\n\tdefault\n",
		"[push]\n\tdefault = SIMPLE\n",
		"[push]\n\tdefault = bogus\n",
		"[url \"https://example.com/\"]\n\tinsteadOf\n",
		"[url \"https://example.com/\"]\n\tpushInsteadOf\n",
		"[url \"\"]\n\tinsteadOf\n",
		"[url \"\"]\n\tpushInsteadOf\n",
		"[remote \"origin\"]\n\turl\n",
		"[remote \"origin\"]\n\tpushurl\n",
		"[remote \"origin\"]\n\tmirror = not-a-bool\n",
		"[remote \"origin\"]\n\tfetch\n",
		"[remote \"origin\"]\n\tpush\n",
		// Invalid fetch refspecs:
		"[remote \"origin\"]\n\tfetch = ^refs/heads/a:refs/remotes/origin/a\n",
		"[remote \"origin\"]\n\tfetch = ^\n",
		fmt.Sprintf("[remote \"origin\"]\n\tfetch = ^%s\n", sha1Hex),
		"[remote \"origin\"]\n\tfetch = ^refs/heads/a..b\n",
		"[remote \"origin\"]\n\tfetch = refs/heads/*\n",
		"[remote \"origin\"]\n\tfetch = refs/heads/*:refs/remotes/origin/main\n",
		"[remote \"origin\"]\n\tfetch = refs/heads/main:refs/remotes/origin/*\n",
		"[remote \"origin\"]\n\tfetch = refs/heads/*/*:refs/remotes/origin/*/*\n",
		"[remote \"origin\"]\n\tfetch = refs/heads/a..b:refs/remotes/origin/a\n",
		"[remote \"origin\"]\n\tfetch = refs/heads/a:refs/remotes/origin/a.lock\n",
		"[remote \"origin\"]\n\tfetch = ::\n",
		// Invalid push refspecs:
		"[remote \"origin\"]\n\tpush =\n",
		"[remote \"origin\"]\n\tpush = refs/heads/main:\n",
		"[remote \"origin\"]\n\tpush = refs/heads/*/*:refs/heads/*/*\n",
		"[remote \"origin\"]\n\tpush = refs/heads/a..b\n",
		"[remote \"origin\"]\n\tpush = refs/heads/a..*:refs/heads/*\n",
		"[remote \"origin\"]\n\tpush = refs/heads/main:refs/heads/a..b\n",
	}

	for _, raw := range badConfigs {
		view := mustParseConfigView(t, config.ScopeLocal, raw)
		_, err := repo.TranslateBranchTracking(view)
		var convErr *config.ConversionError
		if !errors.Is(err, config.ErrInvalidConfig) || !errors.As(err, &convErr) {
			t.Fatalf("TranslateBranchTracking(%q) err = %v, want config.ErrInvalidConfig (*ConversionError)", raw, err)
		}
	}
}

func TestRapidTranslateTracking(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-revision-tracking",
		"REQ-revision-tracking-compose",
	)

	rapid.Check(t, func(rt *rapid.T) {
		remoteName := rapid.SampledFrom([]string{"origin", "upstream", "fork"}).Draw(rt, "remote")
		pushRemoteName := rapid.SampledFrom([]string{"", "origin", "fork"}).Draw(rt, "pushRemote")
		modeRaw := rapid.SampledFrom([]string{"simple", "nothing", "matching", "upstream", "tracking", "current"}).Draw(rt, "pushDefault")
		branch := rapid.StringMatching(`[a-z][a-z0-9-]{0,10}(/[a-z][a-z0-9-]{0,8})?`).Draw(rt, "branch")
		mergeBranch := rapid.SampledFrom([]string{branch, "main", "develop"}).Draw(rt, "mergeBranch")
		hasMerge := rapid.Bool().Draw(rt, "hasMerge")

		var sb strings.Builder
		for _, r := range []string{"origin", "upstream", "fork"} {
			fmt.Fprintf(&sb, "[remote %q]\n\turl = https://example.com/%s.git\n\tfetch = +refs/heads/*:refs/remotes/%s/*\n", r, r, r)
		}
		fmt.Fprintf(&sb, "[push]\n\tdefault = %s\n", modeRaw)
		fmt.Fprintf(&sb, "[branch %q]\n\tremote = %s\n", branch, remoteName)
		if pushRemoteName != "" {
			fmt.Fprintf(&sb, "\tpushRemote = %s\n", pushRemoteName)
		}
		if hasMerge {
			fmt.Fprintf(&sb, "\tmerge = refs/heads/%s\n", mergeBranch)
		}

		src, err := config.Parse([]byte(sb.String()), config.Origin{
			Scope: config.ScopeLocal,
			Kind:  config.OriginKindFile,
			Name:  "rapid.cfg",
		})
		if err != nil {
			rt.Fatalf("Parse: %v", err)
		}
		view, err := config.NewView(src)
		if err != nil {
			rt.Fatalf("NewView: %v", err)
		}

		tc, err := repo.TranslateBranchTracking(&view)
		if err != nil {
			rt.Fatalf("TranslateBranchTracking: %v", err)
		}

		var wantUp string
		if hasMerge {
			wantUp = "refs/remotes/" + remoteName + "/" + mergeBranch
		}
		effPushRemote := remoteName
		if pushRemoteName != "" {
			effPushRemote = pushRemoteName
		}
		curDest := "refs/remotes/" + effPushRemote + "/" + branch

		var wantPush string
		switch modeRaw {
		case "nothing":
			wantPush = ""
		case "matching", "current":
			wantPush = curDest
		case "upstream", "tracking":
			wantPush = wantUp
		case "simple":
			if wantUp != "" && wantUp == curDest {
				wantPush = curDest
			}
		}

		bt, ok := tc.LookupBranchTracking(branch)
		wantOK := wantUp != "" || wantPush != ""
		if ok != wantOK || bt.Upstream.String() != wantUp || bt.Push.String() != wantPush {
			rt.Fatalf("branch=%q remote=%q pushRemote=%q mode=%q merge=%q (hasMerge=%v): got (%+v, %v), want Up=%q Push=%q ok=%v",
				branch, remoteName, pushRemoteName, modeRaw, mergeBranch, hasMerge, bt, ok, wantUp, wantPush, wantOK)
		}

		exported := tc.ExportMap()
		gotExp, okExp := exported.LookupBranchTracking(branch)
		if okExp != wantOK || gotExp != bt {
			rt.Fatalf("ExportMap mismatch: got (%+v, %v), want (%+v, %v)", gotExp, okExp, bt, wantOK)
		}
	})
}
