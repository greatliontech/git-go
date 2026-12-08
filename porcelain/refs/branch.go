package refs

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/config/settings"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/refpolicy"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/syntax/revparse"
)

// TrackMode selects upstream branch-tracking configuration behavior for
// [CreateBranch].
type TrackMode uint8

const (
	// TrackDefault defers to `branch.autoSetupMerge` (default `"true"`, tracking
	// remote-tracking start branches).
	TrackDefault TrackMode = iota
	// TrackDirect (`--track` / `--track=direct`) sets upstream directly on the
	// local or remote-tracking start branch, refusing a non-branch start point.
	TrackDirect
	// TrackInherit (`--track=inherit`) copies `remote` and `merge` settings from
	// the start branch when present.
	TrackInherit
	// TrackNone (`--no-track`) suppresses upstream configuration.
	TrackNone
)

// Valid reports whether m is a defined [TrackMode].
func (m TrackMode) Valid() bool {
	return m <= TrackNone
}

// String returns the canonical name of m.
func (m TrackMode) String() string {
	switch m {
	case TrackDefault:
		return "default"
	case TrackDirect:
		return "direct"
	case TrackInherit:
		return "inherit"
	case TrackNone:
		return "none"
	default:
		return fmt.Sprintf("TrackMode(%d)", uint8(m))
	}
}

// CreateBranchOptions configures [CreateBranch].
type CreateBranchOptions struct {
	Name                    string
	BranchRef               reference.Name
	StartPoint              string
	StartRef                reference.Name
	StartCommitID           object.ID
	Force                   bool
	AllowCheckedOutOverride bool
	Track                   TrackMode
	AutoMerge               settings.AutoMergePolicy
	AutoRebase              settings.AutoRebasePolicy
	CreateReflog            bool
	Committer               *merge.Actor
	IdentityResolver        merge.IdentityResolver
	Clock                   object.Clock
	HistoryMessageOverride  string
	DateParser              revparse.DateParser
	AllowPromisorFetch      bool
	LockWaitBound           time.Duration
	Events                  EventSink
}

// DefaultCreateBranchOptions returns default [CreateBranchOptions].
func DefaultCreateBranchOptions() CreateBranchOptions {
	return CreateBranchOptions{}
}

// TrackingSetupReport describes any `branch.<name>.*` configuration written by
// [CreateBranch] or [SetBranchUpstream].
type TrackingSetupReport struct {
	Configured bool
	Remote     string
	MergeRefs  []string
	Rebase     bool
}

// CreateBranchResult reports the outcome of [CreateBranch].
type CreateBranchResult struct {
	Ref              reference.Name
	Branch           string
	CommitID         object.ID
	Replaced         bool
	OldCommitID      object.ID
	StartRef         reference.Name
	BatchResult      reference.BatchResult
	HistoryResult    *reflog.BatchResult
	Tracking         TrackingSetupReport
	ProposedTracking *settings.ProposedBranchTracking
	Notices          []string
	Steps            []StepRecord
}

func mergeRefStrings(refs []reference.Name) []string {
	if len(refs) == 0 {
		return nil
	}
	out := make([]string, len(refs))
	for i, r := range refs {
		out[i] = r.String()
	}
	return out
}

func formatRebaseInfo(info settings.BranchTrackingInfo) string {
	if info.HasRebaseMode {
		return info.RebaseMode.String()
	}
	return ""
}

func validateShortBranchName(op, raw string) (reference.Name, error) {
	return validateShortBranchNameWithOpt(op, "Name", raw)
}

func validateShortBranchNameWithOpt(op, optName, raw string) (reference.Name, error) {
	if raw == "" {
		return reference.Name{}, &InvalidOptionsError{
			Operation: op,
			Option:    optName,
			Reason:    "branch name must not be empty",
		}
	}
	if raw == "HEAD" || strings.HasPrefix(raw, "-") {
		return reference.Name{}, &InvalidOptionsError{
			Operation: op,
			Option:    optName,
			Value:     raw,
			Reason:    "not a valid branch name",
		}
	}
	full := "refs/heads/" + raw
	if !refpolicy.IsValidRefName(full) {
		return reference.Name{}, &InvalidOptionsError{
			Operation: op,
			Option:    optName,
			Value:     raw,
			Reason:    "branch name fails reference-format rules",
		}
	}
	return reference.NewName(full)
}

func validateLocalBranchInput(
	op, nameOpt, refOpt, rawName string,
	branchRef reference.Name,
	allowEmpty bool,
) (short string, fullRef reference.Name, hasInput bool, err error) {
	if rawName != "" && !branchRef.IsZero() {
		return "", reference.Name{}, false, &InvalidOptionsError{
			Operation: op,
			Option:    refOpt,
			Reason:    fmt.Sprintf("%s and %s cannot both be set", nameOpt, refOpt),
		}
	}
	if !branchRef.IsZero() {
		s := branchRef.String()
		shortSuffix, ok := strings.CutPrefix(s, "refs/heads/")
		if !ok || shortSuffix == "" || shortSuffix == "HEAD" || strings.HasPrefix(shortSuffix, "-") || !refpolicy.IsValidRefName(s) {
			return "", reference.Name{}, false, &InvalidOptionsError{
				Operation: op,
				Option:    refOpt,
				Value:     s,
				Reason:    "must be a valid refs/heads/* branch reference",
			}
		}
		return shortSuffix, branchRef, true, nil
	}
	if rawName != "" {
		ref, vErr := validateShortBranchNameWithOpt(op, nameOpt, rawName)
		if vErr != nil {
			return "", reference.Name{}, false, vErr
		}
		return rawName, ref, true, nil
	}
	if !allowEmpty {
		return "", reference.Name{}, false, &InvalidOptionsError{
			Operation: op,
			Option:    nameOpt,
			Reason:    fmt.Sprintf("%s or %s is required", nameOpt, refOpt),
		}
	}
	return "", reference.Name{}, false, nil
}

