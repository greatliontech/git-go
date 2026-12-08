package repo_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/host"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func mustParseIdentityView(t *testing.T, scope config.Scope, raw string) *config.View {
	t.Helper()
	src, err := config.Parse([]byte(raw), config.Origin{
		Scope: scope,
		Kind:  config.OriginKindFile,
		Name:  "test.cfg",
	})
	if err != nil {
		t.Fatalf("Parse(%q): %v", raw, err)
	}
	v, err := config.NewView(src)
	if err != nil {
		t.Fatalf("NewView: %v", err)
	}
	return &v
}

func TestIdentityResolverPrecedenceAndFieldSanitization(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-config-identity",
		"REQ-config-identity-error",
		"REQ-host-clock",
		"REQ-host-like-git-variables",
	)

	fixedNow := time.Date(2026, 11, 9, 15, 30, 0, 0, time.FixedZone("EET", 2*3600))
	clock := func() time.Time { return fixedNow }

	// 1. StaticIdentityResolver fails with *NoIdentityError when no explicit or default identity is configured.
	emptyResolver := repo.StaticIdentityResolver(opt.Unset[object.Identity](), clock)
	_, err := emptyResolver.ResolveIdentity(repo.IdentityResolveRequest{
		Operation: "commit",
		Role:      repo.RoleAuthor,
	})
	if !errors.Is(err, repo.ErrNoIdentity) {
		t.Fatalf("StaticIdentityResolver(unset) err = %v, want ErrNoIdentity", err)
	}
	var noIdent *repo.NoIdentityError
	if !errors.As(err, &noIdent) || noIdent.Operation != "commit" || noIdent.Role != repo.RoleAuthor {
		t.Fatalf("NoIdentityError = %+v", noIdent)
	}

	// 2. StaticIdentityResolver copies defaultIdent at construction and fills When from explicit When or Clock.
	defIdent := object.Identity{Name: "Default User", Email: "default@example.com"}
	staticRes := repo.StaticIdentityResolver(opt.Of(defIdent), clock)
	defIdent.Name = "Mutated After Construction"

	gotStatic, err := staticRes.ResolveIdentity(repo.IdentityResolveRequest{
		Operation: "commit",
		Role:      repo.RoleCommitter,
	})
	if err != nil {
		t.Fatalf("StaticIdentityResolver default: %v", err)
	}
	if gotStatic.Name != "Default User" || gotStatic.Email != "default@example.com" || gotStatic.When.Seconds != fixedNow.Unix() || gotStatic.When.OffsetMinutes != 120 {
		t.Fatalf("gotStatic = %+v", gotStatic)
	}

	explicitWhen := time.Date(2025, 4, 5, 6, 7, 8, 0, time.FixedZone("UTC-3", -3*3600))
	gotExplicitWhen, err := staticRes.ResolveIdentity(repo.IdentityResolveRequest{
		Operation: "commit",
		Role:      repo.RoleCommitter,
		When:      explicitWhen,
	})
	if err != nil || gotExplicitWhen.When.Seconds != explicitWhen.Unix() || gotExplicitWhen.When.OffsetMinutes != -180 {
		t.Fatalf("gotExplicitWhen = (%+v, %v)", gotExplicitWhen, err)
	}

	// 3. LikeGitIdentityResolver precedence:
	// Explicit override > GIT_AUTHOR_*/GIT_COMMITTER_* > author.*/committer.* > user.* > DefaultIdentity > FallbackIdentity.
	view := mustParseIdentityView(t, config.ScopeGlobal, `
[user]
	name = " ,; User Name <> "
	email = " <user@example.com> "
[author]
	name = Author Config
	email = author-cfg@example.com
[committer]
	name = Committer Config
	email = committer-cfg@example.com
`)
	hostEnv := host.NewEnvironment(host.EnvironmentOptions{
		Clock:            clock,
		FallbackUserName: "Fallback User",
		FallbackEmail:    "fallback@example.com",
	})
	resolver := repo.LikeGitIdentityResolver(repo.LikeGitIdentityOptions{
		Environment: hostEnv,
		ConfigView:  view,
	})

	gotAuthor, err := resolver.ResolveIdentity(repo.IdentityResolveRequest{
		Operation: "commit",
		Role:      repo.RoleAuthor,
	})
	if err != nil || gotAuthor.Name != "Author Config" || gotAuthor.Email != "author-cfg@example.com" {
		t.Fatalf("ResolveIdentity(RoleAuthor) = (%+v, %v)", gotAuthor, err)
	}

	gotCommitter, err := resolver.ResolveIdentity(repo.IdentityResolveRequest{
		Operation: "commit",
		Role:      repo.RoleCommitter,
	})
	if err != nil || gotCommitter.Name != "Committer Config" || gotCommitter.Email != "committer-cfg@example.com" {
		t.Fatalf("ResolveIdentity(RoleCommitter) = (%+v, %v)", gotCommitter, err)
	}

	// Environment variables override author.*/committer.* and user.*, and parse GIT_AUTHOR_DATE.
	envOverride := host.NewEnvironment(host.EnvironmentOptions{
		Env: map[string]string{
			"GIT_AUTHOR_NAME":  "Env Author",
			"GIT_AUTHOR_EMAIL": "env-author@example.com",
			"GIT_AUTHOR_DATE":  "1700000000 -0500",
		},
		Clock: clock,
	})
	envResolver := repo.LikeGitIdentityResolver(repo.LikeGitIdentityOptions{
		Environment: envOverride,
		ConfigView:  view,
	})
	gotEnvAuthor, err := envResolver.ResolveIdentity(repo.IdentityResolveRequest{
		Operation: "commit",
		Role:      repo.RoleAuthor,
	})
	if err != nil || gotEnvAuthor.Name != "Env Author" || gotEnvAuthor.Email != "env-author@example.com" || gotEnvAuthor.When.Seconds != 1700000000 || gotEnvAuthor.When.OffsetMinutes != -300 {
		t.Fatalf("gotEnvAuthor = (%+v, %v)", gotEnvAuthor, err)
	}

	// Explicit empty-string environment variable (GIT_AUTHOR_NAME="") overrides config/fallback
	// and fails with ErrNoIdentity rather than falling back to lower-precedence sources.
	envEmptyName := host.NewEnvironment(host.EnvironmentOptions{
		Env: map[string]string{
			"GIT_AUTHOR_NAME":  "",
			"GIT_AUTHOR_EMAIL": "env-author@example.com",
		},
		Clock:            clock,
		FallbackUserName: "Fallback User",
		FallbackEmail:    "fallback@example.com",
	})
	emptyNameRes := repo.LikeGitIdentityResolver(repo.LikeGitIdentityOptions{
		Environment: envEmptyName,
		ConfigView:  view,
	})
	if _, err := emptyNameRes.ResolveIdentity(repo.IdentityResolveRequest{
		Operation: "commit",
		Role:      repo.RoleAuthor,
	}); !errors.Is(err, repo.ErrNoIdentity) {
		t.Fatalf("explicit empty GIT_AUTHOR_NAME err = %v, want ErrNoIdentity", err)
	}

	// Explicit identity overrides everything.
	expIdent := object.Identity{
		Name:  "Explicit Caller",
		Email: "explicit@example.com",
		When:  object.RecordedTime{Seconds: 1711111111, OffsetMinutes: 60},
	}
	gotExplicit, err := envResolver.ResolveIdentity(repo.IdentityResolveRequest{
		Operation: "commit",
		Role:      repo.RoleAuthor,
		Explicit:  opt.Of(expIdent),
	})
	if err != nil || gotExplicit != expIdent {
		t.Fatalf("gotExplicit = (%+v, %v), want %+v", gotExplicit, err, expIdent)
	}

	// user.name / user.email field sanitization and user.useConfigOnly enforcement.
	userOnlyView := mustParseIdentityView(t, config.ScopeGlobal, `
[user]
	name = " ,;:\"Alice <In> Chains\"'\\ "
	email = " <alice@example.com> "
`)
	userOnlyRes := repo.LikeGitIdentityResolver(repo.LikeGitIdentityOptions{
		Environment: hostEnv,
		ConfigView:  userOnlyView,
	})
	gotUserOnly, err := userOnlyRes.ResolveIdentity(repo.IdentityResolveRequest{
		Operation: "tag",
		Role:      repo.RoleTagger,
	})
	if err != nil || gotUserOnly.Name != "Alice In Chains" || gotUserOnly.Email != "alice@example.com" {
		t.Fatalf("gotUserOnly = (%+v, %v)", gotUserOnly, err)
	}

	// When user.useConfigOnly = true and no config or env identity is given, FallbackIdentity is refused.
	strictCfgView := mustParseIdentityView(t, config.ScopeGlobal, "[user]\n\tuseConfigOnly = true\n")
	strictRes := repo.LikeGitIdentityResolver(repo.LikeGitIdentityOptions{
		Environment: hostEnv,
		ConfigView:  strictCfgView,
	})
	if _, err := strictRes.ResolveIdentity(repo.IdentityResolveRequest{
		Operation: "commit",
		Role:      repo.RoleAuthor,
	}); !errors.Is(err, repo.ErrNoIdentity) {
		t.Fatalf("useConfigOnly without config identity err = %v, want ErrNoIdentity", err)
	}

	// DefaultIdentity in LikeGitIdentityOptions takes precedence over Environment.FallbackIdentity.
	optDefIdent := object.Identity{Name: "Option Default", Email: "opt-default@example.com"}
	optDefRes := repo.LikeGitIdentityResolver(repo.LikeGitIdentityOptions{
		Environment:     hostEnv,
		DefaultIdentity: opt.Of(optDefIdent),
	})
	gotOptDef, err := optDefRes.ResolveIdentity(repo.IdentityResolveRequest{
		Operation: "reflog",
		Role:      repo.RoleReflog,
	})
	if err != nil || gotOptDef.Name != "Option Default" || gotOptDef.Email != "opt-default@example.com" {
		t.Fatalf("gotOptDef = (%+v, %v)", gotOptDef, err)
	}

	// When user.useConfigOnly = false and DefaultIdentity is nil, FallbackIdentity from Environment is used.
	fallbackRes := repo.LikeGitIdentityResolver(repo.LikeGitIdentityOptions{
		Environment: hostEnv,
	})
	gotFallback, err := fallbackRes.ResolveIdentity(repo.IdentityResolveRequest{
		Operation: "reflog",
		Role:      repo.RoleReflog,
	})
	if err != nil || gotFallback.Name != "Fallback User" || gotFallback.Email != "fallback@example.com" {
		t.Fatalf("gotFallback = (%+v, %v)", gotFallback, err)
	}

	// Malformed boolean user.useConfigOnly or valueless user.name surfaces config.ErrInvalidConfig, never ErrNoIdentity.
	badBoolView := mustParseIdentityView(t, config.ScopeGlobal, "[user]\n\tuseConfigOnly = bogus\n")
	badBoolRes := repo.LikeGitIdentityResolver(repo.LikeGitIdentityOptions{
		Environment: hostEnv,
		ConfigView:  badBoolView,
	})
	if _, err := badBoolRes.ResolveIdentity(repo.IdentityResolveRequest{
		Operation: "commit",
		Role:      repo.RoleAuthor,
	}); !errors.Is(err, config.ErrInvalidConfig) || errors.Is(err, repo.ErrNoIdentity) {
		t.Fatalf("invalid user.useConfigOnly err = %v, want ErrInvalidConfig and not ErrNoIdentity", err)
	}
}

