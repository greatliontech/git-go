package partition

import (
	"context"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"maps"
	"slices"
)

// InterceptedCapabilities returns optional capability adapters supported by s's
// underlying partitions so [reference.UnwrapAs] exposes only capabilities that
// are actually available.
func (s *Store) InterceptedCapabilities() []any {
	var caps []any

	if s.propsOverride != nil || s.bothSupport(hasCap[reference.PropertyReporter]) {
		caps = append(caps, &storePropsCap{s: s})
	}
	if s.bothSupport(hasCap[reference.PeeledScanner]) {
		caps = append(caps, &peeledScannerCap{s: s})
	}
	if s.supportsObjectIndex() {
		caps = append(caps, &objectIndexCap{s: s})
	}
	if s.supportsExtraRoots() {
		caps = append(caps, &extraRootCap{s: s})
	}

	hasReflogProps := s.logPropsOverride != nil || s.bothSupport(hasCap[reflog.PropertyReporter])
	if hasReflogProps {
		caps = append(caps, &reflogPropsCap{s: s})
	}

	hasPeerCoord := s.private != nil && s.peerCoord != nil
	hasReader := s.bothSupport(hasCap[reflog.Reader])
	hasChecker := s.bothSupport(hasCap[reflog.Checker])
	hasLister := s.bothSupport(hasCap[reflog.Lister])
	hasAppender := s.bothSupport(hasCap[reflog.Appender])
	hasImporter := s.bothSupport(hasCap[reflog.Importer])
	hasDeleter := s.bothSupport(hasCap[reflog.Deleter])
	hasBatchUpdater := s.batchLogHook != nil ||
		hasPeerCoord ||
		(s.private == nil && hasCap[reflog.BatchUpdater](s.shared)) ||
		(s.bothSupport(hasCap[reflog.BatchUpdater]) && hasAppender)
	hasTransferrer := s.transferHook != nil ||
		hasPeerCoord ||
		(s.private == nil && hasCap[reflog.Transferrer](s.shared)) ||
		(s.bothSupport(hasCap[reflog.Transferrer]) && hasReader && hasChecker && hasImporter && hasDeleter)

	if hasBatchUpdater && hasReader && hasChecker && hasLister && hasAppender && hasImporter && hasDeleter && hasTransferrer {
		caps = append(caps, &fullReflogCap{s: s})
		return caps
	}
	if hasReader && hasChecker && hasLister {
		caps = append(caps, &historyReaderCap{s: s})
	} else {
		if hasReader {
			caps = append(caps, &readerCap{s: s})
		}
		if hasChecker {
			caps = append(caps, &checkerCap{s: s})
		}
		if hasLister {
			caps = append(caps, &listerCap{s: s})
		}
	}
	if hasBatchUpdater {
		caps = append(caps, &batchUpdaterCap{s: s})
	}
	if hasAppender {
		caps = append(caps, &appenderCap{s: s})
	}
	if hasImporter {
		caps = append(caps, &importerCap{s: s})
	}
	if hasDeleter {
		caps = append(caps, &deleterCap{s: s})
	}
	if hasTransferrer {
		caps = append(caps, &transferrerCap{s: s})
	}
	return caps
}

func hasCap[T any](st reference.Store) bool {
	if st == nil {
		return false
	}
	_, ok := reference.UnwrapAs[T](st)
	return ok
}

func (s *Store) bothSupport(pred func(reference.Store) bool) bool {
	if !pred(s.shared) {
		return false
	}
	if s.private != nil && !pred(s.private) {
		return false
	}
	return true
}

func (s *Store) supportsObjectIndex() bool {
	return s.bothSupport(hasCap[reference.ObjectIndexReader])
}

func (s *Store) supportsExtraRoots() bool {
	return hasCap[reference.ExtraRootSource](s.shared) || (s.private != nil && hasCap[reference.ExtraRootSource](s.private))
}

