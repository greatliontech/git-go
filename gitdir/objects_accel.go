package gitdir

import (
	"context"
	"errors"
	"os"
	"slices"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	corepack "github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/revision"
	"github.com/greatliontech/git-go/revision/bitmap"
	"github.com/greatliontech/git-go/revision/commitgraph"
	objcommitgraph "github.com/greatliontech/git-go/stores/object/commitgraph"
	objmidx "github.com/greatliontech/git-go/stores/object/midx"
	objpack "github.com/greatliontech/git-go/stores/object/pack"
)

// CommitGraphOptions configures commit-graph read acceleration on [ObjectStore].
//
// Zero-value fields select [commitgraph.TrustNativeChecksum],
// [commitgraph.DamageFallback], and [commitgraph.BloomVersionInherit] with
// Bloom filters, topological levels, and corrected committer dates enabled.
type CommitGraphOptions struct {
	Trust                commitgraph.TrustMode
	Damage               commitgraph.DamagePolicy
	BloomVersion         commitgraph.BloomHashVersion
	DisableBloom         bool
	DisableGenerations   bool
	DisableCorrectedDate bool
}

// DefaultCommitGraphOptions returns [CommitGraphOptions] configured for
// checksum-trusted acceleration ([commitgraph.TrustNativeChecksum]),
// authoritative fallback ([commitgraph.DamageFallback]), and inherited Bloom
// hash version ([commitgraph.BloomVersionInherit]).
func DefaultCommitGraphOptions() CommitGraphOptions {
	return CommitGraphOptions{
		Trust:        commitgraph.TrustNativeChecksum,
		Damage:       commitgraph.DamageFallback,
		BloomVersion: commitgraph.BloomVersionInherit,
	}
}

// Validate checks that o holds valid enum discriminators.
func (o CommitGraphOptions) Validate() error {
	return commitgraph.ValidateReaderOptions(commitgraph.ReaderOptions{
		Trust:                o.Trust,
		Damage:               o.Damage,
		BloomVersion:         o.BloomVersion,
		DisableBloom:         o.DisableBloom,
		DisableGenerations:   o.DisableGenerations,
		DisableCorrectedDate: o.DisableCorrectedDate,
	})
}

// BitmapOptions configures reachability bitmap read acceleration on [ObjectStore].
//
// Zero-value fields select [bitmap.TrustNativeChecksum] and [bitmap.DamageFallback]
// with classic full-exclusion bitmap traversal and pseudo-merges enabled.
type BitmapOptions struct {
	Trust              bitmap.TrustMode
	Damage             bitmap.DamagePolicy
	BoundaryTraversal  bool
	DisablePseudoMerge bool
}

// DefaultBitmapOptions returns [BitmapOptions] configured for checksum-trusted
// acceleration ([bitmap.TrustNativeChecksum]) and authoritative fallback
// ([bitmap.DamageFallback]).
func DefaultBitmapOptions() BitmapOptions {
	return BitmapOptions{
		Trust:  bitmap.TrustNativeChecksum,
		Damage: bitmap.DamageFallback,
	}
}

// Validate checks that o holds valid enum discriminators.
func (o BitmapOptions) Validate() error {
	return bitmap.ValidateReaderOptions(o.readerOptions(object.FormatUnset))
}

func (o BitmapOptions) readerOptions(format object.Format) bitmap.ReaderOptions {
	return bitmap.ReaderOptions{
		Format:             format,
		Trust:              o.Trust,
		Damage:             o.Damage,
		BoundaryTraversal:  o.BoundaryTraversal,
		DisablePseudoMerge: o.DisablePseudoMerge,
	}
}

// authoritativeStoreView exposes s's raw object reads and membership checks
// without s's commit-graph or bitmap accelerators, serving as the single-target
// unwrap root beneath [ObjectStore] when commit-graph read acceleration is active.
type authoritativeStoreView struct {
	s *ObjectStore
}

