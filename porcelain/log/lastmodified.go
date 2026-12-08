package log

import (
	"context"
	"fmt"
	"strconv"

	"github.com/greatliontech/git-go/diff"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/regex"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/rules/attr"
	"github.com/greatliontech/git-go/syntax/revparse"
)

// LastModifiedOptions configures [LastModified]. Use
// [DefaultLastModifiedOptions] for standard defaults (`Target.HeadRef`, depth
// `0`, `IncludeTrees: false`, and `MaxCount: Unlimited`).
type LastModifiedOptions struct {
	Revision       string
	StartCommit    object.Commit
	Excludes       []string
	ExcludeCommits []object.Commit

	Recursive      bool
	MaxDepth       int
	IncludeTrees   bool
	RelativePrefix string
	CommandPrefix  string
	Pathspecs      []string
	Selector       diff.Selector
	Attrs          attr.Reader
	MaxCount       int

	Disambiguate   revision.DisambiguationHint
	DateParser     revparse.DateParser
	Tracking       revision.TrackingSource
	OperationNames revparse.OperationNameSource
	RegexCompiler  regex.Compiler
	RegexLocale    regex.Locale
	GlobCompiler   pattern.GlobCompiler
}

// DefaultLastModifiedOptions returns [LastModifiedOptions] with standard
// defaults (`Target.HeadRef()`, depth `0`, `IncludeTrees: false`,
// `MaxCount: Unlimited`).
func DefaultLastModifiedOptions() LastModifiedOptions {
	return LastModifiedOptions{
		MaxCount: Unlimited,
	}
}

// LastModifiedResult holds the structured path-to-commit attribution entries
// and shallow/promised report from [LastModified].
type LastModifiedResult struct {
	Entries []revision.LastModifiedEntry
	Report  revision.LastModifiedReport
}

