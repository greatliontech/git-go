package reflog

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// TransferRequest configures [Transferrer.TransferHistory] (rename or copy).
type TransferRequest struct {
	Source                reference.Name
	Destination           reference.Name
	Copy                  bool
	OldSource             reference.Expectation
	OldDestination        reference.Expectation
	ExpectedSourceHistory Expectation // optional source history existence and ordered-entry expectation
	Committer             object.Identity
	Message               string                  // verbatim reflog message recorded on transfer and retargeted symref entries
	RecordLog             bool                    // record destination transfer entry even when source has no history
	RetargetSymref        opt.Val[reference.Name] // optional symbolic reference retargeted on rename; unset inherits Properties.RetargetSymref, opt.Of(reference.Name{}) disables retargeting for this call
	RecordSymrefLog       bool                    // record retargeted symref transfer entries even when it has no prior history
	LockTimeout           opt.Val[time.Duration]  // optional per-call writer lock wait bound; opt.Of(0) forces immediate non-blocking attempt
}

// CheckHistoryExpectation verifies exp (when set) against locked logExists
// and newest-first curEntries, returning [*HistorySelectionChangedError] on mismatch.
func CheckHistoryExpectation(name reference.Name, exp Expectation, logExists bool, curEntries []Entry, baseRes Result) error {
	if exp.Matches(logExists, curEntries) {
		return nil
	}
	resCopy := baseRes
	return &HistorySelectionChangedError{
		Name:           name,
		ExpectedExists: exp.Exists(),
		Expected:       exp.Entries(),
		ObservedExists: logExists,
		Observed:       slices.Clone(curEntries),
		Result:         &resCopy,
	}
}

// EffectiveRetargetSymref resolves the active retargeted symbolic reference for
// req: an explicit zero override (`opt.Of(reference.Name{})`) disables
// retargeting for that call, a non-zero override overrides props.RetargetSymref,
// and an unset req.RetargetSymref inherits props.RetargetSymref when non-zero.
func EffectiveRetargetSymref(req TransferRequest, props Properties) (reference.Name, bool) {
	if override, ok := req.RetargetSymref.Get(); ok {
		if override.IsZero() {
			return reference.Name{}, false
		}
		return override, true
	}
	if !props.RetargetSymref.IsZero() {
		return props.RetargetSymref, true
	}
	return reference.Name{}, false
}

// AdmitRetargetSymref resolves and validates the active retargeted symbolic
// reference for req before cancellation. An explicit non-zero req.RetargetSymref
// failing wire or validator history admission fails the transfer with that error;
// a store-inherited props.RetargetSymref excluded by a stricter validator view
// with [reference.ErrInvalidName] disables retargeting in that view while still
// failing on wire-framing or operational validator errors.
func AdmitRetargetSymref(ctx context.Context, req TransferRequest, props Properties, v reference.Validator) (reference.Name, bool, error) {
	if override, ok := req.RetargetSymref.Get(); ok {
		if override.IsZero() {
			return reference.Name{}, false, nil
		}
		if _, err := reference.NewName(override.String()); err != nil {
			return reference.Name{}, false, err
		}
		if err := reference.ValidateName(ctx, reference.ValidateOpHistory, override, v); err != nil {
			return reference.Name{}, false, err
		}
		return override, true, nil
	}
	if props.RetargetSymref.IsZero() {
		return reference.Name{}, false, nil
	}
	if _, err := reference.NewName(props.RetargetSymref.String()); err != nil {
		return reference.Name{}, false, err
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, props.RetargetSymref, v); err != nil {
		if errors.Is(err, reference.ErrInvalidName) {
			return reference.Name{}, false, nil
		}
		return reference.Name{}, false, err
	}
	return props.RetargetSymref, true, nil
}

