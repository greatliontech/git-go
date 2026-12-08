package merge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/object/translate"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
)

// TagAnnotation holds the annotated-tag object fields shared by
// [PrepareTagRequest] and [CreateTagRequest] without duplicating target, name,
// or lightweight tag state.
type TagAnnotation struct {
	Tagger            *Actor
	Message           []byte
	CleanupMode       CleanupMode
	CommentPrefix     string
	Cleanup           MessageCleanup
	ExtraHeaders      []object.Header
	Signer            signature.Signer
	SignatureFormats  []signature.Format
	AllowEmptyMessage bool
}

// DefaultTagAnnotation returns default annotated-tag fields: `CleanupStrip`,
// comment prefix `"#"`, and `AllowEmptyMessage: false`.
func DefaultTagAnnotation() TagAnnotation {
	return TagAnnotation{
		CleanupMode:   CleanupStrip,
		CommentPrefix: "#",
	}
}

// PrepareTagRequest configures independent in-memory annotated-tag preparation
// without requiring a writable object store or reference target.
type PrepareTagRequest struct {
	Format           object.Format
	Target           object.ID
	Name             string
	IdentityResolver IdentityResolver
	Clock            object.Clock
	Annotation       TagAnnotation
}

// DefaultPrepareTagRequest returns default annotated-tag preparation options
// with [DefaultTagAnnotation].
func DefaultPrepareTagRequest() PrepareTagRequest {
	return PrepareTagRequest{
		Annotation: DefaultTagAnnotation(),
	}
}

// PreparedTag holds the result of [PrepareTag].
type PreparedTag struct {
	Tag              object.Tag
	TargetKind       object.Kind
	Tagger           object.Identity
	FinalMessage     []byte
	Signed           bool
	DualSignedCompat object.ID
}

// ID returns the built tag object's ID.
func (p PreparedTag) ID() object.ID {
	if p.Tag == nil {
		return object.ID{}
	}
	return p.Tag.ID()
}

// CreateTagRequest configures lightweight (`Annotation == nil`) or annotated
// (`Annotation != nil`) tag creation.
type CreateTagRequest struct {
	Target                 object.ID
	Name                   string
	Annotation             *TagAnnotation
	Expectation            *reference.Expectation
	HistoryMode            reflog.HistoryMode
	HistoryActor           *Actor
	IdentityResolver       IdentityResolver
	Clock                  object.Clock
	TargetAbbrevLen        int
	ReflogActionOverride   string
	ExplicitHistoryMessage string
}

// DefaultCreateTagRequest returns default lightweight tag creation options
// (`Annotation: nil`, `Expectation: Expect(reference.ExpectNoRef())`,
// [reflog.HistoryIfExists], and target abbreviation length `7`).
func DefaultCreateTagRequest() CreateTagRequest {
	return CreateTagRequest{
		Expectation:     Expect(reference.ExpectNoRef()),
		HistoryMode:     reflog.HistoryIfExists,
		TargetAbbrevLen: 7,
	}
}

// TagResult holds the completed result of [CreateTag].
type TagResult struct {
	Ref              reference.Name
	Annotated        bool
	TargetID         object.ID
	Prepared         *PreparedTag
	Persisted        []PersistedObject
	TranslationPairs []translate.Pair
	BatchResult      reflog.BatchResult
}

// RefTargetID returns the object ID written to `refs/tags/<Name>`: the tag
// object's ID for annotated tags, or TargetID for lightweight tags.
func (r TagResult) RefTargetID() object.ID {
	if r.Annotated && r.Prepared != nil {
		return r.Prepared.ID()
	}
	return r.TargetID
}

func validateTagNameAndRef(tagName string) (reference.Name, error) {
	if tagName == "" || strings.ContainsAny(tagName, "\x00\n") {
		return reference.Name{}, &InvalidCommitOptionsError{
			Option: "Name",
			Value:  tagName,
			Reason: "tag name must be non-empty and contain neither NUL nor LF",
		}
	}
	fullName := "refs/tags/" + tagName
	refName, err := reference.NewName(fullName)
	if err != nil {
		return reference.Name{}, &InvalidCommitOptionsError{
			Option: "Name",
			Value:  tagName,
			Reason: err.Error(),
			Cause:  err,
		}
	}
	return refName, nil
}

