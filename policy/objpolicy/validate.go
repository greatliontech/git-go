// Package objpolicy implements opt-in Git raw object checking, HFS+/NTFS
// path-safety matching, composable validation [Rule] registries, [Options] and
// [check.Policy] evaluation, and [object.Persister] and [object.Store] admission
// decorators.
//
// [WrapStore] intercepts optional [promisor.Persister] (PersistPromisor) and
// object/shallow Store (ChangeShallow) write capabilities alongside
// [object.Persister] (Persist) via [object.CapabilityInterceptor], so
// preserving underlying store capabilities through [object.StoreUnwrapper] and
// [object.UnwrapAs] never opens a side door past object admission policies.
package objpolicy

import (
	"context"
	"slices"

	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/object"
)

const (
	panicNilObject = "objpolicy: nil Object is misuse"
	panicNilStore  = "objpolicy: nil Store is misuse"
)

// DefaultOptions returns baseline [Options] with [DefaultLargePathnameLimit] (4096)
// and unmodified Git fsck default severities.
func DefaultOptions() Options {
	return Options{
		LargePathnameLimit: DefaultLargePathnameLimit,
	}
}

// GitDefaultOptions returns the standard Git tree/object admission profile,
// promoting [CheckHasDotgit] and [CheckLargePathname] from warning to error on top
// of fsck default severities with [DefaultLargePathnameLimit] (4096).
func GitDefaultOptions() Options {
	return Options{
		LargePathnameLimit: DefaultLargePathnameLimit,
		Overrides: map[check.ID]check.Severity{
			CheckHasDotgit:     check.SeverityError,
			CheckLargePathname: check.SeverityError,
		},
	}
}

// StrictFsckOptions returns the strict git-fsck / hash-object admission profile,
// promoting all warnings to error (Strict: true), promoting [CheckBadTagName]
// and [CheckMissingTaggerEntry] from info to error, and setting
// [DefaultLargePathnameLimit] (4096).
func StrictFsckOptions() Options {
	return Options{
		Strict:             true,
		LargePathnameLimit: DefaultLargePathnameLimit,
		Overrides: map[check.ID]check.Severity{
			CheckBadTagName:         check.SeverityError,
			CheckMissingTaggerEntry: check.SeverityError,
		},
	}
}

func newFindingError(f CheckFinding, findings []CheckFinding) *InvalidObjectError {
	return &InvalidObjectError{
		Check: string(f.Check), Field: f.Field, Severity: string(f.EffectiveSeverity),
		Offset: f.Offset, Detail: f.Detail, Findings: slices.Clone(findings),
	}
}

// FirstRefusingFindingError returns an *InvalidObjectError for the first fatal or error finding in rep.
func FirstRefusingFindingError(rep ValidationReport) error {
	for _, f := range rep.Findings {
		if f.EffectiveSeverity == check.SeverityFatal || f.EffectiveSeverity == check.SeverityError {
			return newFindingError(f, rep.Findings)
		}
	}
	return nil
}

// Validate checks a single [object.Object] against opts and link readability rules.
func Validate(ctx context.Context, obj object.Object, opts Options) error {
	if ctx == nil {
		panic("objpolicy: nil context.Context is misuse")
	}
	if obj == nil {
		panic(panicNilObject)
	}
	format, kind := obj.Format(), obj.Kind()
	if !format.Valid() {
		return &object.InvalidIDError{Format: format}
	}
	if err := object.ValidateKind(kind); err != nil {
		return err
	}
	resPolicy, err := resolveCheckPolicy(opts)
	if err != nil {
		return err
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	if kind == object.KindBlob && !opts.Registry.HasCustomRulesFor(kind) {
		return nil
	}
	rawBytes, err := object.ReadAll(ctx, obj)
	if err != nil {
		return err
	}
	content := object.NewBytesContent(rawBytes)
	if kind != object.KindBlob {
		linkObj := obj
		if lazy, lErr := object.NewLazyObject(obj.ID(), kind, content, nil); lErr == nil {
			linkObj = lazy
		}
		if _, err := object.Links(ctx, linkObj); err != nil {
			return err
		}
	}
	rep, err := checkRawObjectWithResolved(ctx, format, []byte(kind.String()), content, resPolicy)
	if err != nil {
		return err
	}
	if fErr := FirstRefusingFindingError(rep); fErr != nil {
		if inv, ok := fErr.(*InvalidObjectError); ok {
			inv.ID = obj.ID()
		}
		return fErr
	}
	return nil
}

// ValidateObject implements [object.Validator] on [Options].
func (o Options) ValidateObject(ctx context.Context, obj object.Object) error {
	return Validate(ctx, obj, o)
}

var _ object.Validator = Options{}