var (
	_ object.Formatter            = (*authoritativeStoreView)(nil)
	_ object.Checker              = (*authoritativeStoreView)(nil)
	_ object.Reader               = (*authoritativeStoreView)(nil)
	_ object.BoundObjectReader    = (*authoritativeStoreView)(nil)
	_ object.PrefixResolver       = (*authoritativeStoreView)(nil)
	_ object.Scanner              = (*authoritativeStoreView)(nil)
	_ object.MemberReaderProvider = (*authoritativeStoreView)(nil)
	_ corepack.StoredEntrySource  = (*authoritativeStoreView)(nil)
	_ promisor.Source             = (*authoritativeStoreView)(nil)
	_ promisor.Checker            = (*authoritativeStoreView)(nil)
	_ promisor.ConfiguredReporter = (*authoritativeStoreView)(nil)
	_ promisor.EvidenceProvider   = (*authoritativeStoreView)(nil)
	_ promisor.PromisedIDMapper   = (*authoritativeStoreView)(nil)
)

func (v *authoritativeStoreView) Format() object.Format {
	if v == nil || v.s == nil {
		return object.FormatUnset
	}
	return v.s.Format()
}

func (v *authoritativeStoreView) Has(ctx context.Context, id object.ID) (bool, error) {
	return v.s.Has(ctx, id)
}

func (v *authoritativeStoreView) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return v.s.readRawObjectBoundTo(ctx, id, v)
}

func (v *authoritativeStoreView) ObjectBoundTo(ctx context.Context, id object.ID, bound object.Reader) (object.Object, error) {
	if bound == nil {
		bound = v
	}
	return v.s.readRawObjectBoundTo(ctx, id, bound)
}

func (v *authoritativeStoreView) ReadStoredEntry(ctx context.Context, id object.ID) (corepack.StoredEntry, bool, error) {
	return v.s.ReadStoredEntry(ctx, id)
}

func (v *authoritativeStoreView) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	return v.s.ResolvePrefix(ctx, hexPrefix)
}

func (v *authoritativeStoreView) Each(ctx context.Context, fn func(object.ID) error) error {
	return v.s.Each(ctx, fn)
}

func (v *authoritativeStoreView) MemberReaders() []object.Reader {
	return v.s.MemberReaders()
}

func (v *authoritativeStoreView) PromisorConfigured() bool {
	return v.s.PromisorConfigured()
}

func (v *authoritativeStoreView) HasPromisorEvidence(ctx context.Context) (string, bool, error) {
	return v.s.HasPromisorEvidence(ctx)
}

func (v *authoritativeStoreView) PromisorObjects(ctx context.Context) ([]object.ID, error) {
	return v.s.PromisorObjects(ctx)
}

func (v *authoritativeStoreView) PromisedIDMap(ctx context.Context) (map[object.ID]object.ID, error) {
	return v.s.PromisedIDMap(ctx)
}

func (v *authoritativeStoreView) PromisedIDs(ctx context.Context) ([]object.ID, error) {
	return v.s.PromisedIDs(ctx)
}

func (v *authoritativeStoreView) IsPromised(ctx context.Context, id object.ID) (object.ID, bool, error) {
	return v.s.IsPromised(ctx, id)
}

// UnwrapStore implements [object.StoreUnwrapper]. When commit-graph read
// acceleration is enabled on s, UnwrapStore returns an authoritative raw store
// view bypassing s's commit-graph projection so verification and graph-building
// engines always compare against physical object bytes.
func (s *ObjectStore) UnwrapStore() object.Reader {
	if s == nil || !s.readCommitGraph {
		return nil
	}
	return &s.authView
}

// InterceptedCapabilities implements [object.CapabilityInterceptor],
// conditionally advertising commit-graph and reachability-bitmap accelerators
// according to [ObjectOptions.ReadCommitGraph] and [ObjectOptions.ReadBitmaps].
func (s *ObjectStore) InterceptedCapabilities() []any {
	if s == nil {
		return nil
	}
	return slices.Clone(s.interceptedCaps)
}

type commitGraphStoreAdapter struct {
	s *ObjectStore
}

var (
	_ object.Formatter          = (*commitGraphStoreAdapter)(nil)
	_ revision.GraphAccelerator = (*commitGraphStoreAdapter)(nil)
	_ commitgraph.Source        = (*commitGraphStoreAdapter)(nil)
)

func (a *commitGraphStoreAdapter) Format() object.Format {
	if a == nil || a.s == nil {
		return object.FormatUnset
	}
	return a.s.Format()
}

