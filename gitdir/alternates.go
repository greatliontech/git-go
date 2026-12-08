package gitdir

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lib/fsio"
	"github.com/greatliontech/git-go/lib/lockfile"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/multi"
	corepack "github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/repack"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/revision/bitmap"
	"github.com/greatliontech/git-go/revision/commitgraph"
	objloose "github.com/greatliontech/git-go/stores/object/loose"
	objmidx "github.com/greatliontech/git-go/stores/object/midx"
	objpack "github.com/greatliontech/git-go/stores/object/pack"
)

// DissociateOptions configures [ObjectStore.Dissociate].
type DissociateOptions struct {
	RootSources      []gc.RootSource
	MaintWaitBound   time.Duration
	LockWaitBound    time.Duration
	beforeImportHook func(ctx context.Context) error
	beforeEditHook   func(ctx context.Context) error
}

// DefaultDissociateOptions returns standard [DissociateOptions] with 1-minute
// maintenance and lock wait bounds.
func DefaultDissociateOptions() DissociateOptions {
	return DissociateOptions{
		MaintWaitBound: time.Minute,
		LockWaitBound:  time.Minute,
	}
}

// DissociateResult reports the outcome of a completed [ObjectStore.Dissociate] call.
type DissociateResult struct {
	ImportedObjects []object.ID
	WrittenPacks    []string
	RemovedEntries  []string
}

func resolveAlternatePath(objectsDir, entry string) string {
	if filepath.IsAbs(entry) {
		return filepath.Clean(entry)
	}
	return filepath.Clean(filepath.Join(objectsDir, entry))
}

func canonicalizePath(p string) string {
	if p == "" {
		return ""
	}
	out := filepath.Clean(p)
	if abs, err := filepath.Abs(out); err == nil {
		out = filepath.Clean(abs)
	}
	return fsio.CanonicalizeBestEffort(out)
}

func canonicalizeForObjectsDir(objectsDir string) func(string) string {
	return func(entry string) string {
		return canonicalizePath(resolveAlternatePath(objectsDir, entry))
	}
}

func (s *ObjectStore) openReadOnlyAlternate(ctx context.Context, resolved string) (*ObjectStore, bool) {
	altLoose, _ := objloose.Open(ctx, resolved, s.format, objloose.Options{
		Clock:           s.clock,
		MinPrefixHexLen: s.minPrefixHexLen,
		SharedPerm:      s.sharedPerm,
	})
	altPackDir := filepath.Join(resolved, "pack")
	altPack, pErr := objpack.Open(ctx, altPackDir, s.format, objpack.Options{
		RequirePackForIdx: true,
		IgnoreCorruptRev:  true,
		LexicalOrder:      true,
		Clock:             s.clock,
		MinPrefixHexLen:   s.minPrefixHexLen,
		ReadReverseIndex:  s.readReverseIndex,
		SharedPerm:        s.sharedPerm,
	})
	if pErr != nil {
		return nil, false
	}
	altMIDX, mErr := objmidx.Open(ctx, altPackDir, s.format, altPack, objmidx.Options{
		SharedPerm:      s.sharedPerm,
		CompanionPID:    s.companionPID,
		MinPrefixHexLen: s.minPrefixHexLen,
	})
	if mErr != nil {
		_ = altPack.Close()
		return nil, false
	}
	altStore := &ObjectStore{
		objectsDir:            resolved,
		sharedDir:             filepath.Dir(resolved),
		storeID:               object.NewStoreID(),
		format:                s.format,
		clock:                 s.clock,
		minPrefixHexLen:       s.minPrefixHexLen,
		precious:              true,
		sharedPerm:            s.sharedPerm,
		companionPID:          s.companionPID,
		pidLockOpts:           lockfile.PIDLockOptions{Now: s.clock.Now},
		readReverseIndex:      s.readReverseIndex,
		disableMultiPackIndex: s.disableMultiPackIndex,
		causalLooseShards:     make(map[string]bool),
		looseStore:            altLoose,
		packStore:             altPack,
		midxStore:             altMIDX,
	}
	altStore.initViews()
	altStore.locker = gc.NewMaintenanceLocker(altStore.storeID, objectMaintenanceLockName)
	if err := altStore.initCombinators(false); err != nil {
		_ = altPack.Close()
		return nil, false
	}
	return altStore, true
}

