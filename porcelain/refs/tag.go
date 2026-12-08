package refs

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/greatliontech/git-go/merge"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/policy/refpolicy"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/syntax/revparse"
)

// CreateTagOptions configures [CreateTag].
type CreateTagOptions struct {
	Name                   string
	TagRef                 reference.Name
	Target                 string
	TargetRef              reference.Name
	TargetID               object.ID
	Annotated              bool
	Sign                   bool
	Force                  bool
	Message                []byte
	AllowEmptyMessage      bool
	CleanupMode            merge.CleanupMode
	CommentPrefix          string
	Cleanup                merge.MessageCleanup
	Tagger                 *merge.Actor
	IdentityResolver       merge.IdentityResolver
	Clock                  object.Clock
	Signer                 signature.Signer
	SignatureFormats       []signature.Format
	ExtraHeaders           []object.Header
	HistoryMode            reflog.HistoryMode
	HistoryActor           *merge.Actor
	ExplicitHistoryMessage string
	ReflogActionOverride   string
	TargetAbbrevLen        int
	DateParser             revparse.DateParser
	AllowPromisorFetch     bool
	Events                 EventSink
}

// DefaultCreateTagOptions returns default [CreateTagOptions] (`CleanupStrip`,
// `"#"` comment prefix, [reflog.HistoryIfExists], and abbreviation length `7`).
func DefaultCreateTagOptions() CreateTagOptions {
	return CreateTagOptions{
		CleanupMode:     merge.CleanupStrip,
		CommentPrefix:   "#",
		HistoryMode:     reflog.HistoryIfExists,
		TargetAbbrevLen: 7,
	}
}

// CreateTagResult reports the outcome of [CreateTag].
type CreateTagResult struct {
	TagResult merge.TagResult
	Replaced  bool
	OldRefID  object.ID
	Notices   []string
	Steps     []StepRecord
}

func validateTagInput(op, rawName string, tagRef reference.Name, forbidHEAD bool) (string, reference.Name, error) {
	if rawName != "" && !tagRef.IsZero() {
		return "", reference.Name{}, &InvalidOptionsError{
			Operation: op,
			Option:    "TagRef",
			Reason:    "Name and TagRef cannot both be set",
		}
	}
	if !tagRef.IsZero() {
		s := tagRef.String()
		short, ok := strings.CutPrefix(s, "refs/tags/")
		if !ok || short == "" || (forbidHEAD && short == "HEAD") || strings.HasPrefix(short, "-") || !refpolicy.IsValidRefName(s) {
			return "", reference.Name{}, &InvalidOptionsError{
				Operation: op,
				Option:    "TagRef",
				Value:     s,
				Reason:    "must be a valid refs/tags/* tag reference",
			}
		}
		return short, tagRef, nil
	}
	if rawName == "" || (forbidHEAD && rawName == "HEAD") || strings.HasPrefix(rawName, "-") {
		return "", reference.Name{}, &InvalidOptionsError{
			Operation: op,
			Option:    "Name",
			Value:     rawName,
			Reason:    "invalid tag name",
		}
	}
	fullTagName := "refs/tags/" + rawName
	if !refpolicy.IsValidRefName(fullTagName) {
		return "", reference.Name{}, &InvalidOptionsError{
			Operation: op,
			Option:    "Name",
			Value:     rawName,
			Reason:    "tag name fails reference-format rules",
		}
	}
	rn, err := reference.NewName(fullTagName)
	if err != nil {
		return "", reference.Name{}, &InvalidOptionsError{
			Operation: op,
			Option:    "Name",
			Value:     rawName,
			Reason:    err.Error(),
			Cause:     err,
		}
	}
	return rawName, rn, nil
}