func (a *commitGraphStoreAdapter) CommitterTime(ctx context.Context, id object.ID) (int64, bool, error) {
	if err := object.AdmitLookup(ctx, a.Format(), id); err != nil {
		return 0, false, err
	}
	a.s.beginAltOp()
	defer a.s.endAltOp()
	cg, err := a.s.ensureCommitGraphStore(ctx)
	if err != nil {
		return 0, false, object.AttachSourceErrorID(id, err)
	}
	if cg == nil {
		return 0, false, nil
	}
	return cg.CommitterTime(ctx, id)
}

func (a *commitGraphStoreAdapter) CommitGeneration(ctx context.Context, id object.ID) (uint32, uint64, bool, error) {
	if err := object.AdmitLookup(ctx, a.Format(), id); err != nil {
		return 0, 0, false, err
	}
	a.s.beginAltOp()
	defer a.s.endAltOp()
	cg, err := a.s.ensureCommitGraphStore(ctx)
	if err != nil {
		return 0, 0, false, object.AttachSourceErrorID(id, err)
	}
	if cg == nil {
		return 0, 0, false, nil
	}
	return cg.CommitGeneration(ctx, id)
}

func (a *commitGraphStoreAdapter) MayContainChangedPath(ctx context.Context, id object.ID, path string) (bool, error) {
	if err := object.AdmitLookup(ctx, a.Format(), id); err != nil {
		return true, err
	}
	a.s.beginAltOp()
	defer a.s.endAltOp()
	cg, err := a.s.ensureCommitGraphStore(ctx)
	if err != nil {
		return true, object.AttachSourceErrorID(id, err)
	}
	if cg == nil {
		return true, nil
	}
	return cg.MayContainChangedPath(ctx, id, path)
}

func (a *commitGraphStoreAdapter) CommitGraph(ctx context.Context) (commitgraph.Graph, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	a.s.beginAltOp()
	defer a.s.endAltOp()
	cg, err := a.s.ensureCommitGraphStore(ctx)
	if err != nil {
		return nil, err
	}
	if cg == nil {
		return nil, nil
	}
	return cg.CommitGraph(ctx)
}

type bitmapStoreAdapter struct {
	s *ObjectStore
}

var (
	_ object.Formatter                       = (*bitmapStoreAdapter)(nil)
	_ revision.ObjectReachabilityAccelerator = (*bitmapStoreAdapter)(nil)
	_ revision.PreWalkObjectAccelerator      = (*bitmapStoreAdapter)(nil)
	_ bitmap.Source                          = (*bitmapStoreAdapter)(nil)
	_ bitmap.ReachabilityProvider            = (*bitmapStoreAdapter)(nil)
)

func (a *bitmapStoreAdapter) Format() object.Format {
	if a == nil || a.s == nil {
		return object.FormatUnset
	}
	return a.s.Format()
}

func (a *bitmapStoreAdapter) BitmapFamily(ctx context.Context) (*bitmap.Family, error) {
	if a == nil || a.s == nil {
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		return nil, nil
	}
	return a.s.discoverBitmapFamily(ctx, a.s.bitmapOpts.Damage)
}

func (a *bitmapStoreAdapter) AccelerateObjectWalk(
	ctx context.Context,
	req revision.ObjectAccelerationRequest,
) (revision.ObjectAccelerationPlan, bool, error) {
	if err := checkContext(ctx); err != nil {
		return revision.ObjectAccelerationPlan{}, false, err
	}
	if a == nil || a.s == nil || a.s.bitmapAccel == nil {
		return revision.ObjectAccelerationPlan{}, false, nil
	}
	if err := a.s.checkClosed(a.s.objectsDir); err != nil {
		return revision.ObjectAccelerationPlan{}, false, err
	}
	return a.s.bitmapAccel.AccelerateObjectWalk(ctx, req)
}

func (a *bitmapStoreAdapter) AccelerateObjectWalkPreWalk(
	ctx context.Context,
	req revision.ObjectAccelerationRequest,
) (revision.ObjectAccelerationPlan, bool, error) {
	if err := checkContext(ctx); err != nil {
		return revision.ObjectAccelerationPlan{}, false, err
	}
	if a == nil || a.s == nil || a.s.bitmapAccel == nil {
		return revision.ObjectAccelerationPlan{}, false, nil
	}
	if err := a.s.checkClosed(a.s.objectsDir); err != nil {
		return revision.ObjectAccelerationPlan{}, false, err
	}
	return a.s.bitmapAccel.AccelerateObjectWalkPreWalk(ctx, req)
}