func validatePrepareTagUpfront(objs object.Reader, req PrepareTagRequest, outFormat *object.Format) error {
	var fmtDetected object.Format
	if req.Format != object.FormatUnset {
		if !req.Format.Valid() {
			return &object.InvalidIDError{Format: req.Format}
		}
		fmtDetected = req.Format
	}
	if objs != nil {
		if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f.Format().Valid() {
			if !fmtDetected.Valid() {
				fmtDetected = f.Format()
			} else if f.Format() != fmtDetected {
				return &object.FormatMismatchError{Expected: fmtDetected, Actual: f.Format()}
			}
		}
	}
	if req.Target.IsSet() {
		if !fmtDetected.Valid() {
			fmtDetected = req.Target.Format()
		} else if req.Target.Format() != fmtDetected {
			return &object.FormatMismatchError{Expected: fmtDetected, Actual: req.Target.Format(), ID: req.Target}
		}
	}
	if !fmtDetected.Valid() {
		return &InvalidCommitOptionsError{Option: "Format", Reason: "unable to determine hash format"}
	}
	*outFormat = fmtDetected

	if req.Target.IsAbsent() {
		return &object.InvalidLookupArgumentError{ID: req.Target}
	}
	if _, err := validateTagNameAndRef(req.Name); err != nil {
		return err
	}
	ann := req.Annotation
	if !ann.CleanupMode.ValidForTag() {
		return &InvalidCommitOptionsError{
			Option: "Annotation.CleanupMode",
			Value:  ann.CleanupMode.String(),
			Reason: "annotated tag cleanup mode must be verbatim, whitespace, or strip",
		}
	}
	if ann.CleanupMode == CleanupStrip {
		if err := ValidateCommentPrefix(ann.CommentPrefix); err != nil {
			return err
		}
	} else if ann.CommentPrefix != "" {
		if err := ValidateCommentPrefix(ann.CommentPrefix); err != nil {
			return err
		}
	}
	if ann.Message == nil {
		return &InvalidCommitOptionsError{
			Option: "Annotation.Message",
			Reason: "annotated tag requires caller-supplied message bytes",
		}
	}
	if fn, ok := ann.Cleanup.(MessageCleanupFunc); ok && fn == nil {
		return &InvalidCommitOptionsError{Option: "Annotation.Cleanup", Reason: "nil MessageCleanupFunc"}
	}
	if fn, ok := req.IdentityResolver.(IdentityResolverFunc); ok && fn == nil {
		return &InvalidCommitOptionsError{Option: "IdentityResolver", Reason: "nil IdentityResolverFunc"}
	}
	if fn, ok := ann.Signer.(signature.SignerFunc); ok && fn == nil {
		return &InvalidCommitOptionsError{Option: "Annotation.Signer", Reason: "nil SignerFunc"}
	}
	if len(ann.SignatureFormats) > 0 {
		if err := signature.ValidateFormats(ann.SignatureFormats...); err != nil {
			return err
		}
	}
	if objs == nil {
		return &InvalidCommitOptionsError{Option: "Objects", Reason: "annotated tag preparation requires a non-nil object.Reader"}
	}
	return nil
}

// PrepareTag validates, cleans, builds, and optionally signs an in-memory
// annotated [object.Tag] without persisting it or updating a reference.
func PrepareTag(
	ctx context.Context,
	objs object.Reader,
	req PrepareTagRequest,
) (PreparedTag, error) {
	if ctx == nil {
		panic("merge: nil context.Context in PrepareTag is misuse")
	}
	return prepareTagInternal(ctx, objs, nil, req, PersistenceNotSelected, BatchNotSelected)
}

