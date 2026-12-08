package repo_test

import (
	"errors"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/diff/lines"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestTranslateLogConfigDiffMergesAndHideRefs(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-porcelain-log-config",
		"REQ-porcelain-log-diff-merges",
		"REQ-porcelain-log-filter-options",
		"REQ-porcelain-log-revision-exclusions",
		"REQ-porcelain-config",
	)

	sampleID, err := object.ParseID(object.SHA1, "0123456789abcdef0123456789abcdef01234567")
	if err != nil {
		t.Fatal(err)
	}
	resolver := stubAbbrevPrefixResolver{id: sampleID}

	// 1. Nil view defaults: ShowRoot=true, ShowSignature=false, DiffMerges=Unset, ConfiguredDiffMerges=separate, Follow=false, ConfiguredFollow=false; invalid non-zero format rejected.
	defBundle, err := repo.TranslateLogConfig(nil, repo.LogConfigInput{
		PrefixResolver:    resolver,
		ApproxObjectCount: 100,
		Format:            object.SHA1,
	})
	if err != nil {
		t.Fatalf("TranslateLogConfig(nil): %v", err)
	}
	if !defBundle.ShowRoot || defBundle.ShowSignature || defBundle.DiffMerges != repo.LogDiffMergesUnset || defBundle.ConfiguredDiffMerges != repo.LogDiffMergesSeparate || defBundle.HasConfiguredDiffMerges || defBundle.Follow || defBundle.ConfiguredFollow || !defBundle.NamespacePrefix.IsZero() {
		t.Fatalf("unexpected default LogConfigBundle: %+v", defBundle)
	}
	if _, badFmtErr := repo.TranslateLogConfig(nil, repo.LogConfigInput{Format: object.Format(99)}); !errors.Is(badFmtErr, object.ErrInvalidID) {
		t.Fatalf("expected ErrInvalidID for invalid non-zero format, got %v", badFmtErr)
	}
	if _, badSecErr := repo.TranslateLogHideRefs(nil, "bogus"); !errors.Is(badSecErr, config.ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for invalid hideRefs section, got %v", badSecErr)
	}

	// 2. Full log + grep + diff + abbrev + hideRefs + namespace translation preserving configured vs explicit rank.
	src, err := config.Parse([]byte(`
[log]
	showRoot = false
	showSignature = true
	diffMerges = first-parent
	diffMerges = on
	follow = true
[grep]
	patternType = extended
[diff]
	renames = copies
	renameLimit = 777
	algorithm = patience
[core]
	abbrev = 11
[transfer]
	hideRefs = refs/hidden/
[uploadpack]
	hideRefs = !refs/hidden/public
`), config.Origin{Scope: config.ScopeLocal, Kind: config.OriginKindFile, Name: ".git/config"})
	if err != nil {
		t.Fatal(err)
	}
	view, err := config.NewView(src)
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := repo.TranslateLogConfig(&view, repo.LogConfigInput{
		PrefixResolver:    resolver,
		ApproxObjectCount: 100,
		Format:            object.SHA1,
		RawNamespace:      "acme/team",
	})
	if err != nil {
		t.Fatalf("TranslateLogConfig: %v", err)
	}
	if bundle.ShowRoot || !bundle.ShowSignature || bundle.DiffMerges != repo.LogDiffMergesUnset || !bundle.HasConfiguredDiffMerges || bundle.ConfiguredDiffMerges != repo.LogDiffMergesFirstParent || bundle.Follow || !bundle.ConfiguredFollow {
		t.Fatalf("unexpected log settings: %+v", bundle)
	}
	if bundle.NamespacePrefix.String() != "refs/namespaces/acme/refs/namespaces/team/" {
		t.Fatalf("unexpected NamespacePrefix: %q", bundle.NamespacePrefix)
	}
	if bundle.Grep.Dialect != regex.DialectERE {
		t.Fatalf("expected grep dialect ERE, got %q", bundle.Grep.Dialect)
	}
	if bundle.Detection.Mode != diff.DetectCopies || bundle.Detection.RenameLimit != 777 || lines.AlgorithmName(bundle.LineDiff.ConfiguredAlgorithm) != "patience" {
		t.Fatalf("unexpected diff settings: %+v / %+v", bundle.Detection, bundle.LineDiff)
	}
	if bundle.AbbrevLen != 11 {
		t.Fatalf("expected AbbrevLen=11, got %d", bundle.AbbrevLen)
	}
	upRules := bundle.HideRefsBySection["uploadpack"]
	if len(upRules) != 2 || upRules[0].Prefix != "refs/hidden" || !upRules[1].Negated || upRules[1].Prefix != "refs/hidden/public" {
		t.Fatalf("unexpected uploadpack hideRefs rules: %+v", upRules)
	}

	// 3. Explicit caller overrides win ahead of configuration while preserving ConfiguredDiffMerges for `on`.
	onOverride, err := repo.TranslateLogConfig(&view, repo.LogConfigInput{
		PrefixResolver:    resolver,
		ApproxObjectCount: 100,
		Format:            object.SHA1,
		DiffMerges:        opt.Of(repo.LogDiffMergesUnset),
		Follow:            opt.ToggleTrue,
	})
	if err != nil {
		t.Fatalf("TranslateLogConfig(onOverride): %v", err)
	}
	if onOverride.DiffMerges != repo.LogDiffMergesOn || onOverride.ConfiguredDiffMerges != repo.LogDiffMergesFirstParent || !onOverride.Follow || !onOverride.ConfiguredFollow {
		t.Fatalf("explicit `on` / `Follow: true` did not preserve configured rank: %+v", onOverride)
	}

	overridden, err := repo.TranslateLogConfig(&view, repo.LogConfigInput{
		PrefixResolver:    resolver,
		ApproxObjectCount: 100,
		Format:            object.SHA1,
		ShowRoot:          opt.ToggleTrue,
		ShowSignature:     opt.ToggleFalse,
		DiffMerges:        opt.Of(repo.LogDiffMergesOff),
		Follow:            opt.ToggleFalse,
	})
	if err != nil {
		t.Fatalf("TranslateLogConfig(overrides): %v", err)
	}
	if !overridden.ShowRoot || overridden.ShowSignature || overridden.DiffMerges != repo.LogDiffMergesOff || overridden.ConfiguredDiffMerges != repo.LogDiffMergesFirstParent || overridden.Follow || overridden.ConfiguredFollow {
		t.Fatalf("explicit caller overrides not honored: %+v", overridden)
	}
	if _, badOvErr := repo.TranslateLogConfig(&view, repo.LogConfigInput{
		PrefixResolver:    resolver,
		ApproxObjectCount: 100,
		Format:            object.SHA1,
		DiffMerges:        opt.Of(repo.LogDiffMergesMode(99)),
	}); !errors.Is(badOvErr, config.ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for invalid DiffMerges override, got %v", badOvErr)
	}

	// 4. Unsupported combined/remerge and unknown `log.diffMerges` values fail with ConversionError preserving Origin!
	for _, bad := range []string{"combined", "cc", "remerge", "bogus"} {
		badSrc, pErr := config.Parse([]byte("[log]\n\tdiffMerges = "+bad+"\n"), config.Origin{
			Scope: config.ScopeGlobal,
			Kind:  config.OriginKindFile,
			Name:  "global-gitconfig",
		})
		if pErr != nil {
			t.Fatal(pErr)
		}
		badView, vErr := config.NewView(badSrc)
		if vErr != nil {
			t.Fatal(vErr)
		}
		_, cErr := repo.TranslateLogConfig(&badView, repo.LogConfigInput{
			PrefixResolver:    resolver,
			ApproxObjectCount: 100,
			Format:            object.SHA1,
		})
		var convErr *config.ConversionError
		if !errors.As(cErr, &convErr) || convErr.Origin.Name != "global-gitconfig" {
			t.Fatalf("expected ConversionError with origin global-gitconfig for diffMerges=%q, got %v", bad, cErr)
		}
	}
}
