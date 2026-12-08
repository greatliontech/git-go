// Package island compiles regular-expression rule lists into a
// [pack.IslandClassifier] over an explicitly supplied [regex.Compiler].
//
// Separating regular-expression rule compilation from [pack] keeps core pack
// stream generation free of regular-expression dialect assumptions so Git
// servers and custom storage engines can assign delta islands directly by
// [object.ID] or reference prefix, while Git-compatible callers supply their
// chosen POSIX ERE, native-libc, PCRE2, or Go regexp adapter explicitly.
package island

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/regex"
)

// Rule associates a regular-expression pattern matched against full reference
// names with an optional island-name prefix and diagnostic origin label.
//
// Pattern is compiled verbatim as supplied (without implicit "^" anchoring).
// Callers translating configuration rules apply "^" left-anchoring in the
// configuration translation layer before constructing Rules.
//
// When Prefix is empty, a matching pattern derives the island name solely by
// joining participating capture groups with "-" (all participating groups by
// default, or up to [Options.MaxCaptureGroups] when positive; yielding "" when
// zero capture groups participate or all participating captures are empty).
// When Prefix is non-empty, Prefix is used when the joined capture string is
// empty and Prefix + "-" + joined otherwise.
type Rule struct {
	Prefix  string
	Pattern string
	Origin  string
}

// TooManyCapturesNotice describes a winning [Rule] match in which a capture
// group beyond a configured positive [Options.MaxCaptureGroups] participated.
type TooManyCapturesNotice struct {
	RuleIndex int
	Rule      Rule
	RefName   string
	MaxGroups int
}

// Options configures dialect selection, optional capture-group cap, and
// diagnostic hooks for [Compile].
type Options struct {
	// Dialect selects the regular-expression dialect passed to
	// [regex.Compiler.Compile]. When empty, Dialect is passed through unset so
	// the supplied [regex.Compiler] uses its own default dialect; use
	// [DefaultOptions] to select [regex.DialectERE] explicitly.
	Dialect regex.Dialect
	// MaxCaptureGroups optionally limits how many participating capture groups
	// are joined into an island name. Zero (the default) joins all
	// participating capture groups without limit. Positive values join groups
	// 1..MaxCaptureGroups and trigger OnTooManyCaptures when any capture group
	// above MaxCaptureGroups participates. Negative values fail [Compile] with
	// [*pack.InvalidOptionsError].
	MaxCaptureGroups int
	// OnTooManyCaptures, when non-nil and MaxCaptureGroups > 0, is invoked
	// synchronously (with no locks held) when the winning rule for a reference
	// has a participating capture group above MaxCaptureGroups. Groups
	// 1..MaxCaptureGroups are still joined.
	OnTooManyCaptures func(TooManyCapturesNotice)
}

// DefaultOptions returns [Options] configured with [regex.DialectERE] and
// unbounded participating capture groups.
func DefaultOptions() Options {
	return Options{
		Dialect: regex.DialectERE,
	}
}

type compiledRule struct {
	index   int
	rule    Rule
	matcher regex.Matcher
}

// Classifier evaluates a compiled list of [Rule] values in Git's
// last-match-wins order and implements [pack.IslandClassifier].
type Classifier struct {
	rules             []*compiledRule
	maxCaptureGroups  int
	onTooManyCaptures func(TooManyCapturesNotice)
}

// Compile compiles rules using compiler into a [*Classifier].
//
// Each rule's Pattern is compiled as-is with opts.Dialect, [regex.LocaleC],
// Newline == false, and Origin defaulting to "island-rule" when Rule.Origin is
// empty. When opts.MaxCaptureGroups < 0, Compile fails with
// [*pack.InvalidOptionsError]. When rules is non-empty and compiler is nil, or
// when a compiled matcher lacks occurrence ranges or capture groups, Compile
// fails with [*object.CapabilityUnavailableError].
func Compile(ctx context.Context, compiler regex.Compiler, rules []Rule, opts Options) (*Classifier, error) {
	if ctx == nil {
		panic("island: nil context.Context in Compile is misuse")
	}
	if opts.MaxCaptureGroups < 0 {
		return nil, &pack.InvalidOptionsError{
			Field:  "MaxCaptureGroups",
			Value:  strconv.Itoa(opts.MaxCaptureGroups),
			Reason: "max capture groups must be non-negative",
		}
	}
	if len(rules) > 0 && compiler == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability:         "regex.Compiler",
			Subject:            "island.Compile",
			RequestedSemantics: "submatch regular-expression compiler",
		}
	}
	if len(rules) == 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return &Classifier{
			maxCaptureGroups:  opts.MaxCaptureGroups,
			onTooManyCaptures: opts.OnTooManyCaptures,
		}, nil
	}

	compiled := make([]*compiledRule, 0, len(rules))
	var firstCancelErr error
	for i, r := range rules {
		compileOpts := regex.CompileOptions{
			Dialect: opts.Dialect,
			Locale:  regex.LocaleC,
			Newline: false,
			Origin:  cmp.Or(r.Origin, "island-rule"),
		}
		m, err := compiler.Compile(ctx, r.Pattern, compileOpts)
		if err != nil {
			if isContextCancelError(ctx, err) {
				if firstCancelErr == nil {
					firstCancelErr = err
				}
				continue
			}
			return nil, classifyCompileError(r.Pattern, err)
		}
		if m == nil {
			return nil, &object.CallbackFailedError{
				Callback: "regex.Compiler",
				Subject:  r.Pattern,
				Cause:    errors.New("compiler returned nil Matcher"),
			}
		}
		caps := m.Capabilities()
		if !caps.Ranges || !caps.Captures {
			return nil, &object.CapabilityUnavailableError{
				Capability:         "regex.Captures",
				Subject:            r.Pattern,
				RequestedSemantics: "capture-group regular-expression matcher",
			}
		}
		if firstCancelErr == nil {
			if err := ctx.Err(); err != nil {
				firstCancelErr = err
			}
		}
		compiled = append(compiled, &compiledRule{
			index:   i,
			rule:    r,
			matcher: regex.Serialize(m),
		})
	}
	if firstCancelErr != nil {
		return nil, firstCancelErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &Classifier{
		rules:             compiled,
		maxCaptureGroups:  opts.MaxCaptureGroups,
		onTooManyCaptures: opts.OnTooManyCaptures,
	}, nil
}

