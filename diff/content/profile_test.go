package content_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/content"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestResolveSideProfileFuncnameAndAlgorithmPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-config",
		"REQ-patch-driver-select",
	)
	ctx := context.Background()

	def := content.DefaultProfile()
	if def.Name != "default" || def.Binary != diff.BinaryAuto {
		t.Fatalf("DefaultProfile() = %+v", def)
	}

	// Nil resolver or empty path returns DefaultProfile without calling resolver.
	failResolver := content.ProfileResolverFunc(func(_ context.Context, _ string) (content.PathProfile, error) {
		return content.PathProfile{}, errors.New("must not be called")
	})
	if got, err := content.ResolveSideProfile(ctx, nil, "main.go"); err != nil || got.Name != "default" {
		t.Fatalf("ResolveSideProfile(nil) = (%+v, %v)", got, err)
	}
	if got, err := content.ResolveSideProfile(ctx, failResolver, ""); err != nil || got.Name != "default" {
		t.Fatalf("ResolveSideProfile(empty path) = (%+v, %v)", got, err)
	}

	// Cancelled context returns context.Canceled ahead of resolver call.
	cancCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := content.ResolveSideProfile(cancCtx, failResolver, "main.go"); !errors.Is(err, context.Canceled) {
		t.Fatalf("ResolveSideProfile(cancelled) = %v, want context.Canceled", err)
	}

	// Non-empty path delegates to resolver.
	okResolver := content.ProfileResolverFunc(func(_ context.Context, path string) (content.PathProfile, error) {
		return content.PathProfile{Name: "custom:" + path, Binary: diff.BinaryText}, nil
	})
	if got, err := content.ResolveSideProfile(ctx, okResolver, "main.go"); err != nil || got.Name != "custom:main.go" || got.Binary != diff.BinaryText {
		t.Fatalf("ResolveSideProfile(okResolver) = (%+v, %v)", got, err)
	}

	// ResolveEffectiveFuncname: explicit > oldProfile > newProfile.
	oldProf := content.PathProfile{Funcname: content.FuncnamePattern{Pattern: "^old", Dialect: regex.DialectERE}}
	newProf := content.PathProfile{Funcname: content.FuncnamePattern{Pattern: "^new", Dialect: regex.DialectERE}}
	if fp, ok := content.ResolveEffectiveFuncname(nil, oldProf, newProf); !ok || fp.Pattern != "^old" {
		t.Fatalf("expected oldProfile funcname, got (%+v, %v)", fp, ok)
	}
	if fp, ok := content.ResolveEffectiveFuncname(nil, def, newProf); !ok || fp.Pattern != "^new" {
		t.Fatalf("expected newProfile funcname, got (%+v, %v)", fp, ok)
	}
	if _, ok := content.ResolveEffectiveFuncname(nil, def, def); ok {
		t.Fatal("expected ok=false when all funcname patterns are empty")
	}
	exp := content.FuncnamePattern{Pattern: "^explicit", Dialect: regex.DialectBRE}
	if fp, ok := content.ResolveEffectiveFuncname(&exp, oldProf, newProf); !ok || fp.Pattern != "^explicit" {
		t.Fatalf("expected explicit funcname, got (%+v, %v)", fp, ok)
	}

	// ResolveEffectiveAlgorithm: explicitAlg > profileAlg > configuredAlg > nil/"myers".
	if alg, name := content.ResolveEffectiveAlgorithm(nil, nil, nil); alg != nil || name != "myers" {
		t.Fatalf("default algorithm = (%v, %q), want (nil, myers)", alg, name)
	}
	if _, name := content.ResolveEffectiveAlgorithm(nil, nil, lines.Histogram()); name != "histogram" {
		t.Fatalf("configured algorithm name = %q, want histogram", name)
	}
	if _, name := content.ResolveEffectiveAlgorithm(nil, lines.Patience(), lines.Histogram()); name != "patience" {
		t.Fatalf("profile algorithm name = %q, want patience", name)
	}
	if _, name := content.ResolveEffectiveAlgorithm(unnamedTestAlgorithm{}, lines.Patience(), lines.Histogram()); name != "custom" {
		t.Fatalf("custom unnamed algorithm name = %q, want custom", name)
	}
}

func TestPropertyProfileFuncnameAndAlgorithmPrecedence(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-line-diff-config",
		"REQ-patch-driver-select",
	)

	rapid.Check(t, func(rt *rapid.T) {
		oldHas := rapid.Bool().Draw(rt, "oldHas")
		newHas := rapid.Bool().Draw(rt, "newHas")
		expHas := rapid.Bool().Draw(rt, "expHas")

		var oldProf, newProf content.PathProfile
		if oldHas {
			oldProf.Funcname = content.FuncnamePattern{Pattern: "old_pat"}
		}
		if newHas {
			newProf.Funcname = content.FuncnamePattern{Pattern: "new_pat"}
		}
		var expPtr *content.FuncnamePattern
		if expHas {
			exp := content.FuncnamePattern{Pattern: "exp_pat"}
			expPtr = &exp
		}
		fp, ok := content.ResolveEffectiveFuncname(expPtr, oldProf, newProf)
		switch {
		case expHas:
			if !ok || fp.Pattern != "exp_pat" {
				rt.Fatalf("explicit must win: (%+v, %v)", fp, ok)
			}
		case oldHas:
			if !ok || fp.Pattern != "old_pat" {
				rt.Fatalf("old must win: (%+v, %v)", fp, ok)
			}
		case newHas:
			if !ok || fp.Pattern != "new_pat" {
				rt.Fatalf("new must win: (%+v, %v)", fp, ok)
			}
		default:
			if ok {
				rt.Fatalf("expected false when all empty: %+v", fp)
			}
		}

		algs := []lines.Algorithm{nil, lines.Myers(), lines.Minimal(), lines.Patience(), lines.Histogram(), unnamedTestAlgorithm{}}
		expAlg := algs[rapid.IntRange(0, len(algs)-1).Draw(rt, "expAlg")]
		profAlg := algs[rapid.IntRange(0, len(algs)-1).Draw(rt, "profAlg")]
		cfgAlg := algs[rapid.IntRange(0, len(algs)-1).Draw(rt, "cfgAlg")]

		gotAlg, gotName := content.ResolveEffectiveAlgorithm(expAlg, profAlg, cfgAlg)
		var wantAlg lines.Algorithm
		switch {
		case expAlg != nil:
			wantAlg = expAlg
		case profAlg != nil:
			wantAlg = profAlg
		case cfgAlg != nil:
			wantAlg = cfgAlg
		}
		if wantAlg == nil {
			if gotAlg != nil || gotName != "myers" {
				rt.Fatalf("got (%v, %q), want (nil, myers)", gotAlg, gotName)
			}
		} else if named, isNamed := wantAlg.(lines.NamedAlgorithm); isNamed {
			if gotName != named.Name() {
				rt.Fatalf("got name %q, want %q", gotName, named.Name())
			}
		} else if gotName != "custom" {
			rt.Fatalf("got name %q, want custom", gotName)
		}
	})
}