func peelIDToCommit(ctx context.Context, objs object.Reader, id object.ID) (object.Commit, error) {
	raw, err := objs.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	peeled, err := revision.PeelToKind(ctx, object.BindReader(raw, objs), object.KindCommit)
	if err != nil {
		return nil, err
	}
	return peeled.(object.Commit), nil
}

func peelIDToNonTag(ctx context.Context, objs object.Reader, id object.ID) (object.Object, error) {
	raw, err := objs.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	return revision.PeelNonTag(ctx, object.BindReader(raw, objs))
}

func validateBranchStartInputs(
	op string,
	expectedFmt object.Format,
	startSpec string,
	startRef reference.Name,
	startID object.ID,
) error {
	startSources := 0
	if startSpec != "" {
		startSources++
	}
	if !startRef.IsZero() {
		startSources++
	}
	if startID.IsSet() {
		startSources++
	}
	if startSources > 1 {
		return &InvalidOptionsError{
			Operation: op,
			Option:    "StartPoint",
			Reason:    "at most one of StartPoint, StartRef, or StartCommitID may be set",
		}
	}
	if startID.IsSet() {
		if startID.Format() != expectedFmt {
			return &object.FormatMismatchError{
				Expected: expectedFmt,
				Actual:   startID.Format(),
			}
		}
		if startID.IsNull() {
			return &InvalidOptionsError{
				Operation: op,
				Option:    "StartCommitID",
				Value:     startID.String(),
				Reason:    "StartCommitID must not be null",
			}
		}
	}
	if !startRef.IsZero() {
		if _, err := reference.NewName(startRef.String()); err != nil {
			return &InvalidOptionsError{
				Operation: op,
				Option:    "StartRef",
				Value:     startRef.String(),
				Reason:    err.Error(),
				Cause:     err,
			}
		}
	}
	return nil
}

func resolveBranchOrCommitStart(
	ctx context.Context,
	target Target,
	op string,
	startSpec string,
	startRef reference.Name,
	startID object.ID,
	dateParser revparse.DateParser,
	allowFetch bool,
) (commitID object.ID, realRef reference.Name, ambiguousRef bool, startLabel string, err error) {
	if err := validateBranchStartInputs(op, target.Format(), startSpec, startRef, startID); err != nil {
		return object.ID{}, reference.Name{}, false, "", err
	}

	if startID.IsSet() {
		peeled, pErr := peelIDToCommit(ctx, target.Objects(), startID)
		if pErr != nil {
			return object.ID{}, reference.Name{}, false, "", &PreconditionFailedError{
				Operation: op,
				Check:     "start-commit",
				Subject:   startID.String(),
				Reason:    "start object does not peel to a commit",
				Cause:     pErr,
			}
		}
		return peeled.ID(), reference.Name{}, false, startID.String(), nil
	}

	if !startRef.IsZero() {
		res, rErr := reference.Resolve(ctx, target.References(), startRef)
		if rErr != nil {
			return object.ID{}, reference.Name{}, false, "", &PreconditionFailedError{
				Operation: op,
				Check:     "start-point",
				Subject:   startRef.String(),
				Reason:    rErr.Error(),
				Cause:     rErr,
			}
		}
		if res.Unborn || !res.ID.IsSet() {
			return object.ID{}, reference.Name{}, false, "", &PreconditionFailedError{
				Operation: op,
				Check:     "start-point",
				Subject:   startRef.String(),
				Reason:    fmt.Sprintf("start reference %q is unborn", startRef),
			}
		}
		peeled, pErr := peelIDToCommit(ctx, target.Objects(), res.ID)
		if pErr != nil {
			return object.ID{}, reference.Name{}, false, "", &PreconditionFailedError{
				Operation: op,
				Check:     "start-commit",
				Subject:   startRef.String(),
				Reason:    "start reference does not peel to a commit",
				Cause:     pErr,
			}
		}
		if !res.Name.IsZero() && strings.HasPrefix(res.Name.String(), "refs/") {
			realRef = res.Name
		}
		return peeled.ID(), realRef, false, startRef.String(), nil
	}

	headName := target.headRefName()
	if startSpec == "" || startSpec == headName.String() {
		res, rErr := reference.Resolve(ctx, target.References(), headName)
		if rErr != nil {
			return object.ID{}, reference.Name{}, false, "", &PreconditionFailedError{
				Operation: op,
				Check:     "start-point",
				Subject:   headName.String(),
				Reason:    rErr.Error(),
				Cause:     rErr,
			}
		}
		if res.Unborn || !res.ID.IsSet() {
			return object.ID{}, reference.Name{}, false, "", &PreconditionFailedError{
				Operation: op,
				Check:     "start-point",
				Subject:   headName.String(),
				Reason:    fmt.Sprintf("%s is unborn", headName),
			}
		}
		peeled, pErr := peelIDToCommit(ctx, target.Objects(), res.ID)
		if pErr != nil {
			return object.ID{}, reference.Name{}, false, "", &PreconditionFailedError{
				Operation: op,
				Check:     "start-commit",
				Subject:   headName.String(),
				Reason:    "start point does not peel to a commit",
				Cause:     pErr,
			}
		}
		if !res.Name.IsZero() && strings.HasPrefix(res.Name.String(), "refs/") {
			realRef = res.Name
		}
		return peeled.ID(), realRef, false, headName.String(), nil
	}

	rOpts := revparse.DefaultResolveOptions()
	rOpts.Disambiguate = revision.HintCommittish
	rOpts.History = target.historySource()
	rOpts.Tracking = target.Tracking()
	rOpts.DateParser = dateParser
	rOpts.AllowPromisorFetch = allowFetch

	res, rErr := revparse.Resolve(ctx, target.Objects(), target.aliasedRefs(), target.Format(), startSpec, rOpts)
	if rErr != nil {
		return object.ID{}, reference.Name{}, false, "", &PreconditionFailedError{
			Operation: op,
			Check:     "start-point",
			Subject:   startSpec,
			Reason:    rErr.Error(),
			Cause:     rErr,
		}
	}
	if res.IsRange {
		return object.ID{}, reference.Name{}, false, "", &InvalidOptionsError{
			Operation: op,
			Option:    "StartPoint",
			Value:     startSpec,
			Reason:    "start point must resolve to a single commit, not a range",
		}
	}
	peeled, pErr := peelIDToCommit(ctx, target.Objects(), res.Object.ID)
	if pErr != nil {
		return object.ID{}, reference.Name{}, false, "", &PreconditionFailedError{
			Operation: op,
			Check:     "start-commit",
			Subject:   startSpec,
			Reason:    "start point does not peel to a commit",
			Cause:     pErr,
		}
	}

	// Determine unambiguous reference completion (`realRef`) when `startSpec`
	// itself is a reference spelling (without commit/peel operators).
	matchedRef, refCount, dErr := dwimSingleRefWithHead(ctx, target.References(), startSpec, target.headRefName())
	if dErr != nil {
		return object.ID{}, reference.Name{}, false, "", dErr
	}
	if refCount > 1 {
		return peeled.ID(), reference.Name{}, true, startSpec, nil
	}
	return peeled.ID(), matchedRef, false, startSpec, nil
}