// LastModified attributes each matching tree entry at the starting commit
// (`"HEAD"` by default) to the first commit in default traversal order at which
// no parent holds the identical entry.
func LastModified(ctx context.Context, target Target, opts LastModifiedOptions) (LastModifiedResult, error) {
	if ctx == nil {
		panic("porcelain/log: nil context.Context in LastModified is misuse")
	}
	if err := target.validate("LastModified"); err != nil {
		return LastModifiedResult{}, err
	}
	if opts.Revision != "" && opts.StartCommit != nil {
		return LastModifiedResult{}, &InvalidOptionsError{
			Operation: "LastModified",
			Option:    "StartCommit",
			Reason:    "cannot specify both Revision and StartCommit",
		}
	}
	if len(opts.Excludes) > 0 && len(opts.ExcludeCommits) > 0 {
		return LastModifiedResult{}, &InvalidOptionsError{
			Operation: "LastModified",
			Option:    "ExcludeCommits",
			Reason:    "cannot specify both Excludes and ExcludeCommits",
		}
	}
	if opts.MaxCount < Unlimited {
		return LastModifiedResult{}, &InvalidOptionsError{
			Operation: "LastModified",
			Option:    "MaxCount",
			Value:     strconv.Itoa(opts.MaxCount),
			Reason:    "MaxCount must be >= -1",
		}
	}
	if opts.StartCommit != nil && opts.StartCommit.Format() != target.format {
		return LastModifiedResult{}, &object.FormatMismatchError{Expected: target.format, Actual: opts.StartCommit.Format()}
	}
	for _, exCm := range opts.ExcludeCommits {
		if exCm == nil {
			return LastModifiedResult{}, &InvalidOptionsError{
				Operation: "LastModified",
				Option:    "ExcludeCommits",
				Reason:    "excluded commit must not be nil",
			}
		}
		if exCm.Format() != target.format {
			return LastModifiedResult{}, &object.FormatMismatchError{Expected: target.format, Actual: exCm.Format()}
		}
	}
	sel := normalizeDiffSelector(opts.Selector)
	if len(opts.Pathspecs) > 0 && sel != nil {
		return LastModifiedResult{}, &InvalidOptionsError{
			Operation: "LastModified",
			Option:    "Selector",
			Reason:    "Pathspecs and Selector cannot both be set",
		}
	}
	if fn, ok := opts.GlobCompiler.(pattern.GlobCompilerFunc); ok && fn == nil {
		return LastModifiedResult{}, &InvalidOptionsError{
			Operation: "LastModified",
			Option:    "GlobCompiler",
			Reason:    "typed-nil GlobCompilerFunc",
		}
	}

	compiledSel, _, err := buildPathspecSelector("LastModified", opts.CommandPrefix, opts.Pathspecs, sel, opts.GlobCompiler, opts.Attrs)
	if err != nil {
		return LastModifiedResult{}, err
	}

	lmOpts := revision.LastModifiedOptions{
		Recursive:      opts.Recursive,
		MaxDepth:       opts.MaxDepth,
		IncludeTrees:   opts.IncludeTrees,
		RelativePrefix: opts.RelativePrefix,
		Selector:       compiledSel,
	}
	if opts.MaxCount >= 0 {
		lmOpts.MaxCount = opt.Of(opts.MaxCount)
	}
	if vErr := revision.ValidateLastModifiedOptions(lmOpts); vErr != nil {
		return LastModifiedResult{}, &InvalidOptionsError{
			Operation: "LastModified",
			Option:    "Options",
			Reason:    vErr.Error(),
			Cause:     vErr,
		}
	}
	headRef := target.HeadRef()
	headStr := headRef.String()
	if opts.StartCommit == nil && opts.Revision == "" && target.refs == nil {
		return LastModifiedResult{}, &InvalidOptionsError{
			Operation: "LastModified",
			Option:    "Revision",
			Reason:    fmt.Sprintf("default %s resolution requires reference.Reader on Target", headStr),
		}
	}

	pOpts := revparse.DefaultParseOptions()
	pOpts.DateParser = opts.DateParser
	var parsedRev revparse.Expression
	if opts.StartCommit == nil && opts.Revision != "" {
		var pErr error
		parsedRev, pErr = revparse.ParseWithOptions(target.format, opts.Revision, pOpts)
		if pErr != nil {
			return LastModifiedResult{}, pErr
		}
		if rk, isRng := parsedRev.RangeKind(); isRng {
			if rk == revparse.RangeSymmetric || rk == revparse.RangeNegative {
				return LastModifiedResult{}, &InvalidOptionsError{
					Operation: "LastModified",
					Option:    "Revision",
					Value:     opts.Revision,
					Reason:    "LastModified requires a single positive commit revision or two-dot range",
				}
			}
		}
	}
	parsedExcludes := make([]revparse.Expression, len(opts.Excludes))
	for i, exRaw := range opts.Excludes {
		parsedEx, pErr := revparse.ParseWithOptions(target.format, exRaw, pOpts)
		if pErr != nil {
			return LastModifiedResult{}, pErr
		}
		if inner, isNeg := parsedEx.NegativeTarget(); isNeg {
			parsedExcludes[i] = inner
		} else if parsedEx.IsRange() {
			return LastModifiedResult{}, &InvalidOptionsError{
				Operation: "LastModified",
				Option:    "Excludes",
				Value:     exRaw,
				Reason:    "exclude revision must resolve to a single commit, not a range",
			}
		} else {
			parsedExcludes[i] = parsedEx
		}
	}

	if cErr := ctx.Err(); cErr != nil {
		return LastModifiedResult{}, cErr
	}

	ro := revparse.DefaultResolveOptions()
	ro.Disambiguate = opts.Disambiguate
	ro.DateParser = opts.DateParser
	ro.Tracking = opts.Tracking
	ro.OperationNames = opts.OperationNames
	ro.RegexCompiler = opts.RegexCompiler
	ro.RegexLocale = opts.RegexLocale
	ro.CommandPrefix = opts.CommandPrefix
	ro.History = target.historySource()
	if target.idx != nil {
		ro.Index = target.idx
	}

	aliasedRefs := target.aliasedRefs()
	resolveSingleCommit := func(parsed revparse.Expression, exprStr string, optField string) (object.Commit, error) {
		objRes, eErr := revparse.ResolveObject(ctx, target.objs, aliasedRefs, parsed, ro)
		if eErr != nil {
			return nil, eErr
		}
		obj, oErr := target.objs.Object(ctx, objRes.ID)
		if oErr != nil {
			return nil, oErr
		}
		peeled, plErr := revision.PeelNonTag(ctx, obj)
		if plErr != nil {
			return nil, plErr
		}
		if peeled.Kind() != object.KindCommit {
			return nil, &InvalidOptionsError{
				Operation: "LastModified",
				Option:    optField,
				Value:     exprStr,
				Reason:    fmt.Sprintf("target %s resolves to %s, want commit", exprStr, peeled.Kind()),
			}
		}
		return peeled.(object.Commit), nil
	}

	var startCm object.Commit
	var excludes []object.Commit
	excludes = append(excludes, opts.ExcludeCommits...)

	if opts.StartCommit != nil {
		startCm = opts.StartCommit
	} else if opts.Revision != "" {
		ev, eErr := revparse.Eval(ctx, target.objs, aliasedRefs, parsedRev, ro)
		if eErr != nil {
			return LastModifiedResult{}, eErr
		}
		if ev.IsRange {
			if ev.Range.Walk.Symmetric != nil || len(ev.Range.Walk.Starts) != 1 {
				return LastModifiedResult{}, &InvalidOptionsError{
					Operation: "LastModified",
					Option:    "Revision",
					Value:     opts.Revision,
					Reason:    "LastModified requires exactly 1 positive commit revision",
				}
			}
			startCm = ev.Range.Walk.Starts[0]
			excludes = append(excludes, ev.Range.Walk.Excludes...)
		} else {
			obj, oErr := target.objs.Object(ctx, ev.Object.ID)
			if oErr != nil {
				return LastModifiedResult{}, oErr
			}
			peeled, plErr := revision.PeelNonTag(ctx, obj)
			if plErr != nil {
				return LastModifiedResult{}, plErr
			}
			if peeled.Kind() != object.KindCommit {
				return LastModifiedResult{}, &InvalidOptionsError{
					Operation: "LastModified",
					Option:    "Revision",
					Value:     opts.Revision,
					Reason:    fmt.Sprintf("target %s resolves to %s, want commit", opts.Revision, peeled.Kind()),
				}
			}
			startCm = peeled.(object.Commit)
		}
	} else {
		hRes, hErr := reference.Resolve(ctx, target.refs, headRef)
		if hErr != nil {
			return LastModifiedResult{}, hErr
		}
		if hRes.Unborn || hRes.ID.IsAbsent() {
			return LastModifiedResult{}, &PreconditionFailedError{
				Operation: "LastModified",
				Check:     "unborn-head",
				Subject:   headStr,
				Reason:    "current branch does not have any commits yet",
			}
		}
		obj, oErr := target.objs.Object(ctx, hRes.ID)
		if oErr != nil {
			return LastModifiedResult{}, oErr
		}
		peeled, pErr := revision.PeelNonTag(ctx, obj)
		if pErr != nil {
			return LastModifiedResult{}, pErr
		}
		if peeled.Kind() != object.KindCommit {
			return LastModifiedResult{}, &InvalidOptionsError{
				Operation: "LastModified",
				Option:    "Revision",
				Value:     headStr,
				Reason:    fmt.Sprintf("%s resolves to %s, want commit", headStr, peeled.Kind()),
			}
		}
		startCm = peeled.(object.Commit)
	}

	for i, exRaw := range opts.Excludes {
		cm, cErr := resolveSingleCommit(parsedExcludes[i], exRaw, "Excludes")
		if cErr != nil {
			return LastModifiedResult{}, cErr
		}
		excludes = append(excludes, cm)
	}

	entries, report, err := revision.LastModified(ctx, revision.LastModifiedRequest{
		Start:    startCm,
		Excludes: excludes,
		Options:  lmOpts,
	})
	if err != nil {
		return LastModifiedResult{}, wrapRevisionWalkError("LastModified", err)
	}
	return LastModifiedResult{
		Entries: entries,
		Report:  report,
	}, nil
}
