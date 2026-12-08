package repo_test

import (
	"errors"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/syntax/gitdate"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestParseEntryExpiryDate(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-expiry",
		"REQ-config-expiry-invalid",
		"REQ-config-conversion-origin",
		"REQ-config-expiry-shared",
	)

	now := time.Unix(1700000000, 0).UTC()
	orig := config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: ".git/config", Line: 9}
	key := config.MustParseKey("gc.reflogexpire")

	t.Run("SpecialAndAnchorValues", func(t *testing.T) {
		t.Parallel()
		for _, s := range []string{"never", "Never", "NEVER", "false"} {
			c, err := repo.ParseEntryExpiryDate(config.Entry{Key: key, Value: s, Origin: orig}, now)
			if err != nil {
				t.Fatalf("ParseEntryExpiryDate(%q) unexpected error: %v", s, err)
			}
			if c.Kind != gitdate.ExpiryNever || c.WorktreePruneUnix() != 0 {
				t.Fatalf("ParseEntryExpiryDate(%q) = %+v", s, c)
			}
		}
		for _, s := range []string{"now", "all"} {
			c, err := repo.ParseEntryExpiryDate(config.Entry{Key: key, Value: s, Origin: orig}, now)
			if err != nil {
				t.Fatalf("ParseEntryExpiryDate(%q) unexpected error: %v", s, err)
			}
			if c.Kind != gitdate.ExpiryAll || c.WorktreePruneUnix() != math.MaxInt64 {
				t.Fatalf("ParseEntryExpiryDate(%q) = %+v", s, c)
			}
		}
		cNowCap, err := repo.ParseEntryExpiryDate(config.Entry{Key: key, Value: "Now", Origin: orig}, now)
		if err != nil {
			t.Fatalf("ParseEntryExpiryDate(\"Now\") unexpected error: %v", err)
		}
		if cNowCap.Kind != gitdate.ExpiryInstant || cNowCap.Unix != 1700000000 {
			t.Fatalf("ParseEntryExpiryDate(\"Now\") = %+v, want instant 1700000000", cNowCap)
		}

		for _, tc := range []struct {
			input string
			want  int64
		}{
			{"@1700000000", 1700000000},
			{"@0", 0},
			{"@100", 100},
			{"@1", 1},
			{"@0 +0000", 0},
			{"2.weeks.ago", 1698790400},
			{"yesterday", 1699913600},
			{"2023-11-14T22:13:20Z", 1700000000},
			{"Tue, 14 Nov 2023 22:13:20 +0000", 1700000000},
		} {
			c, err := repo.ParseEntryExpiryDate(config.Entry{Key: key, Value: tc.input, Origin: orig}, now)
			if err != nil {
				t.Fatalf("ParseEntryExpiryDate(%q) unexpected error: %v", tc.input, err)
			}
			if c.Kind != gitdate.ExpiryInstant || c.Unix != tc.want || c.WorktreePruneUnix() != tc.want {
				t.Fatalf("ParseEntryExpiryDate(%q) = %+v, want instant %d", tc.input, c, tc.want)
			}
		}
	})

	t.Run("InvalidExpiryInputs", func(t *testing.T) {
		t.Parallel()
		_, valuelessErr := repo.ParseEntryExpiryDate(config.Entry{Key: key, Valueless: true, Origin: orig}, now)
		if !errors.Is(valuelessErr, config.ErrInvalidConfig) {
			t.Fatalf("ParseEntryExpiryDate(valueless) = %v, want ErrInvalidConfig", valuelessErr)
		}
		var valConvErr *config.ConversionError
		if !errors.As(valuelessErr, &valConvErr) || !valConvErr.Valueless || valConvErr.Key != key || valConvErr.Origin != orig || valConvErr.Type != "expiry-date" {
			t.Fatalf("ParseEntryExpiryDate(valueless) ConversionError = %+v", valConvErr)
		}

		zeroNowErr := func() error {
			_, err := repo.ParseEntryExpiryDate(config.Entry{Key: key, Value: "2.weeks.ago", Origin: orig}, time.Time{})
			return err
		}()
		if !errors.Is(zeroNowErr, config.ErrInvalidConfig) || !errors.Is(zeroNowErr, gitdate.ErrInvalidDate) {
			t.Fatalf("ParseEntryExpiryDate(zero now) = %v, want ErrInvalidConfig wrapping ErrInvalidDate", zeroNowErr)
		}

		for _, bad := range []string{"", "abc", "False", "ALL", "---"} {
			_, err := repo.ParseEntryExpiryDate(config.Entry{Key: key, Value: bad, Origin: orig}, now)
			if !errors.Is(err, config.ErrInvalidConfig) || !errors.Is(err, gitdate.ErrInvalidDate) {
				t.Fatalf("ParseEntryExpiryDate(%q) = %v, want ErrInvalidConfig wrapping ErrInvalidDate", bad, err)
			}
			var convErr *config.ConversionError
			if !errors.As(err, &convErr) || convErr.Key != key || convErr.Origin != orig || convErr.Type != "expiry-date" || convErr.Value != bad {
				t.Fatalf("ParseEntryExpiryDate(%q) ConversionError = %+v", bad, convErr)
			}
		}
	})
}