func (s *ObjectStore) reloadAlternates(ctx context.Context) error {
	s.mu.Lock()
	err := s.reloadAlternatesLocked(ctx)
	retiredCG, retiredAlts := s.takeRetiredIfQuiescentLocked()
	s.mu.Unlock()
	closeRetiredObjectHandles(retiredCG, retiredAlts)
	return err
}

func (s *ObjectStore) reloadAlternatesLocked(ctx context.Context) error {
	if s.closed {
		return &object.StorageFailureError{
			Location: s.objectsDir,
			Cause:    errGitdirObjectStoreClosed,
		}
	}
	rootCanon := canonicalizePath(s.objectsDir)
	dirByCanon := map[string]string{rootCanon: s.objectsDir}
	childrenByCanon := make(map[string][]string)
	storeByCanon := make(map[string]*ObjectStore)
	var opened []*ObjectStore

	nodes, err := multi.ResolveAlternatesGraph[string, *ObjectStore](
		ctx,
		rootCanon,
		multi.DefaultMaxAlternateDepth,
		func(stepCtx context.Context, parentCanon string, _ int) ([]multi.AlternateCandidateNode[string], error) {
			if err := checkContext(stepCtx); err != nil {
				return nil, err
			}
			currDir := dirByCanon[parentCanon]
			_, data, rErr := fsio.ReadNonDir(filepath.Join(currDir, "info", "alternates"))
			if rErr != nil {
				if parentCanon != rootCanon || errors.Is(rErr, os.ErrNotExist) {
					return nil, nil
				}
				return nil, &object.StorageFailureError{Cause: rErr}
			}
			var candidates []multi.AlternateCandidateNode[string]
			var directKeys []string
			for _, rawEntry := range multi.ParseAlternates(data) {
				if err := checkContext(stepCtx); err != nil {
					return nil, err
				}
				if strings.ContainsRune(rawEntry, '\x00') {
					continue
				}
				resolved := resolveAlternatePath(currDir, rawEntry)
				if fi, statErr := os.Stat(resolved); statErr != nil || !fi.IsDir() {
					continue
				}
				canon := canonicalizePath(resolved)
				if _, exists := dirByCanon[canon]; !exists {
					dirByCanon[canon] = resolved
				}
				directKeys = append(directKeys, canon)
				candidates = append(candidates, multi.AlternateCandidateNode[string]{
					Key:      canon,
					RawEntry: rawEntry,
				})
			}
			if _, recorded := childrenByCanon[parentCanon]; !recorded {
				childrenByCanon[parentCanon] = directKeys
			}
			return candidates, nil
		},
		func(stepCtx context.Context, canon, _ string, _ int) (*ObjectStore, bool, error) {
			if err := checkContext(stepCtx); err != nil {
				return nil, false, err
			}
			altStore, ok := s.openReadOnlyAlternate(stepCtx, dirByCanon[canon])
			if !ok {
				return nil, false, nil
			}
			opened = append(opened, altStore)
			storeByCanon[canon] = altStore
			return altStore, true, nil
		},
	)
	if err != nil {
		for _, st := range opened {
			_ = st.Close()
		}
		return err
	}

	// Ensure direct info/alternates edges are loaded for every opened alternate node
	// even if root's hop limit stopped before expanding a leaf node's children.
	loadDirectEdges := func(canon string) []string {
		if edges, ok := childrenByCanon[canon]; ok {
			return edges
		}
		currDir := dirByCanon[canon]
		_, data, rErr := fsio.ReadNonDir(filepath.Join(currDir, "info", "alternates"))
		if rErr != nil {
			childrenByCanon[canon] = nil
			return nil
		}
		var edges []string
		for _, rawEntry := range multi.ParseAlternates(data) {
			if strings.ContainsRune(rawEntry, '\x00') {
				continue
			}
			resolved := resolveAlternatePath(currDir, rawEntry)
			if fi, statErr := os.Stat(resolved); statErr != nil || !fi.IsDir() {
				continue
			}
			c := canonicalizePath(resolved)
			edges = append(edges, c)
		}
		childrenByCanon[canon] = edges
		return edges
	}

	computeSubClosure := func(startCanon string) ([]*ObjectStore, []string) {
		seen := map[string]bool{startCanon: true}
		var subAlts []*ObjectStore
		var subPaths []string
		var dfs func(parent string, depth int)
		dfs = func(parent string, depth int) {
			if depth >= multi.DefaultMaxAlternateDepth {
				return
			}
			for _, child := range loadDirectEdges(parent) {
				if seen[child] {
					continue
				}
				st, ok := storeByCanon[child]
				if !ok || st == nil {
					continue
				}
				seen[child] = true
				subAlts = append(subAlts, st)
				subPaths = append(subPaths, st.objectsDir)
				dfs(child, depth+1)
			}
		}
		dfs(startCanon, 0)
		return subAlts, subPaths
	}

	alts := make([]*ObjectStore, len(nodes))
	altPaths := make([]string, len(nodes))
	for i, n := range nodes {
		alts[i] = n.Store
		altPaths[i] = n.Store.objectsDir
		subAlts, subPaths := computeSubClosure(n.Key)
		if len(subAlts) > 0 {
			n.Store.alternatePaths = subPaths
			n.Store.alternates = subAlts
			n.Store.rebuildCachedTiersLocked()
		}
	}
	retiredAdded := int64(0)
	if s.cgStore != nil {
		s.retiredCGStores = append(s.retiredCGStores, s.cgStore)
		s.cgStore = nil
		retiredAdded++
	}
	for _, oldAlt := range s.alternates {
		if oldAlt != nil {
			s.retiredAlternates = append(s.retiredAlternates, oldAlt)
			retiredAdded++
		}
	}
	if retiredAdded > 0 {
		s.retiredCount.Add(retiredAdded)
	}
	s.alternatePaths = altPaths
	if len(alts) > 0 {
		s.alternates = alts
	} else {
		s.alternates = nil
	}
	s.rebuildCachedTiersLocked()
	s.inventoryGen.Add(1)
	if s.readCommitGraph {
		cgBrick, cgErr := s.openCommitGraphBrick(ctx, altPaths, s.commitGraphOpts)
		if cgErr != nil {
			return cgErr
		}
		s.cgStore = cgBrick
	}
	return nil
}