func dwimSingleRef(ctx context.Context, refs reference.Reader, spelling string) (reference.Name, int, error) {
	return dwimSingleRefWithHead(ctx, refs, spelling, reference.MustNewName("HEAD"))
}

func dwimSingleRefWithHead(ctx context.Context, refs reference.Reader, spelling string, headRef reference.Name) (reference.Name, int, error) {
	if spelling == "" || refs == nil {
		return reference.Name{}, 0, nil
	}
	if spelling == "@" || spelling == "HEAD" {
		if !headRef.IsZero() {
			spelling = headRef.String()
		} else {
			spelling = "HEAD"
		}
	}
	candidates := []string{
		spelling,
		"refs/" + spelling,
		"refs/tags/" + spelling,
		"refs/heads/" + spelling,
		"refs/remotes/" + spelling,
		"refs/remotes/" + spelling + "/HEAD",
	}
	var first reference.Name
	seen := make(map[string]bool, len(candidates))
	count := 0
	for i, cand := range candidates {
		if err := ctx.Err(); err != nil {
			return reference.Name{}, 0, err
		}
		isConfiguredHead := i == 0 && !headRef.IsZero() && cand == headRef.String()
		if !isConfiguredHead && !refpolicy.IsValidRefName(cand) {
			continue
		}
		cn, nErr := reference.NewName(cand)
		if nErr != nil {
			continue
		}
		res, rErr := reference.Resolve(ctx, refs, cn)
		if rErr != nil {
			if errors.Is(rErr, reference.ErrNotExist) ||
				errors.Is(rErr, reference.ErrInvalidName) ||
				errors.Is(rErr, reference.ErrUnresolvable) {
				continue
			}
			return reference.Name{}, 0, rErr
		}
		if res.Unborn || !res.ID.IsSet() || res.Name.IsZero() {
			continue
		}
		key := res.Name.String()
		if seen[key] {
			continue
		}
		seen[key] = true
		if count == 0 {
			first = res.Name
		}
		count++
	}
	return first, count, nil
}

// ResolveStartRefForTracking resolves `spelling` to a canonical unambiguous
// reference name (`refs/heads/*`, `refs/remotes/*`, `refs/tags/*`, etc.) for
// branch-tracking preflight.
func ResolveStartRefForTracking(ctx context.Context, refs reference.Reader, spelling string) (reference.Name, bool, error) {
	return ResolveStartRefForTrackingWithHead(ctx, refs, spelling, reference.MustNewName("HEAD"))
}

// ResolveStartRefForTrackingWithHead resolves `spelling` to a canonical
// unambiguous reference name for branch-tracking preflight, substituting
// `headRef` (or `"HEAD"` when zero) for `"@"` and `"HEAD"` spellings.
func ResolveStartRefForTrackingWithHead(ctx context.Context, refs reference.Reader, spelling string, headRef reference.Name) (reference.Name, bool, error) {
	matched, count, err := dwimSingleRefWithHead(ctx, refs, spelling, headRef)
	if err != nil {
		return reference.Name{}, false, err
	}
	if count > 1 {
		return reference.Name{}, true, nil
	}
	return matched, false, nil
}

// PlannedBranchTracking describes the preflight-validated branch-tracking
// configuration computed by [PlanBranchTracking].
type PlannedBranchTracking struct {
	Apply      bool
	SelfSkip   bool
	RemoteName string
	MergeRefs  []reference.Name
	SetRebase  bool
}