func (a *bitmapStoreAdapter) ComputeReachability(
	ctx context.Context,
	req bitmap.ReachabilityRequest,
) (bitmap.ReachabilityResult, bool, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context is misuse")
	}
	if a != nil && a.s != nil && req.Objects == nil {
		req.Objects = a.s
	}
	if err := bitmap.ValidateReachabilityRequest(req); err != nil {
		return bitmap.ReachabilityResult{}, false, err
	}
	if err := ctx.Err(); err != nil {
		return bitmap.ReachabilityResult{}, false, err
	}
	if a == nil || a.s == nil || a.s.bitmapAccel == nil {
		return bitmap.ReachabilityResult{}, false, nil
	}
	if err := a.s.checkClosed(a.s.objectsDir); err != nil {
		return bitmap.ReachabilityResult{}, false, err
	}
	return a.s.bitmapAccel.ComputeReachability(ctx, req)
}

func (s *ObjectStore) discoverBitmapFamily(ctx context.Context, damage bitmap.DamagePolicy) (*bitmap.Family, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if s == nil {
		return nil, &object.CapabilityUnavailableError{
			Capability: "bitmap.Source",
			Subject:    "gitdir.ObjectStore",
		}
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return nil, err
	}
	isSourceAttached := func(target *ObjectStore) bool {
		if s == nil || target == nil || s.isClosed() || target.isClosed() {
			return false
		}
		if target == s {
			return true
		}
		return slices.Contains(s.alternatesList(), target)
	}
	bindGitDirInventory := func(fam *bitmap.Family, isLive func() bool) {
		fam.BindInventoryReader(s, isLive)
		fam.BindInventoryReader(&s.authView, isLive)
	}
	s.beginAltOp()
	defer s.endAltOp()
	alts := s.alternatesList()
	sources := make([]*ObjectStore, 0, 1+len(alts))
	sources = append(sources, s)
	for _, alt := range alts {
		if alt != nil {
			sources = append(sources, alt)
		}
	}
	for _, st := range sources {
		if err := checkContext(ctx); err != nil {
			return nil, err
		}
		if err := st.rescanPacks(ctx); err != nil {
			return nil, err
		}
		if !st.disableMultiPackIndex && st.midxStore != nil {
			mRes, mErr := st.midxStore.OpenActiveBitmap(ctx, objmidx.BitmapOpenOptions{
				Damage: damage,
			})
			if mErr != nil {
				return nil, mErr
			}
			if mRes.Family != nil {
				sourceStore := st
				space := mRes.Space
				isLive := func() bool {
					return isSourceAttached(sourceStore) &&
						sourceStore.packStore != nil &&
						space != nil &&
						space.HasAllMIDXPacks(sourceStore.packStore.MIDXPacks())
				}
				if isLive() {
					bindGitDirInventory(mRes.Family, isLive)
				}
				return mRes.Family, nil
			}
		}
		if st.packStore != nil {
			for _, pf := range st.packStore.Packfiles() {
				if err := checkContext(ctx); err != nil {
					return nil, err
				}
				pRes, pErr := pf.OpenBitmap(ctx, objpack.BitmapOpenOptions{
					Damage:           damage,
					ReadReverseIndex: st.readReverseIndex,
					IgnoreCorruptRev: true,
				})
				if pErr != nil {
					return nil, pErr
				}
				if pRes.Family != nil {
					sourceStore := st
					fam := pRes.Family
					isLive := func() bool {
						return isSourceAttached(sourceStore) &&
							sourceStore.packStore != nil &&
							fam.IsInventoryBound(sourceStore.packStore)
					}
					if isLive() {
						bindGitDirInventory(fam, isLive)
					}
					return fam, nil
				}
			}
		}
	}
	return nil, nil
}

func (s *ObjectStore) currentCommitGraphStore() *objcommitgraph.Store {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	cg := s.cgStore
	s.mu.RUnlock()
	return cg
}

