package repo_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/config/repo"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestTranslateDisambiguateConfig(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-revision-hints")

	// 1. Nil and unset views return (HintNone, nil, nil).
	if hint, orig, err := repo.TranslateDisambiguateConfig(nil); err != nil || orig != nil || hint != revision.HintNone {
		t.Fatalf("TranslateDisambiguateConfig(nil) = (%v, %+v, %v), want (HintNone, nil, nil)", hint, orig, err)
	}
	unsetView := mustParseConfigView(t, config.ScopeLocal, "[core]\n\tbare = false\n")
	if hint, orig, err := repo.TranslateDisambiguateConfig(unsetView); err != nil || orig != nil || hint != revision.HintNone {
		t.Fatalf("TranslateDisambiguateConfig(unset) = (%v, %+v, %v), want (HintNone, nil, nil)", hint, orig, err)
	}

	// 2. All 6 canonical hints in lowercase, uppercase, and mixed case.
	cases := []struct {
		raw  string
		want revision.DisambiguationHint
	}{
		{raw: "none", want: revision.HintNone},
		{raw: "NONE", want: revision.HintNone},
		{raw: "NoNe", want: revision.HintNone},
		{raw: "commit", want: revision.HintCommit},
		{raw: "COMMIT", want: revision.HintCommit},
		{raw: "CoMmIt", want: revision.HintCommit},
		{raw: "committish", want: revision.HintCommittish},
		{raw: "COMMITTISH", want: revision.HintCommittish},
		{raw: "CommitTish", want: revision.HintCommittish},
		{raw: "tree", want: revision.HintTree},
		{raw: "TREE", want: revision.HintTree},
		{raw: "TrEe", want: revision.HintTree},
		{raw: "treeish", want: revision.HintTreeish},
		{raw: "TREEISH", want: revision.HintTreeish},
		{raw: "TreeIsh", want: revision.HintTreeish},
		{raw: "blob", want: revision.HintBlob},
		{raw: "BLOB", want: revision.HintBlob},
		{raw: "BlOb", want: revision.HintBlob},
	}

	for _, tc := range cases {
		view := mustParseConfigView(t, config.ScopeLocal, fmt.Sprintf("[core]\n\tdisambiguate = %s\n", tc.raw))
		got, orig, err := repo.TranslateDisambiguateConfig(view)
		if err != nil {
			t.Fatalf("TranslateDisambiguateConfig(%q) unexpected err: %v", tc.raw, err)
		}
		if orig == nil || orig.Name != "test.cfg" || orig.Scope != config.ScopeLocal {
			t.Fatalf("TranslateDisambiguateConfig(%q) origin = %+v", tc.raw, orig)
		}
		if got != tc.want {
			t.Fatalf("TranslateDisambiguateConfig(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}

	// 3. Multi-entry and multi-scope last-value-wins precedence.
	globalSrc, err := config.Parse([]byte("[core]\n\tdisambiguate = commit\n"), config.Origin{
		Scope: config.ScopeGlobal,
		Kind:  config.OriginKindFile,
		Name:  "global.cfg",
	})
	if err != nil {
		t.Fatalf("Parse global: %v", err)
	}
	localSrc, err := config.Parse([]byte("[core]\n\tdisambiguate = tree\n\tdisambiguate = TreeIsh\n"), config.Origin{
		Scope: config.ScopeLocal,
		Kind:  config.OriginKindFile,
		Name:  "local.cfg",
	})
	if err != nil {
		t.Fatalf("Parse local: %v", err)
	}
	multiView, err := config.NewView(globalSrc, localSrc)
	if err != nil {
		t.Fatalf("NewView: %v", err)
	}
	gotMulti, origMulti, err := repo.TranslateDisambiguateConfig(&multiView)
	if err != nil || gotMulti != revision.HintTreeish || origMulti == nil || origMulti.Name != "local.cfg" || origMulti.Line != 3 {
		t.Fatalf("TranslateDisambiguateConfig(multi) = (%v, %+v, %v), want (HintTreeish, local.cfg:3, nil)", gotMulti, origMulti, err)
	}

	// 4. Empty value, valueless boolean, and unknown hint strings fail with ErrInvalidConfig (*config.ConversionError).
	for _, badCfg := range []string{
		"[core]\n\tdisambiguate =\n",
		"[core]\n\tdisambiguate\n",
		"[core]\n\tdisambiguate = tag\n",
		"[core]\n\tdisambiguate = object\n",
		"[core]\n\tdisambiguate = commit-ish\n",
	} {
		view := mustParseConfigView(t, config.ScopeLocal, badCfg)
		_, orig, cErr := repo.TranslateDisambiguateConfig(view)
		var convErr *config.ConversionError
		if !errors.Is(cErr, config.ErrInvalidConfig) || !errors.As(cErr, &convErr) {
			t.Fatalf("TranslateDisambiguateConfig(%q) err = %v, want config.ErrInvalidConfig (*ConversionError)", badCfg, cErr)
		}
		if orig == nil || orig.Name != "test.cfg" || convErr.Origin.Name != "test.cfg" {
			t.Fatalf("TranslateDisambiguateConfig(%q) origin = %+v, convErr.Origin = %+v", badCfg, orig, convErr.Origin)
		}
	}
}

func TestRapidTranslateDisambiguateConfig(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-revision-hints")

	hints := []revision.DisambiguationHint{
		revision.HintNone,
		revision.HintCommit,
		revision.HintCommittish,
		revision.HintTree,
		revision.HintTreeish,
		revision.HintBlob,
	}

	rapid.Check(t, func(rt *rapid.T) {
		entries := rapid.SliceOfN(
			rapid.Custom(func(rt *rapid.T) struct {
				raw  string
				want revision.DisambiguationHint
			} {
				h := rapid.SampledFrom(hints).Draw(rt, "hint")
				base := h.String()
				mask := rapid.Uint16().Draw(rt, "mask")
				var sb strings.Builder
				for i := 0; i < len(base); i++ {
					ch := base[i]
					if (mask>>uint(i%16))&1 == 1 {
						ch -= 'a' - 'A'
					}
					sb.WriteByte(ch)
				}
				return struct {
					raw  string
					want revision.DisambiguationHint
				}{raw: sb.String(), want: h}
			}),
			0, 5,
		).Draw(rt, "entries")

		var cfg strings.Builder
		cfg.WriteString("[core]\n")
		for _, e := range entries {
			fmt.Fprintf(&cfg, "\tdisambiguate = %q\n", e.raw)
		}
		src, err := config.Parse([]byte(cfg.String()), config.Origin{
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
		got, orig, err := repo.TranslateDisambiguateConfig(&view)
		if err != nil {
			rt.Fatalf("TranslateDisambiguateConfig: %v", err)
		}
		if len(entries) == 0 {
			if got != revision.HintNone || orig != nil {
				rt.Fatalf("empty entries: got=(%v, %+v), want (HintNone, nil)", got, orig)
			}
			return
		}
		want := entries[len(entries)-1].want
		if got != want || orig == nil || orig.Line != len(entries)+1 {
			rt.Fatalf("got=(%v, %+v), want (%v, line %d)", got, orig, want, len(entries)+1)
		}
	})
}
