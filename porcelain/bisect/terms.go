package bisect

import (
	"context"
	"fmt"

	"github.com/greatliontech/git-go/policy/refpolicy"
	revbisect "github.com/greatliontech/git-go/revision/bisect"
)

// DefaultTerms returns the standard `bad` / `good` bisection terms.
func DefaultTerms() revbisect.Terms {
	return revbisect.DefaultTerms()
}

// OldNewTerms returns the alternate `new` / `old` bisection terms.
func OldNewTerms() revbisect.Terms {
	return revbisect.Terms{Bad: "new", Good: "old"}
}

func isReservedBisectSubcommand(term string) bool {
	switch term {
	case "help", "start", "skip", "next", "reset",
		"visualize", "view", "replay", "log", "run", "terms":
		return true
	default:
		return false
	}
}

// CheckTermFormat validates a single bisection term for role (`"bad"` or
// `"good"`) against Git's `refs/bisect/<term>` reference-name syntax, reserved
// subcommand blacklist, and inverted-vocabulary prohibition.
func CheckTermFormat(term, role string) error {
	if role != "bad" && role != "good" {
		return &InvalidOptionsError{
			Operation: "CheckTermFormat",
			Option:    "Role",
			Value:     role,
			Reason:    "term role must be \"bad\" or \"good\"",
		}
	}
	if term == "" || !refpolicy.IsValidRefName("refs/bisect/"+term) {
		return &InvalidOptionsError{
			Option: "Terms",
			Value:  term,
			Reason: fmt.Sprintf("%q is not a valid bisection term", term),
		}
	}
	if isReservedBisectSubcommand(term) {
		return &InvalidOptionsError{
			Option: "Terms",
			Value:  term,
			Reason: fmt.Sprintf("cannot use reserved command %q as a bisection term", term),
		}
	}
	if role == "good" && (term == "bad" || term == "new") {
		return &InvalidOptionsError{
			Option: "Terms.Good",
			Value:  term,
			Reason: fmt.Sprintf("cannot use %q as a good term", term),
		}
	}
	if role == "bad" && (term == "good" || term == "old") {
		return &InvalidOptionsError{
			Option: "Terms.Bad",
			Value:  term,
			Reason: fmt.Sprintf("cannot use %q as a bad term", term),
		}
	}
	return nil
}

// ValidateTerms validates an explicit (Bad, Good) term pair, applying defaults
// (`bad` / `good`) for empty fields and rejecting equal, malformed, reserved,
// or inverted terms with [*InvalidOptionsError].
func ValidateTerms(terms revbisect.Terms) (revbisect.Terms, error) {
	eff := terms.Effective()
	if eff.Bad == eff.Good {
		return revbisect.Terms{}, &InvalidOptionsError{
			Option: "Terms",
			Value:  eff.Bad,
			Reason: "bad and good terms must be distinct",
		}
	}
	if err := CheckTermFormat(eff.Bad, "bad"); err != nil {
		return revbisect.Terms{}, err
	}
	if err := CheckTermFormat(eff.Good, "good"); err != nil {
		return revbisect.Terms{}, err
	}
	return eff, nil
}

// ResolveCommandTerm classifies a classification command token (`bad`, `good`,
// `new`, `old`, `skip`, or custom term) against currently established terms:
//   - When `hasTermsFile` is false (`BISECT_TERMS` not yet written), `bad`/`good`
//     establishes `bad`/`good` and `new`/`old` establishes `new`/`old`.
//   - When `hasTermsFile` is true, mixing vocabularies (e.g. invoking `old` in
//     a `bad`/`good` session) fails as [*InvalidOptionsError].
func ResolveCommandTerm(
	current revbisect.Terms,
	hasTermsFile bool,
	cmd string,
) (verdict revbisect.Verdict, resolved revbisect.Terms, writeTerms bool, err error) {
	eff := current.Effective()
	if cmd == "skip" {
		return revbisect.VerdictSkip, eff, false, nil
	}
	if !hasTermsFile {
		switch cmd {
		case "bad":
			t, vErr := ValidateTerms(DefaultTerms())
			return revbisect.VerdictBad, t, true, vErr
		case "good":
			t, vErr := ValidateTerms(DefaultTerms())
			return revbisect.VerdictGood, t, true, vErr
		case "new":
			t, vErr := ValidateTerms(OldNewTerms())
			return revbisect.VerdictBad, t, true, vErr
		case "old":
			t, vErr := ValidateTerms(OldNewTerms())
			return revbisect.VerdictGood, t, true, vErr
		}
	}
	if cmd == eff.Bad {
		return revbisect.VerdictBad, eff, !hasTermsFile, nil
	}
	if cmd == eff.Good {
		return revbisect.VerdictGood, eff, !hasTermsFile, nil
	}
	return "", revbisect.Terms{}, false, &InvalidOptionsError{
		Operation: "Classify",
		Option:    "Term",
		Value:     cmd,
		Reason:    fmt.Sprintf("invalid command %q for %s/%s bisection", cmd, eff.Bad, eff.Good),
	}
}

// Terms reads the established `BISECT_TERMS` pair from target without mutating
// state, failing with [*PreconditionError] when no terms are defined.
func Terms(ctx context.Context, target Target) (revbisect.Terms, error) {
	if ctx == nil {
		panic("bisect: nil context.Context in Terms is misuse")
	}
	if _, err := validateReadTarget("Terms", target); err != nil {
		return revbisect.Terms{}, err
	}
	if err := ctx.Err(); err != nil {
		return revbisect.Terms{}, err
	}
	natSt, err := readTargetSnapshot(ctx, target)
	if err != nil {
		return revbisect.Terms{}, err
	}
	if natSt.Bisect == nil || !natSt.Bisect.HasTerms {
		return revbisect.Terms{}, &PreconditionError{
			Operation: "Terms",
			Rule:      "defined-terms",
			Reason:    "no bisection terms defined",
		}
	}
	return ValidateTerms(revbisect.Terms{
		Bad:  natSt.Bisect.BadTerm,
		Good: natSt.Bisect.GoodTerm,
	})
}