func TestIdentityFieldSanitizationProperty(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-config-identity", "REQ-config-identity-error")

	rapid.Check(t, func(rt *rapid.T) {
		rawName := rapid.StringOf(rapid.RuneFrom([]rune("abcXYZ ,;:<>\"\\'\n\t"))).Draw(rt, "rawName")
		rawEmail := rapid.StringOf(rapid.RuneFrom([]rune("user@example.com ,;:<>\"\\'\n\t"))).Draw(rt, "rawEmail")

		hostEnv := host.NewEnvironment(host.EnvironmentOptions{
			Env: map[string]string{
				"GIT_AUTHOR_NAME":  rawName,
				"GIT_AUTHOR_EMAIL": rawEmail,
			},
			Clock: func() time.Time { return time.Unix(1700000000, 0).UTC() },
		})
		res := repo.LikeGitIdentityResolver(repo.LikeGitIdentityOptions{
			Environment: hostEnv,
		})
		id, err := res.ResolveIdentity(repo.IdentityResolveRequest{
			Operation: "commit",
			Role:      repo.RoleAuthor,
		})
		if err != nil {
			if !errors.Is(err, repo.ErrNoIdentity) {
				rt.Fatalf("unexpected error: %v", err)
			}
			return
		}
		if id.Name == "" || id.Email == "" {
			rt.Fatalf("resolved empty component in %+v", id)
		}
		if strings.ContainsAny(id.Name, "<>\n\x00") || strings.ContainsAny(id.Email, "<>\n\x00") {
			rt.Fatalf("resolved identity retained forbidden delimiter bytes: %+v", id)
		}
	})
}