// ValidateTransferSampleEntry validates the transfer log sample entry for
// req.Destination and (when checkSymref is true) retargetSymref.
// Pre-lock callers pass unconditional=false so Committer/Message are validated
// pre-lock only when req.RecordLog (or req.RecordSymrefLog) is requested or
// explicit Committer/Message input is supplied; under-lock callers pass
// unconditional=true once existing history confirms a transfer entry will
// actually be written.
func ValidateTransferSampleEntry(
	dstFormat object.Format,
	maxDstEntryBytes int,
	symFormat object.Format,
	maxSymEntryBytes int,
	req TransferRequest,
	retargetSymref reference.Name,
	checkSymref bool,
	unconditional bool,
	extraDstValidate EntryValidator,
) error {
	hasExplicitEntryInput := req.Committer != (object.Identity{}) || req.Message != ""
	sampleDst := Entry{
		OldID:     reference.NullID(dstFormat),
		NewID:     reference.NullID(dstFormat),
		Committer: req.Committer,
		Message:   req.Message,
	}
	if unconditional || req.RecordLog || hasExplicitEntryInput {
		if err := ValidateEntry(dstFormat, req.Destination, sampleDst, maxDstEntryBytes); err != nil {
			return err
		}
		if extraDstValidate != nil {
			if err := extraDstValidate(req.Destination, sampleDst); err != nil {
				return err
			}
		}
	}
	if checkSymref && (unconditional || req.RecordSymrefLog || hasExplicitEntryInput) {
		sampleSym := Entry{
			OldID:     reference.NullID(symFormat),
			NewID:     reference.NullID(symFormat),
			Committer: req.Committer,
			Message:   req.Message,
		}
		if err := ValidateEntry(symFormat, retargetSymref, sampleSym, maxSymEntryBytes); err != nil {
			return err
		}
	}
	return nil
}

// TransferPlanInput supplies the locked state for [PlanTransfer].
type TransferPlanInput struct {
	Request          TransferRequest
	SrcFormat        object.Format
	DstFormat        object.Format
	SymFormat        object.Format
	MaxDstEntryBytes int
	MaxSymEntryBytes int
	ExtraDstValidate EntryValidator
	ExtraSymValidate EntryValidator
	DstValidator     reference.Validator
	SrcRef           reference.SnapshotEntry
	SrcExists        bool
	DstRef           reference.SnapshotEntry
	DstExists        bool
	SrcEntries       []Entry
	SrcHasLog        bool
	DstHadLog        bool
	CheckSymref      bool
	RetargetSymref   reference.Name
	SymRef           reference.SnapshotEntry
	SymExists        bool
	SymEntries       []Entry
	SymHasLog        bool
	CombinedSnapshot map[string]reference.SnapshotEntry
	CaseConflicts    bool
}

// PlannedTransfer describes the validated outcome of [PlanTransfer] under writer exclusion.
type PlannedTransfer struct {
	BaseResult         Result
	TipID              object.ID
	WriteDstLog        bool
	TransferEntry      Entry
	DstEntries         []Entry
	NeedSymrefRetarget bool
	WriteSymrefLog     bool
	SymrefDelEntry     Entry
	SymrefSetEntry     Entry
	SymrefEntries      []Entry
	Result             Result
}