func (s *ObjectStore) ensureCommitGraphStore(ctx context.Context) (*objcommitgraph.Store, error) {
	if s == nil {
		return nil, nil
	}
	s.mu.RLock()
	closed := s.closed
	readCG := s.readCommitGraph
	cg := s.cgStore
	s.mu.RUnlock()
	if closed {
		return nil, &object.StorageFailureError{
			Location: objcommitgraph.SingleGraphPath,
			Cause:    errGitdirObjectStoreClosed,
		}
	}
	if !readCG {
		return nil, nil
	}
	if cg != nil {
		return cg, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, &object.StorageFailureError{
			Location: objcommitgraph.SingleGraphPath,
			Cause:    errGitdirObjectStoreClosed,
		}
	}
	if !s.readCommitGraph {
		return nil, nil
	}
	if s.cgStore != nil {
		return s.cgStore, nil
	}
	altPaths := slices.Clone(s.alternatePaths)
	cgBrick, err := s.openCommitGraphBrick(ctx, altPaths, s.commitGraphOpts)
	if err != nil {
		return nil, err
	}
	s.cgStore = cgBrick
	return cgBrick, nil
}

func (s *ObjectStore) openCommitGraphBrick(
	ctx context.Context,
	altPaths []string,
	cgOpts CommitGraphOptions,
) (*objcommitgraph.Store, error) {
	var sh shallow.Source
	if s.shallowStore != nil {
		sh = s.shallowStore
	}
	return s.openCommitGraphBrickWith(ctx, altPaths, sh, cgOpts, false)
}

func (s *ObjectStore) openCommitGraphBrickWith(
	ctx context.Context,
	altPaths []string,
	sh shallow.Source,
	cgOpts CommitGraphOptions,
	deferInitialDiscovery bool,
) (*objcommitgraph.Store, error) {
	return objcommitgraph.Open(
		ctx,
		s.objectsDir,
		altPaths,
		s.format,
		&s.authView,
		sh,
		objcommitgraph.Options{
			Trust:                 cgOpts.Trust,
			Damage:                cgOpts.Damage,
			BloomVersion:          cgOpts.BloomVersion,
			DisableBloom:          cgOpts.DisableBloom,
			DisableGenerations:    cgOpts.DisableGenerations,
			DisableCorrectedDate:  cgOpts.DisableCorrectedDate,
			Perm:                  s.sharedPerm,
			CreateParents:         false,
			CompanionPID:          s.companionPID,
			Clock:                 s.clock,
			DeferInitialDiscovery: deferInitialDiscovery,
		},
	)
}

// CommitGraphStore returns a snapshot of the active commit-graph store brick
// when [ObjectOptions.ReadCommitGraph] is enabled on s, or nil when disabled.
// Concurrent [ObjectStore.EditAlternates] or [ObjectStore.Dissociate] calls
// replace and close detached commit-graph bricks once in-flight ObjectStore
// operations drain; callers holding the returned brick directly must not
// overlap its use with alternate reloads.
func (s *ObjectStore) CommitGraphStore() *objcommitgraph.Store {
	if s == nil || !s.readCommitGraph {
		return nil
	}
	return s.currentCommitGraphStore()
}

// WriteCommitGraph builds and durably publishes a standalone or split
// commit-graph update for s, even when [ObjectOptions.ReadCommitGraph] is disabled.
func (s *ObjectStore) WriteCommitGraph(
	ctx context.Context,
	opts objcommitgraph.WriteOptions,
) (objcommitgraph.WriteResult, error) {
	if s == nil {
		return ((*objcommitgraph.Store)(nil)).Write(ctx, opts)
	}
	if err := objcommitgraph.PreflightWrite(ctx, s.format, opts); err != nil {
		return objcommitgraph.WriteResult{}, err
	}
	if err := s.checkClosed(objcommitgraph.SingleGraphPath); err != nil {
		return objcommitgraph.WriteResult{}, err
	}
	s.beginAltOp()
	defer s.endAltOp()
	if cg := s.currentCommitGraphStore(); cg != nil {
		return cg.Write(ctx, opts)
	}
	if boundary, bErr := s.ShallowBoundary(ctx); bErr != nil {
		return objcommitgraph.WriteResult{}, bErr
	} else if len(boundary) > 0 {
		return objcommitgraph.WriteResult{
			NoOp:        true,
			ShallowNoOp: true,
		}, ctx.Err()
	}
	var sh shallow.Source
	if s.shallowStore != nil {
		sh = s.shallowStore
	}
	maintCG, err := s.openCommitGraphBrickWith(ctx, s.Alternates(), sh, s.commitGraphOpts, true)
	if err != nil {
		return objcommitgraph.WriteResult{}, err
	}
	defer func() { _ = maintCG.Close() }()
	return maintCG.Write(ctx, opts)
}

