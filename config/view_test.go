package config_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestViewScopeOrderAndLookups(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-order",
		"REQ-config-lookup",
		"REQ-config-all",
		"REQ-config-key-pattern",
		"REQ-config-value-pattern",
		"REQ-config-pattern-invalid",
		"REQ-config-include-report",
		"REQ-config-precedence",
	)

	userNameKey := config.MustNewKey("user", "", "name")
	coreBareKey := config.MustNewKey("core", "", "bare")

	// Intentionally supply sources out of scope order to verify View sorts
	// system -> global -> local -> worktree while preserving relative
	// order within a scope (REQ-config-order).
	sources := []config.Source{
		{
			Origin:  config.Origin{Scope: config.ScopeWorktree, Kind: config.OriginKindFile, Name: ".git/config.worktree"},
			Entries: []config.Entry{{Key: userNameKey, Value: "wt"}},
		},
		{
			Origin: config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: ".git/config"},
			Entries: []config.Entry{
				{Key: userNameKey, Value: "local"},
				{Key: coreBareKey, Value: "false"},
			},
		},
		{
			Origin:  config.Origin{Scope: config.ScopeGlobal, Kind: config.OriginKindFile, Name: "/home/u/.config/git/config"},
			Entries: []config.Entry{{Key: userNameKey, Value: "xdg"}},
		},
		{
			Origin:  config.Origin{Scope: config.ScopeGlobal, Kind: config.OriginKindFile, Name: "/home/u/.gitconfig"},
			Entries: []config.Entry{{Key: userNameKey, Value: "home"}},
		},
		{
			Origin:  config.Origin{Scope: config.ScopeSystem, Kind: config.OriginKindFile, Name: "/etc/gitconfig"},
			Entries: []config.Entry{{Key: userNameKey, Value: "sys"}},
		},
	}

	view, err := config.NewView(sources...)
	if err != nil {
		t.Fatalf("NewView: %v", err)
	}

	last, ok, _, err := view.Get(userNameKey, config.SelectAllValues())
	if err != nil || !ok {
		t.Fatalf("Get(user.name): ok=%v, err=%v", ok, err)
	}
	if last.Value != "wt" || last.Origin.Scope != config.ScopeWorktree {
		t.Fatalf("Get(user.name) = %+v, want wt in worktree scope", last)
	}

	all, _, err := view.GetAll(userNameKey, config.SelectAllValues())
	if err != nil {
		t.Fatalf("GetAll(user.name): %v", err)
	}
	wantValues := []string{"sys", "xdg", "home", "local", "wt"}
	if len(all) != len(wantValues) {
		t.Fatalf("GetAll len = %d, want %d", len(all), len(wantValues))
	}
	for i, w := range wantValues {
		if all[i].Value != w {
			t.Errorf("all[%d].Value = %q, want %q", i, all[i].Value, w)
		}
	}

	// Value selector with negation (!^wt$) selects "local" as last match.
	notWtSel, err := config.CompileValueSelector(context.Background(), "!^wt$", false, newPOSIXTestCompiler())
	if err != nil {
		t.Fatalf("CompileValueSelector: %v", err)
	}
	prev, ok, _, err := view.Get(userNameKey, notWtSel)
	if err != nil || !ok || prev.Value != "local" {
		t.Fatalf("Get with !^wt$ = (%+v, %v, %v), want local", prev, ok, err)
	}

	// Key-pattern lookup
	byPat, _, err := view.GetByPattern(context.Background(), "^core\\.", config.SelectAllValues(), newPOSIXTestCompiler())
	if err != nil {
		t.Fatalf("GetByPattern: %v", err)
	}
	if len(byPat) != 1 || byPat[0].Key.String() != "core.bare" {
		t.Fatalf("GetByPattern = %+v", byPat)
	}

	// Invalid key in NewView fails with ErrInvalidKey.
	if _, err := config.NewView(config.Source{Entries: []config.Entry{{}}}); !errors.Is(err, config.ErrInvalidKey) {
		t.Fatalf("NewView(invalid entry key) = %v, want ErrInvalidKey", err)
	}
	// NUL byte in struct-constructed Source entry value fails with ErrInvalidConfig.
	if _, err := config.NewView(config.Source{Entries: []config.Entry{{Key: userNameKey, Value: "bad\x00nul"}}}); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("NewView(NUL entry value) = %v, want ErrInvalidConfig", err)
	}

	// Invalid key or pattern Precedence (REQ-config-precedence)
	if _, _, _, err := view.Get(config.Key{}, config.SelectAllValues()); !errors.Is(err, config.ErrInvalidKey) {
		t.Fatalf("Get(invalid key) = %v, want ErrInvalidKey", err)
	}
	if _, _, err := view.GetByPattern(context.Background(), "[unclosed", config.SelectAllValues(), newPOSIXTestCompiler()); !errors.Is(err, config.ErrInvalidPattern) {
		t.Fatalf("GetByPattern(invalid pattern) = %v, want ErrInvalidPattern", err)
	}
	if _, _, err := view.GetByPattern(context.Background(), "^core\\.", config.SelectAllValues(), nil); !errors.Is(err, config.ErrInvalidPattern) || !errors.Is(err, regex.ErrCapabilityUnavailable) {
		t.Fatalf("GetByPattern(nil compiler) = %v, want ErrInvalidPattern wrapping regex.ErrCapabilityUnavailable", err)
	}
	cancCtx, cancel := context.WithCancel(context.Background())
	cancel()
	nilMatcherComp := regex.CompilerFunc(func(_ context.Context, _ string, _ regex.CompileOptions) (regex.Matcher, error) {
		return nil, nil
	})
	if _, _, err := view.GetByPattern(cancCtx, "^core\\.", config.SelectAllValues(), nilMatcherComp); !errors.Is(err, config.ErrInvalidPattern) || !errors.Is(err, regex.ErrCapabilityUnavailable) {
		t.Fatalf("GetByPattern(nil matcher, cancelled) = %v, want ErrInvalidPattern wrapping regex.ErrCapabilityUnavailable", err)
	}
}