// Alternates returns a copy of the resolved alternate object directory paths in
// lookup order.
func (s *ObjectStore) Alternates() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.alternatePaths)
}

// LocalObjectSource returns a read-only [object.Reader] scoped strictly to s's
// own local object directory without alternate fallback or commit-graph
// synthesis, satisfying [object.SourcePartitionProvider].
func (s *ObjectStore) LocalObjectSource() object.Reader {
	if s == nil {
		return nil
	}
	return &s.localView
}

// AlternateObjectSources returns a snapshot of read-only [object.Reader] views
// for each currently discovered alternate object directory in resolution order,
// satisfying [object.SourcePartitionProvider]. Callers holding returned views
// directly must not overlap their use with [ObjectStore.EditAlternates] or
// [ObjectStore.Dissociate].
func (s *ObjectStore) AlternateObjectSources() []object.Reader {
	if s == nil {
		return nil
	}
	alts := s.alternatesList()
	if len(alts) == 0 {
		return nil
	}
	out := make([]object.Reader, 0, len(alts))
	for _, alt := range alts {
		if alt != nil {
			out = append(out, &alt.localView)
		}
	}
	return out
}

// AlternateEditOp selects whether an [AlternateEdit] adds or removes an
// `objects/info/alternates` entry.
type AlternateEditOp uint8