func TestIdentityGitDateEnvFormatsAndRejections(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-config-identity", "REQ-host-like-git-variables")

	fixedNow := time.Date(2026, 11, 9, 15, 30, 0, 0, time.FixedZone("EET", 2*3600))
	clock := func() time.Time { return fixedNow }

	validCases := []struct {
		raw        string
		wantSec    int64
		wantOffset int16
	}{
		// ISO-8601 forms:
		{"2023-11-14T22:13:20Z", 1700000000, 0},
		{"2023-11-14T22:13:20+02:00", 1700000000 - 2*3600, 120},
		{"2023-11-14 22:13:20 -0500", 1700000000 + 5*3600, -300},
		// RFC 2822 forms:
		{"Tue, 14 Nov 2023 22:13:20 +0000", 1700000000, 0},
		{"Tue, 14 Nov 2023 23:13:20 +0100", 1700000000, 60},
		// @<epoch>, @<epoch> <tz>, and <epoch> <tz> object-header forms:
		{"@0", 0, 120},
		{"@0 +0000", 0, 0},
		{"@1700000000 -0700", 1700000000, -420},
		{"1700000000 +0530", 1700000000, 330},
	}

	for _, tc := range validCases {
		for _, roleCase := range []struct {
			role   repo.IdentityRole
			envKey string
		}{
			{repo.RoleAuthor, "GIT_AUTHOR_DATE"},
			{repo.RoleCommitter, "GIT_COMMITTER_DATE"},
		} {
			hostEnv := host.NewEnvironment(host.EnvironmentOptions{
				Env: map[string]string{
					roleCase.envKey: tc.raw,
				},
				Clock:            clock,
				FallbackUserName: "Alice",
				FallbackEmail:    "alice@example.com",
			})
			res := repo.LikeGitIdentityResolver(repo.LikeGitIdentityOptions{
				Environment: hostEnv,
			})
			id, err := res.ResolveIdentity(repo.IdentityResolveRequest{
				Operation: "commit",
				Role:      roleCase.role,
			})
			if err != nil {
				t.Fatalf("%s=%q unexpected error: %v", roleCase.envKey, tc.raw, err)
			}
			if id.When.Seconds != tc.wantSec || id.When.OffsetMinutes != tc.wantOffset {
				t.Fatalf("%s=%q got When=%+v, want Seconds=%d OffsetMinutes=%d",
					roleCase.envKey, tc.raw, id.When, tc.wantSec, tc.wantOffset)
			}
		}
	}

	// Relative date expressions and malformed epoch strings must be rejected
	// in GIT_AUTHOR_DATE / GIT_COMMITTER_DATE.
	invalidCases := []string{
		"yesterday",
		"2.weeks.ago",
		"@-1",
		"@0 +9999",
		"   ",
		"not-a-date",
	}
	for _, bad := range invalidCases {
		for _, roleCase := range []struct {
			role   repo.IdentityRole
			envKey string
		}{
			{repo.RoleAuthor, "GIT_AUTHOR_DATE"},
			{repo.RoleCommitter, "GIT_COMMITTER_DATE"},
		} {
			hostEnv := host.NewEnvironment(host.EnvironmentOptions{
				Env: map[string]string{
					roleCase.envKey: bad,
				},
				Clock:            clock,
				FallbackUserName: "Alice",
				FallbackEmail:    "alice@example.com",
			})
			res := repo.LikeGitIdentityResolver(repo.LikeGitIdentityOptions{
				Environment: hostEnv,
			})
			_, err := res.ResolveIdentity(repo.IdentityResolveRequest{
				Operation: "commit",
				Role:      roleCase.role,
			})
			if !errors.Is(err, config.ErrInvalidConfig) {
				t.Fatalf("%s=%q err = %v, want config.ErrInvalidConfig", roleCase.envKey, bad, err)
			}
		}
	}
}