func isContextCancelError(ctx context.Context, err error) bool {
	return errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		(ctx.Err() != nil && errors.Is(err, ctx.Err()))
}

// ClassifyRef evaluates the compiled rules against refName in reverse
// configuration order (last match wins) and returns either nil (no rule
// matched) or a single-element slice holding the derived island name.
func (c *Classifier) ClassifyRef(ctx context.Context, refName string) ([]string, error) {
	if ctx == nil {
		panic("island: nil context.Context in ClassifyRef is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c == nil || len(c.rules) == 0 {
		return nil, nil
	}

	req := regex.Request{
		Subject:   refName,
		MaxGroups: -1,
	}

	for i := len(c.rules) - 1; i >= 0; i-- {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		cr := c.rules[i]
		res, err := cr.matcher.Search(ctx, req)
		if err != nil {
			return nil, classifyMatchError(refName, err)
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !res.Matched {
			continue
		}
		if err := regex.ValidateMatch(req, cr.matcher.Capabilities(), res); err != nil {
			return nil, &object.CallbackFailedError{
				Callback: "regex.Matcher",
				Subject:  refName,
				Cause:    err,
			}
		}

		maxSub := len(res.Groups) - 1
		if c.maxCaptureGroups > 0 {
			if c.onTooManyCaptures != nil && maxSub > c.maxCaptureGroups {
				for sub := c.maxCaptureGroups + 1; sub <= maxSub; sub++ {
					if res.Groups[sub].Matched {
						c.onTooManyCaptures(TooManyCapturesNotice{
							RuleIndex: cr.index,
							Rule:      cr.rule,
							RefName:   refName,
							MaxGroups: c.maxCaptureGroups,
						})
						break
					}
				}
			}
			maxSub = min(c.maxCaptureGroups, maxSub)
		}

		var buf strings.Builder
		for sub := 1; sub <= maxSub; sub++ {
			g := res.Groups[sub]
			if !g.Matched {
				continue
			}
			if buf.Len() > 0 {
				buf.WriteByte('-')
			}
			buf.WriteString(refName[g.Start:g.End])
		}
		islandName := buf.String()
		if cr.rule.Prefix != "" {
			if islandName == "" {
				islandName = cr.rule.Prefix
			} else {
				islandName = cr.rule.Prefix + "-" + islandName
			}
		}
		return []string{islandName}, nil
	}
	return nil, nil
}

func classifyCompileError(pattern string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, object.ErrCapabilityUnavailable) ||
		errors.Is(err, object.ErrCallbackFailed) ||
		errors.Is(err, pack.ErrInvalidOptions) {
		return err
	}
	if errors.Is(err, regex.ErrCapabilityUnavailable) {
		return fmt.Errorf("%w: %w", &object.CapabilityUnavailableError{
			Capability:         "regex.Compiler",
			Subject:            pattern,
			RequestedSemantics: err.Error(),
		}, err)
	}
	return &pack.InvalidOptionsError{
		Field:  "IslandRules",
		Value:  pattern,
		Reason: err.Error(),
		Cause:  err,
	}
}

func classifyMatchError(refName string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, object.ErrCapabilityUnavailable) ||
		errors.Is(err, object.ErrStorageFailure) ||
		errors.Is(err, object.ErrCallbackFailed) ||
		errors.Is(err, object.ErrOutcomeUnknown) {
		return err
	}
	if errors.Is(err, regex.ErrCapabilityUnavailable) {
		return fmt.Errorf("%w: %w", &object.CapabilityUnavailableError{
			Capability:         "regex.Matcher",
			Subject:            refName,
			RequestedSemantics: err.Error(),
		}, err)
	}
	return &object.CallbackFailedError{
		Callback: "regex.Matcher",
		Subject:  refName,
		Cause:    err,
	}
}