// PlanTransfer validates a [TransferRequest] against locked source, destination,
// and optional RetargetSymref state, validating Committer/Message only when
// existing history or explicit RecordLog/RecordSymrefLog requires writing a
// history entry.
func PlanTransfer(ctx context.Context, in TransferPlanInput) (PlannedTransfer, error) {
	req := in.Request
	srcStr := req.Source.String()
	dstStr := req.Destination.String()

	baseRes := Result{
		Source:       req.Source,
		Destination:  req.Destination,
		OldSourceRef: in.SrcRef.Value,
		HadSourceRef: in.SrcExists && !in.SrcRef.Broken,
		NewSourceRef: in.SrcRef.Value,
		HasSourceRef: in.SrcExists && !in.SrcRef.Broken,
		OldDestRef:   in.DstRef.Value,
		HadDestRef:   in.DstExists && !in.DstRef.Broken,
		NewDestRef:   in.DstRef.Value,
		HasDestRef:   in.DstExists && !in.DstRef.Broken,
		LogExists:    in.DstHadLog,
	}

	if !in.SrcExists {
		return PlannedTransfer{}, &reference.NotExistError{Name: req.Source}
	}
	if in.SrcRef.Broken {
		return PlannedTransfer{}, &reference.CorruptError{Location: srcStr, Detail: in.SrcRef.BrokenDetail}
	}
	if in.SrcRef.Value.IsSymbolic() {
		resCopy := baseRes
		return PlannedTransfer{}, &InvalidHistoryOpError{
			Name:   req.Source,
			Reason: "cannot transfer symbolic reference",
			Result: &resCopy,
		}
	}
	if err := reference.CheckExpectation(req.Source, req.OldSource, in.SrcRef, true, in.SrcFormat, nil, 0); err != nil {
		return PlannedTransfer{}, err
	}
	if err := reference.CheckExpectation(req.Destination, req.OldDestination, in.DstRef, in.DstExists, in.DstFormat, nil, 0); err != nil {
		return PlannedTransfer{}, err
	}
	if err := CheckHistoryExpectation(req.Source, req.ExpectedSourceHistory, in.SrcHasLog, in.SrcEntries, baseRes); err != nil {
		return PlannedTransfer{}, err
	}
	if in.DstValidator != nil {
		if vErr := in.DstValidator.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpUpdateTarget,
			OriginalName: req.Destination,
			TargetName:   req.Destination,
			Old:          req.OldDestination,
			New:          reference.SetValue(in.SrcRef.Value),
			NoDeref:      true,
		}); vErr != nil {
			return PlannedTransfer{}, vErr
		}
	}

	if in.CombinedSnapshot != nil {
		proposed := make(map[string]reference.SnapshotEntry, len(in.CombinedSnapshot))
		for k, v := range in.CombinedSnapshot {
			proposed[k] = v
		}
		if !req.Copy {
			delete(proposed, srcStr)
		}
		delete(proposed, dstStr)
		if other, conflict := reference.FindPrefixConflictForName(proposed, dstStr); conflict {
			return PlannedTransfer{}, &reference.NameConflictError{
				Name:        req.Destination,
				Conflicting: reference.RawName(other),
			}
		}
		if in.CaseConflicts {
			if other, conflict := reference.FindCaseConflictForName(proposed, dstStr); conflict {
				return PlannedTransfer{}, &reference.CaseConflictError{
					Name:        req.Destination,
					Conflicting: reference.RawName(other),
				}
			}
		}
	}

	tipID := in.SrcRef.Value.TargetID()
	writeDstLog := in.SrcHasLog || req.RecordLog
	tEntry := Entry{
		OldID:     tipID,
		NewID:     tipID,
		Committer: req.Committer,
		Message:   req.Message,
	}
	if writeDstLog {
		if err := ValidateEntry(in.DstFormat, req.Destination, tEntry, in.MaxDstEntryBytes); err != nil {
			return PlannedTransfer{}, err
		}
		if in.ExtraDstValidate != nil {
			if err := in.ExtraDstValidate(req.Destination, tEntry); err != nil {
				return PlannedTransfer{}, err
			}
		}
	}

	needSymref := !req.Copy &&
		in.CheckSymref &&
		in.SymExists &&
		!in.SymRef.Broken &&
		in.SymRef.Value.IsSymbolic() &&
		in.SymRef.Value.Target() == req.Source
	writeSymLog := needSymref && (in.SymHasLog || req.RecordSymrefLog)

	symFormat := in.SymFormat
	if !symFormat.Valid() {
		symFormat = in.DstFormat
	}
	nullSymID := reference.NullID(symFormat)
	delSymEntry := Entry{OldID: tipID, NewID: nullSymID, Committer: req.Committer, Message: req.Message}
	setSymEntry := Entry{OldID: nullSymID, NewID: tipID, Committer: req.Committer, Message: req.Message}
	if writeSymLog {
		if err := ValidateEntry(symFormat, in.RetargetSymref, setSymEntry, in.MaxSymEntryBytes); err != nil {
			return PlannedTransfer{}, err
		}
		if in.ExtraSymValidate != nil {
			if err := in.ExtraSymValidate(in.RetargetSymref, setSymEntry); err != nil {
				return PlannedTransfer{}, err
			}
		}
	}

	var dstEntries []Entry
	var steps []Step
	if writeDstLog {
		dstEntries = make([]Entry, 0, len(in.SrcEntries)+1)
		dstEntries = append(dstEntries, tEntry)
		dstEntries = append(dstEntries, in.SrcEntries...)
		steps = append(steps, Step{Kind: "install-destination-log", Name: req.Destination, Applied: true})
	}
	steps = append(steps, Step{Kind: "install-destination-ref", Name: req.Destination, Applied: true})

	var symEntries []Entry
	if !req.Copy {
		steps = append(steps, Step{Kind: "delete-source-ref", Name: req.Source, Applied: true})
		if in.SrcHasLog {
			steps = append(steps, Step{Kind: "delete-source-log", Name: req.Source, Applied: true})
		}
		if needSymref {
			if writeSymLog {
				symEntries = make([]Entry, 0, len(in.SymEntries)+2)
				symEntries = append(symEntries, setSymEntry, delSymEntry)
				symEntries = append(symEntries, in.SymEntries...)
				steps = append(steps, Step{Kind: "append-symref-log", Name: in.RetargetSymref, Applied: true})
			}
			steps = append(steps, Step{Kind: "retarget-symref", Name: in.RetargetSymref, Applied: true})
		}
	}

	var newSrcVal reference.Value
	if req.Copy {
		newSrcVal = in.SrcRef.Value
	}
	finalRes := Result{
		Source:         req.Source,
		Destination:    req.Destination,
		Rewritten:      slices.Clone(dstEntries),
		OldSourceRef:   in.SrcRef.Value,
		HadSourceRef:   true,
		NewSourceRef:   newSrcVal,
		HasSourceRef:   req.Copy,
		OldDestRef:     in.DstRef.Value,
		HadDestRef:     in.DstExists && !in.DstRef.Broken,
		NewDestRef:     in.SrcRef.Value,
		HasDestRef:     true,
		LogExists:      writeDstLog,
		CompletedSteps: steps,
	}

	return PlannedTransfer{
		BaseResult:         baseRes,
		TipID:              tipID,
		WriteDstLog:        writeDstLog,
		TransferEntry:      tEntry,
		DstEntries:         dstEntries,
		NeedSymrefRetarget: needSymref,
		WriteSymrefLog:     writeSymLog,
		SymrefDelEntry:     delSymEntry,
		SymrefSetEntry:     setSymEntry,
		SymrefEntries:      symEntries,
		Result:             finalRes,
	}, nil
}