func prepareTagInternal(
	ctx context.Context,
	objs object.Reader,
	persisterForTranslate object.Persister,
	req PrepareTagRequest,
	pStatus PersistenceStatus,
	bStatus BatchStatus,
) (PreparedTag, error) {
	var format object.Format
	if err := validatePrepareTagUpfront(objs, req, &format); err != nil {
		return PreparedTag{}, wrapCommitOpErr(PhaseValidate, "options", "", object.ID{}, pStatus, nil, bStatus, err)
	}
	if err := ctx.Err(); err != nil {
		return PreparedTag{}, wrapCommitOpErr(PhaseValidate, "context", "", object.ID{}, pStatus, nil, bStatus, err)
	}

	ann := req.Annotation
	tagger, err := resolveActorIdentity(ctx, ann.Tagger, IdentityTagger, req.IdentityResolver, req.Clock)
	if err != nil {
		return PreparedTag{}, wrapCommitOpErr(PhaseIdentity, "Tagger", "", object.ID{}, pStatus, nil, bStatus, err)
	}

	targetObj, err := objs.Object(ctx, req.Target)
	if err != nil {
		return PreparedTag{}, wrapCommitOpErr(PhaseBuild, "Target", "", object.ID{}, pStatus, nil, bStatus, object.AttachSourceErrorID(req.Target, err))
	}

	msgBytes := bytes.Clone(ann.Message)
	if ann.Cleanup != nil {
		msgBytes, err = ann.Cleanup.CleanMessage(ctx, msgBytes, ann.CleanupMode, ann.CommentPrefix)
		if err != nil {
			if !errors.Is(err, context.Canceled) &&
				!errors.Is(err, context.DeadlineExceeded) &&
				!errors.Is(err, ErrMessageFuncFailed) &&
				!errors.Is(err, ErrInvalidCommitOptions) {
				err = &MessageFuncFailedError{Role: "cleanup", Cause: err}
			}
			return PreparedTag{}, wrapCommitOpErr(PhaseCleanup, "Cleanup", "", object.ID{}, pStatus, nil, bStatus, err)
		}
	} else {
		msgBytes, err = CleanMessageBytes(msgBytes, ann.CleanupMode, ann.CommentPrefix)
		if err != nil {
			return PreparedTag{}, wrapCommitOpErr(PhaseCleanup, "CleanupMode", "", object.ID{}, pStatus, nil, bStatus, err)
		}
	}

	if !ann.AllowEmptyMessage && IsMessageEmpty(msgBytes, ann.CleanupMode) {
		return PreparedTag{}, wrapCommitOpErr(
			PhaseCheckEmpty,
			"Message",
			"",
			object.ID{},
			pStatus,
			nil,
			bStatus,
			&EmptyMessageRefusedError{
				MessageKind: EmptyMessage,
				Reason:      "annotated tag message is empty after cleanup",
			},
		)
	}

	built, err := object.NewTag(ctx, format, object.TagSpec{
		Target:       object.BindReader(targetObj, objs),
		Name:         req.Name,
		Tagger:       opt.Of(tagger),
		ExtraHeaders: ann.ExtraHeaders,
		Message:      object.NewBytesContent(msgBytes),
	})
	if err != nil {
		return PreparedTag{}, wrapCommitOpErr(PhaseBuild, "TagSpec", "", object.ID{}, pStatus, nil, bStatus, err)
	}

	signed := false
	var dualCompatID object.ID
	if ann.Signer != nil {
		tr := discoverTranslatingReader(objs, persisterForTranslate)
		if tr != nil {
			trSig, sErr := tr.SignTag(ctx, built, ann.Signer, ann.SignatureFormats...)
			if sErr != nil {
				return PreparedTag{}, wrapCommitOpErr(PhaseSign, "Signer", "", built.ID(), pStatus, nil, bStatus, sErr)
			}
			built = trSig.NativeTag
			dualCompatID = trSig.CompatID
		} else {
			st, sErr := signature.SignTag(ctx, built, ann.Signer, ann.SignatureFormats...)
			if sErr != nil {
				return PreparedTag{}, wrapCommitOpErr(PhaseSign, "Signer", "", built.ID(), pStatus, nil, bStatus, sErr)
			}
			built = st
		}
		signed = true
	}

	built = object.BindReader(built, objs).(object.Tag)

	return PreparedTag{
		Tag:              built,
		TargetKind:       targetObj.Kind(),
		Tagger:           tagger,
		FinalMessage:     bytes.Clone(msgBytes),
		Signed:           signed,
		DualSignedCompat: dualCompatID,
	}, nil
}