// CreateTag creates a lightweight, annotated, or cryptographically signed tag
// by delegating to [merge.CreateTag].
func CreateTag(ctx context.Context, target Target, opts CreateTagOptions) (CreateTagResult, error) {
	if ctx == nil {
		panic("porcelain/refs: nil context.Context in CreateTag is misuse")
	}
	refStore, err := target.requireRefStore("CreateTag")
	if err != nil {
		return CreateTagResult{}, err
	}
	annotated := opts.Annotated || opts.Sign || len(opts.Message) > 0
	var persister object.Persister
	if annotated {
		persister, err = target.requirePersister("CreateTag")
		if err != nil {
			return CreateTagResult{}, err
		}
	}
	tagShort, tagRef, err := validateTagInput("CreateTag", opts.Name, opts.TagRef, true)
	if err != nil {
		return CreateTagResult{}, err
	}
	if err := validateRefIdentityHooks("CreateTag", opts.IdentityResolver, opts.Clock); err != nil {
		return CreateTagResult{}, err
	}
	if !opts.HistoryMode.Valid() {
		return CreateTagResult{}, &InvalidOptionsError{
			Operation: "CreateTag",
			Option:    "HistoryMode",
			Value:     fmt.Sprintf("%d", opts.HistoryMode),
			Reason:    "unknown HistoryMode",
		}
	}
	if !opts.CleanupMode.Valid() {
		return CreateTagResult{}, &InvalidOptionsError{
			Operation: "CreateTag",
			Option:    "CleanupMode",
			Value:     fmt.Sprintf("%d", opts.CleanupMode),
			Reason:    "unknown CleanupMode",
		}
	}
	if opts.Tagger != nil && opts.Tagger.When != nil && opts.Tagger.When.Seconds < 1 {
		return CreateTagResult{}, &InvalidOptionsError{
			Operation: "CreateTag",
			Option:    "Tagger.When",
			Reason:    "timestamp seconds must be >= 1",
		}
	}
	if opts.HistoryActor != nil && opts.HistoryActor.When != nil && opts.HistoryActor.When.Seconds < 1 {
		return CreateTagResult{}, &InvalidOptionsError{
			Operation: "CreateTag",
			Option:    "HistoryActor.When",
			Reason:    "timestamp seconds must be >= 1",
		}
	}
	targetSources := 0
	if opts.Target != "" {
		targetSources++
	}
	if !opts.TargetRef.IsZero() {
		targetSources++
	}
	if opts.TargetID.IsSet() {
		targetSources++
	}
	if targetSources > 1 {
		return CreateTagResult{}, &InvalidOptionsError{
			Operation: "CreateTag",
			Option:    "Target",
			Reason:    "at most one of Target, TargetRef, or TargetID may be set",
		}
	}
	if opts.TargetID.IsSet() {
		if opts.TargetID.Format() != target.Format() {
			return CreateTagResult{}, &object.FormatMismatchError{
				Expected: target.Format(),
				Actual:   opts.TargetID.Format(),
			}
		}
		if opts.TargetID.IsNull() {
			return CreateTagResult{}, &InvalidOptionsError{
				Operation: "CreateTag",
				Option:    "TargetID",
				Value:     opts.TargetID.String(),
				Reason:    "TargetID must not be null",
			}
		}
	}
	if !opts.TargetRef.IsZero() {
		if _, rErr := reference.NewName(opts.TargetRef.String()); rErr != nil {
			return CreateTagResult{}, &InvalidOptionsError{
				Operation: "CreateTag",
				Option:    "TargetRef",
				Value:     opts.TargetRef.String(),
				Reason:    rErr.Error(),
				Cause:     rErr,
			}
		}
	}
	if opts.Sign && opts.Signer == nil {
		return CreateTagResult{}, &InvalidOptionsError{
			Operation: "CreateTag",
			Option:    "Signer",
			Reason:    "Signer is required when Sign is true",
		}
	}
	if opts.TargetAbbrevLen < 0 {
		return CreateTagResult{}, &InvalidOptionsError{
			Operation: "CreateTag",
			Option:    "TargetAbbrevLen",
			Value:     fmt.Sprintf("%d", opts.TargetAbbrevLen),
			Reason:    "TargetAbbrevLen must be non-negative",
		}
	}
	if err := ctx.Err(); err != nil {
		return CreateTagResult{}, err
	}

	existingVal, existed, err := inspectDirectOrMissingRef(ctx, refStore, tagRef)
	if err != nil {
		return CreateTagResult{}, err
	}
	if existed && !opts.Force {
		return CreateTagResult{}, &PreconditionFailedError{
			Operation: "CreateTag",
			Check:     "tag-absent",
			Subject:   tagRef.String(),
			Reason:    fmt.Sprintf("tag %q already exists", tagShort),
			Cause:     &reference.AlreadyExistsError{Name: tagRef, Found: existingVal},
		}
	}

	var targetID object.ID
	headName := target.headRefName()
	switch {
	case opts.TargetID.IsSet():
		targetID = opts.TargetID
	case !opts.TargetRef.IsZero():
		res, rErr := reference.Resolve(ctx, target.References(), opts.TargetRef)
		if rErr != nil {
			return CreateTagResult{}, &PreconditionFailedError{
				Operation: "CreateTag",
				Check:     "target-object",
				Subject:   opts.TargetRef.String(),
				Reason:    rErr.Error(),
				Cause:     rErr,
			}
		}
		if res.Unborn || !res.ID.IsSet() {
			return CreateTagResult{}, &PreconditionFailedError{
				Operation: "CreateTag",
				Check:     "target-object",
				Subject:   opts.TargetRef.String(),
				Reason:    fmt.Sprintf("target reference %q is unborn", opts.TargetRef),
			}
		}
		targetID = res.ID
	case opts.Target == "" || opts.Target == headName.String():
		res, rErr := reference.Resolve(ctx, target.References(), headName)
		if rErr != nil {
			return CreateTagResult{}, &PreconditionFailedError{
				Operation: "CreateTag",
				Check:     "target-object",
				Subject:   headName.String(),
				Reason:    rErr.Error(),
				Cause:     rErr,
			}
		}
		if res.Unborn || !res.ID.IsSet() {
			return CreateTagResult{}, &PreconditionFailedError{
				Operation: "CreateTag",
				Check:     "target-object",
				Subject:   headName.String(),
				Reason:    fmt.Sprintf("%s is unborn", headName),
			}
		}
		targetID = res.ID
	default:
		rOpts := revparse.DefaultResolveOptions()
		rOpts.History = target.historySource()
		rOpts.Tracking = target.Tracking()
		rOpts.DateParser = opts.DateParser
		rOpts.AllowPromisorFetch = opts.AllowPromisorFetch
		res, rErr := revparse.Resolve(ctx, target.Objects(), target.aliasedRefs(), target.Format(), opts.Target, rOpts)
		if rErr != nil {
			return CreateTagResult{}, &PreconditionFailedError{
				Operation: "CreateTag",
				Check:     "target-object",
				Subject:   opts.Target,
				Reason:    rErr.Error(),
				Cause:     rErr,
			}
		}
		if res.IsRange {
			return CreateTagResult{}, &InvalidOptionsError{
				Operation: "CreateTag",
				Option:    "Target",
				Value:     opts.Target,
				Reason:    "tag target must resolve to a single object, not a range",
			}
		}
		targetID = res.Object.ID
	}

	// Verify target exists in object store before delegating.
	if _, oErr := target.Objects().Object(ctx, targetID); oErr != nil {
		return CreateTagResult{}, &PreconditionFailedError{
			Operation: "CreateTag",
			Check:     "target-exists",
			Subject:   targetID.String(),
			Reason:    oErr.Error(),
			Cause:     oErr,
		}
	}

	exp := reference.ExpectNoRef()
	var oldRefID object.ID
	if existed {
		exp = reference.ExpectValue(existingVal)
		if existingVal.IsDirect() {
			oldRefID = existingVal.TargetID()
		}
	}

	var annPtr *merge.TagAnnotation
	if annotated {
		ann := merge.TagAnnotation{
			Tagger:            opts.Tagger,
			Message:           opts.Message,
			CleanupMode:       opts.CleanupMode,
			CommentPrefix:     opts.CommentPrefix,
			Cleanup:           opts.Cleanup,
			ExtraHeaders:      opts.ExtraHeaders,
			AllowEmptyMessage: opts.AllowEmptyMessage,
		}
		if opts.Sign {
			ann.Signer = opts.Signer
			ann.SignatureFormats = opts.SignatureFormats
		}
		annPtr = &ann
	}

	effClock := opts.Clock
	if effClock == nil {
		effClock = object.ClockFunc(func() time.Time {
			return time.Unix(1, 0).UTC()
		})
	}
	effHistoryActor := opts.HistoryActor
	if !annotated && effHistoryActor == nil && opts.IdentityResolver == nil {
		fallbackIdent := object.Identity{
			Name:  "git-go",
			Email: "git-go@localhost",
			When:  defaultRefRecordedTime(opts.Clock),
		}
		effHistoryActor = merge.ActorFromIdentity(fallbackIdent)
	}

	createReq := merge.CreateTagRequest{
		Target:                 targetID,
		Name:                   tagShort,
		Annotation:             annPtr,
		Expectation:            merge.Expect(exp),
		HistoryMode:            opts.HistoryMode,
		HistoryActor:           effHistoryActor,
		IdentityResolver:       opts.IdentityResolver,
		Clock:                  effClock,
		TargetAbbrevLen:        opts.TargetAbbrevLen,
		ReflogActionOverride:   opts.ReflogActionOverride,
		ExplicitHistoryMessage: opts.ExplicitHistoryMessage,
	}

	callCtx := ctx
	if opts.AllowPromisorFetch {
		callCtx = repository.WithFetchOnMiss(callCtx)
	}
	tRes, err := merge.CreateTag(callCtx, target.Objects(), persister, refStore, createReq)
	if err != nil {
		return CreateTagResult{}, err
	}

	out := CreateTagResult{
		TagResult: tRes,
		Replaced:  existed,
		OldRefID:  oldRefID,
	}
	if len(tRes.Persisted) > 0 {
		recordCompletedStep(ctx, opts.Events, &out.Steps, "CreateTag", "persist-tag-object", tRes.RefTargetID().String())
	}
	recordCompletedStep(ctx, opts.Events, &out.Steps, "CreateTag", "update-tag-ref", tRes.Ref.String())
	return out, nil
}

