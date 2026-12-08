package reflog

import (
	"context"
	"errors"
	"time"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// BatchUpdate is one item of a [Batch] passed to [Update] or [BatchUpdater.UpdateWithLog].
type BatchUpdate struct {
	Name    reference.Name
	Old     reference.Expectation
	New     reference.NewState
	NoDeref bool
	Log     opt.Val[Input]
}

// CloneBatchUpdate returns a copy of u.
func CloneBatchUpdate(u BatchUpdate) BatchUpdate { return u }

// ToRefUpdate returns the pure [reference.Update] projection of u.
func ToRefUpdate(u BatchUpdate) reference.Update {
	return reference.Update{
		Name:    u.Name,
		Old:     u.Old,
		New:     u.New,
		NoDeref: u.NoDeref,
	}
}

// Batch configures a call to [Update] or [BatchUpdater.UpdateWithLog].
type Batch struct {
	Updates            []BatchUpdate
	Partial            bool
	MaxSymrefDepth     int
	TrackedSymref      opt.Val[reference.Name] // optional symbolic reference dual-logged on target updates; unset inherits Properties.TrackedSymref, opt.Of(reference.Name{}) disables tracking for this batch
	LockTimeout        opt.Val[time.Duration]  // optional per-call writer lock wait bound; opt.Of(0) forces immediate non-blocking attempt
	Callback           reference.TransactionHook
	SuppressCommitNote bool // suppresses PhaseCommitted notification (e.g. initial repo creation batch)
	SkipObjectCheck    bool // skips target-object type/existence checks (e.g. store-to-store Migrate)
}

// HasLogs reports whether any update in b carries a set Log input.
func HasLogs(b Batch) bool {
	for i := range b.Updates {
		if b.Updates[i].Log.IsSet() {
			return true
		}
	}
	return false
}

// ToRefBatch projects b to a pure [reference.Batch].
func ToRefBatch(b Batch) reference.Batch {
	updates := make([]reference.Update, len(b.Updates))
	for i, u := range b.Updates {
		updates[i] = ToRefUpdate(u)
	}
	return reference.Batch{
		Updates:            updates,
		Partial:            b.Partial,
		MaxSymrefDepth:     b.MaxSymrefDepth,
		LockTimeout:        b.LockTimeout,
		Callback:           b.Callback,
		SuppressCommitNote: b.SuppressCommitNote,
		SkipObjectCheck:    b.SkipObjectCheck,
	}
}

// FromRefBatch lifts a pure [reference.Batch] into a [Batch] with unset Log inputs.
func FromRefBatch(b reference.Batch) Batch {
	updates := make([]BatchUpdate, len(b.Updates))
	for i, u := range b.Updates {
		updates[i] = BatchUpdate{
			Name:    u.Name,
			Old:     u.Old,
			New:     u.New,
			NoDeref: u.NoDeref,
		}
	}
	return Batch{
		Updates:            updates,
		Partial:            b.Partial,
		MaxSymrefDepth:     b.MaxSymrefDepth,
		TrackedSymref:      opt.Of(reference.Name{}),
		LockTimeout:        b.LockTimeout,
		Callback:           b.Callback,
		SuppressCommitNote: b.SuppressCommitNote,
		SkipObjectCheck:    b.SkipObjectCheck,
	}
}

// WriteEffect describes one reference, metadata, and reflog mutation of a [Batch].
type WriteEffect struct {
	Original             reference.Name
	Target               reference.Name
	Value                reference.Value
	Deleted              bool
	Unchanged            bool
	NonReferenceMetadata bool
	LogTargets           []reference.Name
}

// ToRefWriteEffect projects e to a pure [reference.WriteEffect].
func ToRefWriteEffect(e WriteEffect) reference.WriteEffect {
	return reference.WriteEffect{
		Original:             e.Original,
		Target:               e.Target,
		Value:                e.Value,
		Deleted:              e.Deleted,
		Unchanged:            e.Unchanged,
		NonReferenceMetadata: e.NonReferenceMetadata,
	}
}

// BatchResult reports the outcome of [Update] or [BatchUpdater.UpdateWithLog].
type BatchResult struct {
	Profile         string
	Outcomes        []reference.UpdateOutcome
	Effects         []WriteEffect
	NotificationErr error
}

// ToRefBatchResult projects r to a pure [reference.BatchResult].
func ToRefBatchResult(r BatchResult) reference.BatchResult {
	var effects []reference.WriteEffect
	if r.Effects != nil {
		effects = make([]reference.WriteEffect, len(r.Effects))
		for i, e := range r.Effects {
			effects[i] = ToRefWriteEffect(e)
		}
	}
	return reference.BatchResult{
		Profile:         r.Profile,
		Outcomes:        r.Outcomes,
		Effects:         effects,
		NotificationErr: r.NotificationErr,
	}
}

// FromRefBatchResult lifts a pure [reference.BatchResult] into a [BatchResult].
func FromRefBatchResult(r reference.BatchResult) BatchResult {
	var effects []WriteEffect
	if r.Effects != nil {
		effects = make([]WriteEffect, len(r.Effects))
		for i, e := range r.Effects {
			effects[i] = WriteEffect{
				Original:             e.Original,
				Target:               e.Target,
				Value:                e.Value,
				Deleted:              e.Deleted,
				Unchanged:            e.Unchanged,
				NonReferenceMetadata: e.NonReferenceMetadata,
			}
		}
	}
	return BatchResult{
		Profile:         r.Profile,
		Outcomes:        r.Outcomes,
		Effects:         effects,
		NotificationErr: r.NotificationErr,
	}
}

// EffectiveTrackedSymref resolves the active tracked symbolic reference for batch:
// an explicit zero override (`opt.Of(reference.Name{})`) disables tracking for
// that batch, a non-zero override overrides props.TrackedSymref, and an unset
// batch.TrackedSymref inherits props.TrackedSymref when non-zero.
func EffectiveTrackedSymref(batch Batch, props Properties) (reference.Name, bool) {
	if override, ok := batch.TrackedSymref.Get(); ok {
		if override.IsZero() {
			return reference.Name{}, false
		}
		return override, true
	}
	if !props.TrackedSymref.IsZero() {
		return props.TrackedSymref, true
	}
	return reference.Name{}, false
}

// AdmitTrackedSymref resolves and validates the active tracked symbolic
// reference for batch before cancellation. An explicit non-zero batch.TrackedSymref
// failing wire or validator history admission fails the batch with that error;
// a store-inherited props.TrackedSymref excluded by a stricter validator view
// with [reference.ErrInvalidName] disables dual-logging in that view while still
// failing on wire-framing or operational validator errors.
func AdmitTrackedSymref(ctx context.Context, batch Batch, props Properties, v reference.Validator) (reference.Name, bool, error) {
	if override, ok := batch.TrackedSymref.Get(); ok {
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
	if props.TrackedSymref.IsZero() {
		return reference.Name{}, false, nil
	}
	if _, err := reference.NewName(props.TrackedSymref.String()); err != nil {
		return reference.Name{}, false, err
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, props.TrackedSymref, v); err != nil {
		if errors.Is(err, reference.ErrInvalidName) {
			return reference.Name{}, false, nil
		}
		return reference.Name{}, false, err
	}
	return props.TrackedSymref, true, nil
}

// PlannedLogWrite describes one reflog entry to append as part of an applied batch.
type PlannedLogWrite struct {
	Name        reference.Name
	Entry       Entry
	UpdateIndex int
	IsSymrefLog bool
}

// PlannedBatch holds the validated, conflict-checked execution plan for a [Batch].
type PlannedBatch struct {
	Profile          string
	Outcomes         []reference.UpdateOutcome
	Effects          []WriteEffect
	TargetNames      []reference.Name
	TrackedSymref    reference.Name
	HasTrackedSymref bool
	EffExisting      map[string]reference.SnapshotEntry
	FinalState       map[string]reference.SnapshotEntry
	EffFinalState    map[string]reference.SnapshotEntry
	LogWrites        []PlannedLogWrite
	TxUpdates        []reference.TransactionUpdate
}

// EntryValidator is an optional store-specific entry validator (for example
// reftable's single-block uncompressed log record size check).
type EntryValidator func(name reference.Name, entry Entry) error

// PlanBatchLogs validates and plans a [Batch] with co-committed reflog entries
// against an existing snapshot in exact batch validation priority order,
// handling atomic/all-or-nothing and partial batches, name/case conflicts,
// opt-in TrackedSymref dual-reflog writes, and optional extraValidate record
// size checks.
func PlanBatchLogs(
	ctx context.Context,
	format object.Format,
	refProps reference.StoreProperties,
	logProps Properties,
	existing map[string]reference.SnapshotEntry,
	batch Batch,
	v reference.Validator,
	extraValidate EntryValidator,
) (PlannedBatch, error) {
	var trackedSymref reference.Name
	var hasTracked bool
	var trackedTarget reference.Name
	var hasTrackedTarget bool

	hooks := reference.BatchPlanHooks{
		PreCancel: func() error {
			var err error
			trackedSymref, hasTracked, err = AdmitTrackedSymref(ctx, batch, logProps, v)
			return err
		},
		ValidateTier2: func(effExisting map[string]reference.SnapshotEntry, targetNames []reference.Name, resErrs []error) error {
			trackedTarget, hasTrackedTarget = reference.ResolveTrackedTargetInSnapshot(effExisting, trackedSymref, hasTracked, batch.MaxSymrefDepth)
			if err := CheckBatchLogEntries(format, logProps.MaxEntryBytes, batch.Updates, trackedSymref, hasTracked); err != nil {
				return err
			}
			if extraValidate != nil {
				if err := checkTier2ExtraLogValidator(format, effExisting, batch, v, trackedSymref, hasTracked, trackedTarget, hasTrackedTarget, extraValidate); err != nil {
					return err
				}
			}
			return nil
		},
		ValidateTier4: func(_ map[string]reference.SnapshotEntry, targetNames []reference.Name) error {
			return CheckBatchDuplicates(batch.Updates, targetNames, trackedSymref, hasTracked, trackedTarget, hasTrackedTarget)
		},
	}

	refPlan, err := reference.PlanBatchWithHooks(ctx, format, refProps, existing, ToRefBatch(batch), v, hooks)
	if err != nil {
		return PlannedBatch{}, err
	}

	var effects []WriteEffect
	var logWrites []PlannedLogWrite
	for i := range batch.Updates {
		if refPlan.Outcomes[i].Rejected {
			continue
		}
		u := batch.Updates[i]
		tName := refPlan.TargetNames[i]
		eff := WriteEffect{
			Original:             u.Name,
			Target:               tName,
			Value:                u.New.Value(),
			Deleted:              u.New.Kind() == reference.UpdateDelete,
			Unchanged:            u.New.Kind() == reference.UpdateUnchanged,
			NonReferenceMetadata: reference.IsNonReferenceMetadata(v, tName.String()),
		}
		if logIn, hasLog := u.Log.Get(); hasLog && u.New.Kind() != reference.UpdateUnchanged {
			oldID := reference.ResolveIDInSnapshot(format, refPlan.EffExisting, tName, batch.MaxSymrefDepth)
			newID := reference.ResolveIDInSnapshot(format, refPlan.EffFinalState, tName, batch.MaxSymrefDepth)
			msg := logIn.Message
			if symMsg, hasSym := EffectiveSymrefMessage(logIn); hasTracked && tName == trackedSymref && hasSym {
				msg = symMsg
			}
			eff.LogTargets = append(eff.LogTargets, tName)
			logWrites = append(logWrites, PlannedLogWrite{
				Name: tName,
				Entry: Entry{
					OldID:     oldID,
					NewID:     newID,
					Committer: logIn.Committer,
					Message:   msg,
				},
				UpdateIndex: i,
			})
			if _, symSurvives := refPlan.FinalState[trackedSymref.String()]; symSurvives && writesSymrefLogToo(u, tName, trackedSymref, hasTracked, trackedTarget, hasTrackedTarget) {
				eff.LogTargets = append(eff.LogTargets, trackedSymref)
				symOldID := reference.ResolveIDInSnapshot(format, refPlan.EffExisting, trackedSymref, batch.MaxSymrefDepth)
				symNewID := reference.ResolveIDInSnapshot(format, refPlan.EffFinalState, trackedSymref, batch.MaxSymrefDepth)
				symMsg, _ := EffectiveSymrefMessage(logIn)
				logWrites = append(logWrites, PlannedLogWrite{
					Name: trackedSymref,
					Entry: Entry{
						OldID:     symOldID,
						NewID:     symNewID,
						Committer: logIn.Committer,
						Message:   symMsg,
					},
					UpdateIndex: i,
					IsSymrefLog: true,
				})
			}
		}
		effects = append(effects, eff)
	}

	if extraValidate != nil {
		for _, lw := range logWrites {
			if err := extraValidate(lw.Name, lw.Entry); err != nil {
				if lw.UpdateIndex >= 0 && lw.UpdateIndex < len(batch.Updates) {
					return PlannedBatch{}, wrapBatchHistoryErr(err, batch.Updates[lw.UpdateIndex], lw.Entry, lw.UpdateIndex)
				}
				return PlannedBatch{}, err
			}
		}
	}

	return PlannedBatch{
		Profile:          refPlan.Profile,
		Outcomes:         refPlan.Outcomes,
		Effects:          effects,
		TargetNames:      refPlan.TargetNames,
		TrackedSymref:    trackedSymref,
		HasTrackedSymref: hasTracked,
		EffExisting:      refPlan.EffExisting,
		FinalState:       refPlan.FinalState,
		EffFinalState:    refPlan.EffFinalState,
		LogWrites:        logWrites,
		TxUpdates:        refPlan.TxUpdates,
	}, nil
}

// CheckBatchLogEntries evaluates Tier 2 reflog admission across all updates in
// batch order, failing whole even on partial batches.
func CheckBatchLogEntries(format object.Format, maxEntryBytes int, updates []BatchUpdate, trackedSymref reference.Name, hasTracked bool) error {
	checkFmt := format
	if !checkFmt.Valid() {
		checkFmt = object.SHA1
	}
	nullID := reference.NullID(checkFmt)
	for i := range updates {
		u := updates[i]
		logIn, hasLog := u.Log.Get()
		if !hasLog {
			continue
		}
		uPtr := reference.CloneUpdatePtr(ToRefUpdate(u))
		entry := Entry{
			OldID:     nullID,
			NewID:     nullID,
			Committer: logIn.Committer,
			Message:   logIn.Message,
		}
		if err := ValidateEntry(checkFmt, u.Name, entry, maxEntryBytes); err != nil {
			var he *InvalidHistoryEntryError
			if errors.As(err, &he) {
				return &InvalidHistoryEntryError{
					Name:   u.Name,
					Entry:  entry,
					Reason: he.Reason,
					Update: uPtr,
					Index:  i,
				}
			}
			return err
		}
		if symMsg, hasSym := EffectiveSymrefMessage(logIn); hasSym {
			symEntry := entry
			symEntry.Message = symMsg
			symName := u.Name
			if hasTracked {
				symName = trackedSymref
			}
			if err := ValidateEntry(checkFmt, symName, symEntry, maxEntryBytes); err != nil {
				var he *InvalidHistoryEntryError
				if errors.As(err, &he) {
					return &InvalidHistoryEntryError{
						Name:   u.Name,
						Entry:  symEntry,
						Reason: he.Reason,
						Update: uPtr,
						Index:  i,
					}
				}
				return err
			}
		}
	}
	return nil
}

func checkTier2ExtraLogValidator(
	format object.Format,
	eff map[string]reference.SnapshotEntry,
	batch Batch,
	v reference.Validator,
	trackedSymref reference.Name,
	hasTracked bool,
	trackedTarget reference.Name,
	hasTrackedTarget bool,
	extraValidate EntryValidator,
) error {
	symDeletedInBatch := false
	if hasTracked {
		for i := range batch.Updates {
			if wouldDeleteApplyToTrackedSymref(format, eff, ToRefUpdate(batch.Updates[i]), trackedSymref, batch.MaxSymrefDepth, batch.Partial, v) {
				symDeletedInBatch = true
				break
			}
		}
	}
	checkFmt := format
	if !checkFmt.Valid() {
		checkFmt = object.SHA1
	}
	nullID := reference.NullID(checkFmt)
	for i := range batch.Updates {
		u := batch.Updates[i]
		logIn, hasLog := u.Log.Get()
		if !hasLog {
			continue
		}
		targetName := u.Name
		if !u.NoDeref {
			if leaf, _, _, _, _ := reference.ChaseSnapshot(eff, u.Name, batch.MaxSymrefDepth); !leaf.IsZero() {
				targetName = leaf
			}
		}
		entry := Entry{
			OldID:     nullID,
			NewID:     nullID,
			Committer: logIn.Committer,
			Message:   logIn.Message,
		}
		symMsg, hasSym := EffectiveSymrefMessage(logIn)
		if hasTracked && hasSym && targetName == trackedSymref {
			entry.Message = symMsg
		}
		if err := extraValidate(targetName, entry); err != nil {
			return wrapBatchHistoryErr(err, u, entry, i)
		}
		writesSymrefToo := hasTracked &&
			!symDeletedInBatch &&
			u.New.Kind() != reference.UpdateUnchanged &&
			targetName != trackedSymref &&
			(u.Name == trackedSymref || (hasTrackedTarget && targetName == trackedTarget))
		if writesSymrefToo {
			symEntry := entry
			if hasSym {
				symEntry.Message = symMsg
			}
			if err := extraValidate(trackedSymref, symEntry); err != nil {
				return wrapBatchHistoryErr(err, u, symEntry, i)
			}
		} else if hasSym {
			symEntry := entry
			symEntry.Message = symMsg
			symCheckName := targetName
			if hasTracked && !symDeletedInBatch && (u.Name == trackedSymref || (hasTrackedTarget && targetName == trackedTarget)) {
				symCheckName = trackedSymref
			}
			if err := extraValidate(symCheckName, symEntry); err != nil {
				return wrapBatchHistoryErr(err, u, symEntry, i)
			}
		}
	}
	return nil
}

func wouldDeleteApplyToTrackedSymref(
	format object.Format,
	eff map[string]reference.SnapshotEntry,
	du reference.Update,
	trackedSymref reference.Name,
	hopLimit int,
	partial bool,
	v reference.Validator,
) bool {
	if du.New.Kind() != reference.UpdateDelete || !du.NoDeref || du.Name != trackedSymref {
		return false
	}
	if !partial || du.Old.Kind() == reference.ExpectAnything {
		return true
	}
	if nr, ok := v.(reference.NoDerefResolvedExpectationer); ok && nr.CompareResolvedOnNoDeref() && du.Old.Kind() == reference.ExpectDirect {
		if reference.ValidateExpectationDirectID(format, trackedSymref, du.Old) != nil {
			return false
		}
		_, resID, _, _, _ := reference.ChaseSnapshot(eff, du.Name, hopLimit)
		return resID == du.Old.ID()
	}
	cur, exists := eff[trackedSymref.String()]
	return reference.CheckExpectation(trackedSymref, du.Old, cur, exists, format, nil, 0) == nil
}

func wrapBatchHistoryErr(err error, u BatchUpdate, entry Entry, idx int) error {
	var he *InvalidHistoryEntryError
	if errors.As(err, &he) {
		return &InvalidHistoryEntryError{
			Name:   u.Name,
			Entry:  entry,
			Reason: he.Reason,
			Update: reference.CloneUpdatePtr(ToRefUpdate(u)),
			Index:  idx,
		}
	}
	return err
}

// CheckBatchDuplicates evaluates Tier 4 duplicate target and duplicate reflog
// target detection across all updates in batch order, including opt-in
// TrackedSymref dual-logged updates.
func CheckBatchDuplicates(
	updates []BatchUpdate,
	targetNames []reference.Name,
	trackedSymref reference.Name,
	hasTracked bool,
	trackedTarget reference.Name,
	hasTrackedTarget bool,
) error {
	n := len(updates)
	symDeleted := false
	if hasTracked {
		for j := range updates {
			if targetNames[j] == trackedSymref && updates[j].New.Kind() == reference.UpdateDelete {
				symDeleted = true
				break
			}
		}
	}
	seenTarget := make(map[string]int, n)
	seenLog := make(map[string]int, n)
	for i := range updates {
		u := updates[i]
		uPtr := reference.CloneUpdatePtr(ToRefUpdate(u))
		tStr := targetNames[i].String()
		if first, dup := seenTarget[tStr]; dup {
			return &reference.DuplicateUpdateError{
				Target:      targetNames[i],
				FirstIndex:  first,
				SecondIndex: i,
				Update:      uPtr,
			}
		}
		seenTarget[tStr] = i

		if u.Log.IsSet() && u.New.Kind() != reference.UpdateUnchanged {
			if first, dup := seenLog[tStr]; dup {
				return &reference.DuplicateUpdateError{
					Target:      targetNames[i],
					FirstIndex:  first,
					SecondIndex: i,
					Reason:      "duplicate history entry target",
					Update:      uPtr,
				}
			}
			seenLog[tStr] = i
			if !symDeleted && writesSymrefLogToo(u, targetNames[i], trackedSymref, hasTracked, trackedTarget, hasTrackedTarget) {
				symStr := trackedSymref.String()
				if first, dup := seenLog[symStr]; dup {
					return &reference.DuplicateUpdateError{
						Target:      trackedSymref,
						FirstIndex:  first,
						SecondIndex: i,
						Reason:      "duplicate history entry for " + symStr,
						Update:      uPtr,
					}
				}
				seenLog[symStr] = i
			}
		}
	}
	return nil
}

func writesSymrefLogToo(
	u BatchUpdate,
	targetName reference.Name,
	trackedSymref reference.Name,
	hasTracked bool,
	trackedTarget reference.Name,
	hasTrackedTarget bool,
) bool {
	if !hasTracked || targetName == trackedSymref {
		return false
	}
	if u.Name == trackedSymref {
		return true
	}
	return hasTrackedTarget && targetName == trackedTarget
}
