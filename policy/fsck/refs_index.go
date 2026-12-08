package fsck

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/check"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/policy/refpolicy"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/partition"
	"github.com/greatliontech/git-go/reference/reflog"
)

const maxSymrefResolveHops = 16

type refViewTarget struct {
	view     string
	isMain   bool
	headName reference.Name
	store    reference.Source
}

type indexTarget struct {
	view   string
	isMain bool
	store  index.Reader
}

type privateOnlyRefStore struct {
	reference.Source
	spec partition.PhysicalViewSpec
}

func (p privateOnlyRefStore) PhysicalViewSpec() partition.PhysicalViewSpec {
	s := p.spec
	s.Shared = nil
	return s
}

func (p privateOnlyRefStore) UnwrapDecorator() any {
	return p.Source
}

func sameComparableInterface(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	va := reflect.ValueOf(a)
	vb := reflect.ValueOf(b)
	return va.IsValid() && vb.IsValid() && va.Comparable() && vb.Comparable() && a == b
}

func sameRefStoreView(a, b reference.Source) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	ra := reference.RawSource(a)
	rb := reference.RawSource(b)
	if sameComparableInterface(ra, rb) {
		return true
	}
	if irA, okA := reference.UnwrapAs[reference.StoreIdentityReporter](ra); okA {
		if irB, okB := reference.UnwrapAs[reference.StoreIdentityReporter](rb); okB {
			idA := irA.StoreIdentity()
			idB := irB.StoreIdentity()
			if idA.IsSet() && idB.IsSet() {
				return idA == idB
			}
		}
	}
	regsA := reference.CollectStoreRegions(ra)
	regsB := reference.CollectStoreRegions(rb)
	return len(regsA) > 0 && slices.Equal(regsA, regsB)
}

func extractPartitionStores(s reference.Source) (priv, shared reference.Source, ok bool) {
	if s == nil {
		return nil, nil, false
	}
	if pvp, hasPVP := reference.UnwrapAs[partition.PhysicalViewProvider](s); hasPVP {
		spec := pvp.PhysicalViewSpec()
		if spec.Private != nil && spec.Shared != nil {
			return spec.Private, spec.Shared, true
		}
	}
	if pp, hasPP := reference.UnwrapAs[partition.Provider](s); hasPP {
		pr, sh := pp.Partitions()
		if pr != nil && sh != nil {
			return pr, sh, true
		}
	}
	return nil, nil, false
}

func sameIndexStore(a, b index.Reader) bool {
	return sameComparableInterface(a, b)
}

func qualifyWorktreeRefName(view string, isMain bool, rawName string) string {
	if rawName == "" {
		return ""
	}
	if isMain || view == "" || view == "main" {
		return rawName
	}
	if strings.HasPrefix(rawName, "worktrees/") {
		return rawName
	}
	return "worktrees/" + view + "/" + rawName
}

func (st *checkState) collectRefViews() []refViewTarget {
	var views []refViewTarget
	mainHead := reference.MustNewName("HEAD")
	var mainStore reference.Source
	var extraWorktreeStore reference.Source

	for _, wt := range st.parts.Worktrees {
		if wt.IsMain {
			if !wt.HeadRef.IsZero() {
				mainHead = wt.HeadRef
			}
			if mainStore == nil && wt.References != nil {
				mainStore = wt.References
			}
		}
	}
	if mainStore == nil && st.parts.References != nil {
		if _, shared, isPart := extractPartitionStores(st.parts.References); isPart {
			mainStore = shared
			extraWorktreeStore = st.parts.References
		} else {
			mainStore = st.parts.References
		}
	}
	if mainStore != nil {
		views = append(views, refViewTarget{
			view:     "main",
			isMain:   true,
			headName: mainHead,
			store:    mainStore,
		})
	}

	addLinkedView := func(id string, head reference.Name, store reference.Source) {
		if store == nil {
			return
		}
		for _, prev := range views {
			if sameRefStoreView(prev.store, store) {
				return
			}
		}
		if head.IsZero() {
			head = reference.MustNewName("HEAD")
		}
		views = append(views, refViewTarget{
			view:     id,
			isMain:   false,
			headName: head,
			store:    store,
		})
	}

	for i, wt := range st.parts.Worktrees {
		if wt.IsMain || wt.References == nil {
			continue
		}
		id := wt.ID
		if id == "" {
			id = fmt.Sprintf("worktree-%d", i)
		}
		addLinkedView(id, wt.HeadRef, wt.References)
	}
	if extraWorktreeStore != nil {
		addLinkedView("worktree", reference.MustNewName("HEAD"), extraWorktreeStore)
	}
	return views
}