// PlanBranchTracking validates and computes upstream tracking settings for
// creating `branchShort` from `realRef` (`startSpec` for error diagnostics)
// before mutating references or working-tree files.
func PlanBranchTracking(
	ctx context.Context,
	target Target,
	op string,
	branchShort string,
	startSpec string,
	realRef reference.Name,
	ambiguousRef bool,
	explicitTrack TrackMode,
	explicitAutoMerge settings.AutoMergePolicy,
	explicitAutoRebase settings.AutoRebasePolicy,
	requireDirect bool,
) (PlannedBranchTracking, error) {
	if !explicitTrack.Valid() {
		return PlannedBranchTracking{}, &InvalidOptionsError{
			Operation: op,
			Option:    "Track",
			Value:     explicitTrack.String(),
			Reason:    "unknown TrackMode",
		}
	}
	if !explicitAutoMerge.Valid() {
		return PlannedBranchTracking{}, &InvalidOptionsError{
			Operation: op,
			Option:    "AutoMerge",
			Value:     explicitAutoMerge.String(),
			Reason:    "unknown AutoMergePolicy",
		}
	}
	if !explicitAutoRebase.Valid() {
		return PlannedBranchTracking{}, &InvalidOptionsError{
			Operation: op,
			Option:    "AutoRebase",
			Value:     explicitAutoRebase.String(),
			Reason:    "unknown AutoRebasePolicy",
		}
	}
	cfg := target.Config()

	autoMerge := explicitAutoMerge
	autoRebase := explicitAutoRebase
	if cfg != nil && (autoMerge == settings.AutoMergeDefault || autoRebase == settings.AutoRebaseDefault) {
		bs, cErr := cfg.ReadBranchSettings(ctx)
		if cErr != nil {
			return PlannedBranchTracking{}, cErr
		}
		if autoMerge == settings.AutoMergeDefault {
			if !bs.AutoMerge.Valid() {
				return PlannedBranchTracking{}, &InvalidOptionsError{
					Operation: op,
					Option:    "AutoMerge",
					Value:     bs.AutoMerge.String(),
					Reason:    "unrecognized branch.autoSetupMerge value",
				}
			}
			autoMerge = bs.AutoMerge
		}
		if autoRebase == settings.AutoRebaseDefault {
			if !bs.AutoRebase.Valid() {
				return PlannedBranchTracking{}, &InvalidOptionsError{
					Operation: op,
					Option:    "AutoRebase",
					Value:     bs.AutoRebase.String(),
					Reason:    "unrecognized branch.autoSetupRebase value",
				}
			}
			autoRebase = bs.AutoRebase
		}
	}
	if autoMerge == settings.AutoMergeDefault {
		autoMerge = settings.AutoMergeTrue
	}
	if autoRebase == settings.AutoRebaseDefault {
		autoRebase = settings.AutoRebaseNever
	}

	effMode := "remote-only"
	explicitTracking := requireDirect
	switch explicitTrack {
	case TrackNone:
		return PlannedBranchTracking{}, nil
	case TrackDirect:
		effMode = "direct"
		explicitTracking = true
	case TrackInherit:
		effMode = "inherit"
	case TrackDefault:
		if requireDirect {
			effMode = "direct"
		} else {
			switch autoMerge {
			case settings.AutoMergeFalse:
				return PlannedBranchTracking{}, nil
			case settings.AutoMergeAlways:
				effMode = "always"
			case settings.AutoMergeInherit:
				effMode = "inherit"
			case settings.AutoMergeSimple:
				effMode = "simple"
			case settings.AutoMergeTrue:
				effMode = "remote-only"
			}
		}
	}

	if ambiguousRef {
		return PlannedBranchTracking{}, &PreconditionFailedError{
			Operation: op,
			Check:     "ambiguous-start-ref",
			Subject:   startSpec,
			Reason:    fmt.Sprintf("ambiguous reference name %q", startSpec),
		}
	}

	if realRef.IsZero() {
		if explicitTracking {
			return PlannedBranchTracking{}, &PreconditionFailedError{
				Operation: op,
				Check:     "upstream-is-branch",
				Subject:   startSpec,
				Reason:    fmt.Sprintf("starting point %q is not a branch", startSpec),
			}
		}
		return PlannedBranchTracking{}, nil
	}

	realStr := realRef.String()
	isLocalBranch := strings.HasPrefix(realStr, "refs/heads/")
	var matches []settings.RemoteTrackingMatch
	if !isLocalBranch && cfg != nil {
		var mErr error
		matches, mErr = cfg.ResolveRemoteTrackingMatches(ctx, realRef, target.Format())
		if mErr != nil {
			return PlannedBranchTracking{}, mErr
		}
	}
	if !isLocalBranch && len(matches) == 0 {
		if cfg == nil && strings.HasPrefix(realStr, "refs/remotes/") {
			rest := strings.TrimPrefix(realStr, "refs/remotes/")
			if slash := strings.IndexByte(rest, '/'); slash > 0 && slash+1 < len(rest) && rest[slash+1:] != "HEAD" {
				if srcName, nErr := reference.NewName("refs/heads/" + rest[slash+1:]); nErr == nil {
					matches = []settings.RemoteTrackingMatch{{
						RemoteName: rest[:slash],
						SourceRef:  srcName,
					}}
				}
			}
		}
	}
	if !isLocalBranch && len(matches) == 0 {
		if explicitTracking {
			return PlannedBranchTracking{}, &PreconditionFailedError{
				Operation: op,
				Check:     "upstream-is-branch",
				Subject:   startSpec,
				Observed:  realStr,
				Reason:    fmt.Sprintf("starting point %q (%s) is not a local or remote-tracking branch", startSpec, realStr),
			}
		}
		return PlannedBranchTracking{}, nil
	}

	if effMode == "inherit" {
		var inhRem string
		var inhMerges []reference.Name
		var hasTrack bool
		if cfg != nil {
			var srcShort string
			if isLocalBranch {
				srcShort = strings.TrimPrefix(realStr, "refs/heads/")
			} else {
				srcShort = realStr
			}
			info, lErr := cfg.LookupBranchTracking(ctx, srcShort, target.Format(), target.References())
			if lErr != nil {
				return PlannedBranchTracking{}, lErr
			}
			inhRem = info.RemoteName
			inhMerges = info.MergeRefs
			hasTrack = info.HasTracking
		} else if isLocalBranch && target.Tracking() != nil {
			srcShort := strings.TrimPrefix(realStr, "refs/heads/")
			if bt, ok := target.Tracking().LookupBranchTracking(srcShort); ok && !bt.Upstream.IsZero() {
				upStr := bt.Upstream.String()
				if strings.HasPrefix(upStr, "refs/heads/") {
					inhRem = "."
					inhMerges = []reference.Name{bt.Upstream}
					hasTrack = true
				} else if strings.HasPrefix(upStr, "refs/remotes/") {
					rest := strings.TrimPrefix(upStr, "refs/remotes/")
					if slash := strings.IndexByte(rest, '/'); slash > 0 && slash+1 < len(rest) && rest[slash+1:] != "HEAD" {
						if mName, nErr := reference.NewName("refs/heads/" + rest[slash+1:]); nErr == nil {
							inhRem = rest[:slash]
							inhMerges = []reference.Name{mName}
							hasTrack = true
						}
					}
				}
			}
		}
		if !hasTrack || inhRem == "" || len(inhMerges) == 0 {
			return PlannedBranchTracking{}, nil
		}
		isRemote := inhRem != "."
		reb := autoRebase.ShouldSetupRebase(isRemote)
		if reb && len(inhMerges) > 1 {
			return PlannedBranchTracking{}, &PreconditionFailedError{
				Operation: op,
				Check:     "inherit-multiple-rebase",
				Subject:   branchShort,
				Reason:    "cannot inherit multiple upstream merge references when rebase is enabled",
			}
		}
		if selfRef, nErr := reference.NewName("refs/heads/" + branchShort); nErr == nil && !isRemote && slices.Contains(inhMerges, selfRef) {
			return PlannedBranchTracking{SelfSkip: true}, nil
		}
		return PlannedBranchTracking{
			Apply:      true,
			RemoteName: inhRem,
			MergeRefs:  slices.Clone(inhMerges),
			SetRebase:  reb,
		}, nil
	}

	if len(matches) > 1 {
		remNames := make([]string, len(matches))
		for i, m := range matches {
			remNames[i] = m.RemoteName
		}
		return PlannedBranchTracking{}, &PreconditionFailedError{
			Operation: op,
			Check:     "ambiguous-remote-tracking",
			Subject:   realStr,
			Observed:  strings.Join(remNames, ","),
			Reason:    fmt.Sprintf("multiple remotes map to remote-tracking reference %s", realStr),
		}
	}

	if len(matches) == 1 {
		srcRef := matches[0].SourceRef
		if effMode == "simple" {
			trackedShort, ok := strings.CutPrefix(srcRef.String(), "refs/heads/")
			if !ok || trackedShort != branchShort {
				return PlannedBranchTracking{}, nil
			}
		}
		return PlannedBranchTracking{
			Apply:      true,
			RemoteName: matches[0].RemoteName,
			MergeRefs:  []reference.Name{srcRef},
			SetRebase:  autoRebase.ShouldSetupRebase(true),
		}, nil
	}

	// Local branch (`isLocalBranch == true`).
	if effMode != "direct" && effMode != "always" {
		return PlannedBranchTracking{}, nil
	}
	if realStr == "refs/heads/"+branchShort {
		return PlannedBranchTracking{SelfSkip: true}, nil
	}
	return PlannedBranchTracking{
		Apply:      true,
		RemoteName: ".",
		MergeRefs:  []reference.Name{realRef},
		SetRebase:  autoRebase.ShouldSetupRebase(false),
	}, nil
}