func TestViewWithSkipsExpandedViewAndProtectedView(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-protected",
		"REQ-config-protected-includes",
		"REQ-config-include-report",
	)

	safeDirKey := config.MustNewKey("safe", "", "directory")
	globalEntry := config.Entry{
		Key:    safeDirKey,
		Value:  "/trusted/global",
		Origin: config.Origin{Scope: config.ScopeGlobal, Kind: config.OriginKindFile, Name: "/home/u/.gitconfig"},
	}
	repoCondGlobalEntry := config.Entry{
		Key:    safeDirKey,
		Value:  "/from-gitdir-inc",
		Origin: config.Origin{Scope: config.ScopeGlobal, Kind: config.OriginKindFile, Name: "/global/inc"},
	}
	localEntry := config.Entry{
		Key:    safeDirKey,
		Value:  "/repo",
		Origin: config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: "/repo/.git/config"},
	}

	globalSkip := config.SkipRecord{
		Origin:        globalEntry.Origin,
		RequestedPath: "~/missing",
		ResolvedPath:  "/home/u/missing",
		Reason:        config.SkipMissing,
	}
	localSkip := config.SkipRecord{
		Origin:        localEntry.Origin,
		RequestedPath: "../secret",
		ResolvedPath:  "/repo/secret",
		Reason:        config.SkipNotPermitted,
	}

	// 1. NewViewWithSkips clones inputs and ProtectedView filters by Scope.IsProtectedScope().
	entriesIn := []config.Entry{globalEntry, localEntry}
	skipsIn := []config.SkipRecord{globalSkip, localSkip}
	vSkips := config.NewViewWithSkips(entriesIn, skipsIn)
	entriesIn[0].Value = "mutated"
	skipsIn[0].RequestedPath = "mutated"

	gotEntries, gotSkips := vSkips.Entries()
	if len(gotEntries) != 2 || gotEntries[0].Value != "/trusted/global" {
		t.Fatalf("NewViewWithSkips entries = %+v", gotEntries)
	}
	if len(gotSkips) != 2 || gotSkips[0].RequestedPath != "~/missing" {
		t.Fatalf("NewViewWithSkips skips = %+v", gotSkips)
	}

	protUnexpanded := vSkips.ProtectedView()
	protEntries, protSkips := protUnexpanded.Entries()
	if len(protEntries) != 1 || protEntries[0].Value != "/trusted/global" {
		t.Fatalf("ProtectedView(unexpanded) entries = %+v, want only [/trusted/global]", protEntries)
	}
	if len(protSkips) != 1 || protSkips[0].RequestedPath != "~/missing" {
		t.Fatalf("ProtectedView(unexpanded) skips = %+v, want only [~/missing]", protSkips)
	}

	// 2. NewExpandedView preserves explicit protectedEntries/protectedSkips (excluding
	//    repoCondGlobalEntry even though its scope is ScopeGlobal) and clones slices.
	fullSlice := []config.Entry{globalEntry, repoCondGlobalEntry, localEntry}
	fullSkips := []config.SkipRecord{globalSkip, localSkip}
	protSlice := []config.Entry{globalEntry}
	protSkipSlice := []config.SkipRecord{globalSkip}

	expanded := config.NewExpandedView(fullSlice, fullSkips, protSlice, protSkipSlice, true)
	fullSlice[0].Value = "mutated"
	protSlice[0].Value = "mutated"

	allSafe, _, err := expanded.GetAll(safeDirKey, config.SelectAllValues())
	if err != nil || len(allSafe) != 3 {
		t.Fatalf("expanded.GetAll = %+v, err=%v, want 3 entries", allSafe, err)
	}
	protExpanded := expanded.ProtectedView()
	protSafe, pSkips, err := protExpanded.GetAll(safeDirKey, config.SelectAllValues())
	if err != nil || len(protSafe) != 1 || protSafe[0].Value != "/trusted/global" {
		t.Fatalf("expanded.ProtectedView().GetAll = %+v, err=%v, want [/trusted/global]", protSafe, err)
	}
	if len(pSkips) != 1 || pSkips[0].RequestedPath != "~/missing" {
		t.Fatalf("expanded.ProtectedView() skips = %+v", pSkips)
	}
}

func TestViewPrecedenceProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-config-order", "REQ-config-lookup", "REQ-config-all")

	rapid.Check(t, func(rt *rapid.T) {
		k := drawConfigKey(rt, "key")
		scopes := []config.Scope{
			config.ScopeSystem,
			config.ScopeGlobal,
			config.ScopeLocal,
			config.ScopeWorktree,
		}
		var sources []config.Source
		var expectedAll []string
		for _, sc := range scopes {
			if rapid.Bool().Draw(rt, sc.String()+".present") {
				v := drawConfigValue(rt, sc.String()+".val")
				src, err := config.NewValueSource(sc, sc.String(), config.Entry{
					Key:   k,
					Value: v,
				})
				if err != nil {
					rt.Fatalf("NewValueSource: %v", err)
				}
				sources = append(sources, src)
				expectedAll = append(expectedAll, v)
			}
		}

		// Permute sources randomly before passing to NewView.
		shuffled := rapid.Permutation(sources).Draw(rt, "perm")

		view, err := config.NewView(shuffled...)
		if err != nil {
			rt.Fatalf("NewView: %v", err)
		}

		gotLast, ok, _, err := view.Get(k, config.SelectAllValues())
		if err != nil {
			rt.Fatalf("Get: %v", err)
		}
		if len(expectedAll) == 0 {
			if ok {
				rt.Fatalf("expected absent, got %+v", gotLast)
			}
		} else {
			if !ok || gotLast.Value != expectedAll[len(expectedAll)-1] {
				rt.Fatalf("Get = (%q, %v), want %q", gotLast.Value, ok, expectedAll[len(expectedAll)-1])
			}
		}

		gotAll, _, err := view.GetAll(k, config.SelectAllValues())
		if err != nil {
			rt.Fatalf("GetAll: %v", err)
		}
		if len(gotAll) != len(expectedAll) {
			rt.Fatalf("GetAll len = %d, want %d", len(gotAll), len(expectedAll))
		}
		for i, want := range expectedAll {
			if gotAll[i].Value != want {
				rt.Fatalf("gotAll[%d] = %q, want %q", i, gotAll[i].Value, want)
			}
		}
	})
}