// VerifyCommitGraph verifies the discovered commit-graph file or split chain
// structurally and against authoritative objects in s without modifying any file.
func (s *ObjectStore) VerifyCommitGraph(
	ctx context.Context,
	opts commitgraph.VerifyOptions,
) (commitgraph.VerifyReport, error) {
	if s == nil {
		return ((*objcommitgraph.Store)(nil)).Verify(ctx, opts)
	}
	if err := checkContext(ctx); err != nil {
		return commitgraph.VerifyReport{}, err
	}
	if err := s.checkClosed(objcommitgraph.SingleGraphPath); err != nil {
		return commitgraph.VerifyReport{}, err
	}
	s.beginAltOp()
	defer s.endAltOp()
	if cg := s.currentCommitGraphStore(); cg != nil {
		return cg.Verify(ctx, opts)
	}
	maintCG, err := s.openCommitGraphBrickWith(ctx, s.Alternates(), nil, s.commitGraphOpts, true)
	if err != nil {
		return commitgraph.VerifyReport{}, err
	}
	defer func() { _ = maintCG.Close() }()
	return maintCG.Verify(ctx, opts)
}

func (s *ObjectStore) verifyLocalCommitGraph(
	ctx context.Context,
	opts commitgraph.VerifyOptions,
) (commitgraph.VerifyReport, error) {
	if s == nil {
		return ((*objcommitgraph.Store)(nil)).VerifyLocal(ctx, opts)
	}
	if err := checkContext(ctx); err != nil {
		return commitgraph.VerifyReport{}, err
	}
	if err := s.checkClosed(objcommitgraph.SingleGraphPath); err != nil {
		return commitgraph.VerifyReport{}, err
	}
	s.beginAltOp()
	defer s.endAltOp()
	if cg := s.currentCommitGraphStore(); cg != nil {
		return cg.VerifyLocal(ctx, opts)
	}
	maintCG, err := s.openCommitGraphBrickWith(ctx, s.Alternates(), nil, s.commitGraphOpts, true)
	if err != nil {
		return commitgraph.VerifyReport{}, err
	}
	defer func() { _ = maintCG.Close() }()
	return maintCG.VerifyLocal(ctx, opts)
}

// VerifyBitmaps verifies active MIDX bitmaps (when multi-pack-index lookup is
// enabled on s) and all local pack `.bitmap` sidecars structurally and against
// authoritative objects in s without modifying any file.
func (s *ObjectStore) VerifyBitmaps(ctx context.Context) (bitmap.VerifyReport, error) {
	if err := checkContext(ctx); err != nil {
		return bitmap.VerifyReport{}, err
	}
	if s == nil {
		return bitmap.VerifyReport{}, &object.CapabilityUnavailableError{
			Capability: "bitmap.StoreVerifier",
			Subject:    "gitdir.ObjectStore.VerifyBitmaps",
		}
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return bitmap.VerifyReport{}, err
	}
	if _, err := os.Stat(s.objectsDir); err != nil {
		return bitmap.VerifyReport{}, &object.StorageFailureError{Location: s.objectsDir, Cause: err}
	}
	s.beginAltOp()
	defer s.endAltOp()

	auth := &s.authView
	var examined []string
	var findings []bitmap.Finding

	if !s.disableMultiPackIndex && s.midxStore != nil {
		mRep, mErr := s.midxStore.VerifyActiveBitmap(ctx, auth, objmidx.DefaultBitmapVerifyOptions())
		if mErr != nil {
			return bitmap.VerifyReport{}, mErr
		}
		if !mRep.Absent {
			examined = append(examined, mRep.ExaminedFiles...)
			findings = append(findings, mRep.Findings...)
		}
	}

	if s.packStore != nil {
		pOpts := objpack.DefaultBitmapVerifyOptions()
		pOpts.ReadReverseIndex = s.readReverseIndex
		pOpts.IgnoreCorruptRev = true
		pRep, pErr := s.packStore.VerifyAllBitmaps(ctx, auth, pOpts)
		if pErr != nil {
			return bitmap.VerifyReport{}, pErr
		}
		if !pRep.Absent {
			examined = append(examined, pRep.ExaminedFiles...)
			findings = append(findings, pRep.Findings...)
		}
	}

	return bitmap.VerifyReport{
		Absent:        len(examined) == 0 && len(findings) == 0,
		ExaminedFiles: examined,
		Findings:      findings,
	}, nil
}