func rawReferenceReader(refs reference.Reader) reference.Reader {
	if refs == nil {
		return nil
	}
	if st, ok := refs.(reference.Store); ok {
		if rv := reference.RawView(st); rv != nil {
			return rv
		}
	}
	if st, ok := reference.UnwrapAs[reference.Store](refs); ok {
		if rv := reference.RawView(st); rv != nil {
			return rv
		}
	}
	return refs
}

func inspectDirectOrMissingRef(ctx context.Context, refs reference.Reader, name reference.Name) (reference.Value, bool, error) {
	raw := rawReferenceReader(refs)
	val, err := raw.Lookup(ctx, name)
	if err != nil {
		if errors.Is(err, reference.ErrNotExist) {
			return reference.Value{}, false, nil
		}
		return reference.Value{}, false, err
	}
	return val, true, nil
}

func effectiveLockTimeout(d time.Duration) opt.Val[time.Duration] {
	if d <= 0 {
		return opt.Val[time.Duration]{}
	}
	return opt.Of(d)
}

// CreateBranch creates or force-resets `refs/heads/<Name>` at the resolved
// start commit and applies any selected `branch.<Name>.*` tracking
// configuration.
func CreateBranch(ctx context.Context, target Target, opts CreateBranchOptions) (CreateBranchResult, error) {
	if ctx == nil {
		panic("porcelain/refs: nil context.Context in CreateBranch is misuse")
	}
	refStore, err := target.requireRefStore("CreateBranch")
	if err != nil {
		return CreateBranchResult{}, err
	}
	if !opts.Track.Valid() {
		return CreateBranchResult{}, &InvalidOptionsError{
			Operation: "CreateBranch",
			Option:    "Track",
			Value:     opts.Track.String(),
			Reason:    "unknown TrackMode",
		}
	}
	if !opts.AutoMerge.Valid() {
		return CreateBranchResult{}, &InvalidOptionsError{
			Operation: "CreateBranch",
			Option:    "AutoMerge",
			Value:     opts.AutoMerge.String(),
			Reason:    "unknown AutoMergePolicy",
		}
	}
	if !opts.AutoRebase.Valid() {
		return CreateBranchResult{}, &InvalidOptionsError{
			Operation: "CreateBranch",
			Option:    "AutoRebase",
			Value:     opts.AutoRebase.String(),
			Reason:    "unknown AutoRebasePolicy",
		}
	}
	if opts.LockWaitBound < 0 {
		return CreateBranchResult{}, &InvalidOptionsError{
			Operation: "CreateBranch",
			Option:    "LockWaitBound",
			Reason:    "LockWaitBound must be non-negative",
		}
	}
	branchShort, branchRef, _, err := validateLocalBranchInput("CreateBranch", "Name", "BranchRef", opts.Name, opts.BranchRef, false)
	if err != nil {
		return CreateBranchResult{}, err
	}
	if err := validateBranchStartInputs("CreateBranch", target.Format(), opts.StartPoint, opts.StartRef, opts.StartCommitID); err != nil {
		return CreateBranchResult{}, err
	}
	if err := validateRefCommitterInputs("CreateBranch", opts.Committer, opts.IdentityResolver, opts.Clock); err != nil {
		return CreateBranchResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return CreateBranchResult{}, err
	}
	committer, err := resolveReflogCommitter(ctx, "CreateBranch", opts.Committer, opts.IdentityResolver, opts.Clock)
	if err != nil {
		return CreateBranchResult{}, err
	}

	existingVal, existed, err := inspectDirectOrMissingRef(ctx, refStore, branchRef)
	if err != nil {
		return CreateBranchResult{}, err
	}
	if existed && !opts.Force {
		return CreateBranchResult{}, &PreconditionFailedError{
			Operation: "CreateBranch",
			Check:     "branch-absent",
			Subject:   branchRef.String(),
			Reason:    fmt.Sprintf("branch %q already exists", branchShort),
			Cause:     &reference.AlreadyExistsError{Name: branchRef, Found: existingVal},
		}
	}
	if existed && !opts.AllowCheckedOutOverride {
		atts, aErr := target.effectiveWorktreeAttachments(ctx)
		if aErr != nil {
			return CreateBranchResult{}, aErr
		}
		for _, att := range atts {
			if !att.Detached && att.CheckedOutBranch == branchRef {
				return CreateBranchResult{}, &PreconditionFailedError{
					Operation: "CreateBranch",
					Check:     "not-checked-out",
					Subject:   branchRef.String(),
					Observed:  att.WorktreeID,
					Reason:    fmt.Sprintf("branch %q is checked out in worktree %q", branchShort, att.WorktreeID),
				}
			}
		}
	}

	commitID, realRef, ambiguousRef, startLabel, err := resolveBranchOrCommitStart(
		ctx,
		target,
		"CreateBranch",
		opts.StartPoint,
		opts.StartRef,
		opts.StartCommitID,
		opts.DateParser,
		opts.AllowPromisorFetch,
	)
	if err != nil {
		return CreateBranchResult{}, err
	}

	trackPlan, err := PlanBranchTracking(
		ctx,
		target,
		"CreateBranch",
		branchShort,
		startLabel,
		realRef,
		ambiguousRef,
		opts.Track,
		opts.AutoMerge,
		opts.AutoRebase,
		false,
	)
	if err != nil {
		return CreateBranchResult{}, err
	}

	var cfgStore ConfigStore
	if trackPlan.Apply && !trackPlan.SelfSkip && target.Config() != nil {
		cfgStore, err = target.requireConfigStore("CreateBranch")
		if err != nil {
			return CreateBranchResult{
				ProposedTracking: &settings.ProposedBranchTracking{
					Branch:    branchShort,
					Remote:    trackPlan.RemoteName,
					MergeRefs: slices.Clone(trackPlan.MergeRefs),
					Rebase:    trackPlan.SetRebase,
					Applied:   false,
				},
			}, err
		}
	}

	exp := reference.ExpectNoRef()
	var oldCommitID object.ID
	if existed {
		exp = reference.ExpectValue(existingVal)
		if existingVal.IsDirect() {
			oldCommitID = existingVal.TargetID()
		}
	}

	msg := opts.HistoryMessageOverride
	if msg == "" {
		if existed {
			msg = "branch: Reset to " + startLabel
		} else {
			msg = "branch: Created from " + startLabel
		}
	}

	batchCtx := repository.WithLogMetadata(ctx, committer, msg)
	if opts.CreateReflog {
		batchCtx = repository.WithRecordHistory(batchCtx)
	}
	if opts.AllowCheckedOutOverride {
		batchCtx = reference.WithAllowCheckedOutRefs(batchCtx, branchRef)
	}
	if opts.AllowPromisorFetch {
		batchCtx = repository.WithFetchOnMiss(batchCtx)
	}

	var out CreateBranchResult
	out.Ref = branchRef
	out.Branch = branchShort
	out.CommitID = commitID
	out.Replaced = existed
	out.OldCommitID = oldCommitID
	out.StartRef = realRef

	if bu, ok := reference.UnwrapAs[reflog.BatchUpdater](refStore); ok {
		var logInput opt.Val[reflog.Input]
		if opts.CreateReflog {
			logInput = opt.Of(reflog.Input{
				Committer: committer,
				Message:   msg,
			})
		}
		hRes, uErr := bu.UpdateWithLog(batchCtx, reflog.Batch{
			Updates: []reflog.BatchUpdate{{
				Name:    branchRef,
				Old:     exp,
				New:     reference.SetDirect(commitID),
				NoDeref: true,
				Log:     logInput,
			}},
			LockTimeout: effectiveLockTimeout(opts.LockWaitBound),
		})
		if uErr != nil {
			return out, uErr
		}
		out.HistoryResult = &hRes
		out.BatchResult = reflog.ToRefBatchResult(hRes)
	} else {
		bRes, uErr := refStore.Update(batchCtx, reference.Batch{
			Updates: []reference.Update{{
				Name:    branchRef,
				Old:     exp,
				New:     reference.SetDirect(commitID),
				NoDeref: true,
			}},
			LockTimeout: effectiveLockTimeout(opts.LockWaitBound),
		})
		if uErr != nil {
			return out, uErr
		}
		out.BatchResult = bRes
	}
	recordCompletedStep(ctx, opts.Events, &out.Steps, "CreateBranch", "update-ref", branchRef.String())

	if trackPlan.SelfSkip {
		emitNotice(
			ctx,
			opts.Events,
			&out.Notices,
			"CreateBranch",
			"tracking",
			branchRef.String(),
			fmt.Sprintf("not setting branch %q as its own upstream", branchShort),
		)
	} else if trackPlan.Apply {
		prop := &settings.ProposedBranchTracking{
			Branch:    branchShort,
			Remote:    trackPlan.RemoteName,
			MergeRefs: slices.Clone(trackPlan.MergeRefs),
			Rebase:    trackPlan.SetRebase,
		}
		out.ProposedTracking = prop
		if target.Config() != nil {
			if cfgStore == nil {
				var capErr error
				cfgStore, capErr = target.requireConfigStore("CreateBranch")
				if capErr != nil {
					return out, &PhaseFailureError{
						Operation: "CreateBranch",
						Phase:     "set-tracking-config",
						Steps:     slices.Clone(out.Steps),
						Notices:   slices.Clone(out.Notices),
						Cause:     capErr,
					}
				}
			}
			if cErr := cfgStore.SetBranchTracking(ctx, settings.SetBranchTrackingRequest{
				Branch:     branchShort,
				RemoteName: trackPlan.RemoteName,
				MergeRefs:  slices.Clone(trackPlan.MergeRefs),
				SetRebase:  trackPlan.SetRebase,
				WaitBound:  opts.LockWaitBound,
			}); cErr != nil {
				return out, &PhaseFailureError{
					Operation: "CreateBranch",
					Phase:     "set-tracking-config",
					Steps:     slices.Clone(out.Steps),
					Notices:   slices.Clone(out.Notices),
					Cause:     cErr,
				}
			}
			prop.Applied = true
			out.Tracking = TrackingSetupReport{
				Configured: true,
				Remote:     trackPlan.RemoteName,
				MergeRefs:  mergeRefStrings(trackPlan.MergeRefs),
				Rebase:     trackPlan.SetRebase,
			}
			recordCompletedStep(ctx, opts.Events, &out.Steps, "CreateBranch", "set-tracking-config", branchShort)
		}
	}

	return out, nil
}