func TestReflogExpiryScheduleForRef(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-config-expiry-shared")

	defExp := gitdate.ExpiryCutoff{Kind: gitdate.ExpiryInstant, Unix: 1000}
	defUnreach := gitdate.ExpiryCutoff{Kind: gitdate.ExpiryInstant, Unix: 500}
	never := gitdate.ExpiryCutoff{Kind: gitdate.ExpiryNever}

	sched := repo.ReflogExpirySchedule{
		DefaultExpire:            defExp,
		DefaultExpireUnreachable: defUnreach,
		Rules: []repo.ReflogExpiryRule{
			{
				Pattern:           "refs/heads/release/*",
				Matcher:           pattern.Func(func(s string) bool { return strings.HasPrefix(s, "refs/heads/release/") }),
				Expire:            never,
				ExpireUnreachable: gitdate.ExpiryCutoff{Kind: gitdate.ExpiryAll},
			},
			{
				Pattern:           "refs/heads/*",
				Matcher:           pattern.Func(func(s string) bool { return strings.HasPrefix(s, "refs/heads/") }),
				Expire:            gitdate.ExpiryCutoff{Kind: gitdate.ExpiryInstant, Unix: 2000},
				ExpireUnreachable: never,
			},
			{
				// Nil Matcher falls back to exact Pattern equality.
				Pattern:           "refs/stash",
				Expire:            never,
				ExpireUnreachable: never,
			},
		},
	}

	tagExp, tagUnreach := sched.ForRef(reference.MustNewName("refs/tags/v1.0.0"))
	if tagExp != defExp || tagUnreach != defUnreach {
		t.Fatalf("ForRef(tags/v1.0.0) = (%+v, %+v), want (%+v, %+v)", tagExp, tagUnreach, defExp, defUnreach)
	}

	stashExp, stashUnreach := sched.ForRef(reference.MustNewName("refs/stash"))
	if stashExp != never || stashUnreach != never {
		t.Fatalf("ForRef(refs/stash) = (%+v, %+v), want (never, never)", stashExp, stashUnreach)
	}

	relExp, relUnreach := sched.ForRef(reference.MustNewName("refs/heads/release/1.0"))
	if relExp != never || relUnreach.Kind != gitdate.ExpiryAll {
		t.Fatalf("ForRef(refs/heads/release/1.0) = (%+v, %+v), want (never, all)", relExp, relUnreach)
	}

	mainExp, mainUnreach := sched.ForRef(reference.MustNewName("refs/heads/main"))
	if mainExp.Unix != 2000 || mainUnreach != never {
		t.Fatalf("ForRef(refs/heads/main) = (%+v, %+v), want (2000, never)", mainExp, mainUnreach)
	}
}