const maxTransferValidatedAttempts = 16

// TransferHistoryValidated executes transfer against rawBase under validator v,
// enforcing pre-lock request/expectation/retarget admission, effective
// stored-reference domain inspection on both Source and Destination, optimistic
// CAS retry when OldSource is ExpectAnything, and result/error scrubbing for
// stores that do not natively bind v via [reference.ValidatorBindable].
func TransferHistoryValidated(
	ctx context.Context,
	format object.Format,
	rawBase reference.Reader,
	props Properties,
	transfer func(context.Context, TransferRequest) (Result, error),
	v reference.Validator,
	req TransferRequest,
) (Result, error) {
	if ctx == nil {
		panic("reflog: nil context.Context in TransferHistory is misuse")
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, req.Source, v); err != nil {
		return Result{}, err
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, req.Destination, v); err != nil {
		return Result{}, err
	}
	if err := reference.ValidateExpectationSyntax(ctx, req.Source, req.OldSource, v); err != nil {
		return Result{}, err
	}
	if err := reference.ValidateExpectationSyntax(ctx, req.Destination, req.OldDestination, v); err != nil {
		return Result{}, err
	}
	retargetSymref, hasRetarget, rErr := AdmitRetargetSymref(ctx, req, props, v)
	if rErr != nil {
		return Result{}, rErr
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if req.Source == req.Destination {
		preCur, preExists, pErr := reference.InspectEffectiveStoreRef(ctx, rawBase, v, req.Source)
		if pErr != nil {
			return Result{}, pErr
		}
		var preLog bool
		if lc, ok := reference.UnwrapAs[Checker](rawBase); ok {
			has, hErr := lc.HasHistory(ctx, req.Source)
			if hErr != nil && !errors.Is(hErr, reference.ErrInvalidName) {
				return Result{}, hErr
			}
			preLog = has
		}
		preRes := Result{
			Source:       req.Source,
			Destination:  req.Destination,
			OldSourceRef: preCur.Value,
			HadSourceRef: preExists && !preCur.Broken,
			NewSourceRef: preCur.Value,
			HasSourceRef: preExists && !preCur.Broken,
			OldDestRef:   preCur.Value,
			HadDestRef:   preExists && !preCur.Broken,
			NewDestRef:   preCur.Value,
			HasDestRef:   preExists && !preCur.Broken,
			LogExists:    preLog,
		}
		return Result{}, &InvalidHistoryOpError{
			Name:   req.Source,
			Reason: "source and destination names are equal",
			Result: &preRes,
		}
	}
	if err := reference.ValidateExpectationDirectID(format, req.Source, req.OldSource); err != nil {
		return Result{}, err
	}
	if err := reference.ValidateExpectationDirectID(format, req.Destination, req.OldDestination); err != nil {
		return Result{}, err
	}
	checkSymref := !req.Copy && hasRetarget && retargetSymref != req.Destination
	if err := ValidateTransferSampleEntry(format, props.MaxEntryBytes, format, props.MaxEntryBytes, req, retargetSymref, checkSymref, false, nil); err != nil {
		return Result{}, err
	}

	for attempt := 0; attempt < maxTransferValidatedAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		srcEntry, srcExists, sErr := reference.InspectEffectiveStoreRef(ctx, rawBase, v, req.Source)
		if sErr != nil {
			return Result{}, sErr
		}
		dstEntry, dstExists, dErr := reference.InspectEffectiveStoreRef(ctx, rawBase, v, req.Destination)
		if dErr != nil {
			return Result{}, dErr
		}
		if !srcExists {
			return Result{}, &reference.NotExistError{Name: req.Source}
		}
		if srcEntry.Broken {
			return Result{}, &reference.CorruptError{Location: req.Source.String(), Detail: srcEntry.BrokenDetail}
		}
		if srcEntry.Value.IsSymbolic() {
			var dstHadLog bool
			if lc, ok := reference.UnwrapAs[Checker](rawBase); ok {
				has, hErr := lc.HasHistory(ctx, req.Destination)
				if hErr != nil && !errors.Is(hErr, reference.ErrInvalidName) {
					return Result{}, hErr
				}
				dstHadLog = has
			}
			baseRes := Result{
				Source:       req.Source,
				Destination:  req.Destination,
				OldSourceRef: srcEntry.Value,
				HadSourceRef: true,
				NewSourceRef: srcEntry.Value,
				HasSourceRef: true,
				OldDestRef:   dstEntry.Value,
				HadDestRef:   dstExists && !dstEntry.Broken,
				NewDestRef:   dstEntry.Value,
				HasDestRef:   dstExists && !dstEntry.Broken,
				LogExists:    dstHadLog,
			}
			return Result{}, &InvalidHistoryOpError{
				Name:   req.Source,
				Reason: "cannot transfer symbolic reference",
				Result: &baseRes,
			}
		}
		if err := reference.CheckExpectation(req.Source, req.OldSource, srcEntry, true, format, nil, 0); err != nil {
			return Result{}, err
		}
		if err := reference.CheckExpectation(req.Destination, req.OldDestination, dstEntry, dstExists, format, nil, 0); err != nil {
			return Result{}, err
		}
		if v != nil {
			if err := v.Validate(ctx, reference.ValidationRequest{
				Op:           reference.ValidateOpUpdateTarget,
				OriginalName: req.Destination,
				TargetName:   req.Destination,
				Old:          req.OldDestination,
				New:          reference.SetValue(srcEntry.Value),
				NoDeref:      true,
			}); err != nil {
				return Result{}, err
			}
		}

		delegatedReq := req
		if hasRetarget {
			delegatedReq.RetargetSymref = opt.Of(retargetSymref)
		} else {
			delegatedReq.RetargetSymref = opt.Of(reference.Name{})
		}
		if req.OldSource.Kind() == reference.ExpectAnything {
			delegatedReq.OldSource = reference.ExpectID(srcEntry.Value.TargetID())
		}
		res, tErr := transfer(ctx, delegatedReq)
		scrubHistoryResult(ctx, v, &res)
		if tErr != nil {
			tErr = scrubHistoryError(ctx, v, tErr, req.Source)
			if req.OldSource.Kind() == reference.ExpectAnything {
				var wov *reference.WrongOldValueError
				if errors.As(tErr, &wov) && wov.Name == req.Source {
					if attempt+1 < maxTransferValidatedAttempts {
						continue
					}
					return res, &reference.LockHeldError{
						Resource: req.Source.String(),
						Name:     req.Source,
					}
				}
			}
			return res, tErr
		}
		return res, nil
	}
	return Result{}, &reference.LockHeldError{
		Resource: req.Source.String(),
		Name:     req.Source,
	}
}