// SetBranchUpstreamOptions configures [SetBranchUpstream].
type SetBranchUpstreamOptions struct {
	Branch        string
	BranchRef     reference.Name
	Upstream      string
	UpstreamRef   reference.Name
	AutoRebase    settings.AutoRebasePolicy
	LockWaitBound time.Duration
	Events        EventSink
}

// DefaultSetBranchUpstreamOptions returns default [SetBranchUpstreamOptions].
func DefaultSetBranchUpstreamOptions() SetBranchUpstreamOptions {
	return SetBranchUpstreamOptions{}
}

// SetBranchUpstreamResult reports the outcome of [SetBranchUpstream].
type SetBranchUpstreamResult struct {
	Branch      string
	BranchRef   reference.Name
	UpstreamRef reference.Name
	Tracking    TrackingSetupReport
	Notices     []string
	Steps       []StepRecord
}

func resolveTargetLocalBranchName(ctx context.Context, target Target, op, rawBranch string, branchRef reference.Name) (string, reference.Name, error) {
	short, fullRef, hasInput, err := validateLocalBranchInput(op, "Branch", "BranchRef", rawBranch, branchRef, true)
	if err != nil {
		return "", reference.Name{}, err
	}
	if hasInput {
		return short, fullRef, nil
	}
	headName := target.headRefName()
	headVal, err := target.References().Lookup(ctx, headName)
	if err != nil {
		return "", reference.Name{}, &PreconditionFailedError{
			Operation: op,
			Check:     "current-branch",
			Subject:   headName.String(),
			Reason:    fmt.Sprintf("%s does not exist", headName),
			Cause:     err,
		}
	}
	if !headVal.IsSymbolic() || !strings.HasPrefix(headVal.Target().String(), "refs/heads/") {
		return "", reference.Name{}, &PreconditionFailedError{
			Operation: op,
			Check:     "current-branch",
			Subject:   headName.String(),
			Reason:    fmt.Sprintf("%s is detached; explicit branch name is required", headName),
		}
	}
	targetRef := headVal.Target()
	return strings.TrimPrefix(targetRef.String(), "refs/heads/"), targetRef, nil
}