// ExpireCommitGraph expires inactive local split commit-graph files and chains
// on s according to opts.
func (s *ObjectStore) ExpireCommitGraph(
	ctx context.Context,
	opts objcommitgraph.ExpireOptions,
) (objcommitgraph.ExpireSummary, error) {
	if s == nil {
		return ((*objcommitgraph.Store)(nil)).Expire(ctx, opts)
	}
	if err := checkContext(ctx); err != nil {
		return objcommitgraph.ExpireSummary{}, err
	}
	if err := s.checkClosed(objcommitgraph.SingleGraphPath); err != nil {
		return objcommitgraph.ExpireSummary{}, err
	}
	s.beginAltOp()
	defer s.endAltOp()
	if cg := s.currentCommitGraphStore(); cg != nil {
		return cg.Expire(ctx, opts)
	}
	maintCG, err := s.openCommitGraphBrickWith(ctx, s.Alternates(), nil, s.commitGraphOpts, true)
	if err != nil {
		return objcommitgraph.ExpireSummary{}, err
	}
	defer func() { _ = maintCG.Close() }()
	return maintCG.Expire(ctx, opts)
}

// WriteRepositoryCommitGraph writes a standalone or split commit-graph for repo
// over its unwrapped [objcommitgraph.CommitGraphWriter], bypassing any active
// replacement overlay on [repository.Repository.Objects].
//
// When opts.Selection is [commitgraph.SelectReachable] and both opts.Commits
// and opts.PackIndexes are empty, WriteRepositoryCommitGraph enumerates
// [repository.Repository.References], resolves symbolic chains and peels tag
// chains over the unwrapped object store to collect held commit tips (treating
// replacement references as ordinary reference values without substituting
// replacement content under original IDs), and ignores non-commit or dangling
// reference targets.
func WriteRepositoryCommitGraph(
	ctx context.Context,
	repo *repository.Repository,
	opts objcommitgraph.WriteOptions,
) (objcommitgraph.WriteResult, error) {
	if ctx == nil {
		panic("gitdir: nil context.Context is misuse")
	}
	if err := (objcommitgraph.WriteOptions{PackIndexes: opts.PackIndexes}).Validate(); errors.Is(err, filetree.ErrOutsideRoot) {
		return objcommitgraph.WriteResult{}, err
	}
	if repo == nil {
		return objcommitgraph.WriteResult{}, &object.CapabilityUnavailableError{
			Capability: "repository.Repository",
			Subject:    "gitdir.WriteRepositoryCommitGraph",
		}
	}
	writer, ok := object.UnwrapAs[objcommitgraph.CommitGraphWriter](repo.RawObjects())
	if !ok || writer == nil {
		return objcommitgraph.WriteResult{}, &object.CapabilityUnavailableError{
			Capability: "objcommitgraph.CommitGraphWriter",
			Subject:    "gitdir.WriteRepositoryCommitGraph",
		}
	}
	if opts.Selection == commitgraph.SelectReachable && len(opts.Commits) == 0 && len(opts.PackIndexes) == 0 {
		if err := objcommitgraph.PreflightWrite(ctx, repo.Format(), opts); err != nil {
			return objcommitgraph.WriteResult{}, err
		}
		if boundary, bErr := shallow.ResolveBoundary(ctx, repo.Format(), nil, repo.RawObjects()); bErr != nil {
			return objcommitgraph.WriteResult{}, bErr
		} else if len(boundary) > 0 {
			return writer.WriteCommitGraph(ctx, opts)
		}
		if refs := repo.References(); refs != nil {
			tips, err := commitgraph.CollectReachableTips(ctx, refs, repo.RawObjects())
			if err != nil {
				return objcommitgraph.WriteResult{}, err
			}
			opts.Commits = tips
		}
	}
	return writer.WriteCommitGraph(ctx, opts)
}