const (
	// AlternateAdd appends an alternate object directory entry if not already present.
	AlternateAdd AlternateEditOp = 1
	// AlternateRemove removes matching alternate object directory entries.
	AlternateRemove AlternateEditOp = 2
)

// AlternateEdit describes one addition or removal against `objects/info/alternates`.
type AlternateEdit struct {
	Op   AlternateEditOp
	Path string
}

// EditAlternatesResult reports the updated `objects/info/alternates` path and
// its pre-edit and post-edit entries.
type EditAlternatesResult struct {
	Path       string
	OldEntries []string
	NewEntries []string
}

type (
	fsAlternatesBackend struct {
		s             *ObjectStore
		cancelSubject string
	}
	fsLockedAlternates struct {
		s             *ObjectStore
		altPath       string
		cancelSubject string
		lf            *lockfile.FileLock
	}
	localStoreView struct {
		s *ObjectStore
	}
	localAlternateView struct {
		alt *ObjectStore
	}
)

func (b fsAlternatesBackend) altPath() string {
	return filepath.Join(b.s.infoDir(), "alternates")
}

func (b fsAlternatesBackend) ReadAlternates(ctx context.Context) ([]byte, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	_, data, err := fsio.ReadNonDir(b.altPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, &object.StorageFailureError{Cause: err}
	}
	return data, nil
}

func (b fsAlternatesBackend) LockAlternates(ctx context.Context, waitBound time.Duration) (multi.LockedAlternates, error) {
	altPath := b.altPath()
	lf, err := lockfile.Acquire(ctx, altPath, lockfile.AcquireOptions{
		WaitBound:     max(time.Duration(0), waitBound),
		Perm:          b.s.sharedPerm,
		BaseMode:      0o644,
		CreateParents: true,
		CompanionPID:  b.s.companionPID,
	})
	if err != nil {
		return nil, mapGitdirLockfileErr(b.cancelSubject, lockfile.LockPath(altPath), err)
	}
	return &fsLockedAlternates{
		s:             b.s,
		altPath:       altPath,
		cancelSubject: b.cancelSubject,
		lf:            lf,
	}, nil
}

func (l *fsLockedAlternates) Location() string { return l.altPath }
func (l *fsLockedAlternates) Close() error     { return l.lf.Close() }

func (l *fsLockedAlternates) Read() ([]byte, error) {
	_, data, err := fsio.ReadNonDir(l.altPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, &object.StorageFailureError{Cause: err}
	}
	return data, nil
}

func (l *fsLockedAlternates) Commit(ctx context.Context, encoded []byte) error {
	if _, err := l.lf.Write(encoded); err != nil {
		return mapGitdirLockfileErr(l.cancelSubject, l.lf.Path(), err)
	}
	if err := mapGitdirLockfileErr(l.cancelSubject, l.altPath, l.lf.Commit(ctx)); err != nil {
		return err
	}
	if err := fsio.SyncDir(l.s.objectsDir); err != nil {
		return &object.OutcomeUnknownError{Subject: l.altPath, Cause: err}
	}
	return l.s.reloadAlternates(context.WithoutCancel(ctx))
}

func (s *ObjectStore) updateAlternatesLocked(
	lockCtx context.Context,
	expected []string,
	lockWaitBound time.Duration,
	conflictReason, cancelSubject string,
	beforeCommit func(ctx context.Context, oldEntries []string) ([]string, error),
) (EditAlternatesResult, error) {
	res, err := multi.UpdateAlternates(
		lockCtx,
		fsAlternatesBackend{s: s, cancelSubject: cancelSubject},
		expected,
		multi.AlternateEditOptions{
			Canonicalize:   canonicalizeForObjectsDir(s.objectsDir),
			LockWaitBound:  lockWaitBound,
			ConflictReason: conflictReason,
		},
		beforeCommit,
	)
	if err != nil {
		return EditAlternatesResult{}, err
	}
	return EditAlternatesResult{
		Path:       res.Path,
		OldEntries: res.OldEntries,
		NewEntries: res.NewEntries,
	}, nil
}