func (st *checkState) collectIndexTargets() []indexTarget {
	var out []indexTarget
	addTarget := func(view string, isMain bool, s index.Reader) {
		if s == nil {
			return
		}
		for _, prev := range out {
			if sameIndexStore(prev.store, s) {
				return
			}
		}
		out = append(out, indexTarget{view: view, isMain: isMain, store: s})
	}

	for i, wt := range st.parts.Worktrees {
		if wt.Index == nil {
			continue
		}
		view := wt.ID
		if wt.IsMain || view == "" {
			if wt.IsMain {
				view = "main"
			} else {
				view = fmt.Sprintf("worktree-%d", i)
			}
		}
		addTarget(view, wt.IsMain, wt.Index)
	}
	if st.parts.Index != nil {
		addTarget("main", len(out) == 0, st.parts.Index)
	}
	return out
}

func isPackedRefsCorruptError(err error) bool {
	var ce *reference.CorruptError
	if !errors.As(err, &ce) || ce == nil {
		return false
	}
	loc := ce.Location
	return loc == "packed-refs" ||
		strings.HasSuffix(loc, "/packed-refs") ||
		strings.HasSuffix(loc, `\packed-refs`)
}

func (st *checkState) useIndexRoots() bool {
	if st.opts.CacheRoots {
		return true
	}
	return len(st.pol.roots) == 0 && st.opts.IndexRoots
}

func (st *checkState) useRefRoots() bool {
	return len(st.pol.roots) == 0 && st.opts.ReferenceRoots
}

func (st *checkState) useHistoryRoots() bool {
	return len(st.pol.roots) == 0 && st.opts.HistoryRoots
}