func TestViewRegexRuntimeFailureAndCancellationPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-config-precedence", "REQ-config-key-pattern")

	ctx := context.Background()
	cancCtx, cancel := context.WithCancel(ctx)
	cancel()

	src, err := config.NewValueSource(config.ScopeLocal, "mem", config.Entry{
		Key:   config.MustParseKey("core.bare"),
		Value: "true",
	})
	if err != nil {
		t.Fatalf("NewValueSource: %v", err)
	}
	view, err := config.NewView(src)
	if err != nil {
		t.Fatalf("NewView: %v", err)
	}

	errCostly := &regex.PatternTooCostlyError{
		Engine:  "test",
		Dialect: regex.DialectERE,
		Phase:   "match",
		Limit:   "match_steps",
		Bound:   5,
	}
	negatedFailingSel := config.SelectRegexMatcher(regex.NewBooleanMatcher(false, func(_ context.Context, _ string) (bool, error) {
		return false, errCostly
	}), true)

	bareKey := config.MustParseKey("core.bare")
	if _, ok, _, err := view.Get(bareKey, negatedFailingSel); ok || !errors.Is(err, regex.ErrPatternTooCostly) {
		t.Fatalf("Get(negated failing selector) = (ok=%v, err=%v), want ErrPatternTooCostly", ok, err)
	}
	if _, _, err := view.GetAll(bareKey, negatedFailingSel); !errors.Is(err, regex.ErrPatternTooCostly) {
		t.Fatalf("GetAll(negated failing selector) = %v, want ErrPatternTooCostly", err)
	}
	if _, _, err := view.GetByPattern(ctx, "^core\\.", negatedFailingSel, newPOSIXTestCompiler()); !errors.Is(err, regex.ErrPatternTooCostly) {
		t.Fatalf("GetByPattern(negated failing selector) = %v, want ErrPatternTooCostly", err)
	}

	// GetByPattern precedence on cancelled context:
	// - Invalid keyPattern -> ErrInvalidPattern
	// - Valid keyPattern + invalid ValueSelector -> ErrInvalidPattern
	// - Valid keyPattern + valid ValueSelector -> context.Canceled
	if _, _, err := view.GetByPattern(cancCtx, "[unclosed", config.SelectAllValues(), newPOSIXTestCompiler()); !errors.Is(err, config.ErrInvalidPattern) {
		t.Fatalf("GetByPattern(invalid keyPattern, cancelled) = %v, want ErrInvalidPattern", err)
	}
	badSel := config.SelectRegexMatcher(nil, false)
	if _, _, err := view.GetByPattern(cancCtx, "^core\\.", badSel, newPOSIXTestCompiler()); !errors.Is(err, config.ErrInvalidPattern) {
		t.Fatalf("GetByPattern(invalid sel, cancelled) = %v, want ErrInvalidPattern", err)
	}
	if _, _, err := view.GetByPattern(cancCtx, "^core\\.", config.SelectAllValues(), newPOSIXTestCompiler()); !errors.Is(err, context.Canceled) {
		t.Fatalf("GetByPattern(valid, cancelled) = %v, want context.Canceled", err)
	}

	// Runtime error from keyMatcher in GetByPattern is propagated directly.
	failingKeyCompiler := regex.CompilerFunc(func(_ context.Context, _ string, _ regex.CompileOptions) (regex.Matcher, error) {
		return regex.NewBooleanMatcher(true, func(_ context.Context, _ string) (bool, error) {
			return false, errCostly
		}), nil
	})
	if _, _, err := view.GetByPattern(ctx, "^core\\.", config.SelectAllValues(), failingKeyCompiler); !errors.Is(err, regex.ErrPatternTooCostly) {
		t.Fatalf("GetByPattern(failing keyMatcher) = %v, want ErrPatternTooCostly", err)
	}
}

