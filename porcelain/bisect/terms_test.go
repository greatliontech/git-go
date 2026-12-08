package bisect_test

import (
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/object"
	pbisect "github.com/greatliontech/git-go/porcelain/bisect"
	revbisect "github.com/greatliontech/git-go/revision/bisect"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestTermsValidationVocabularyAndInspection(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-bisect-terms", "REQ-bisect-outcomes")
	ctx := context.Background()

	if d := pbisect.DefaultTerms(); d.Bad != "bad" || d.Good != "good" {
		t.Fatalf("DefaultTerms = %+v", d)
	}
	if on := pbisect.OldNewTerms(); on.Bad != "new" || on.Good != "old" {
		t.Fatalf("OldNewTerms = %+v", on)
	}

	// Reserved commands must be rejected.
	for _, reserved := range []string{"help", "start", "skip", "next", "reset", "visualize", "view", "replay", "log", "run", "terms"} {
		if _, err := pbisect.ValidateTerms(revbisect.Terms{Bad: reserved, Good: "ok"}); !errors.Is(err, pbisect.ErrInvalidOptions) {
			t.Fatalf("expected reserved term %q rejected, got %v", reserved, err)
		}
	}

	// Inverted meaning must be rejected.
	for _, inverted := range []revbisect.Terms{
		{Bad: "good", Good: "ok"},
		{Bad: "old", Good: "ok"},
		{Bad: "broken", Good: "bad"},
		{Bad: "broken", Good: "new"},
		{Bad: "same", Good: "same"},
		{Bad: "bad..name", Good: "good"},
	} {
		if _, err := pbisect.ValidateTerms(inverted); !errors.Is(err, pbisect.ErrInvalidOptions) {
			t.Fatalf("expected %+v rejected with ErrInvalidOptions, got %v", inverted, err)
		}
	}

	// Vocabulary establishment and mixed-vocabulary rejection.
	v, est, wr, err := pbisect.ResolveCommandTerm(pbisect.DefaultTerms(), false, "new")
	if err != nil || v != revbisect.VerdictBad || est != pbisect.OldNewTerms() || !wr {
		t.Fatalf("ResolveCommandTerm(new) = (%v, %+v, %v, %v)", v, est, wr, err)
	}
	if _, _, _, err := pbisect.ResolveCommandTerm(pbisect.OldNewTerms(), true, "good"); !errors.Is(err, pbisect.ErrInvalidOptions) {
		t.Fatalf("expected mixed vocabulary rejected, got %v", err)
	}

	// Terms inspection before & after establishing terms.
	env := newLinearBisectEnv(t, ctx, object.SHA1, 5)
	if _, err := pbisect.Terms(ctx, env.target); !errors.Is(err, pbisect.ErrPrecondition) {
		t.Fatalf("expected ErrPrecondition before bisect start, got %v", err)
	}
	sOpts := pbisect.DefaultStartOptions()
	sOpts.Terms = revbisect.Terms{Bad: "broken", Good: "fixed"}
	if _, err := pbisect.Start(ctx, env.target, sOpts); err != nil {
		t.Fatalf("Start with custom terms: %v", err)
	}
	gotTerms, err := pbisect.Terms(ctx, env.target)
	if err != nil || gotTerms.Bad != "broken" || gotTerms.Good != "fixed" {
		t.Fatalf("Terms = (%+v, %v), want broken/fixed", gotTerms, err)
	}
}

func TestValidateTermsRapid(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t, "REQ-bisect-terms")

	rapid.Check(t, func(rt *rapid.T) {
		bad := rapid.StringMatching(`custom-[a-z0-9]{2,8}`).Draw(rt, "bad")
		good := rapid.StringMatching(`clean-[a-z0-9]{2,8}`).Draw(rt, "good")
		got, err := pbisect.ValidateTerms(revbisect.Terms{Bad: bad, Good: good})
		if err != nil {
			rt.Fatalf("ValidateTerms(%q, %q) failed: %v", bad, good, err)
		}
		if got.Bad != bad || got.Good != good {
			rt.Fatalf("ValidateTerms = %+v", got)
		}
		// Equal terms always fail.
		if _, eqErr := pbisect.ValidateTerms(revbisect.Terms{Bad: bad, Good: bad}); !errors.Is(eqErr, pbisect.ErrInvalidOptions) {
			rt.Fatalf("expected equal terms %q rejected, got %v", bad, eqErr)
		}
	})
}