// SetBranchUpstream validates `opts.Upstream` or `opts.UpstreamRef` as an
// existing local or remote-tracking branch and updates `branch.<Branch>.remote`
// and `branch.<Branch>.merge` without moving `refs/heads/<Branch>`.
func SetBranchUpstream(ctx context.Context, target Target, opts SetBranchUpstreamOptions) (SetBranchUpstreamResult, error) {
	if ctx == nil {
		panic("porcelain/refs: nil context.Context in SetBranchUpstream is misuse")
	}
	if err := target.validateRead("SetBranchUpstream"); err != nil {
		return SetBranchUpstreamResult{}, err
	}
	if target.Config() == nil {
		return SetBranchUpstreamResult{}, &InvalidOptionsError{
			Operation: "SetBranchUpstream",
			Option:    "target.Config",
			Reason:    "Target.Config is required for SetBranchUpstream",
		}
	}
	cfgStore, err := target.requireConfigStore("SetBranchUpstream")
	if err != nil {
		return SetBranchUpstreamResult{}, err
	}
	if opts.Upstream != "" && !opts.UpstreamRef.IsZero() {
		return SetBranchUpstreamResult{}, &InvalidOptionsError{
			Operation: "SetBranchUpstream",
			Option:    "UpstreamRef",
			Reason:    "Upstream and UpstreamRef cannot both be set",
		}
	}
	if opts.Upstream == "" && opts.UpstreamRef.IsZero() {
		return SetBranchUpstreamResult{}, &InvalidOptionsError{
			Operation: "SetBranchUpstream",
			Option:    "Upstream",
			Reason:    "Upstream or UpstreamRef is required",
		}
	}
	if !opts.UpstreamRef.IsZero() {
		if _, uErr := reference.NewName(opts.UpstreamRef.String()); uErr != nil {
			return SetBranchUpstreamResult{}, &InvalidOptionsError{
				Operation: "SetBranchUpstream",
				Option:    "UpstreamRef",
				Value:     opts.UpstreamRef.String(),
				Reason:    uErr.Error(),
				Cause:     uErr,
			}
		}
	}
	if !opts.AutoRebase.Valid() {
		return SetBranchUpstreamResult{}, &InvalidOptionsError{
			Operation: "SetBranchUpstream",
			Option:    "AutoRebase",
			Value:     opts.AutoRebase.String(),
			Reason:    "unknown AutoRebasePolicy",
		}
	}
	if opts.LockWaitBound < 0 {
		return SetBranchUpstreamResult{}, &InvalidOptionsError{
			Operation: "SetBranchUpstream",
			Option:    "LockWaitBound",
			Reason:    "LockWaitBound must be non-negative",
		}
	}
	if _, _, _, vErr := validateLocalBranchInput("SetBranchUpstream", "Branch", "BranchRef", opts.Branch, opts.BranchRef, true); vErr != nil {
		return SetBranchUpstreamResult{}, vErr
	}
	if err := ctx.Err(); err != nil {
		return SetBranchUpstreamResult{}, err
	}

	branchShort, branchRef, err := resolveTargetLocalBranchName(ctx, target, "SetBranchUpstream", opts.Branch, opts.BranchRef)
	if err != nil {
		return SetBranchUpstreamResult{}, err
	}
	if _, existed, lErr := inspectDirectOrMissingRef(ctx, target.References(), branchRef); lErr != nil {
		return SetBranchUpstreamResult{}, lErr
	} else if !existed {
		return SetBranchUpstreamResult{}, &PreconditionFailedError{
			Operation: "SetBranchUpstream",
			Check:     "branch-exists",
			Subject:   branchRef.String(),
			Reason:    fmt.Sprintf("branch %q does not exist", branchShort),
		}
	}

	_, realRef, ambiguousRef, startLabel, err := resolveBranchOrCommitStart(
		ctx,
		target,
		"SetBranchUpstream",
		opts.Upstream,
		opts.UpstreamRef,
		object.ID{},
		nil,
		false,
	)
	if err != nil {
		return SetBranchUpstreamResult{}, err
	}

	trackPlan, err := PlanBranchTracking(
		ctx,
		target,
		"SetBranchUpstream",
		branchShort,
		startLabel,
		realRef,
		ambiguousRef,
		TrackDirect,
		settings.AutoMergeDefault,
		opts.AutoRebase,
		true,
	)
	if err != nil {
		return SetBranchUpstreamResult{}, err
	}

	out := SetBranchUpstreamResult{
		Branch:      branchShort,
		BranchRef:   branchRef,
		UpstreamRef: realRef,
	}
	if trackPlan.SelfSkip {
		emitNotice(
			ctx,
			opts.Events,
			&out.Notices,
			"SetBranchUpstream",
			"tracking",
			branchRef.String(),
			fmt.Sprintf("not setting branch %q as its own upstream", branchShort),
		)
		return out, nil
	}

	if err := cfgStore.SetBranchTracking(ctx, settings.SetBranchTrackingRequest{
		Branch:     branchShort,
		RemoteName: trackPlan.RemoteName,
		MergeRefs:  slices.Clone(trackPlan.MergeRefs),
		SetRebase:  trackPlan.SetRebase,
		WaitBound:  opts.LockWaitBound,
	}); err != nil {
		return out, err
	}
	out.Tracking = TrackingSetupReport{
		Configured: true,
		Remote:     trackPlan.RemoteName,
		MergeRefs:  mergeRefStrings(trackPlan.MergeRefs),
		Rebase:     trackPlan.SetRebase,
	}
	recordCompletedStep(ctx, opts.Events, &out.Steps, "SetBranchUpstream", "set-tracking-config", branchShort)
	return out, nil
}