func TestViewGetContextAndLookupEffective(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-lookup",
		"REQ-config-all",
		"REQ-config-value-pattern",
		"REQ-config-protected",
		"REQ-config-protected-includes",
		"REQ-config-protected-context",
		"REQ-config-ssh",
		"REQ-config-include-report",
		"REQ-config-precedence",
	)

	safeDirKey := config.MustNewKey("safe", "", "directory")
	sshKey := config.MustNewKey("core", "", "sshCommand")

	globalSkip := config.SkipRecord{
		Origin:        config.Origin{Scope: config.ScopeGlobal, Kind: config.OriginKindFile, Name: "/home/u/.gitconfig"},
		RequestedPath: "~/missing",
		ResolvedPath:  "/home/u/missing",
		Reason:        config.SkipMissing,
	}
	localSkip := config.SkipRecord{
		Origin:        config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: "/repo/.git/config"},
		RequestedPath: "../secret",
		ResolvedPath:  "/repo/secret",
		Reason:        config.SkipNotPermitted,
	}

	globalSafe := config.Entry{
		Key:    safeDirKey,
		Value:  "/trusted/global",
		Origin: globalSkip.Origin,
	}
	repoCondGlobalSafe := config.Entry{
		Key:    safeDirKey,
		Value:  "/from-gitdir-inc",
		Origin: config.Origin{Scope: config.ScopeGlobal, Kind: config.OriginKindFile, Name: "/global/inc"},
	}
	localSafe := config.Entry{
		Key:    safeDirKey,
		Value:  "/repo",
		Origin: localSkip.Origin,
	}
	localSSH := config.Entry{
		Key:    sshKey,
		Value:  "ssh -i /custom",
		Origin: localSkip.Origin,
	}

	view := config.NewExpandedView(
		[]config.Entry{globalSafe, repoCondGlobalSafe, localSafe, localSSH},
		[]config.SkipRecord{globalSkip, localSkip},
		[]config.Entry{globalSafe},
		[]config.SkipRecord{globalSkip},
		true,
	)

	// 1. Nil context panics on GetContext, GetAllContext, LookupEffectiveContext, LookupAllEffectiveContext.
	var nilCtx context.Context
	for _, fn := range []struct {
		name string
		call func()
	}{
		{"GetContext", func() { _, _, _, _ = view.GetContext(nilCtx, safeDirKey, config.SelectAllValues()) }},
		{"GetAllContext", func() { _, _, _ = view.GetAllContext(nilCtx, safeDirKey, config.SelectAllValues()) }},
		{"LookupEffectiveContext", func() { _, _, _, _ = config.LookupEffectiveContext(nilCtx, view, safeDirKey, config.SelectAllValues()) }},
		{"LookupAllEffectiveContext", func() { _, _, _ = config.LookupAllEffectiveContext(nilCtx, view, safeDirKey, config.SelectAllValues()) }},
	} {
		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			fn.call()
		}()
		if !panicked {
			t.Fatalf("%s did not panic on nil context", fn.name)
		}
	}

	// 2. REQ-config-precedence on already-canceled context:
	//    invalid Key > invalid ValueSelector > context.Canceled, all preserving full v.Skips().
	cancCtx, cancel := context.WithCancel(context.Background())
	cancel()
	badSel := config.SelectRegexMatcher(nil, false)

	if _, ok, skips, err := view.GetContext(cancCtx, config.Key{}, badSel); ok || !errors.Is(err, config.ErrInvalidKey) || len(skips) != 2 {
		t.Fatalf("GetContext(invalid key, badSel, canceled) = (ok=%v, skips=%d, err=%v), want ErrInvalidKey and 2 skips", ok, len(skips), err)
	}
	if _, skips, err := view.GetAllContext(cancCtx, config.Key{}, badSel); !errors.Is(err, config.ErrInvalidKey) || len(skips) != 2 {
		t.Fatalf("GetAllContext(invalid key, badSel, canceled) = (skips=%d, err=%v), want ErrInvalidKey and 2 skips", len(skips), err)
	}
	if _, ok, skips, err := view.GetContext(cancCtx, safeDirKey, badSel); ok || !errors.Is(err, config.ErrInvalidPattern) || len(skips) != 2 {
		t.Fatalf("GetContext(valid key, badSel, canceled) = (ok=%v, skips=%d, err=%v), want ErrInvalidPattern and 2 skips", ok, len(skips), err)
	}
	if _, skips, err := view.GetAllContext(cancCtx, safeDirKey, badSel); !errors.Is(err, config.ErrInvalidPattern) || len(skips) != 2 {
		t.Fatalf("GetAllContext(valid key, badSel, canceled) = (skips=%d, err=%v), want ErrInvalidPattern and 2 skips", len(skips), err)
	}
	if _, ok, skips, err := view.GetContext(cancCtx, safeDirKey, config.SelectAllValues()); ok || !errors.Is(err, context.Canceled) || len(skips) != 2 {
		t.Fatalf("GetContext(valid, canceled) = (ok=%v, skips=%d, err=%v), want context.Canceled and 2 skips", ok, len(skips), err)
	}
	if _, skips, err := view.GetAllContext(cancCtx, safeDirKey, config.SelectAllValues()); !errors.Is(err, context.Canceled) || len(skips) != 2 {
		t.Fatalf("GetAllContext(valid, canceled) = (skips=%d, err=%v), want context.Canceled and 2 skips", len(skips), err)
	}

	// Same precedence on LookupEffectiveContext and LookupAllEffectiveContext for both protected and ordinary keys.
	if _, _, skips, err := config.LookupEffectiveContext(cancCtx, view, config.Key{}, badSel); !errors.Is(err, config.ErrInvalidKey) || len(skips) != 2 {
		t.Fatalf("LookupEffectiveContext(invalid key) = (skips=%d, err=%v)", len(skips), err)
	}
	if _, skips, err := config.LookupAllEffectiveContext(cancCtx, view, config.Key{}, badSel); !errors.Is(err, config.ErrInvalidKey) || len(skips) != 2 {
		t.Fatalf("LookupAllEffectiveContext(invalid key) = (skips=%d, err=%v)", len(skips), err)
	}
	for _, k := range []config.Key{safeDirKey, sshKey} {
		if _, _, skips, err := config.LookupEffectiveContext(cancCtx, view, k, badSel); !errors.Is(err, config.ErrInvalidPattern) || len(skips) != 2 {
			t.Fatalf("LookupEffectiveContext(%s, badSel, canceled) = (skips=%d, err=%v), want ErrInvalidPattern and 2 skips", k, len(skips), err)
		}
		if _, skips, err := config.LookupAllEffectiveContext(cancCtx, view, k, badSel); !errors.Is(err, config.ErrInvalidPattern) || len(skips) != 2 {
			t.Fatalf("LookupAllEffectiveContext(%s, badSel, canceled) = (skips=%d, err=%v), want ErrInvalidPattern and 2 skips", k, len(skips), err)
		}
		if _, _, skips, err := config.LookupEffectiveContext(cancCtx, view, k, config.SelectAllValues()); !errors.Is(err, context.Canceled) || len(skips) != 2 {
			t.Fatalf("LookupEffectiveContext(%s, valid, canceled) = (skips=%d, err=%v), want context.Canceled and 2 skips", k, len(skips), err)
		}
		if _, skips, err := config.LookupAllEffectiveContext(cancCtx, view, k, config.SelectAllValues()); !errors.Is(err, context.Canceled) || len(skips) != 2 {
			t.Fatalf("LookupAllEffectiveContext(%s, valid, canceled) = (skips=%d, err=%v), want context.Canceled and 2 skips", k, len(skips), err)
		}
	}

	// 3. Caller ctx propagation and mid-lookup context cancellation during regex ValueMatcher evaluation.
	type ctxTokenKey struct{}
	valCtx := context.WithValue(context.Background(), ctxTokenKey{}, "caller-ctx-token")
	ctxCheckingSel := config.SelectRegexMatcher(regex.NewBooleanMatcher(true, func(mCtx context.Context, val string) (bool, error) {
		if mCtx.Value(ctxTokenKey{}) != "caller-ctx-token" {
			return false, errors.New("caller ctx was not threaded to ValueSelector.MatchEntry")
		}
		return val == "/repo", nil
	}), false)
	if got, ok, _, err := view.GetContext(valCtx, safeDirKey, ctxCheckingSel); err != nil || !ok || got.Value != "/repo" {
		t.Fatalf("GetContext(valCtx) = (%+v, ok=%v, err=%v), want /repo", got, ok, err)
	}
	if gotAll, _, err := view.GetAllContext(valCtx, safeDirKey, ctxCheckingSel); err != nil || len(gotAll) != 1 || gotAll[0].Value != "/repo" {
		t.Fatalf("GetAllContext(valCtx) = (%+v, err=%v), want [/repo]", gotAll, err)
	}

	midCtx1, midCancel1 := context.WithCancel(context.Background())
	calls1 := 0
	cancelingMatcher1 := regex.NewBooleanMatcher(true, func(mCtx context.Context, _ string) (bool, error) {
		calls1++
		midCancel1()
		return true, mCtx.Err()
	})
	if _, ok, skips, err := view.GetContext(midCtx1, safeDirKey, config.SelectRegexMatcher(cancelingMatcher1, false)); ok || !errors.Is(err, context.Canceled) || calls1 != 1 || len(skips) != 2 {
		t.Fatalf("GetContext mid-cancel = (ok=%v, calls=%d, skips=%d, err=%v)", ok, calls1, len(skips), err)
	}

	midCtx2, midCancel2 := context.WithCancel(context.Background())
	calls2 := 0
	cancelingMatcher2 := regex.NewBooleanMatcher(true, func(_ context.Context, _ string) (bool, error) {
		calls2++
		midCancel2()
		return true, nil
	})
	if entries, skips, err := view.GetAllContext(midCtx2, safeDirKey, config.SelectRegexMatcher(cancelingMatcher2, false)); entries != nil || !errors.Is(err, context.Canceled) || calls2 != 1 || len(skips) != 2 {
		t.Fatalf("GetAllContext mid-cancel = (entries=%+v, calls=%d, skips=%d, err=%v)", entries, calls2, len(skips), err)
	}

	// 4. LookupEffective / LookupAllEffective protected vs ordinary keys + v.Skips() preservation.
	effSafe, ok, skips, err := config.LookupEffective(view, safeDirKey, config.SelectAllValues())
	if err != nil || !ok || effSafe.Value != "/trusted/global" || len(skips) != 2 {
		t.Fatalf("LookupEffective(safe.directory) = (%+v, ok=%v, skips=%+v, err=%v), want /trusted/global with 2 skips", effSafe, ok, skips, err)
	}
	effAllSafe, skips, err := config.LookupAllEffective(view, safeDirKey, config.SelectAllValues())
	if err != nil || len(effAllSafe) != 1 || effAllSafe[0].Value != "/trusted/global" || len(skips) != 2 {
		t.Fatalf("LookupAllEffective(safe.directory) = (%+v, skips=%+v, err=%v), want [/trusted/global] with 2 skips", effAllSafe, skips, err)
	}

	effSSH, ok, skips, err := config.LookupEffective(view, sshKey, config.SelectAllValues())
	if err != nil || !ok || effSSH.Value != "ssh -i /custom" || len(skips) != 2 {
		t.Fatalf("LookupEffective(core.sshCommand) = (%+v, ok=%v, skips=%+v, err=%v), want local sshCommand with 2 skips", effSSH, ok, skips, err)
	}
	effAllSSH, skips, err := config.LookupAllEffective(view, sshKey, config.SelectAllValues())
	if err != nil || len(effAllSSH) != 1 || effAllSSH[0].Value != "ssh -i /custom" || len(skips) != 2 {
		t.Fatalf("LookupAllEffective(core.sshCommand) = (%+v, skips=%+v, err=%v), want [ssh -i /custom] with 2 skips", effAllSSH, skips, err)
	}
}

func TestLookupEffectiveRapidProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-protected",
		"REQ-config-ssh",
		"REQ-config-include-report",
	)

	candidateKeys := []string{
		"safe.directory",
		"safe.bareRepository",
		"uploadpack.packObjectsHook",
		"init.templateDir",
		"safe.other",
		"safe.sub.directory",
		"core.sshCommand",
		"core.bare",
		"user.name",
	}
	scopes := []config.Scope{
		config.ScopeSystem,
		config.ScopeGlobal,
		config.ScopeLocal,
		config.ScopeWorktree,
	}

	rapid.Check(t, func(rt *rapid.T) {
		keyStr := rapid.SampledFrom(candidateKeys).Draw(rt, "key")
		k := config.MustParseKey(keyStr)

		var entries []config.Entry
		var skips []config.SkipRecord
		var expectedProtected []string
		var expectedFull []string

		for _, sc := range scopes {
			if rapid.Bool().Draw(rt, sc.String()+".skip") {
				skips = append(skips, config.SkipRecord{
					Origin:        config.Origin{Scope: sc, Kind: config.OriginKindFile, Name: sc.String()},
					RequestedPath: "inc",
					ResolvedPath:  "/inc",
					Reason:        config.SkipMissing,
				})
			}
			if rapid.Bool().Draw(rt, sc.String()+".present") {
				val := rapid.StringMatching(`[a-z0-9/._-]{1,16}`).Draw(rt, sc.String()+".val")
				entries = append(entries, config.Entry{
					Key:    k,
					Value:  val,
					Origin: config.Origin{Scope: sc, Kind: config.OriginKindValue, Name: sc.String()},
				})
				expectedFull = append(expectedFull, val)
				if sc.IsProtectedScope() {
					expectedProtected = append(expectedProtected, val)
				}
			}
		}

		view := config.NewViewWithSkips(entries, skips)
		wantSlice := expectedFull
		if config.IsProtectedKey(k) {
			wantSlice = expectedProtected
		}

		gotLast, ok, gotSkips, err := config.LookupEffective(view, k, config.SelectAllValues())
		if err != nil {
			rt.Fatalf("LookupEffective: %v", err)
		}
		if len(gotSkips) != len(skips) {
			rt.Fatalf("LookupEffective skips len = %d, want %d", len(gotSkips), len(skips))
		}
		if len(wantSlice) == 0 {
			if ok {
				rt.Fatalf("LookupEffective(%s) = (%+v, true), want absent", k, gotLast)
			}
		} else if !ok || gotLast.Value != wantSlice[len(wantSlice)-1] {
			rt.Fatalf("LookupEffective(%s) = (%q, %v), want %q", k, gotLast.Value, ok, wantSlice[len(wantSlice)-1])
		}

		gotAll, gotAllSkips, err := config.LookupAllEffective(view, k, config.SelectAllValues())
		if err != nil {
			rt.Fatalf("LookupAllEffective: %v", err)
		}
		if len(gotAllSkips) != len(skips) {
			rt.Fatalf("LookupAllEffective skips len = %d, want %d", len(gotAllSkips), len(skips))
		}
		if len(gotAll) != len(wantSlice) {
			rt.Fatalf("LookupAllEffective(%s) len = %d, want %d", k, len(gotAll), len(wantSlice))
		}
		for i, want := range wantSlice {
			if gotAll[i].Value != want {
				rt.Fatalf("LookupAllEffective(%s)[%d] = %q, want %q", k, i, gotAll[i].Value, want)
			}
		}
	})
}