// DeleteTagOptions configures [DeleteTag].
type DeleteTagOptions struct {
	Name             string
	TagRef           reference.Name
	Committer        *merge.Actor
	IdentityResolver merge.IdentityResolver
	Clock            object.Clock
	LockWaitBound    time.Duration
	Events           EventSink
}

// DefaultDeleteTagOptions returns default [DeleteTagOptions].
func DefaultDeleteTagOptions() DeleteTagOptions {
	return DeleteTagOptions{}
}

// DeleteTagResult reports the outcome of [DeleteTag].
type DeleteTagResult struct {
	Ref         reference.Name
	Name        string
	DeletedID   object.ID
	BatchResult reference.BatchResult
	Steps       []StepRecord
}

// DeleteTag deletes `refs/tags/<Name>` through a repository batch expecting the
// observed tag reference value.
func DeleteTag(ctx context.Context, target Target, opts DeleteTagOptions) (DeleteTagResult, error) {
	if ctx == nil {
		panic("porcelain/refs: nil context.Context in DeleteTag is misuse")
	}
	refStore, err := target.requireRefStore("DeleteTag")
	if err != nil {
		return DeleteTagResult{}, err
	}
	tagShort, tagRef, err := validateTagInput("DeleteTag", opts.Name, opts.TagRef, false)
	if err != nil {
		return DeleteTagResult{}, err
	}
	if opts.LockWaitBound < 0 {
		return DeleteTagResult{}, &InvalidOptionsError{
			Operation: "DeleteTag",
			Option:    "LockWaitBound",
			Reason:    "LockWaitBound must be non-negative",
		}
	}
	if err := validateRefCommitterInputs("DeleteTag", opts.Committer, opts.IdentityResolver, opts.Clock); err != nil {
		return DeleteTagResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return DeleteTagResult{}, err
	}
	committer, err := resolveReflogCommitter(ctx, "DeleteTag", opts.Committer, opts.IdentityResolver, opts.Clock)
	if err != nil {
		return DeleteTagResult{}, err
	}

	curVal, existed, err := inspectDirectOrMissingRef(ctx, refStore, tagRef)
	if err != nil {
		return DeleteTagResult{}, err
	}
	if !existed {
		return DeleteTagResult{}, &PreconditionFailedError{
			Operation: "DeleteTag",
			Check:     "tag-exists",
			Subject:   tagRef.String(),
			Reason:    fmt.Sprintf("tag %q not found", tagShort),
			Cause:     &reference.NotExistError{Name: tagRef},
		}
	}

	batchCtx := repository.WithLogMetadata(ctx, committer, "")
	bRes, err := refStore.Update(batchCtx, reference.Batch{
		Updates: []reference.Update{{
			Name:    tagRef,
			Old:     reference.ExpectValue(curVal),
			New:     reference.Delete(),
			NoDeref: true,
		}},
		LockTimeout: effectiveLockTimeout(opts.LockWaitBound),
	})
	if err != nil {
		return DeleteTagResult{}, err
	}

	var delID object.ID
	if curVal.IsDirect() {
		delID = curVal.TargetID()
	}
	out := DeleteTagResult{
		Ref:         tagRef,
		Name:        tagShort,
		DeletedID:   delID,
		BatchResult: bRes,
	}
	recordCompletedStep(ctx, opts.Events, &out.Steps, "DeleteTag", "delete-tag-ref", tagRef.String())
	return out, nil
}