func (st *checkState) checkReferencesAndRoots(ctx context.Context) error {
	views := st.collectRefViews()
	var mainStore reference.Source
	if len(views) > 0 && views[0].isMain {
		mainStore = views[0].store
	}

	needVerify := st.opts.CheckReferences
	needRoots := st.opts.CheckConnectivity && st.useRefRoots()
	if !needVerify && !needRoots {
		return nil
	}

	for _, vt := range views {
		if err := checkContext(ctx); err != nil {
			return err
		}
		viewRefDamageRecorded := false
		if needVerify {
			verifyTarget := vt.store
			if !vt.isMain && mainStore != nil {
				if pvp, ok := reference.UnwrapAs[partition.PhysicalViewProvider](vt.store); ok {
					spec := pvp.PhysicalViewSpec()
					if spec.Private != nil && spec.Shared != nil && sameRefStoreView(spec.Shared, mainStore) {
						verifyTarget = privateOnlyRefStore{Source: spec.Private, spec: spec}
					}
				} else if pp, ok := reference.UnwrapAs[partition.Provider](vt.store); ok {
					priv, shared := pp.Partitions()
					if priv != nil && shared != nil && sameRefStoreView(shared, mainStore) {
						verifyTarget = priv
					}
				}
			}
			vRep, vErr := VerifyRefsResolved(ctx, verifyTarget, st.pol.refPolicy, DefaultRefVerifyOptions())
			for _, rf := range vRep.Findings {
				viewRefDamageRecorded = true
				st.appendRefVerifyFinding(vt.view, vt.isMain, rf)
			}
			if vErr != nil {
				if errors.Is(vErr, reference.ErrCorrupt) {
					st.refPhaseBlocked = true
					if needRoots {
						st.rootsDamaged = true
					}
					if len(vRep.Findings) == 0 {
						viewRefDamageRecorded = true
						st.report.Findings = append(st.report.Findings, Finding{
							Category:          CategoryInvalidRefTarget,
							DefaultSeverity:   check.SeverityError,
							EffectiveSeverity: check.SeverityError,
							Subject:           SubjectReference,
							View:              vt.view,
							Detail:            vErr.Error(),
						})
					}
				} else {
					return vErr
				}
			}
		}

		// Inspect reference targets and symbolic resolutions in this view.
		scanStore := reference.RawSource(vt.store)
		var includeRaw func(string) bool
		sharesMain := false
		if !vt.isMain && mainStore != nil {
			if pvp, ok := reference.UnwrapAs[partition.PhysicalViewProvider](vt.store); ok {
				spec := pvp.PhysicalViewSpec()
				if spec.Private != nil && spec.Shared != nil && sameRefStoreView(spec.Shared, mainStore) {
					scanStore = reference.RawSource(spec.Private)
					includeRaw = spec.IsPrivateRaw
					sharesMain = true
				}
			} else if pp, ok := reference.UnwrapAs[partition.Provider](vt.store); ok {
				priv, shared := pp.Partitions()
				if priv != nil && shared != nil && sameRefStoreView(shared, mainStore) {
					scanStore = reference.RawSource(priv)
					sharesMain = true
				}
			}
		}

		seenHeadInScan := false
		viewScanDamaged := false
		err := scanStore.Each(ctx, "", func(r reference.Ref) error {
			if cErr := checkContext(ctx); cErr != nil {
				return cErr
			}
			if includeRaw != nil && !includeRaw(r.Name) {
				return nil
			}
			if r.Name == vt.headName.String() {
				seenHeadInScan = true
			}
			if r.Broken {
				if needRoots {
					st.rootsDamaged = true
				}
				return nil
			}
			qName := qualifyWorktreeRefName(vt.view, vt.isMain, r.Name)
			_, innerName, _ := refpolicy.StripWorktreeQualification(qName)
			isBranchOrHead := strings.HasPrefix(innerName, "refs/heads/") || innerName == vt.headName.String()
			if r.Value.IsDirect() {
				oid := r.Value.TargetID()
				if !oid.IsSet() || oid.IsNull() {
					return nil
				}
				return st.inspectResolvedRefTarget(ctx, vt.view, qName, oid, isBranchOrHead, needVerify, needRoots)
			}
			if r.Value.IsSymbolic() {
				return st.inspectSymbolicRef(ctx, vt, sharesMain, includeRaw, false, qName, r.Value.Target(), isBranchOrHead, needVerify, needRoots)
			}
			return nil
		})
		if err != nil {
			if errors.Is(err, reference.ErrCorrupt) {
				viewScanDamaged = true
				st.refPhaseBlocked = true
				if vt.isMain {
					st.mainRefScanDamaged = true
				}
				if needRoots {
					st.rootsDamaged = true
				}
				if needVerify && !viewRefDamageRecorded {
					st.report.Findings = append(st.report.Findings, Finding{
						Category:          CategoryInvalidRefTarget,
						DefaultSeverity:   check.SeverityError,
						EffectiveSeverity: check.SeverityError,
						Subject:           SubjectReference,
						View:              vt.view,
						Detail:            err.Error(),
					})
				}
			} else {
				return err
			}
		}

		if !seenHeadInScan && !vt.headName.IsZero() {
			rawHeadView := reference.RawSource(vt.store)
			val, lErr := rawHeadView.Lookup(ctx, vt.headName)
			if lErr != nil {
				if errors.Is(lErr, reference.ErrNotExist) {
					continue
				}
				if errors.Is(lErr, reference.ErrCorrupt) || errors.Is(lErr, reference.ErrInvalidName) {
					st.refPhaseBlocked = true
					if needRoots {
						st.rootsDamaged = true
					}
					continue
				}
				return lErr
			}
			qHead := qualifyWorktreeRefName(vt.view, vt.isMain, vt.headName.String())
			if val.IsDirect() {
				oid := val.TargetID()
				if oid.IsSet() && !oid.IsNull() {
					if err := st.inspectResolvedRefTarget(ctx, vt.view, qHead, oid, true, needVerify, needRoots); err != nil {
						return err
					}
				}
			} else if val.IsSymbolic() {
				if err := st.inspectSymbolicRef(ctx, vt, sharesMain, includeRaw, viewScanDamaged, qHead, val.Target(), true, needVerify, needRoots); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (st *checkState) appendRefVerifyFinding(view string, isMain bool, rf RefFinding) {
	refName := qualifyWorktreeRefName(view, isMain, rf.RefName)
	if rf.Check == CheckUnresolvableRefSymlink || rf.DefaultSeverity == "" {
		st.report.Findings = append(st.report.Findings, Finding{
			Category:          CategoryInvalidRefTarget,
			DefaultSeverity:   check.SeverityError,
			EffectiveSeverity: check.SeverityError,
			Subject:           SubjectReference,
			RefName:           refName,
			View:              view,
			FilePath:          rf.Path,
			Line:              rf.Line,
			SubCheck:          string(rf.Check),
			Detail:            rf.Detail,
		})
		return
	}
	st.report.Findings = append(st.report.Findings, Finding{
		Category:          CategoryNativeCheck,
		Check:             rf.Check,
		DefaultSeverity:   rf.DefaultSeverity,
		EffectiveSeverity: rf.EffectiveSeverity,
		Subject:           SubjectReference,
		RefName:           refName,
		View:              view,
		FilePath:          rf.Path,
		Line:              rf.Line,
		Detail:            rf.Detail,
	})
}

func (st *checkState) inspectSymbolicRef(
	ctx context.Context,
	vt refViewTarget,
	sharesMain bool,
	includeRaw func(string) bool,
	viewScanDamaged bool,
	qName string,
	initialTarget reference.Name,
	requireCommit bool,
	needVerify bool,
	needRoots bool,
) error {
	rawStore := reference.RawSource(vt.store)
	cur := initialTarget
	for range maxSymrefResolveHops {
		if err := checkContext(ctx); err != nil {
			return err
		}
		val, err := rawStore.Lookup(ctx, cur)
		if err != nil {
			if errors.Is(err, reference.ErrNotExist) {
				st.recordUnborn(UnbornReference{
					RefName: qName,
					Target:  cur.String(),
					View:    vt.view,
				})
				return nil
			}
			if errors.Is(err, reference.ErrCorrupt) || errors.Is(err, reference.ErrInvalidName) {
				st.refPhaseBlocked = true
				if needRoots {
					st.rootsDamaged = true
				}
				return nil
			}
			return err
		}
		if val.IsDirect() {
			oid := val.TargetID()
			if !oid.IsSet() || oid.IsNull() {
				return nil
			}
			// If the resolved direct leaf was itself scanned in main or this view's
			// private scan, avoid duplicating the missing-object diagnostic already
			// emitted for the leaf itself, while enforcing requireCommit when the leaf
			// is not already a branch and seeding reachability provenance for qName.
			leafRaw := cur.String()
			leafScanned := false
			if strings.HasPrefix(leafRaw, "refs/") {
				if vt.isMain {
					leafScanned = !st.mainRefScanDamaged && !viewScanDamaged
				} else if sharesMain {
					if includeRaw != nil && !includeRaw(leafRaw) {
						leafScanned = !st.mainRefScanDamaged
					} else {
						leafScanned = !viewScanDamaged
					}
				} else {
					leafScanned = !viewScanDamaged
				}
			}
			leafIsBranch := leafScanned && strings.HasPrefix(leafRaw, "refs/heads/")

			if !leafScanned {
				return st.inspectResolvedRefTarget(ctx, vt.view, qName, oid, requireCommit, needVerify, needRoots)
			}

			present, kind, indeterminate, pErr := st.lookupObjectKind(ctx, oid)
			if pErr != nil {
				return pErr
			}
			if indeterminate {
				st.refPhaseBlocked = true
				if needRoots {
					st.rootsDamaged = true
				}
				return nil
			}
			if !present {
				promised, prErr := st.isPromisedObject(ctx, oid)
				if prErr != nil {
					return prErr
				}
				if promised {
					st.defaultRefsCount++
					st.recordPromised(PromisedObservation{
						ObjectID: oid,
						RefName:  qName,
						View:     vt.view,
					})
				}
				return nil
			}
			st.defaultRefsCount++
			if needVerify && requireCommit && !leafIsBranch && kind != object.KindCommit {
				st.report.Findings = append(st.report.Findings, Finding{
					Category:          CategoryInvalidRefTarget,
					DefaultSeverity:   check.SeverityError,
					EffectiveSeverity: check.SeverityError,
					Subject:           SubjectReference,
					RefName:           qName,
					View:              vt.view,
					ObjectID:          oid,
					ExpectedKind:      object.KindCommit,
					ActualKind:        kind,
					Detail:            "branch or HEAD reference does not point to a commit",
				})
			}
			if needRoots {
				st.addRootSeed(oid, qName)
			}
			return nil
		}
		if val.IsSymbolic() {
			cur = val.Target()
			continue
		}
		return nil
	}
	if needVerify {
		st.report.Findings = append(st.report.Findings, Finding{
			Category:          CategoryInvalidRefTarget,
			DefaultSeverity:   check.SeverityError,
			EffectiveSeverity: check.SeverityError,
			Subject:           SubjectReference,
			RefName:           qName,
			View:              vt.view,
			Detail:            "symbolic reference cycle or hop limit exceeded",
		})
	}
	return nil
}

func (st *checkState) inspectResolvedRefTarget(
	ctx context.Context,
	view string,
	qName string,
	oid object.ID,
	requireCommit bool,
	needVerify bool,
	needRoots bool,
) error {
	present, kind, indeterminate, err := st.lookupObjectKind(ctx, oid)
	if err != nil {
		return err
	}
	if indeterminate {
		st.refPhaseBlocked = true
		if needRoots {
			st.rootsDamaged = true
		}
		return nil
	}
	if !present {
		promised, pErr := st.isPromisedObject(ctx, oid)
		if pErr != nil {
			return pErr
		}
		if promised {
			st.defaultRefsCount++
			st.recordPromised(PromisedObservation{
				ObjectID: oid,
				RefName:  qName,
				View:     view,
			})
			return nil
		}
		if needVerify {
			st.report.Findings = append(st.report.Findings, Finding{
				Category:          CategoryMissing,
				DefaultSeverity:   check.SeverityError,
				EffectiveSeverity: check.SeverityError,
				Subject:           SubjectReference,
				RefName:           qName,
				View:              view,
				ObjectID:          oid,
				Detail:            "reference points to missing object",
			})
		}
		return nil
	}

	st.defaultRefsCount++
	if needVerify && requireCommit && kind != object.KindCommit {
		st.report.Findings = append(st.report.Findings, Finding{
			Category:          CategoryInvalidRefTarget,
			DefaultSeverity:   check.SeverityError,
			EffectiveSeverity: check.SeverityError,
			Subject:           SubjectReference,
			RefName:           qName,
			View:              view,
			ObjectID:          oid,
			ExpectedKind:      object.KindCommit,
			ActualKind:        kind,
			Detail:            "branch or HEAD reference does not point to a commit",
		})
	}
	if needRoots {
		st.addRootSeed(oid, qName)
	}
	return nil
}

func (st *checkState) checkHistoryAndRoots(ctx context.Context) error {
	needVerify := st.opts.CheckHistory
	needRoots := st.opts.CheckConnectivity && st.useHistoryRoots()
	if !needVerify && !needRoots {
		return nil
	}

	views := st.collectRefViews()
	var mainStore reference.Source
	if len(views) > 0 && views[0].isMain {
		mainStore = views[0].store
	}

	for _, vt := range views {
		if err := checkContext(ctx); err != nil {
			return err
		}
		targetStore := reference.RawSource(vt.store)
		var isPrivate func(string) bool
		if !vt.isMain && mainStore != nil {
			if pvp, ok := reference.UnwrapAs[partition.PhysicalViewProvider](vt.store); ok {
				spec := pvp.PhysicalViewSpec()
				if spec.Private != nil && spec.Shared != nil && sameRefStoreView(spec.Shared, mainStore) {
					targetStore = reference.RawSource(spec.Private)
					isPrivate = spec.IsPrivateRaw
				}
			} else if pp, ok := reference.UnwrapAs[partition.Provider](vt.store); ok {
				priv, shared := pp.Partitions()
				if priv != nil && shared != nil && sameRefStoreView(shared, mainStore) {
					targetStore = reference.RawSource(priv)
				}
			}
		}

		lister, hasLister := reference.UnwrapAs[reflog.Lister](targetStore)
		reader, hasReader := reference.UnwrapAs[reflog.Reader](targetStore)
		if !hasLister || !hasReader {
			continue
		}

		names, err := lister.HistoryNames(ctx)
		if err != nil {
			if errors.Is(err, reference.ErrCorrupt) {
				st.historyPhaseBlocked = true
				if needRoots {
					st.rootsDamaged = true
				}
				if needVerify {
					st.report.Findings = append(st.report.Findings, Finding{
						Category:          CategoryCorruptHistory,
						DefaultSeverity:   check.SeverityError,
						EffectiveSeverity: check.SeverityError,
						Subject:           SubjectHistory,
						View:              vt.view,
						Detail:            err.Error(),
					})
				}
				continue
			}
			return err
		}

		for _, name := range names {
			if err := checkContext(ctx); err != nil {
				return err
			}
			if isPrivate != nil && !isPrivate(name.String()) {
				continue
			}
			qLogName := qualifyWorktreeRefName(vt.view, vt.isMain, name.String())
			entries, hErr := reader.History(ctx, name)
			if hErr != nil {
				if errors.Is(hErr, reference.ErrCorrupt) {
					if needRoots {
						st.rootsDamaged = true
					}
					if isPackedRefsCorruptError(hErr) {
						st.historyPhaseBlocked = true
						continue
					}
					if needVerify {
						st.report.Findings = append(st.report.Findings, Finding{
							Category:          CategoryCorruptHistory,
							DefaultSeverity:   check.SeverityError,
							EffectiveSeverity: check.SeverityError,
							Subject:           SubjectHistory,
							RefName:           qLogName,
							View:              vt.view,
							Detail:            hErr.Error(),
						})
					}
					continue
				}
				return hErr
			}

			for idx, ent := range entries {
				if err := st.inspectHistoryOID(ctx, vt.view, qLogName, ent.OldID, 0, false, idx, needVerify, needRoots); err != nil {
					return err
				}
				ts := ent.Committer.When.Seconds
				hasTS := ts != 0
				if err := st.inspectHistoryOID(ctx, vt.view, qLogName, ent.NewID, ts, hasTS, idx, needVerify, needRoots); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (st *checkState) inspectHistoryOID(
	ctx context.Context,
	view string,
	qLogName string,
	oid object.ID,
	timestamp int64,
	hasTimestamp bool,
	recordIdx int,
	needVerify bool,
	needRoots bool,
) error {
	// Retain all-zero/unset history IDs as creation/deletion sentinels.
	if !oid.IsSet() || oid.IsNull() {
		return nil
	}
	present, _, indeterminate, err := st.lookupObjectKind(ctx, oid)
	if err != nil {
		return err
	}
	if indeterminate {
		st.historyPhaseBlocked = true
		if needRoots {
			st.rootsDamaged = true
		}
		return nil
	}
	if !present {
		promised, pErr := st.isPromisedObject(ctx, oid)
		if pErr != nil {
			return pErr
		}
		if promised {
			st.recordPromised(PromisedObservation{
				ObjectID: oid,
				RefName:  qLogName,
				View:     view,
			})
			return nil
		}
		if needVerify {
			st.report.Findings = append(st.report.Findings, Finding{
				Category:          CategoryInvalidHistoryRef,
				DefaultSeverity:   check.SeverityError,
				EffectiveSeverity: check.SeverityError,
				Subject:           SubjectHistory,
				RefName:           qLogName,
				View:              view,
				ObjectID:          oid,
				Record:            recordIdx,
				Detail:            "missing object referenced by reflog entry",
			})
		}
		return nil
	}
	if needRoots {
		prov := ""
		if hasTimestamp {
			prov = fmt.Sprintf("%s@{%d}", qLogName, timestamp)
		} else {
			prov = fmt.Sprintf("%s@{log}", qLogName)
		}
		st.addRootSeed(oid, prov)
	}
	return nil
}

func (st *checkState) checkIndexesAndRoots(ctx context.Context) error {
	needVerify := st.opts.CheckIndexes
	needRoots := st.opts.CheckConnectivity && st.useIndexRoots()
	if !needVerify && !needRoots {
		return nil
	}

	targets := st.collectIndexTargets()
	for _, it := range targets {
		if err := checkContext(ctx); err != nil {
			return err
		}
		idxFilePath := ""
		if pp, ok := index.UnwrapAs[index.PathProvider](it.store); ok {
			idxFilePath = pp.IndexPath()
		}
		rawSnap, err := it.store.ReadIndex(ctx)
		if err != nil {
			if errors.Is(err, index.ErrCorrupt) ||
				errors.Is(err, index.ErrInvalidEntry) ||
				errors.Is(err, index.ErrUnknownExtension) {
				if needRoots {
					st.rootsDamaged = true
				}
				if needVerify {
					var ce *index.CorruptError
					var off uint64
					var hasOff bool
					var entryPath string
					if errors.As(err, &ce) && ce != nil {
						entryPath = ce.Path
						if ce.File != "" {
							idxFilePath = ce.File
						}
						if ce.Offset >= 0 {
							off = uint64(ce.Offset)
							hasOff = true
						}
					}
					st.report.Findings = append(st.report.Findings, Finding{
						Category:          CategoryIndexDamage,
						DefaultSeverity:   check.SeverityError,
						EffectiveSeverity: check.SeverityError,
						Subject:           SubjectIndex,
						View:              it.view,
						IndexPath:         entryPath,
						FilePath:          idxFilePath,
						Offset:            off,
						HasOffset:         hasOff,
						Detail:            err.Error(),
					})
				}
				continue
			}
			return err
		}
		if !rawSnap.Present || rawSnap.Index == nil {
			continue
		}
		snap := rawSnap.Index

		prefix := ""
		if !it.isMain && idxFilePath != "" {
			prefix = idxFilePath
		} else if !it.isMain {
			prefix = it.view
		}

		for _, e := range snap.Entries() {
			if err := checkContext(ctx); err != nil {
				return err
			}
			if needVerify {
				if pErr := ValidateIndexEntryPolicy(e.Path, e.Mode, e.Stage); pErr != nil {
					st.report.Findings = append(st.report.Findings, Finding{
						Category:          CategoryIndexDamage,
						DefaultSeverity:   check.SeverityError,
						EffectiveSeverity: check.SeverityError,
						Subject:           SubjectIndex,
						View:              it.view,
						IndexPath:         e.Path,
						FilePath:          idxFilePath,
						Detail:            pErr.Error(),
					})
				}
			}
			// Gitlink entries reference commits in submodule repositories.
			if e.Mode == object.ModeGitlink {
				continue
			}
			// Intent-to-add entries are unmaterialized path placeholders.
			if e.Flags.IntentToAdd {
				continue
			}
			expKind := object.KindBlob
			if e.Mode == object.ModeDir {
				expKind = object.KindTree
			}
			present, actualKind, indeterminate, lErr := st.lookupObjectKind(ctx, e.ID)
			if lErr != nil {
				return lErr
			}
			if indeterminate {
				st.indexPhaseBlocked = true
				if needRoots {
					st.rootsDamaged = true
				}
				continue
			}
			if !present {
				promised, prErr := st.isPromisedObject(ctx, e.ID)
				if prErr != nil {
					return prErr
				}
				if promised {
					st.recordPromised(PromisedObservation{
						ObjectID:     e.ID,
						ExpectedKind: expKind,
						IndexPath:    e.Path,
						View:         it.view,
					})
					continue
				}
				if needVerify {
					st.report.Findings = append(st.report.Findings, Finding{
						Category:          CategoryMissing,
						DefaultSeverity:   check.SeverityError,
						EffectiveSeverity: check.SeverityError,
						Subject:           SubjectIndex,
						View:              it.view,
						IndexPath:         e.Path,
						FilePath:          idxFilePath,
						ObjectID:          e.ID,
						ExpectedKind:      expKind,
						Detail:            "index entry references missing object",
					})
				}
				continue
			}
			if needVerify && actualKind != expKind {
				st.report.Findings = append(st.report.Findings, Finding{
					Category:          CategoryWrongTypeInLink,
					DefaultSeverity:   check.SeverityError,
					EffectiveSeverity: check.SeverityError,
					Subject:           SubjectIndex,
					View:              it.view,
					IndexPath:         e.Path,
					FilePath:          idxFilePath,
					ObjectID:          e.ID,
					ExpectedKind:      expKind,
					ActualKind:        actualKind,
					Detail:            "index entry object kind disagrees with entry mode",
				})
			}
			if needRoots {
				st.addRootSeed(e.ID, prefix+":"+e.Path)
			}
		}

		if ct := snap.CacheTree(); ct != nil {
			if err := st.inspectCacheTree(ctx, it, idxFilePath, "", ct, needVerify, needRoots); err != nil {
				return err
			}
		}

		for _, ru := range snap.ResolveUndo() {
			for stageIdx, stg := range ru.Stages {
				if stg.Mode == 0 || (stg.Mode&0o170000) != object.ModeRegular {
					continue
				}
				if err := checkContext(ctx); err != nil {
					return err
				}
				present, actualKind, indeterminate, lErr := st.lookupObjectKind(ctx, stg.ID)
				if lErr != nil {
					return lErr
				}
				if indeterminate {
					st.indexPhaseBlocked = true
					if needRoots {
						st.rootsDamaged = true
					}
					continue
				}
				if !present {
					promised, prErr := st.isPromisedObject(ctx, stg.ID)
					if prErr != nil {
						return prErr
					}
					if promised {
						st.recordPromised(PromisedObservation{
							ObjectID:     stg.ID,
							ExpectedKind: object.KindBlob,
							IndexPath:    ru.Path,
							View:         it.view,
						})
						continue
					}
					if needVerify {
						st.report.Findings = append(st.report.Findings, Finding{
							Category:          CategoryMissing,
							DefaultSeverity:   check.SeverityError,
							EffectiveSeverity: check.SeverityError,
							Subject:           SubjectIndex,
							View:              it.view,
							IndexPath:         ru.Path,
							FilePath:          idxFilePath,
							ObjectID:          stg.ID,
							ExpectedKind:      object.KindBlob,
							Detail:            "resolve-undo entry references missing blob",
						})
					}
					continue
				}
				if needVerify && actualKind != object.KindBlob {
					st.report.Findings = append(st.report.Findings, Finding{
						Category:          CategoryWrongTypeInLink,
						DefaultSeverity:   check.SeverityError,
						EffectiveSeverity: check.SeverityError,
						Subject:           SubjectIndex,
						View:              it.view,
						IndexPath:         ru.Path,
						FilePath:          idxFilePath,
						ObjectID:          stg.ID,
						ExpectedKind:      object.KindBlob,
						ActualKind:        actualKind,
						Detail:            "resolve-undo entry references non-blob object",
					})
				}
				if needRoots {
					st.addRootSeed(stg.ID, fmt.Sprintf(":(%d):%s", stageIdx+1, ru.Path))
				}
			}
		}
	}
	return nil
}

func (st *checkState) inspectCacheTree(
	ctx context.Context,
	it indexTarget,
	idxFilePath string,
	treeRelPath string,
	node *index.CacheTree,
	needVerify bool,
	needRoots bool,
) error {
	if node == nil {
		return nil
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	if node.EntryCount >= 0 && node.ID.IsSet() && !node.ID.IsAbsent() {
		present, actualKind, indeterminate, err := st.lookupObjectKind(ctx, node.ID)
		if err != nil {
			return err
		}
		if indeterminate {
			st.indexPhaseBlocked = true
			if needRoots {
				st.rootsDamaged = true
			}
		} else if !present {
			promised, prErr := st.isPromisedObject(ctx, node.ID)
			if prErr != nil {
				return prErr
			}
			if promised {
				st.recordPromised(PromisedObservation{
					ObjectID:     node.ID,
					ExpectedKind: object.KindTree,
					IndexPath:    treeRelPath,
					View:         it.view,
				})
			} else if needVerify {
				st.report.Findings = append(st.report.Findings, Finding{
					Category:          CategoryMissing,
					DefaultSeverity:   check.SeverityError,
					EffectiveSeverity: check.SeverityError,
					Subject:           SubjectIndex,
					View:              it.view,
					IndexPath:         treeRelPath,
					FilePath:          idxFilePath,
					ObjectID:          node.ID,
					ExpectedKind:      object.KindTree,
					Detail:            "cache-tree references missing tree object",
				})
			}
		} else {
			if needVerify && actualKind != object.KindTree {
				st.report.Findings = append(st.report.Findings, Finding{
					Category:          CategoryWrongTypeInLink,
					DefaultSeverity:   check.SeverityError,
					EffectiveSeverity: check.SeverityError,
					Subject:           SubjectIndex,
					View:              it.view,
					IndexPath:         treeRelPath,
					FilePath:          idxFilePath,
					ObjectID:          node.ID,
					ExpectedKind:      object.KindTree,
					ActualKind:        actualKind,
					Detail:            "non-tree in cache-tree",
				})
			}
			if needRoots {
				st.addRootSeed(node.ID, ":")
			}
		}
	}
	for _, sub := range node.Subtrees {
		childPath := sub.Name
		if treeRelPath != "" {
			childPath = treeRelPath + "/" + sub.Name
		}
		if err := st.inspectCacheTree(ctx, it, idxFilePath, childPath, sub.Tree, needVerify, needRoots); err != nil {
			return err
		}
	}
	return nil
}