func (s *Store) history(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	if ctx == nil {
		panic("reference/partition: nil context.Context in History is misuse")
	}
	target := s.shared
	if s.IsPrivate(name) {
		target = s.private
	}
	if s.needsOwnValidation(target) {
		if err := reference.ValidateName(ctx, reference.ValidateOpHistory, name, s.validator); err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	r, ok := reference.UnwrapAs[reflog.Reader](target)
	if !ok {
		return nil, &reference.CapabilityUnavailableError{Capability: "reflog.Reader"}
	}
	return r.History(ctx, name)
}

func (s *Store) hasHistory(ctx context.Context, name reference.Name) (bool, error) {
	if ctx == nil {
		panic("reference/partition: nil context.Context in HasHistory is misuse")
	}
	target := s.shared
	if s.IsPrivate(name) {
		target = s.private
	}
	if s.needsOwnValidation(target) {
		if err := reference.ValidateName(ctx, reference.ValidateOpHistory, name, s.validator); err != nil {
			return false, err
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
	}
	c, ok := reference.UnwrapAs[reflog.Checker](target)
	if !ok {
		return false, &reference.CapabilityUnavailableError{Capability: "reflog.Checker"}
	}
	return c.HasHistory(ctx, name)
}

func (s *Store) filterHistoryNames(ctx context.Context, st reference.Store, names []reference.Name) ([]reference.Name, error) {
	if !s.needsOwnValidation(st) {
		return names, nil
	}
	out := make([]reference.Name, 0, len(names))
	for _, n := range names {
		inc, err := reflog.IncludeInHistoryNames(ctx, n, s.validator)
		if err != nil {
			return nil, err
		}
		if inc {
			out = append(out, n)
		}
	}
	return out, nil
}

func (s *Store) historyNames(ctx context.Context) ([]reference.Name, error) {
	if ctx == nil {
		panic("reference/partition: nil context.Context in HistoryNames is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sharedLister, ok := reference.UnwrapAs[reflog.Lister](s.shared)
	if !ok {
		return nil, &reference.CapabilityUnavailableError{Capability: "reflog.Lister"}
	}
	sharedNames, err := sharedLister.HistoryNames(ctx)
	if err != nil {
		return nil, err
	}
	sharedNames, err = s.filterHistoryNames(ctx, s.shared, sharedNames)
	if err != nil {
		return nil, err
	}
	if s.private == nil {
		return sharedNames, nil
	}
	privLister, ok := reference.UnwrapAs[reflog.Lister](s.private)
	if !ok {
		return nil, &reference.CapabilityUnavailableError{Capability: "reflog.Lister"}
	}
	privNames, err := privLister.HistoryNames(ctx)
	if err != nil {
		return nil, err
	}
	privNames, err = s.filterHistoryNames(ctx, s.private, privNames)
	if err != nil {
		return nil, err
	}
	var filteredPriv []reference.Name
	for _, n := range privNames {
		if s.IsPrivate(n) {
			filteredPriv = append(filteredPriv, n)
		}
	}
	var filteredShared []reference.Name
	for _, n := range sharedNames {
		if !s.IsPrivate(n) {
			filteredShared = append(filteredShared, n)
		}
	}
	return mergeSortedNames(filteredPriv, filteredShared), nil
}

func (s *Store) appendHistory(ctx context.Context, req reflog.AppendRequest) error {
	if ctx == nil {
		panic("reference/partition: nil context.Context in AppendHistory is misuse")
	}
	target := s.shared
	if s.IsPrivate(req.Name) {
		target = s.private
	}
	if s.needsOwnValidation(target) {
		if err := reference.ValidateName(ctx, reference.ValidateOpHistory, req.Name, s.validator); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	app, ok := reference.UnwrapAs[reflog.Appender](target)
	if !ok {
		return &reference.CapabilityUnavailableError{Capability: "reflog.Appender"}
	}
	return app.AppendHistory(ctx, req)
}

func (s *Store) importHistory(ctx context.Context, name reference.Name, oldestFirst []reflog.Entry) error {
	if ctx == nil {
		panic("reference/partition: nil context.Context in ImportHistory is misuse")
	}
	target := s.shared
	if s.IsPrivate(name) {
		target = s.private
	}
	if s.needsOwnValidation(target) {
		if err := reference.ValidateName(ctx, reference.ValidateOpHistory, name, s.validator); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	imp, ok := reference.UnwrapAs[reflog.Importer](target)
	if !ok {
		return &reference.CapabilityUnavailableError{Capability: "reflog.Importer"}
	}
	return imp.ImportHistory(ctx, name, oldestFirst)
}

type rawPartitionReader struct {
	s *Store
}

func (r rawPartitionReader) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	target := reference.RawView(r.s.shared)
	if r.s.IsPrivate(name) {
		target = reference.RawView(r.s.private)
	}
	return target.Lookup(ctx, name)
}

func (r rawPartitionReader) HasHistory(ctx context.Context, name reference.Name) (bool, error) {
	target := reference.RawView(r.s.shared)
	if r.s.IsPrivate(name) {
		target = reference.RawView(r.s.private)
	}
	return r.s.hasHistoryRaw(ctx, target, name)
}

func (s *Store) deleteHistory(ctx context.Context, req reflog.DeleteRequest) (reflog.Result, error) {
	if ctx == nil {
		panic("reference/partition: nil context.Context in DeleteHistory is misuse")
	}
	target := s.shared
	if s.IsPrivate(req.Name) {
		target = s.private
	}
	del, ok := reference.UnwrapAs[reflog.Deleter](target)
	if !ok {
		return reflog.Result{}, &reference.CapabilityUnavailableError{Capability: "reflog.Deleter"}
	}
	if s.needsOwnValidation(target) {
		return reflog.DeleteHistoryValidated(ctx, target.Format(), reference.RawView(target), del, s.validator, req)
	}
	return del.DeleteHistory(ctx, req)
}

func (s *Store) transferHistory(ctx context.Context, req reflog.TransferRequest) (reflog.Result, error) {
	if ctx == nil {
		panic("reference/partition: nil context.Context in TransferHistory is misuse")
	}
	if s.private == nil {
		tr, ok := reference.UnwrapAs[reflog.Transferrer](s.shared)
		if !ok {
			return reflog.Result{}, &reference.CapabilityUnavailableError{Capability: "reflog.Transferrer"}
		}
		if s.needsOwnValidation(s.shared) {
			return reflog.TransferHistoryValidated(ctx, s.Format(), reference.RawView(s.shared), s.reflogProperties(), tr.TransferHistory, s.validator, req)
		}
		return tr.TransferHistory(ctx, req)
	}
	if s.transferHook != nil {
		doTransfer := func(ctx context.Context, r reflog.TransferRequest) (reflog.Result, error) {
			return s.transferHook(ctx, s.private, s.shared, s.IsPrivateRaw, r)
		}
		if s.needsOwnValidation(s.shared) || s.needsOwnValidation(s.private) {
			return reflog.TransferHistoryValidated(ctx, s.Format(), rawPartitionReader{s: s}, s.reflogProperties(), doTransfer, s.validator, req)
		}
		return doTransfer(ctx, req)
	}
	if s.peerCoord != nil {
		props := s.reflogProperties()
		doTransfer := func(ctx context.Context, r reflog.TransferRequest) (reflog.Result, error) {
			return s.peerCoord.OverlayTransfer(ctx, s.private, s.shared, s.IsPrivateRaw, props, r)
		}
		if s.needsOwnValidation(s.shared) || s.needsOwnValidation(s.private) {
			return reflog.TransferHistoryValidated(ctx, s.Format(), rawPartitionReader{s: s}, props, doTransfer, s.validator, req)
		}
		return doTransfer(ctx, req)
	}
	return s.genericTransferHistory(ctx, req)
}

func (s *Store) genericTransferHistory(ctx context.Context, req reflog.TransferRequest) (reflog.Result, error) {
	if !s.bothSupport(hasCap[reflog.Transferrer]) {
		return reflog.Result{}, &reference.CapabilityUnavailableError{Capability: "reflog.Transferrer"}
	}
	if !s.bothSupport(hasCap[reflog.Reader]) {
		return reflog.Result{}, &reference.CapabilityUnavailableError{Capability: "reflog.Reader"}
	}
	if !s.bothSupport(hasCap[reflog.Checker]) {
		return reflog.Result{}, &reference.CapabilityUnavailableError{Capability: "reflog.Checker"}
	}
	if !s.bothSupport(hasCap[reflog.Importer]) {
		return reflog.Result{}, &reference.CapabilityUnavailableError{Capability: "reflog.Importer"}
	}
	if !s.bothSupport(hasCap[reflog.Deleter]) {
		return reflog.Result{}, &reference.CapabilityUnavailableError{Capability: "reflog.Deleter"}
	}
	v := s.validator
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, req.Source, v); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateName(ctx, reference.ValidateOpHistory, req.Destination, v); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateExpectationSyntax(ctx, req.Source, req.OldSource, v); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateExpectationSyntax(ctx, req.Destination, req.OldDestination, v); err != nil {
		return reflog.Result{}, err
	}
	logProps := s.reflogProperties()
	retargetSymref, hasRetarget, rErr := reflog.AdmitRetargetSymref(ctx, req, logProps, v)
	if rErr != nil {
		return reflog.Result{}, rErr
	}
	if err := ctx.Err(); err != nil {
		return reflog.Result{}, err
	}

	snap, err := s.snapshotMerged(ctx)
	if err != nil {
		return reflog.Result{}, err
	}
	srcStr := req.Source.String()
	dstStr := req.Destination.String()

	rawSrcStore := reference.RawView(s.shared)
	if s.IsPrivate(req.Source) {
		rawSrcStore = reference.RawView(s.private)
	}
	rawDstStore := reference.RawView(s.shared)
	if s.IsPrivate(req.Destination) {
		rawDstStore = reference.RawView(s.private)
	}

	srcRef, srcExists := snap[srcStr]
	if srcExists {
		srcRef, err = reference.EffectiveSnapshotEntry(ctx, srcStr, srcRef, v)
		if err != nil {
			return reflog.Result{}, err
		}
	} else {
		srcRef, srcExists, err = reference.InspectEffectiveStoreRef(ctx, rawSrcStore, v, req.Source)
		if err != nil {
			return reflog.Result{}, err
		}
	}
	dstRef, dstExists := snap[dstStr]
	if dstExists {
		dstRef, err = reference.EffectiveSnapshotEntry(ctx, dstStr, dstRef, v)
		if err != nil {
			return reflog.Result{}, err
		}
	} else {
		dstRef, dstExists, err = reference.InspectEffectiveStoreRef(ctx, rawDstStore, v, req.Destination)
		if err != nil {
			return reflog.Result{}, err
		}
	}

	dstHadLog, _ := s.hasHistoryRaw(ctx, rawDstStore, req.Destination)
	if req.Source == req.Destination {
		preRes := reflog.Result{
			Source:       req.Source,
			Destination:  req.Destination,
			OldSourceRef: srcRef.Value,
			HadSourceRef: srcExists && !srcRef.Broken,
			NewSourceRef: srcRef.Value,
			HasSourceRef: srcExists && !srcRef.Broken,
			OldDestRef:   srcRef.Value,
			HadDestRef:   srcExists && !srcRef.Broken,
			NewDestRef:   srcRef.Value,
			HasDestRef:   srcExists && !srcRef.Broken,
			LogExists:    dstHadLog,
		}
		return reflog.Result{}, &reflog.InvalidHistoryOpError{
			Name:   req.Source,
			Reason: "source and destination names are equal",
			Result: &preRes,
		}
	}

	if err := reference.ValidateExpectationDirectID(s.Format(), req.Source, req.OldSource); err != nil {
		return reflog.Result{}, err
	}
	if err := reference.ValidateExpectationDirectID(s.Format(), req.Destination, req.OldDestination); err != nil {
		return reflog.Result{}, err
	}
	checkSymref := !req.Copy && hasRetarget && retargetSymref != req.Destination
	if err := reflog.ValidateTransferSampleEntry(s.Format(), logProps.MaxEntryBytes, s.Format(), logProps.MaxEntryBytes, req, retargetSymref, checkSymref, false, nil); err != nil {
		return reflog.Result{}, err
	}

	srcHasLog, srcEntries, err := s.readHistoryRaw(ctx, rawSrcStore, req.Source)
	if err != nil {
		return reflog.Result{}, err
	}

	var symRef reference.SnapshotEntry
	var symExists, symHasLog bool
	var symEntries []reflog.Entry
	rawSymStore := reference.RawView(s.shared)
	if checkSymref {
		if s.IsPrivate(retargetSymref) {
			rawSymStore = reference.RawView(s.private)
		}
		symEff, ok := snap[retargetSymref.String()]
		if ok {
			symEff, err = reference.EffectiveSnapshotEntry(ctx, retargetSymref.String(), symEff, v)
			if err != nil {
				return reflog.Result{}, err
			}
		} else {
			symEff, ok, err = reference.InspectEffectiveStoreRef(ctx, rawSymStore, v, retargetSymref)
			if err != nil {
				return reflog.Result{}, err
			}
		}
		if ok {
			symRef = symEff
			symExists = true
			if !symEff.Broken && symEff.Value.IsSymbolic() && symEff.Value.Target() == req.Source {
				symHasLog, symEntries, err = s.readHistoryRaw(ctx, rawSymStore, retargetSymref)
				if err != nil {
					return reflog.Result{}, err
				}
			}
		}
	}

	planned, err := reflog.PlanTransfer(ctx, reflog.TransferPlanInput{
		Request:          req,
		SrcFormat:        s.Format(),
		DstFormat:        s.Format(),
		SymFormat:        s.Format(),
		MaxDstEntryBytes: logProps.MaxEntryBytes,
		MaxSymEntryBytes: logProps.MaxEntryBytes,
		DstValidator:     v,
		SrcRef:           srcRef,
		SrcExists:        srcExists,
		DstRef:           dstRef,
		DstExists:        dstExists,
		SrcEntries:       srcEntries,
		SrcHasLog:        srcHasLog,
		DstHadLog:        dstHadLog,
		CheckSymref:      checkSymref,
		RetargetSymref:   retargetSymref,
		SymRef:           symRef,
		SymExists:        symExists,
		SymEntries:       symEntries,
		SymHasLog:        symHasLog,
		CombinedSnapshot: maps.Clone(snap),
		CaseConflicts:    s.properties().CaseConflictsPossible,
	})
	if err != nil {
		return reflog.Result{}, err
	}

	// Apply destination reference and log.
	if _, err := rawDstStore.Update(ctx, reference.Batch{
		Updates: []reference.Update{{
			Name:    req.Destination,
			Old:     reference.ExpectAny(),
			New:     reference.SetValue(srcRef.Value),
			NoDeref: true,
		}},
		LockTimeout:        req.LockTimeout,
		SuppressCommitNote: true,
		SkipObjectCheck:    true,
	}); err != nil {
		return reflog.Result{}, err
	}
	if planned.WriteDstLog {
		oldest := slices.Clone(planned.DstEntries)
		slices.Reverse(oldest)
		imp, ok := reference.UnwrapAs[reflog.Importer](rawDstStore)
		if !ok {
			return reflog.Result{}, &reference.CapabilityUnavailableError{Capability: "reflog.Importer"}
		}
		if err := imp.ImportHistory(ctx, req.Destination, oldest); err != nil {
			return reflog.Result{}, err
		}
	} else if dstHadLog {
		del, ok := reference.UnwrapAs[reflog.Deleter](rawDstStore)
		if !ok {
			return reflog.Result{}, &reference.CapabilityUnavailableError{Capability: "reflog.Deleter"}
		}
		if _, err := del.DeleteHistory(ctx, reflog.DeleteRequest{Name: req.Destination, RemoveAll: true, LockTimeout: req.LockTimeout}); err != nil {
			return reflog.Result{}, err
		}
	}

	if !req.Copy {
		if del, ok := reference.UnwrapAs[reflog.Deleter](rawSrcStore); ok && srcHasLog {
			if _, err := del.DeleteHistory(ctx, reflog.DeleteRequest{Name: req.Source, RemoveAll: true, DeleteRef: true, LockTimeout: req.LockTimeout}); err != nil {
				return reflog.Result{}, err
			}
		} else {
			if _, err := rawSrcStore.Update(ctx, reference.Batch{
				Updates: []reference.Update{{
					Name:    req.Source,
					Old:     reference.ExpectAny(),
					New:     reference.Delete(),
					NoDeref: true,
				}},
				LockTimeout:        req.LockTimeout,
				SuppressCommitNote: true,
				SkipObjectCheck:    true,
			}); err != nil {
				return reflog.Result{}, err
			}
		}
	}

	if planned.NeedSymrefRetarget {
		if _, err := rawSymStore.Update(ctx, reference.Batch{
			Updates: []reference.Update{{
				Name:    retargetSymref,
				Old:     reference.ExpectAny(),
				New:     reference.SetSymbolic(req.Destination),
				NoDeref: true,
			}},
			LockTimeout:        req.LockTimeout,
			SuppressCommitNote: true,
			SkipObjectCheck:    true,
		}); err != nil {
			return reflog.Result{}, err
		}
		if planned.WriteSymrefLog {
			oldestSym := slices.Clone(planned.SymrefEntries)
			slices.Reverse(oldestSym)
			imp, ok := reference.UnwrapAs[reflog.Importer](rawSymStore)
			if !ok {
				return reflog.Result{}, &reference.CapabilityUnavailableError{Capability: "reflog.Importer"}
			}
			if err := imp.ImportHistory(ctx, retargetSymref, oldestSym); err != nil {
				return reflog.Result{}, err
			}
		}
	}

	return planned.Result, nil
}

func (s *Store) hasHistoryRaw(ctx context.Context, st reference.Store, name reference.Name) (bool, error) {
	c, ok := reference.UnwrapAs[reflog.Checker](st)
	if !ok {
		return false, nil
	}
	return c.HasHistory(ctx, name)
}

func (s *Store) readHistoryRaw(ctx context.Context, st reference.Store, name reference.Name) (bool, []reflog.Entry, error) {
	has, err := s.hasHistoryRaw(ctx, st, name)
	if err != nil || !has {
		return false, nil, err
	}
	r, ok := reference.UnwrapAs[reflog.Reader](st)
	if !ok {
		return true, nil, nil
	}
	entries, err := r.History(ctx, name)
	return true, entries, err
}

func (s *Store) refsForObject(ctx context.Context, id object.ID) ([]reference.Name, error) {
	if ctx == nil {
		panic("reference/partition: nil context.Context in RefsForObject is misuse")
	}
	if err := object.AdmitLookup(ctx, s.Format(), id); err != nil {
		return nil, err
	}
	sharedIdx, ok := reference.UnwrapAs[reference.ObjectIndexReader](s.shared)
	if !ok {
		return nil, &reference.CapabilityUnavailableError{Capability: "reference.ObjectIndexReader"}
	}
	var sharedNames []reference.Name
	var err error
	if s.needsOwnValidation(s.shared) {
		sharedNames, err = reference.RefsForObjectValidated(ctx, s.Format(), sharedIdx, s.validator, id)
	} else {
		sharedNames, err = sharedIdx.RefsForObject(ctx, id)
	}
	if err != nil {
		return nil, err
	}
	if s.private == nil {
		return sharedNames, nil
	}
	privIdx, ok := reference.UnwrapAs[reference.ObjectIndexReader](s.private)
	if !ok {
		return nil, &reference.CapabilityUnavailableError{Capability: "reference.ObjectIndexReader"}
	}
	var privNames []reference.Name
	if s.needsOwnValidation(s.private) {
		privNames, err = reference.RefsForObjectValidated(ctx, s.Format(), privIdx, s.validator, id)
	} else {
		privNames, err = privIdx.RefsForObject(ctx, id)
	}
	if err != nil {
		return nil, err
	}
	var filteredPriv []reference.Name
	for _, n := range privNames {
		if s.IsPrivate(n) {
			filteredPriv = append(filteredPriv, n)
		}
	}
	var filteredShared []reference.Name
	for _, n := range sharedNames {
		if !s.IsPrivate(n) {
			filteredShared = append(filteredShared, n)
		}
	}
	return mergeSortedNames(filteredPriv, filteredShared), nil
}

func (s *Store) extraRoots(ctx context.Context) ([]object.ID, error) {
	if ctx == nil {
		panic("reference/partition: nil context.Context in ExtraRoots is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	seen := make(map[object.ID]struct{})
	var out []object.ID
	addFrom := func(st reference.Store) error {
		if st == nil {
			return nil
		}
		er, ok := reference.UnwrapAs[reference.ExtraRootSource](st)
		if !ok {
			return nil
		}
		ids, err := er.ExtraRoots(ctx)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if id.IsSet() && !id.IsNull() {
				if _, dup := seen[id]; !dup {
					seen[id] = struct{}{}
					out = append(out, id)
				}
			}
		}
		return nil
	}
	if err := addFrom(s.private); err != nil {
		return nil, err
	}
	if err := addFrom(s.shared); err != nil {
		return nil, err
	}
	return out, nil
}

func mergeSortedNames(a, b []reference.Name) []reference.Name {
	if len(a) == 0 {
		return b
	}
	if len(b) == 0 {
		return a
	}
	out := make([]reference.Name, 0, len(a)+len(b))
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		cmp := reference.Compare(a[i], b[j])
		if cmp < 0 {
			out = append(out, a[i])
			i++
		} else if cmp > 0 {
			out = append(out, b[j])
			j++
		} else {
			out = append(out, a[i])
			i++
			j++
		}
	}
	out = append(out, a[i:]...)
	out = append(out, b[j:]...)
	return out
}

type storePropsCap struct{ s *Store }

func (c *storePropsCap) Properties() reference.StoreProperties {
	return c.s.properties()
}

type peeledScannerCap struct{ s *Store }

func (c *peeledScannerCap) EachPeeled(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return c.s.eachPeeled(ctx, prefix, fn)
}

type objectIndexCap struct{ s *Store }

func (c *objectIndexCap) RefsForObject(ctx context.Context, id object.ID) ([]reference.Name, error) {
	return c.s.refsForObject(ctx, id)
}

type extraRootCap struct{ s *Store }

func (c *extraRootCap) ExtraRoots(ctx context.Context) ([]object.ID, error) {
	return c.s.extraRoots(ctx)
}

type reflogPropsCap struct{ s *Store }

func (c *reflogPropsCap) ReflogProperties() reflog.Properties {
	return c.s.reflogProperties()
}

type fullReflogCap struct{ s *Store }

func (c *fullReflogCap) Format() object.Format { return c.s.Format() }
func (c *fullReflogCap) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	return c.s.Lookup(ctx, name)
}
func (c *fullReflogCap) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return c.s.Each(ctx, prefix, fn)
}
func (c *fullReflogCap) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	return c.s.Update(ctx, batch)
}
func (c *fullReflogCap) UpdateWithLog(ctx context.Context, batch reflog.Batch) (reflog.BatchResult, error) {
	return c.s.updateWithLog(ctx, batch)
}
func (c *fullReflogCap) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	return c.s.history(ctx, name)
}
func (c *fullReflogCap) HasHistory(ctx context.Context, name reference.Name) (bool, error) {
	return c.s.hasHistory(ctx, name)
}
func (c *fullReflogCap) HistoryNames(ctx context.Context) ([]reference.Name, error) {
	return c.s.historyNames(ctx)
}
func (c *fullReflogCap) AppendHistory(ctx context.Context, req reflog.AppendRequest) error {
	return c.s.appendHistory(ctx, req)
}
func (c *fullReflogCap) ImportHistory(ctx context.Context, name reference.Name, oldestFirst []reflog.Entry) error {
	return c.s.importHistory(ctx, name, oldestFirst)
}
func (c *fullReflogCap) DeleteHistory(ctx context.Context, req reflog.DeleteRequest) (reflog.Result, error) {
	return c.s.deleteHistory(ctx, req)
}
func (c *fullReflogCap) TransferHistory(ctx context.Context, req reflog.TransferRequest) (reflog.Result, error) {
	return c.s.transferHistory(ctx, req)
}

