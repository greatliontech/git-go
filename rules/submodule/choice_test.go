package submodule_test

import (
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/rules/submodule"
	"github.com/greatliontech/git-go/transport/urlpolicy"
	"github.com/greatliontech/stipulator/stipulate"
)

func TestChoiceAndValuesPatchTypes(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-submodule-choice",
		"REQ-submodule-gitdir-source",
		"REQ-submodule-gitdir-edit-guarantee",
	)

	var zero submodule.Choice
	if zero.Active || zero.HasActive || zero.HasURL || zero.Update.Valid() || zero.Ignore.Valid() {
		t.Fatalf("unexpected non-zero Choice defaults: %+v", zero)
	}

	c := submodule.Choice{
		Name:                "sub",
		Active:              true,
		HasActive:           true,
		URL:                 "https://example.com/sub.git",
		URLOrigin:           urlpolicy.Origin{Kind: urlpolicy.OriginSubmodule, Source: ".gitmodules", Key: "submodule.sub.url"},
		HasURL:              true,
		HasConfiguredURL:    true,
		Update:              submodule.UpdateStrategy{Kind: submodule.UpdateRebase},
		HasConfiguredUpdate: true,
		Ignore:              submodule.IgnoreDirty,
		Branch:              "main",
		HasBranch:           true,
		HasConfiguredBranch: true,
		RecommendShallow:    true,
		HasRecommendShallow: true,
		FetchRecurse:        submodule.FetchRecurseOnDemand,
	}
	if !c.Update.Valid() || !c.Ignore.Valid() || !c.FetchRecurse.Valid() || c.URLOrigin.Kind != urlpolicy.OriginSubmodule {
		t.Fatalf("Choice validation/origin mismatch: %+v", c)
	}

	flags := submodule.LayoutFlags{SubmodulePathConfig: true, WorktreeConfig: true, IgnoreCase: false}
	if !flags.SubmodulePathConfig || !flags.WorktreeConfig || flags.IgnoreCase {
		t.Fatalf("LayoutFlags mismatch: %+v", flags)
	}

	rem := submodule.DefaultRemoteInfo{
		Name:      "origin",
		URL:       opt.Of("https://example.com/parent.git"),
		URLOrigin: urlpolicy.Origin{Kind: urlpolicy.OriginRemoteConfig, Key: "remote.origin.url"},
	}
	if rem.Name != "origin" || !rem.URL.IsSet() {
		t.Fatalf("DefaultRemoteInfo mismatch: %+v", rem)
	}

	gm := submodule.GitDirMapping{
		Mapping:   ".git/modules/sub",
		URLOrigin: urlpolicy.Origin{Kind: urlpolicy.OriginSubmodule, Key: "submodule.sub.gitdir"},
	}
	if gm.Mapping != ".git/modules/sub" {
		t.Fatalf("GitDirMapping mismatch: %+v", gm)
	}

	patch := submodule.ValuesPatch{
		Name:          "sub",
		WorktreeScope: true,
		URL:           opt.Of("https://example.com/sub.git"),
		Update:        opt.Of(submodule.UpdateStrategy{Kind: submodule.UpdateMerge}),
		Active:        opt.ToggleTrue,
		GitDir:        opt.Of(".git/modules/sub"),
		WaitBound:     2 * time.Second,
	}
	u, ok := patch.Update.Get()
	if !ok || !u.Valid() || u.String() != "merge" || !patch.Active.IsSet() || patch.WaitBound != 2*time.Second {
		t.Fatalf("ValuesPatch mismatch: %+v", patch)
	}
}