// EditAlternates atomically compares `objects/info/alternates` against expected
// and applies edits under the repository maintenance and alternates locks.
func (s *ObjectStore) EditAlternates(ctx context.Context, expected []string, edits []AlternateEdit, maintWaitBound, lockWaitBound time.Duration) (EditAlternatesResult, error) {
	if err := checkContext(ctx); err != nil {
		return EditAlternatesResult{}, err
	}
	if maintWaitBound < 0 || lockWaitBound < 0 {
		return EditAlternatesResult{}, &gc.InvalidOptionsError{
			Option: "EditAlternates.waitBound",
			Reason: fmt.Sprintf("wait bounds must be nonnegative (maint=%v lock=%v)", maintWaitBound, lockWaitBound),
		}
	}
	if err := s.checkClosed(s.objectsDir); err != nil {
		return EditAlternatesResult{}, err
	}
	coreEdits := make([]multi.AlternateEdit, len(edits))
	for i, ed := range edits {
		coreEdits[i] = multi.AlternateEdit{
			Op:    multi.AlternateEditOp(ed.Op),
			Entry: ed.Path,
		}
	}
	var result EditAlternatesResult
	err := s.HoldMaintenanceLock(ctx, gc.LockExclusive, maintWaitBound, s.pidLockOpts, func(lockCtx context.Context, _ gc.MaintenanceHold) error {
		res, aErr := multi.ApplyAlternateEdits(
			lockCtx,
			fsAlternatesBackend{s: s, cancelSubject: "gitdir.ObjectStore.EditAlternates"},
			expected,
			coreEdits,
			multi.AlternateEditOptions{
				Canonicalize:   canonicalizeForObjectsDir(s.objectsDir),
				LockWaitBound:  lockWaitBound,
				ConflictReason: "current alternates list differs from expected list",
			},
		)
		if aErr != nil {
			return aErr
		}
		result = EditAlternatesResult{
			Path:       res.Path,
			OldEntries: res.OldEntries,
			NewEntries: res.NewEntries,
		}
		return nil
	})
	return result, err
}

var (
	_ object.Formatter               = (*localStoreView)(nil)
	_ object.Checker                 = (*localStoreView)(nil)
	_ object.Reader                  = (*localStoreView)(nil)
	_ object.Scanner                 = (*localStoreView)(nil)
	_ object.PrefixResolver          = (*localStoreView)(nil)
	_ object.MemberReaderProvider    = (*localStoreView)(nil)
	_ object.PhysicalVerifier        = (*localStoreView)(nil)
	_ object.PhysicalOptionsVerifier = (*localStoreView)(nil)
	_ object.MIDXVerifier            = (*localStoreView)(nil)
	_ commitgraph.StoreVerifier      = (*localStoreView)(nil)
	_ bitmap.StoreVerifier           = (*localStoreView)(nil)
	_ shallow.Source                 = (*localStoreView)(nil)
	_ promisor.Source                = (*localStoreView)(nil)
	_ promisor.ConfiguredReporter    = (*localStoreView)(nil)
)