func extractCommitSubjectForTag(ctx context.Context, c object.Commit) (string, error) {
	raw, err := object.ReadCommitMessageBytes(ctx, c)
	if err != nil {
		return "", err
	}
	pos := 0
	for pos < len(raw) {
		nl := bytes.IndexByte(raw[pos:], '\n')
		var line []byte
		var next int
		if nl >= 0 {
			line = raw[pos : pos+nl]
			next = pos + nl + 1
		} else {
			line = raw[pos:]
			next = len(raw)
		}
		if !isBlankLineBytes(line) {
			return string(line), nil
		}
		pos = next
	}
	return "", nil
}

// FormatTagHistoryMessage constructs the reflog message for a lightweight or
// annotated tag pointing at targetID: returning explicitMessage verbatim when
// non-empty, and otherwise formatting `"tag: tagging <abbrev> (<desc>)"` from
// the original target object.
func FormatTagHistoryMessage(
	ctx context.Context,
	objs object.Reader,
	targetID object.ID,
	abbrevLen int,
	actionOverride string,
	explicitMessage string,
) (string, error) {
	if explicitMessage != "" {
		return explicitMessage, nil
	}
	if objs == nil {
		return "", &InvalidCommitOptionsError{
			Option: "Objects",
			Reason: "generating tag reflog history message requires a non-nil object.Reader",
		}
	}
	targetObj, err := objs.Object(ctx, targetID)
	if err != nil {
		return "", object.AttachSourceErrorID(targetID, err)
	}

	hexStr := strings.ToLower(targetID.String())
	if abbrevLen >= 4 && abbrevLen <= len(hexStr) {
		hexStr = hexStr[:abbrevLen]
	}

	prefix := "tag: tagging " + hexStr
	if actionOverride != "" {
		prefix = actionOverride
	}

	var desc string
	switch targetObj.Kind() {
	case object.KindCommit:
		var commitObj object.Commit
		if c, ok := targetObj.(object.Commit); ok {
			commitObj = object.BindReader(c, objs).(object.Commit)
		} else {
			lazy, lErr := object.NewLazyObject(targetID, object.KindCommit, targetObj, objs)
			if lErr != nil {
				return "", lErr
			}
			commitObj = lazy.(object.Commit)
		}
		subj, sErr := extractCommitSubjectForTag(ctx, commitObj)
		if sErr != nil {
			return "", object.AttachSourceErrorID(targetID, sErr)
		}
		committer, cErr := commitObj.Committer(ctx)
		if cErr != nil {
			return "", object.AttachSourceErrorID(targetID, cErr)
		}
		utcDate := time.Unix(committer.When.Seconds, 0).UTC().Format("2006-01-02")
		desc = subj + ", " + utcDate
	case object.KindTree:
		desc = "tree object"
	case object.KindBlob:
		desc = "blob object"
	case object.KindTag:
		desc = "other tag object"
	default:
		desc = "object of unknown type"
	}

	return NormalizeHistoryMessage(prefix + " (" + desc + ")"), nil
}

func shouldRecordTagReflog(
	ctx context.Context,
	mode reflog.HistoryMode,
	tagRef reference.Name,
	refUpdater reference.Updater,
) (explicitLog bool, policyLog bool, err error) {
	switch mode {
	case reflog.HistoryAlways:
		return true, false, nil
	case reflog.HistoryIfExists:
		if lc, ok := reference.UnwrapAs[reflog.Checker](refUpdater); ok {
			exists, hErr := lc.HasHistory(ctx, tagRef)
			if hErr != nil {
				return false, false, hErr
			}
			if exists {
				return true, false, nil
			}
		}
	}
	if reflog.RecordHistoryFromContext(ctx) {
		return false, true, nil
	}
	if hp, ok := reflog.HistoryPolicyOf(refUpdater); ok {
		refExists := false
		if r, hasR := reference.UnwrapAs[reference.Reader](refUpdater); hasR {
			_, lErr := r.Lookup(ctx, tagRef)
			if lErr == nil {
				refExists = true
			} else if !errors.Is(lErr, reference.ErrNotExist) {
				return false, false, lErr
			}
		}
		should, pErr := hp.ShouldLog(ctx, tagRef, refExists)
		if pErr != nil {
			return false, false, pErr
		}
		if should {
			return false, true, nil
		}
	}
	return false, false, nil
}