type historyReaderCap struct{ s *Store }

func (c *historyReaderCap) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	return c.s.history(ctx, name)
}
func (c *historyReaderCap) HasHistory(ctx context.Context, name reference.Name) (bool, error) {
	return c.s.hasHistory(ctx, name)
}
func (c *historyReaderCap) HistoryNames(ctx context.Context) ([]reference.Name, error) {
	return c.s.historyNames(ctx)
}

type readerCap struct{ s *Store }

func (c *readerCap) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	return c.s.history(ctx, name)
}

type checkerCap struct{ s *Store }

func (c *checkerCap) HasHistory(ctx context.Context, name reference.Name) (bool, error) {
	return c.s.hasHistory(ctx, name)
}

type listerCap struct{ s *Store }

func (c *listerCap) HistoryNames(ctx context.Context) ([]reference.Name, error) {
	return c.s.historyNames(ctx)
}

type batchUpdaterCap struct{ s *Store }

func (c *batchUpdaterCap) UpdateWithLog(ctx context.Context, batch reflog.Batch) (reflog.BatchResult, error) {
	return c.s.updateWithLog(ctx, batch)
}

type appenderCap struct{ s *Store }

func (c *appenderCap) AppendHistory(ctx context.Context, req reflog.AppendRequest) error {
	return c.s.appendHistory(ctx, req)
}

type importerCap struct{ s *Store }

func (c *importerCap) ImportHistory(ctx context.Context, name reference.Name, oldestFirst []reflog.Entry) error {
	return c.s.importHistory(ctx, name, oldestFirst)
}

type deleterCap struct{ s *Store }

func (c *deleterCap) DeleteHistory(ctx context.Context, req reflog.DeleteRequest) (reflog.Result, error) {
	return c.s.deleteHistory(ctx, req)
}

type transferrerCap struct{ s *Store }

func (c *transferrerCap) TransferHistory(ctx context.Context, req reflog.TransferRequest) (reflog.Result, error) {
	return c.s.transferHistory(ctx, req)
}