func (v *localStoreView) Format() object.Format {
	return v.s.format
}
func (v *localStoreView) Has(ctx context.Context, id object.ID) (bool, error) {
	return v.s.hasLocal(ctx, id)
}
func (v *localStoreView) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return v.s.localObject(ctx, id)
}
func (v *localStoreView) Each(ctx context.Context, fn func(object.ID) error) error {
	return v.s.LocalEach(ctx, fn)
}
func (v *localStoreView) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	return v.s.localUnion.ResolvePrefix(ctx, hexPrefix)
}
func (v *localStoreView) MemberReaders() []object.Reader {
	if v == nil || v.s == nil {
		return nil
	}
	var out []object.Reader
	if !v.s.disableMultiPackIndex && v.s.midxStore != nil {
		out = append(out, v.s.midxStore)
	}
	if v.s.packStore != nil {
		out = append(out, v.s.packStore)
	}
	if v.s.looseStore != nil {
		out = append(out, v.s.looseStore)
	}
	return out
}
func (v *localStoreView) VerifyPhysical(ctx context.Context) (object.VerifyReport, error) {
	return v.s.VerifyPhysical(ctx)
}
func (v *localStoreView) VerifyPhysicalWithOptions(ctx context.Context, opts object.VerifyOptions) (object.VerifyReport, error) {
	return v.s.VerifyPhysicalWithOptions(ctx, opts)
}
func (v *localStoreView) VerifyMIDX(ctx context.Context) (object.VerifyReport, error) {
	return v.s.VerifyMIDX(ctx)
}
func (v *localStoreView) VerifyCommitGraph(ctx context.Context, opts commitgraph.VerifyOptions) (commitgraph.VerifyReport, error) {
	return v.s.verifyLocalCommitGraph(ctx, opts)
}
func (v *localStoreView) VerifyBitmaps(ctx context.Context) (bitmap.VerifyReport, error) {
	return v.s.VerifyBitmaps(ctx)
}
func (v *localStoreView) ShallowBoundary(ctx context.Context) ([]object.ID, error) {
	return v.s.ShallowBoundary(ctx)
}
func (v *localStoreView) PromisorConfigured() bool {
	return v.s.PromisorConfigured()
}
func (v *localStoreView) PromisorObjects(ctx context.Context) ([]object.ID, error) {
	return v.s.packStore.PromisorObjects(ctx)
}
func (v *localStoreView) PromisedIDMap(ctx context.Context) (map[object.ID]object.ID, error) {
	raw, err := v.s.packStore.PromisedIDMap(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[object.ID]object.ID, len(raw))
	for id, srcID := range raw {
		held, hErr := v.s.hasLocal(ctx, id)
		if hErr != nil {
			return nil, hErr
		}
		if !held {
			out[id] = srcID
		}
	}
	return out, nil
}
func (v *localStoreView) PromisedIDs(ctx context.Context) ([]object.ID, error) {
	m, err := v.PromisedIDMap(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]object.ID, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	object.SortIDs(ids)
	return ids, nil
}

func (v localAlternateView) Has(ctx context.Context, id object.ID) (bool, error) {
	return v.alt.hasLocal(ctx, id)
}
func (v localAlternateView) Age(ctx context.Context, id object.ID) (time.Time, error) {
	return v.alt.Age(ctx, id)
}
func (v localAlternateView) IsPromisorObject(ctx context.Context, id object.ID) (bool, error) {
	return v.alt.packStore.IsPromisorObject(ctx, id)
}
func (v localAlternateView) PromisorRefs(ctx context.Context) ([]promisor.Ref, error) {
	return v.alt.packStore.PromisorRefs(ctx)
}