// CreateTag creates a lightweight (`req.Annotation == nil`) or annotated
// (`req.Annotation != nil`) tag at `refs/tags/<req.Name>`, ordering object
// capabilities (`objs`, `persister`) before the reference updater
// (`refUpdater`).
func CreateTag(
	ctx context.Context,
	objs object.Reader,
	persister object.Persister,
	refUpdater reference.Updater,
	req CreateTagRequest,
) (TagResult, error) {
	if ctx == nil {
		panic("merge: nil context.Context in CreateTag is misuse")
	}
	annotated := req.Annotation != nil
	pStatus := PersistenceNotSelected
	if annotated {
		pStatus = PersistenceNotReached
	}

	if refUpdater == nil {
		return TagResult{}, wrapCommitOpErr(
			PhaseValidate,
			"RefUpdater",
			"",
			object.ID{},
			pStatus,
			nil,
			BatchNotReached,
			&InvalidCommitOptionsError{Option: "RefUpdater", Reason: "reference updater must not be nil"},
		)
	}
	if annotated && persister == nil {
		return TagResult{}, wrapCommitOpErr(
			PhaseValidate,
			"Persister",
			"",
			object.ID{},
			pStatus,
			nil,
			BatchNotReached,
			&InvalidCommitOptionsError{Option: "Persister", Reason: "annotated tag creation requires a non-nil object.Persister"},
		)
	}
	if !req.HistoryMode.Valid() {
		return TagResult{}, wrapCommitOpErr(
			PhaseValidate,
			"HistoryMode",
			"",
			object.ID{},
			pStatus,
			nil,
			BatchNotReached,
			&InvalidCommitOptionsError{
				Option: "HistoryMode",
				Value:  req.HistoryMode.String(),
				Reason: "unknown tag history mode",
			},
		)
	}
	if req.Expectation == nil {
		return TagResult{}, wrapCommitOpErr(
			PhaseValidate,
			"Expectation",
			"",
			object.ID{},
			pStatus,
			nil,
			BatchNotReached,
			&InvalidCommitOptionsError{
				Option: "Expectation",
				Reason: "tag creation requires an explicit reference expectation",
			},
		)
	}
	effExpect := *req.Expectation

	var format object.Format
	if objs != nil {
		if f, ok := object.UnwrapAs[object.Formatter](objs); ok && f.Format().Valid() {
			format = f.Format()
		}
	}
	if persister != nil {
		if f, ok := object.UnwrapAs[object.Formatter](persister); ok && f.Format().Valid() {
			if !format.Valid() {
				format = f.Format()
			} else if f.Format() != format {
				return TagResult{}, wrapCommitOpErr(PhaseValidate, "Persister", "", object.ID{}, pStatus, nil, BatchNotReached, &object.FormatMismatchError{Expected: format, Actual: f.Format()})
			}
		}
	}
	if rf, ok := reference.UnwrapAs[object.Formatter](refUpdater); ok && rf.Format().Valid() {
		if !format.Valid() {
			format = rf.Format()
		} else if rf.Format() != format {
			return TagResult{}, wrapCommitOpErr(PhaseValidate, "RefUpdater", "", object.ID{}, pStatus, nil, BatchNotReached, &object.FormatMismatchError{Expected: format, Actual: rf.Format()})
		}
	}
	if req.Target.IsSet() {
		if !format.Valid() {
			format = req.Target.Format()
		} else if req.Target.Format() != format {
			return TagResult{}, wrapCommitOpErr(PhaseValidate, "Target", "", object.ID{}, pStatus, nil, BatchNotReached, &object.FormatMismatchError{Expected: format, Actual: req.Target.Format(), ID: req.Target})
		}
	}
	if !format.Valid() {
		return TagResult{}, wrapCommitOpErr(PhaseValidate, "Format", "", object.ID{}, pStatus, nil, BatchNotReached, &InvalidCommitOptionsError{Option: "Format", Reason: "unable to determine hash format"})
	}
	if req.Target.IsAbsent() {
		return TagResult{}, wrapCommitOpErr(PhaseValidate, "Target", "", object.ID{}, pStatus, nil, BatchNotReached, &object.InvalidLookupArgumentError{ID: req.Target})
	}
	if req.TargetAbbrevLen != 0 && (req.TargetAbbrevLen < 4 || req.TargetAbbrevLen > format.HexSize()) {
		return TagResult{}, wrapCommitOpErr(
			PhaseValidate,
			"TargetAbbrevLen",
			"",
			object.ID{},
			pStatus,
			nil,
			BatchNotReached,
			&InvalidCommitOptionsError{
				Option: "TargetAbbrevLen",
				Value:  fmt.Sprintf("%d", req.TargetAbbrevLen),
				Reason: fmt.Sprintf("target abbreviation length must be 0 or in [4, %d]", format.HexSize()),
			},
		)
	}

	tagRef, err := validateTagNameAndRef(req.Name)
	if err != nil {
		return TagResult{}, wrapCommitOpErr(PhaseValidate, "Name", "", object.ID{}, pStatus, nil, BatchNotReached, err)
	}
	if effExpect.Kind() == reference.ExpectDirect && effExpect.ID().IsSet() && effExpect.ID().Format() != format {
		return TagResult{}, wrapCommitOpErr(
			PhaseValidate,
			"Expectation",
			"",
			object.ID{},
			pStatus,
			nil,
			BatchNotReached,
			&object.FormatMismatchError{Expected: format, Actual: effExpect.ID().Format(), ID: effExpect.ID()},
		)
	}
	if err := reference.ValidateExpectationSyntax(ctx, tagRef, effExpect, nil); err != nil {
		return TagResult{}, wrapCommitOpErr(PhaseValidate, "Expectation", "", object.ID{}, pStatus, nil, BatchNotReached, err)
	}

	if annotated {
		prepReq := PrepareTagRequest{
			Format:           format,
			Target:           req.Target,
			Name:             req.Name,
			IdentityResolver: req.IdentityResolver,
			Clock:            req.Clock,
			Annotation:       *req.Annotation,
		}
		if err := validatePrepareTagUpfront(objs, prepReq, &format); err != nil {
			return TagResult{}, wrapCommitOpErr(PhaseValidate, "Annotation", "", object.ID{}, pStatus, nil, BatchNotReached, err)
		}
	} else {
		if fn, ok := req.IdentityResolver.(IdentityResolverFunc); ok && fn == nil {
			return TagResult{}, wrapCommitOpErr(PhaseValidate, "IdentityResolver", "", object.ID{}, pStatus, nil, BatchNotReached, &InvalidCommitOptionsError{Option: "IdentityResolver", Reason: "nil IdentityResolverFunc"})
		}
	}

	if err := ctx.Err(); err != nil {
		return TagResult{}, wrapCommitOpErr(PhaseValidate, "context", "", object.ID{}, pStatus, nil, BatchNotReached, err)
	}

	explicitLog, policyLog, err := shouldRecordTagReflog(ctx, req.HistoryMode, tagRef, refUpdater)
	if err != nil {
		return TagResult{}, wrapCommitOpErr(PhaseReferenceBatch, "HistoryMode", "", object.ID{}, pStatus, nil, BatchNotReached, err)
	}
	wantLog := explicitLog || policyLog

	var prepPtr *PreparedTag
	var persisted []PersistedObject
	var pairs []translate.Pair
	refTargetID := req.Target

	if annotated {
		prep, pErr := prepareTagInternal(ctx, objs, persister, PrepareTagRequest{
			Format:           format,
			Target:           req.Target,
			Name:             req.Name,
			IdentityResolver: req.IdentityResolver,
			Clock:            req.Clock,
			Annotation:       *req.Annotation,
		}, PersistenceNotReached, BatchNotReached)
		if pErr != nil {
			return TagResult{}, pErr
		}
		prepPtr = &prep
		refTargetID = prep.ID()
	}

	var logInput opt.Val[reflog.Input]
	batchCtx := ctx
	if wantLog {
		var histIdent object.Identity
		if req.HistoryActor != nil {
			histIdent, err = resolveActorIdentity(ctx, req.HistoryActor, IdentityReflog, req.IdentityResolver, req.Clock)
			if err != nil {
				builtID := object.ID{}
				if prepPtr != nil {
					builtID = prepPtr.ID()
				}
				return TagResult{}, wrapCommitOpErr(PhaseIdentity, "HistoryActor", "", builtID, pStatus, nil, BatchNotReached, err)
			}
		} else if prepPtr != nil {
			histIdent = prepPtr.Tagger
		} else {
			histIdent, err = resolveActorIdentity(ctx, nil, IdentityReflog, req.IdentityResolver, req.Clock)
			if err != nil {
				return TagResult{}, wrapCommitOpErr(PhaseIdentity, "HistoryActor", "", object.ID{}, pStatus, nil, BatchNotReached, err)
			}
		}

		histMsg, mErr := FormatTagHistoryMessage(
			ctx,
			objs,
			req.Target,
			req.TargetAbbrevLen,
			req.ReflogActionOverride,
			req.ExplicitHistoryMessage,
		)
		if mErr != nil {
			builtID := object.ID{}
			if prepPtr != nil {
				builtID = prepPtr.ID()
			}
			return TagResult{}, wrapCommitOpErr(PhaseBuild, "TagHistoryMessage", "", builtID, pStatus, nil, BatchNotReached, mErr)
		}
		if explicitLog {
			if !rawStoreDirectTargetUnchanged(ctx, refUpdater, tagRef, true, refTargetID) {
				logInput = opt.Of(reflog.Input{
					Committer: histIdent,
					Message:   histMsg,
				})
			}
		} else {
			batchCtx = reflog.WithLogMetadata(ctx, histIdent, histMsg)
		}
	}

	if annotated {
		if err := ctx.Err(); err != nil {
			return TagResult{}, wrapCommitOpErr(PhasePersist, "context", "", prepPtr.ID(), PersistenceNotReached, nil, BatchNotReached, err)
		}
		persisted, pairs, err = persistObjectSubgraph(ctx, objs, persister, prepPtr.Tag)
		if err != nil {
			return TagResult{}, wrapCommitOpErr(PhasePersist, "Persister", "", prepPtr.ID(), PersistenceFailed, nil, BatchNotReached, err)
		}
		pStatus = PersistenceCompleted
	}

	if err := ctx.Err(); err != nil {
		builtID := object.ID{}
		if prepPtr != nil {
			builtID = prepPtr.ID()
		}
		return TagResult{}, wrapCommitOpErr(PhaseReferenceBatch, "context", "", builtID, pStatus, persisted, BatchNotReached, err)
	}

	batchRes, err := reflog.Update(batchCtx, refUpdater, reflog.Batch{
		Updates: []reflog.BatchUpdate{{
			Name:    tagRef,
			Old:     effExpect,
			New:     reference.SetDirect(refTargetID),
			NoDeref: true,
			Log:     logInput,
		}},
		TrackedSymref: opt.Of(reference.Name{}),
	})
	if err != nil {
		builtID := object.ID{}
		if prepPtr != nil {
			builtID = prepPtr.ID()
		}
		return TagResult{}, wrapCommitOpErr(PhaseReferenceBatch, tagRef.String(), "", builtID, pStatus, persisted, BatchFailed, err)
	}

	return TagResult{
		Ref:              tagRef,
		Annotated:        annotated,
		TargetID:         req.Target,
		Prepared:         prepPtr,
		Persisted:        persisted,
		TranslationPairs: pairs,
		BatchResult:      batchRes,
	}, nil
}