func TestTranslateReflogExpiry(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-expiry",
		"REQ-config-expiry-invalid",
		"REQ-config-conversion-origin",
		"REQ-config-expiry-shared",
	)

	now := time.Unix(1700000000, 0).UTC()

	// Missing evaluation instant fails with ErrInvalidConfig even when using defaults.
	if _, err := repo.TranslateReflogExpiry(nil, time.Time{}); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("TranslateReflogExpiry(nil, zero) err = %v, want ErrInvalidConfig", err)
	}

	// Direct ResolveExpirySetting checks: invalid caller key, subsection lookup, and invalid defaultSpec.
	if _, err := repo.ResolveExpirySetting(nil, "", "", "pruneExpire", "2.weeks.ago", now); !errors.Is(err, config.ErrInvalidKey) {
		t.Fatalf("ResolveExpirySetting(empty section) err = %v, want ErrInvalidKey", err)
	}
	if _, err := repo.ResolveExpirySetting(nil, "gc", "", "pruneExpire", "bogus-default", now); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("ResolveExpirySetting(bogus defaultSpec) err = %v, want ErrInvalidConfig", err)
	}
	subView := mustParseConfigView(t, config.ScopeLocal, "[gc \"refs/heads/*\"]\n\treflogExpire = never\n")
	if subCut, err := repo.ResolveExpirySetting(subView, "gc", "refs/heads/*", "reflogExpire", "30.days.ago", now); err != nil || subCut.Kind != gitdate.ExpiryNever {
		t.Fatalf("ResolveExpirySetting(subsection) = (%+v, %v), want ExpiryNever", subCut, err)
	}

	defSched, err := repo.TranslateReflogExpiry(nil, now)
	if err != nil {
		t.Fatalf("TranslateReflogExpiry(nil): %v", err)
	}
	want30d := now.Unix() - 30*24*3600
	want90d := now.Unix() - 90*24*3600
	if defSched.DefaultExpire.Kind != gitdate.ExpiryInstant || defSched.DefaultExpire.Unix != want90d {
		t.Fatalf("default reflogExpire = %+v, want Instant(%d)", defSched.DefaultExpire, want90d)
	}
	if defSched.DefaultExpireUnreachable.Kind != gitdate.ExpiryInstant || defSched.DefaultExpireUnreachable.Unix != want30d {
		t.Fatalf("default reflogExpireUnreachable = %+v, want Instant(%d)", defSched.DefaultExpireUnreachable, want30d)
	}
	if sExp, sUnreach := defSched.ForRef(reference.MustNewName("refs/stash")); sExp.Kind != gitdate.ExpiryNever || sUnreach.Kind != gitdate.ExpiryNever {
		t.Fatalf("default ForRef(refs/stash) = (%+v, %+v), want (never, never)", sExp, sUnreach)
	}

	reflogView := mustParseConfigView(t, config.ScopeLocal, `
[gc "refs/heads/*"]
	reflogExpire = 14.days.ago
[gc "refs/heads/release/*"]
	reflogExpire = 7.days.ago
[gc "refs/heads/*"]
	reflogExpireUnreachable = now
[gc "refs/tags/*"]
	reflogExpireUnreachable = now
`)
	sched, err := repo.TranslateReflogExpiry(reflogView, now)
	if err != nil {
		t.Fatalf("TranslateReflogExpiry: %v", err)
	}
	if stashExp, stashUnreach := sched.ForRef(reference.MustNewName("refs/stash")); stashExp.Kind != gitdate.ExpiryNever || stashUnreach.Kind != gitdate.ExpiryNever {
		t.Fatalf("ForRef(refs/stash) = (%+v, %+v), want (never, never)", stashExp, stashUnreach)
	}
	// Exact pattern "refs/heads/*" coalesced at its first-seen position (before "refs/heads/release/*").
	relExp, relUnreach := sched.ForRef(reference.MustNewName("refs/heads/release/1.0"))
	if relExp.Kind != gitdate.ExpiryInstant || relExp.Unix != now.Unix()-14*24*3600 || relUnreach.Kind != gitdate.ExpiryAll {
		t.Fatalf("ForRef(refs/heads/release/1.0) = (%+v, %+v), want (14d, all)", relExp, relUnreach)
	}
	// Single-slot pattern rule [gc "refs/tags/*"] leaves unset reflogExpire at ExpiryNever.
	tagExp, tagUnreach := sched.ForRef(reference.MustNewName("refs/tags/v1"))
	if tagExp.Kind != gitdate.ExpiryNever || tagUnreach.Kind != gitdate.ExpiryAll {
		t.Fatalf("ForRef(refs/tags/v1) = (%+v, %+v), want (never, all)", tagExp, tagUnreach)
	}

	// Broad [gc "refs/*"] precedes trailing unconfigured refs/stash fallback.
	broadView := mustParseConfigView(t, config.ScopeLocal, `
[gc "refs/*"]
	reflogExpire = all
	reflogExpireUnreachable = all
`)
	broadSched, err := repo.TranslateReflogExpiry(broadView, now)
	if err != nil {
		t.Fatalf("TranslateReflogExpiry(broad): %v", err)
	}
	if bExp, bUnreach := broadSched.ForRef(reference.MustNewName("refs/stash")); bExp.Kind != gitdate.ExpiryAll || bUnreach.Kind != gitdate.ExpiryAll {
		t.Fatalf("broad ForRef(refs/stash) = (%+v, %+v), want (all, all)", bExp, bUnreach)
	}

	// Explicit [gc "refs/stash"] configures refs/stash directly without duplicate fallback.
	explicitStashView := mustParseConfigView(t, config.ScopeLocal, `
[gc "refs/stash"]
	reflogExpire = 7.days.ago
`)
	stashSched, err := repo.TranslateReflogExpiry(explicitStashView, now)
	if err != nil {
		t.Fatalf("TranslateReflogExpiry(explicit stash): %v", err)
	}
	if len(stashSched.Rules) != 1 {
		t.Fatalf("len(stashSched.Rules) = %d, want 1", len(stashSched.Rules))
	}
	if stExp, stUnreach := stashSched.ForRef(reference.MustNewName("refs/stash")); stExp.Unix != now.Unix()-7*24*3600 || stUnreach.Kind != gitdate.ExpiryNever {
		t.Fatalf("explicit ForRef(refs/stash) = (%+v, %+v)", stExp, stUnreach)
	}

	// Invalid expiry value in default or pattern rule fails with *config.ConversionError.
	for _, raw := range []string{
		"[gc]\n\treflogExpire = bogus\n",
		"[gc]\n\treflogExpireUnreachable\n",
		"[gc \"refs/heads/*\"]\n\treflogExpire = bogus\n",
	} {
		badView := mustParseConfigView(t, config.ScopeLocal, raw)
		_, err := repo.TranslateReflogExpiry(badView, now)
		if !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("TranslateReflogExpiry(%q) err = %v, want ErrInvalidConfig", raw, err)
		}
	}
}