// Dissociate copies all objects required from alternates into local storage and
// clears `objects/info/alternates` atomically.
func (s *ObjectStore) Dissociate(ctx context.Context, opts DissociateOptions) (DissociateResult, error) {
	if ctx != nil && ctx.Err() == nil {
		if err := s.checkClosed(s.objectsDir); err != nil {
			return DissociateResult{}, err
		}
	}
	backend := fsAlternatesBackend{s: s, cancelSubject: "gitdir.ObjectStore.Dissociate"}
	res, err := multi.Dissociate(ctx, multi.DissociateConfig{
		Format:         s.format,
		Subject:        objectStoreSubjectName,
		Clock:          s.clock,
		Precious:       s.Precious(),
		MaintWaitBound: opts.MaintWaitBound,
		LockWaitBound:  opts.LockWaitBound,
		Union:          &s.authView,
		Local:          &s.localView,
		Alternates: multi.AlternatesLoaderFunc(func(lockCtx context.Context) ([]object.Checker, []string, error) {
			if rErr := s.reloadAlternates(lockCtx); rErr != nil {
				return nil, nil, rErr
			}
			rawData, rErr := backend.ReadAlternates(lockCtx)
			if rErr != nil {
				return nil, nil, rErr
			}
			alts := s.alternatesList()
			views := make([]object.Checker, len(alts))
			for i, alt := range alts {
				views[i] = localAlternateView{alt: alt}
			}
			return views, multi.ParseAlternates(rawData), nil
		}),
		Importer: multi.BatchImporterFunc(func(lockCtx context.Context, req multi.ImportBatchRequest) ([]string, error) {
			buildMtimes := func(ids []object.ID) map[object.ID]uint32 {
				out := make(map[object.ID]uint32, len(ids))
				for _, id := range ids {
					out[id] = corepack.ClampMtimeSeconds(cmp.Or(req.Ages[id], req.Now))
				}
				return out
			}
			var written []string
			if len(req.PromisorIDs) > 0 {
				pf, wErr := s.syncObjectsDirAfterPackPublish(s.packStore.WriteAndPublishPackWithOptions(lockCtx, req.Source, req.PromisorIDs, corepack.DefaultWriteOptions(), objpack.PackPublishOptions{
					Promisor:     true,
					PromisorRefs: req.PromisorRefs,
					CruftMtimes:  buildMtimes(req.PromisorIDs),
					ModTime:      req.Now,
				}))
				if wErr != nil {
					return nil, wErr
				}
				written = append(written, pf.PackPath())
			}
			if len(req.OrdinaryIDs) > 0 {
				pf, wErr := s.syncObjectsDirAfterPackPublish(s.packStore.WriteAndPublishPackWithOptions(lockCtx, req.Source, req.OrdinaryIDs, corepack.DefaultWriteOptions(), objpack.PackPublishOptions{
					CruftMtimes: buildMtimes(req.OrdinaryIDs),
					ModTime:     req.Now,
				}))
				if wErr != nil {
					return nil, wErr
				}
				written = append(written, pf.PackPath())
			}
			return written, nil
		}),
		Backend:      backend,
		Canonicalize: canonicalizeForObjectsDir(s.objectsDir),
		RootSources:  opts.RootSources,
		Shallow:      s,
		HoldExclusive: func(hCtx context.Context, waitBound time.Duration, fn func(context.Context) error) error {
			return s.HoldMaintenanceLock(hCtx, gc.LockExclusive, waitBound, s.pidLockOpts, func(lockCtx context.Context, _ gc.MaintenanceHold) error {
				return fn(lockCtx)
			})
		},
		CompactLocal: func(cCtx context.Context) ([]string, error) {
			rr, rErr := s.RunRemovalRound(cCtx, repack.RemovalRoundOptions{
				Retention:           gc.RetentionRetainAll,
				Rewrite:             repack.RewriteAllIntoOne,
				Selector:            repack.AllIntoOneSelector(true),
				HoldBound:           opts.MaintWaitBound,
				LayoutLockWaitBound: opts.LockWaitBound,
			})
			if rErr != nil {
				return nil, rErr
			}
			return rr.WrittenPacks, nil
		},
		SyncLocal:    s.syncCausalDependencies,
		BeforeImport: opts.beforeImportHook,
		BeforeClear:  opts.beforeEditHook,
	})
	if err != nil {
		return DissociateResult{}, err
	}
	return DissociateResult{
		ImportedObjects: res.ImportedObjects,
		WrittenPacks:    res.WrittenPacks,
		RemovedEntries:  res.RemovedEntries,
	}, nil
}