// UnsetBranchUpstreamOptions configures [UnsetBranchUpstream].
type UnsetBranchUpstreamOptions struct {
	Branch        string
	BranchRef     reference.Name
	LockWaitBound time.Duration
	Events        EventSink
}

// DefaultUnsetBranchUpstreamOptions returns default [UnsetBranchUpstreamOptions].
func DefaultUnsetBranchUpstreamOptions() UnsetBranchUpstreamOptions {
	return UnsetBranchUpstreamOptions{}
}

// UnsetBranchUpstreamResult reports the outcome of [UnsetBranchUpstream].
type UnsetBranchUpstreamResult struct {
	Branch    string
	BranchRef reference.Name
	Steps     []StepRecord
}

// UnsetBranchUpstream removes `branch.<Branch>.remote` and
// `branch.<Branch>.merge`, refusing their absence as [ErrPreconditionFailed].
func UnsetBranchUpstream(ctx context.Context, target Target, opts UnsetBranchUpstreamOptions) (UnsetBranchUpstreamResult, error) {
	if ctx == nil {
		panic("porcelain/refs: nil context.Context in UnsetBranchUpstream is misuse")
	}
	if err := target.validateRead("UnsetBranchUpstream"); err != nil {
		return UnsetBranchUpstreamResult{}, err
	}
	if target.Config() == nil {
		return UnsetBranchUpstreamResult{}, &InvalidOptionsError{
			Operation: "UnsetBranchUpstream",
			Option:    "target.Config",
			Reason:    "Target.Config is required for UnsetBranchUpstream",
		}
	}
	cfgStore, err := target.requireConfigStore("UnsetBranchUpstream")
	if err != nil {
		return UnsetBranchUpstreamResult{}, err
	}
	if opts.LockWaitBound < 0 {
		return UnsetBranchUpstreamResult{}, &InvalidOptionsError{
			Operation: "UnsetBranchUpstream",
			Option:    "LockWaitBound",
			Reason:    "LockWaitBound must be non-negative",
		}
	}
	if _, _, _, vErr := validateLocalBranchInput("UnsetBranchUpstream", "Branch", "BranchRef", opts.Branch, opts.BranchRef, true); vErr != nil {
		return UnsetBranchUpstreamResult{}, vErr
	}
	if err := ctx.Err(); err != nil {
		return UnsetBranchUpstreamResult{}, err
	}

	branchShort, branchRef, err := resolveTargetLocalBranchName(ctx, target, "UnsetBranchUpstream", opts.Branch, opts.BranchRef)
	if err != nil {
		return UnsetBranchUpstreamResult{}, err
	}
	if _, existed, lErr := inspectDirectOrMissingRef(ctx, target.References(), branchRef); lErr != nil {
		return UnsetBranchUpstreamResult{}, lErr
	} else if !existed {
		return UnsetBranchUpstreamResult{}, &PreconditionFailedError{
			Operation: "UnsetBranchUpstream",
			Check:     "branch-exists",
			Subject:   branchRef.String(),
			Reason:    fmt.Sprintf("branch %q does not exist", branchShort),
		}
	}

	existed, err := cfgStore.UnsetBranchUpstream(ctx, branchShort, opts.LockWaitBound)
	if err != nil {
		return UnsetBranchUpstreamResult{}, err
	}
	if !existed {
		return UnsetBranchUpstreamResult{}, &PreconditionFailedError{
			Operation: "UnsetBranchUpstream",
			Check:     "upstream-configured",
			Subject:   branchShort,
			Reason:    fmt.Sprintf("branch %q has no upstream information", branchShort),
		}
	}

	out := UnsetBranchUpstreamResult{
		Branch:    branchShort,
		BranchRef: branchRef,
	}
	recordCompletedStep(ctx, opts.Events, &out.Steps, "UnsetBranchUpstream", "unset-upstream-config", branchShort)
	return out, nil
}