func TestRapidReflogExpiryProperties(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-expiry",
		"REQ-config-expiry-shared",
	)

	now := time.Unix(1700000000, 0).UTC()
	orig := config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: "rapid.cfg", Line: 3}
	key := config.MustParseKey("gc.reflogexpire")

	drawCutoff := func(t *rapid.T, label string) gitdate.ExpiryCutoff {
		kind := rapid.SampledFrom([]gitdate.ExpiryKind{
			gitdate.ExpiryInstant,
			gitdate.ExpiryNever,
			gitdate.ExpiryAll,
		}).Draw(t, label+".kind")
		unix := rapid.Int64Range(0, 2_000_000_000).Draw(t, label+".unix")
		return gitdate.ExpiryCutoff{Kind: kind, Unix: unix}
	}

	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.IntRange(1, 500).Draw(rt, "n")
		unitIdx := rapid.IntRange(0, 4).Draw(rt, "unitIdx")
		units := []string{"seconds", "minutes", "hours", "days", "weeks"}
		mults := []int64{1, 60, 3600, 86400, 7 * 86400}
		sep := rapid.SampledFrom([]string{".", " "}).Draw(rt, "sep")

		expr := strconv.Itoa(n) + sep + units[unitIdx] + sep + "ago"
		c, err := repo.ParseEntryExpiryDate(config.Entry{Key: key, Value: expr, Origin: orig}, now)
		if err != nil {
			rt.Fatalf("ParseEntryExpiryDate(%q) unexpected error: %v", expr, err)
		}
		wantUnix := now.Unix() - int64(n)*mults[unitIdx]
		if c.Kind != gitdate.ExpiryInstant || c.Unix != wantUnix {
			rt.Fatalf("ParseEntryExpiryDate(%q) = %+v, want instant %d", expr, c, wantUnix)
		}

		defExp := drawCutoff(rt, "defExp")
		defUnreach := drawCutoff(rt, "defUnreach")
		branchSeg := rapid.StringMatching(`[a-z]{1,6}`).Draw(rt, "branch")
		refName := reference.MustNewName("refs/heads/" + branchSeg)

		nRules := rapid.IntRange(0, 6).Draw(rt, "nRules")
		rules := make([]repo.ReflogExpiryRule, nRules)
		wantExp := defExp
		wantUnreach := defUnreach
		matchedFirst := false

		for i := range nRules {
			patKind := rapid.IntRange(0, 3).Draw(rt, "patKind")
			var pat string
			var matcher pattern.Matcher
			matches := false
			switch patKind {
			case 0:
				pat = refName.String()
				matches = true
			case 1:
				pat = "refs/heads/*"
				matcher = pattern.Func(func(s string) bool { return strings.HasPrefix(s, "refs/heads/") })
				matches = true
			case 2:
				pat = "refs/*"
				matcher = pattern.Func(func(s string) bool { return strings.HasPrefix(s, "refs/") })
				matches = true
			default:
				pat = "refs/tags/*"
				matcher = pattern.Func(func(s string) bool { return strings.HasPrefix(s, "refs/tags/") })
				matches = false
			}
			exp := drawCutoff(rt, "ruleExp")
			unreach := drawCutoff(rt, "ruleUnreach")

			rules[i] = repo.ReflogExpiryRule{
				Pattern:           pat,
				Matcher:           matcher,
				Expire:            exp,
				ExpireUnreachable: unreach,
			}
			if matches && !matchedFirst {
				matchedFirst = true
				wantExp = exp
				wantUnreach = unreach
			}
		}

		sched := repo.ReflogExpirySchedule{
			DefaultExpire:            defExp,
			DefaultExpireUnreachable: defUnreach,
			Rules:                    rules,
		}
		gotExp, gotUnreach := sched.ForRef(refName)
		if gotExp != wantExp || gotUnreach != wantUnreach {
			rt.Fatalf("ForRef(%s) = (%+v, %+v), want (%+v, %+v)", refName, gotExp, gotUnreach, wantExp, wantUnreach)
		}
	})
}
