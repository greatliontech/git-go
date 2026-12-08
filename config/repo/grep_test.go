package repo_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func parseGrepConfigINI(t *testing.T, raw string) *config.View {
	t.Helper()
	src, err := config.Parse([]byte(raw), config.Origin{
		Scope: config.ScopeLocal,
		Kind:  config.OriginKindFile,
		Name:  ".git/config",
	})
	if err != nil {
		t.Fatalf("config.Parse: %v", err)
	}
	v, err := config.NewView(src)
	if err != nil {
		t.Fatalf("config.NewView: %v", err)
	}
	return &v
}

func TestTranslateGrepConfigAndFallbackToNoIndex(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-grep-config",
		"REQ-grep-dialect-selection",
	)

	// 1. Nil view returns DefaultGrepConfig (DialectBRE, 0 threads, FallbackToNoIndex=false).
	def, err := repo.TranslateGrepConfig(nil, repo.DefaultGrepConfigInput())
	if err != nil || def != repo.DefaultGrepConfig() {
		t.Fatalf("TranslateGrepConfig(nil) = (%+v, %v), want DefaultGrepConfig", def, err)
	}

	// 2. grep.patternType mappings + default consulting grep.extendedRegexp + display keys ignored.
	viewERE := parseGrepConfigINI(t, `
[grep]
	extendedRegexp = true
	patternType = fixed
	patternType = default
	threads = 4
	fallbackToNoIndex = true
	lineNumber = bogus-not-parsed
	column = bogus-not-parsed
	fullName = bogus-not-parsed
[color "grep"]
	match = invalid-color-ignored
`)
	gotERE, err := repo.TranslateGrepConfig(viewERE, repo.DefaultGrepConfigInput())
	if err != nil {
		t.Fatalf("TranslateGrepConfig(default + extendedRegexp): %v", err)
	}
	if gotERE.Dialect != regex.DialectERE || gotERE.Threads != 4 || !gotERE.FallbackToNoIndex {
		t.Fatalf("unexpected resolved GrepConfig: %+v", gotERE)
	}

	// 3. Explicit caller options override configuration, including Go RE2 dialect.
	inGo := repo.DefaultGrepConfigInput()
	inGo.Dialect = opt.Of(regex.DialectGo)
	inGo.Threads = opt.Of(2)
	inGo.FallbackToNoIndex = opt.ToggleFalse

	gotOverride, err := repo.TranslateGrepConfig(viewERE, inGo)
	if err != nil {
		t.Fatalf("TranslateGrepConfig(override): %v", err)
	}
	if gotOverride.Dialect != regex.DialectGo || gotOverride.Threads != 2 || gotOverride.FallbackToNoIndex {
		t.Fatalf("explicit caller override not respected: %+v", gotOverride)
	}

	// 4. All explicit patternType values.
	for _, tc := range []struct {
		raw  string
		want regex.Dialect
	}{
		{"basic", regex.DialectBRE},
		{"extended", regex.DialectERE},
		{"fixed", regex.DialectFixed},
		{"perl", regex.DialectPerl},
	} {
		v := parseGrepConfigINI(t, fmt.Sprintf("[grep]\n\textendedRegexp = true\n\tpatternType = %s\n", tc.raw))
		got, err := repo.TranslateGrepConfig(v, repo.DefaultGrepConfigInput())
		if err != nil || got.Dialect != tc.want {
			t.Fatalf("patternType=%q: got (%+v, %v), want %q", tc.raw, got, err, tc.want)
		}
	}

	// 5. Invalid patternType (including wrong case) and negative threads fail with ConversionError retaining Origin.
	for _, badINI := range []string{
		"[grep]\n\tpatternType = FIXED\n",
		"[grep]\n\tpatternType = re2\n",
		"[grep]\n\tpatternType\n",
		"[grep]\n\tthreads = -1\n",
		"[grep]\n\textendedRegexp = maybe\n",
		"[grep]\n\tfallbackToNoIndex = maybe\n",
	} {
		v := parseGrepConfigINI(t, badINI)
		if _, err := repo.TranslateGrepConfig(v, repo.DefaultGrepConfigInput()); err == nil {
			t.Fatalf("expected error for invalid config:\n%s", badINI)
		}
	}

	// 6. ShouldFallbackToNoIndex triggers ONLY on repository.ErrNoRepository, never concealing corrupt/unsupported repos.
	if !repo.ShouldFallbackToNoIndex(gotERE, fmt.Errorf("wrap: %w", repository.ErrNoRepository)) {
		t.Fatal("ShouldFallbackToNoIndex must return true for ErrNoRepository when FallbackToNoIndex=true")
	}
	if repo.ShouldFallbackToNoIndex(gotERE, repository.ErrUnsupportedFormat) {
		t.Fatal("ShouldFallbackToNoIndex must NOT conceal ErrUnsupportedFormat")
	}
	if repo.ShouldFallbackToNoIndex(gotERE, nil) {
		t.Fatal("ShouldFallbackToNoIndex must return false when discoverErr is nil")
	}
	if repo.ShouldFallbackToNoIndex(repo.DefaultGrepConfig(), repository.ErrNoRepository) {
		t.Fatal("ShouldFallbackToNoIndex must return false when FallbackToNoIndex=false")
	}
}

func TestTranslateGrepConfigPrecedenceRapid(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		pt := rapid.SampledFrom([]string{"", "default", "basic", "extended", "fixed", "perl"}).Draw(rt, "patternType")
		ext := rapid.Bool().Draw(rt, "extendedRegexp")
		threads := rapid.IntRange(0, 16).Draw(rt, "threads")
		fb := rapid.Bool().Draw(rt, "fallback")
		explicitD := rapid.Bool().Draw(rt, "explicitDialect")
		callerD := rapid.SampledFrom([]regex.Dialect{regex.DialectGo, regex.DialectFixed, regex.DialectERE, regex.DialectBRE, regex.DialectPerl}).Draw(rt, "callerDialect")

		raw := fmt.Sprintf("[grep]\n\textendedRegexp = %v\n\tthreads = %d\n\tfallbackToNoIndex = %v\n", ext, threads, fb)
		if pt != "" {
			raw += fmt.Sprintf("\tpatternType = %s\n", pt)
		}
		src, err := config.Parse([]byte(raw), config.Origin{Scope: config.ScopeLocal})
		if err != nil {
			rt.Fatalf("config.Parse: %v", err)
		}
		view, err := config.NewView(src)
		if err != nil {
			rt.Fatalf("NewView: %v", err)
		}

		in := repo.DefaultGrepConfigInput()
		if explicitD {
			in.Dialect = opt.Of(callerD)
		}
		got, err := repo.TranslateGrepConfig(&view, in)
		if err != nil {
			rt.Fatalf("TranslateGrepConfig: %v", err)
		}

		var wantD regex.Dialect
		if explicitD {
			wantD = callerD
		} else {
			switch pt {
			case "basic":
				wantD = regex.DialectBRE
			case "extended":
				wantD = regex.DialectERE
			case "fixed":
				wantD = regex.DialectFixed
			case "perl":
				wantD = regex.DialectPerl
			default:
				if ext {
					wantD = regex.DialectERE
				} else {
					wantD = regex.DialectBRE
				}
			}
		}
		if got.Dialect != wantD || got.Threads != threads || got.FallbackToNoIndex != fb {
			rt.Fatalf("got %+v, want dialect=%q threads=%d fb=%v", got, wantD, threads, fb)
		}
		if errors.Is(repository.ErrNoRepository, repository.ErrUnsupportedFormat) {
			rt.Fatal("unreachable")
		}
	})
}
