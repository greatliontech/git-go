package worktree_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/worktree"
)

func makeTestID(format object.Format, seed byte) object.ID {
	raw := bytes.Repeat([]byte{seed}, format.RawSize())
	if seed == 0 {
		raw[0] = 1
	}
	id, err := object.IDFromRawBytes(format, raw)
	if err != nil {
		panic(err)
	}
	return id
}

type memObjRecord struct {
	kind object.Kind
	data []byte
}

type memObjStore struct {
	mu      sync.RWMutex
	format  object.Format
	objects map[object.ID]memObjRecord
}

var _ object.Store = (*memObjStore)(nil)

func newMemObjStore(format object.Format) *memObjStore {
	return &memObjStore{
		format:  format,
		objects: make(map[object.ID]memObjRecord),
	}
}

func (s *memObjStore) Format() object.Format { return s.format }

func (s *memObjStore) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return false, err
	}
	s.mu.RLock()
	_, ok := s.objects[id]
	s.mu.RUnlock()
	return ok, nil
}

func (s *memObjStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return nil, err
	}
	s.mu.RLock()
	rec, ok := s.objects[id]
	s.mu.RUnlock()
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return object.NewLazyObject(id, rec.kind, object.NewBytesContent(bytes.Clone(rec.data)), s)
}

func (s *memObjStore) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	norm, err := object.AdmitResolvePrefix(ctx, s.format, 0, hexPrefix)
	if err != nil {
		return object.ID{}, err
	}
	s.mu.RLock()
	var matches []object.ID
	for id := range s.objects {
		if object.MatchesPrefix(id, norm) {
			matches = append(matches, id)
		}
	}
	s.mu.RUnlock()
	object.SortIDs(matches)
	if len(matches) == 0 {
		return object.ID{}, &object.MissingObjectError{}
	}
	if len(matches) > 1 {
		return object.ID{}, &object.AmbiguousPrefixError{Prefix: hexPrefix, Candidates: matches}
	}
	return matches[0], nil
}

func (s *memObjStore) Each(ctx context.Context, fn func(object.ID) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.RLock()
	ids := make([]object.ID, 0, len(s.objects))
	for id := range s.objects {
		ids = append(ids, id)
	}
	s.mu.RUnlock()
	object.SortIDs(ids)
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}

func (s *memObjStore) Persist(ctx context.Context, objs ...object.Object) error {
	batch, err := object.CollectPersistBatch(ctx, s.format, s, nil, objs...)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	for _, entry := range batch {
		s.objects[entry.Object.ID()] = memObjRecord{
			kind: entry.Kind,
			data: bytes.Clone(entry.Data),
		}
	}
	s.mu.Unlock()
	return nil
}

type memRefState struct {
	mu             sync.RWMutex
	format         object.Format
	refs           map[string]reference.Value
	broken         map[string]string
	histories      map[reference.Name][]reflog.Entry
	extraRoots     []object.ID
	hideOutside    bool
	failNextUpdate error
}

type memRefStore struct {
	state     *memRefState
	validator reference.Validator
}

var (
	_ reference.Store             = (*memRefStore)(nil)
	_ reference.ValidatorBindable = (*memRefStore)(nil)
	_ reference.ValidatorReporter = (*memRefStore)(nil)
	_ reference.ExtraRootSource   = (*memRefStore)(nil)
	_ reflog.HistoryReader        = (*memRefStore)(nil)
)

func newMemRefStore(format object.Format) *memRefStore {
	return &memRefStore{
		state: &memRefState{
			format:    format,
			refs:      make(map[string]reference.Value),
			broken:    make(map[string]string),
			histories: make(map[reference.Name][]reflog.Entry),
		},
	}
}

func (s *memRefStore) Format() object.Format          { return s.state.format }
func (s *memRefStore) Validator() reference.Validator { return s.validator }
func (s *memRefStore) WithValidator(v reference.Validator) reference.Store {
	return &memRefStore{state: s.state, validator: v}
}

func (s *memRefStore) putDirect(name reference.Name, id object.ID) {
	s.state.mu.Lock()
	s.state.refs[name.String()] = reference.MustDirect(id)
	s.state.mu.Unlock()
}

func (s *memRefStore) putPeeled(name reference.Name, id, peeled object.ID) {
	v, err := reference.NewDirectPeeled(id, peeled)
	if err != nil {
		panic(err)
	}
	s.state.mu.Lock()
	s.state.refs[name.String()] = v
	s.state.mu.Unlock()
}

func (s *memRefStore) putSymbolic(name, target reference.Name) {
	s.state.mu.Lock()
	s.state.refs[name.String()] = reference.MustSymbolic(target)
	s.state.mu.Unlock()
}

func (s *memRefStore) putBroken(rawName, detail string) {
	s.state.mu.Lock()
	s.state.broken[rawName] = detail
	s.state.mu.Unlock()
}

func (s *memRefStore) putHistory(name reference.Name, entries ...reflog.Entry) {
	s.state.mu.Lock()
	s.state.histories[name] = slices.Clone(entries)
	s.state.mu.Unlock()
}

func (s *memRefStore) setExtraRoots(ids ...object.ID) {
	s.state.mu.Lock()
	s.state.extraRoots = slices.Clone(ids)
	s.state.mu.Unlock()
}

func (s *memRefStore) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if err := ctx.Err(); err != nil {
		return reference.Value{}, err
	}
	s.state.mu.RLock()
	defer s.state.mu.RUnlock()
	if detail, isBroken := s.state.broken[name.String()]; isBroken {
		return reference.Value{}, &reference.CorruptError{Location: name.String(), Detail: detail}
	}
	val, ok := s.state.refs[name.String()]
	if !ok {
		return reference.Value{}, &reference.NotExistError{Name: name}
	}
	return val, nil
}

func (s *memRefStore) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.state.mu.RLock()
	var names []string
	refsCopy := make(map[string]reference.Value, len(s.state.refs))
	for k, v := range s.state.refs {
		if s.state.hideOutside && !strings.HasPrefix(k, "refs/") {
			continue
		}
		if strings.HasPrefix(k, prefix) {
			names = append(names, k)
			refsCopy[k] = v
		}
	}
	brokenCopy := make(map[string]string, len(s.state.broken))
	for k, d := range s.state.broken {
		if strings.HasPrefix(k, prefix) {
			names = append(names, k)
			brokenCopy[k] = d
		}
	}
	s.state.mu.RUnlock()

	slices.Sort(names)
	names = slices.Compact(names)
	for _, raw := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !reference.IncludeInScan(s.validator, raw) {
			continue
		}
		if detail, isBroken := brokenCopy[raw]; isBroken {
			if err := fn(reference.Ref{Name: raw, Broken: true, BrokenDetail: detail}); err != nil {
				return err
			}
			continue
		}
		n, _ := reference.NewName(raw)
		if err := fn(reference.Ref{Name: raw, ValidName: n, Value: refsCopy[raw]}); err != nil {
			return err
		}
	}
	return nil
}

func (s *memRefStore) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	if err := ctx.Err(); err != nil {
		return reference.BatchResult{}, err
	}
	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	if s.state.failNextUpdate != nil {
		err := s.state.failNextUpdate
		s.state.failNextUpdate = nil
		return reference.BatchResult{}, err
	}

	working := make(map[string]reference.Value, len(s.state.refs))
	for k, v := range s.state.refs {
		working[k] = v
	}

	type logAppend struct {
		name  reference.Name
		entry reflog.Entry
	}
	var logWrites []logAppend
	committer, logMsg, hasLogMeta := reflog.LogMetadataFromContext(ctx)
	forceLog := reflog.RecordHistoryFromContext(ctx)

	for idx, u := range batch.Updates {
		targetName := u.Name
		if !u.NoDeref {
			for hops := 0; hops < 10; hops++ {
				cur, ok := working[targetName.String()]
				if !ok || !cur.IsSymbolic() {
					break
				}
				targetName = cur.Target()
			}
		}
		curVal, exists := working[targetName.String()]
		uCopy := u
		switch u.Old.Kind() {
		case reference.ExpectAnything:
		case reference.ExpectAbsent:
			if exists {
				return reference.BatchResult{}, &reference.AlreadyExistsError{
					Name:   targetName,
					Found:  curVal,
					Update: &uCopy,
					Index:  idx,
				}
			}
		case reference.ExpectDirect:
			if !exists || !curVal.IsDirect() || curVal.TargetID() != u.Old.ID() {
				return reference.BatchResult{}, &reference.WrongOldValueError{
					Name:     targetName,
					Expected: u.Old,
					Found:    curVal,
					Update:   &uCopy,
					Index:    idx,
				}
			}
		case reference.ExpectSymbolic:
			if !exists {
				return reference.BatchResult{}, &reference.WrongOldValueError{
					Name:     targetName,
					Expected: u.Old,
					Update:   &uCopy,
					Index:    idx,
				}
			}
			if !curVal.IsSymbolic() {
				return reference.BatchResult{}, &reference.ExpectedSymbolicError{
					Name:     targetName,
					Expected: u.Old.Target(),
					Found:    curVal,
					Update:   &uCopy,
					Index:    idx,
				}
			}
			if curVal.Target() != u.Old.Target() {
				return reference.BatchResult{}, &reference.WrongOldValueError{
					Name:     targetName,
					Expected: u.Old,
					Found:    curVal,
					Update:   &uCopy,
					Index:    idx,
				}
			}
		}

		oldID, _ := s.state.format.NullID()
		if exists && curVal.IsDirect() {
			oldID = curVal.TargetID()
		}
		switch u.New.Kind() {
		case reference.UpdateSet:
			newVal := u.New.Value()
			working[targetName.String()] = newVal
			if newVal.IsDirect() && (forceLog || (hasLogMeta && len(s.state.histories[targetName]) > 0)) {
				logWrites = append(logWrites, logAppend{
					name: targetName,
					entry: reflog.Entry{
						OldID:     oldID,
						NewID:     newVal.TargetID(),
						Committer: committer,
						Message:   logMsg,
					},
				})
			}
		case reference.UpdateDelete:
			delete(working, targetName.String())
			delete(s.state.histories, targetName)
		case reference.UpdateUnchanged:
		}
	}

	s.state.refs = working
	for _, lw := range logWrites {
		s.state.histories[lw.name] = append([]reflog.Entry{lw.entry}, s.state.histories[lw.name]...)
	}
	return reference.BatchResult{}, nil
}

func (s *memRefStore) ExtraRoots(ctx context.Context) ([]object.ID, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.state.mu.RLock()
	defer s.state.mu.RUnlock()
	return slices.Clone(s.state.extraRoots), nil
}

func (s *memRefStore) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.state.mu.RLock()
	defer s.state.mu.RUnlock()
	return slices.Clone(s.state.histories[name]), nil
}

func (s *memRefStore) HasHistory(ctx context.Context, name reference.Name) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	s.state.mu.RLock()
	defer s.state.mu.RUnlock()
	return len(s.state.histories[name]) > 0, nil
}

func (s *memRefStore) HistoryNames(ctx context.Context) ([]reference.Name, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.state.mu.RLock()
	names := make([]reference.Name, 0, len(s.state.histories))
	for k, v := range s.state.histories {
		if len(v) > 0 {
			names = append(names, k)
		}
	}
	s.state.mu.RUnlock()
	slices.SortFunc(names, func(a, b reference.Name) int {
		return strings.Compare(a.String(), b.String())
	})
	return names, nil
}

type refsOnlyScanValidator struct{}

func (refsOnlyScanValidator) Validate(context.Context, reference.ValidationRequest) error {
	return nil
}

func (refsOnlyScanValidator) IncludeInScan(raw string) bool {
	return strings.HasPrefix(raw, "refs/")
}

// linkedWorktreeRefView routes worktree-private names (root refs without '/' and
// refs/worktree/*) to private and all shared refs/* names to shared.
type linkedWorktreeRefView struct {
	private reference.Store
	shared  reference.Store
}

var _ reference.Store = (*linkedWorktreeRefView)(nil)

func isWorktreePrivate(raw string) bool {
	return !strings.Contains(raw, "/") ||
		raw == "refs/worktree" || strings.HasPrefix(raw, "refs/worktree/") ||
		raw == "refs/bisect" || strings.HasPrefix(raw, "refs/bisect/") ||
		raw == "refs/rewritten" || strings.HasPrefix(raw, "refs/rewritten/")
}

func (v *linkedWorktreeRefView) Format() object.Format { return v.shared.Format() }

func (v *linkedWorktreeRefView) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if isWorktreePrivate(name.String()) {
		return v.private.Lookup(ctx, name)
	}
	return v.shared.Lookup(ctx, name)
}

func (v *linkedWorktreeRefView) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	var all []reference.Ref
	if err := v.private.Each(ctx, prefix, func(r reference.Ref) error {
		if isWorktreePrivate(r.Name) {
			all = append(all, r)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := v.shared.Each(ctx, prefix, func(r reference.Ref) error {
		if !isWorktreePrivate(r.Name) {
			all = append(all, r)
		}
		return nil
	}); err != nil {
		return err
	}
	slices.SortFunc(all, func(a, b reference.Ref) int {
		return strings.Compare(a.Name, b.Name)
	})
	for _, r := range all {
		if err := fn(r); err != nil {
			return err
		}
	}
	return nil
}

func (v *linkedWorktreeRefView) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	var privUpdates, sharedUpdates []reference.Update
	for _, u := range batch.Updates {
		if isWorktreePrivate(u.Name.String()) {
			privUpdates = append(privUpdates, u)
		} else {
			sharedUpdates = append(sharedUpdates, u)
		}
	}
	if len(privUpdates) > 0 {
		if _, err := v.private.Update(ctx, reference.Batch{Updates: privUpdates}); err != nil {
			return reference.BatchResult{}, err
		}
	}
	if len(sharedUpdates) > 0 {
		if _, err := v.shared.Update(ctx, reference.Batch{Updates: sharedUpdates}); err != nil {
			return reference.BatchResult{}, err
		}
	}
	return reference.BatchResult{}, nil
}

type memIdxStore struct {
	mu     sync.Mutex
	lockCh chan struct{}
	format object.Format
	snap   index.Snapshot
	reads  int
	writes int
	err    error
}

var _ index.Store = (*memIdxStore)(nil)

func newMemIdxStore(format object.Format, idx *index.Index, present bool) *memIdxStore {
	var cloned *index.Index
	if idx != nil {
		cloned = idx.Clone()
	}
	ch := make(chan struct{}, 1)
	ch <- struct{}{}
	return &memIdxStore{
		lockCh: ch,
		format: format,
		snap: index.Snapshot{
			Index:   cloned,
			Present: present,
		},
	}
}

func (s *memIdxStore) Format() object.Format { return s.format }

func (s *memIdxStore) ReadIndex(ctx context.Context) (index.Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return index.Snapshot{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads++
	if s.err != nil {
		return index.Snapshot{}, s.err
	}
	out := s.snap
	if out.Index != nil {
		out.Index = out.Index.Clone()
	}
	return out, nil
}

func (s *memIdxStore) ReplaceIndex(ctx context.Context, base index.Snapshot, next *index.Index) (index.Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return index.Snapshot{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !index.SnapshotEqualValue(s.snap, base) {
		return index.Snapshot{}, &index.ReplacedError{Reason: "concurrent replace"}
	}
	s.writes++
	s.snap = index.Snapshot{Index: next.Clone(), Present: true}
	return index.Snapshot{Index: s.snap.Index.Clone(), Present: true}, nil
}

type memIdxLease struct {
	store *memIdxStore
	snap  index.Snapshot
	once  sync.Once
}

func (l *memIdxLease) release() {
	l.once.Do(func() {
		if l.store != nil && l.store.lockCh != nil {
			l.store.lockCh <- struct{}{}
		}
	})
}

func (l *memIdxLease) Snapshot() index.Snapshot { return l.snap }

func (l *memIdxLease) Commit(ctx context.Context, next *index.Index) (index.Snapshot, error) {
	defer l.release()
	return l.store.ReplaceIndex(ctx, l.snap, next)
}

func (l *memIdxLease) Rollback() error {
	l.release()
	return nil
}

func (s *memIdxStore) LockIndex(ctx context.Context, waitBound time.Duration) (index.Lease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	acquired := false
	select {
	case <-s.lockCh:
		acquired = true
	default:
	}
	if !acquired {
		if waitBound <= 0 {
			return nil, &index.LockHeldError{Path: "index"}
		}
		timer := time.NewTimer(waitBound)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			return nil, &index.LockHeldError{Path: "index"}
		case <-s.lockCh:
			acquired = true
		}
	}
	snap, err := s.ReadIndex(ctx)
	if err != nil {
		s.lockCh <- struct{}{}
		return nil, err
	}
	return &memIdxLease{store: s, snap: snap}, nil
}

func (s *memIdxStore) Close() error { return nil }

type errReader struct {
	err error
}

func (r errReader) Read([]byte) (int, error) {
	return 0, r.err
}

var _ io.Reader = errReader{}

func readTestBlobBytes(t *testing.T, ctx context.Context, objs object.Reader, id object.ID) []byte {
	t.Helper()
	obj, err := objs.Object(ctx, id)
	if err != nil {
		t.Fatalf("readTestBlobBytes(%s): %v", id, err)
	}
	rc, err := obj.(object.Blob).Open(ctx)
	if err != nil {
		t.Fatalf("Open blob %s: %v", id, err)
	}
	data, rErr := io.ReadAll(rc)
	_ = rc.Close()
	if rErr != nil {
		t.Fatalf("ReadAll blob %s: %v", id, rErr)
	}
	return data
}

type testStateTree struct {
	mu    sync.RWMutex
	files map[string][]byte
	dirs  map[string]struct{}
	locks map[string]struct{}
}

func newTestStateTree() *testStateTree {
	return &testStateTree{
		files: make(map[string][]byte),
		dirs:  make(map[string]struct{}),
		locks: make(map[string]struct{}),
	}
}

func cleanTestStatePath(p string, allowRoot bool) (string, error) {
	if p == "" || p == "." {
		if allowRoot {
			return "", nil
		}
		return "", &statefiles.OutsideRootError{Path: p, Op: "clean"}
	}
	if strings.HasPrefix(p, "/") || strings.Contains(p, "\\") || strings.IndexByte(p, 0) >= 0 {
		return "", &statefiles.OutsideRootError{Path: p, Op: "clean"}
	}
	c := path.Clean(p)
	if c == "." || c == ".." || strings.HasPrefix(c, "../") {
		return "", &statefiles.OutsideRootError{Path: p, Op: "clean"}
	}
	return c, nil
}

func (t *testStateTree) addParentsLocked(norm string) {
	for cur := norm; ; {
		sl := strings.LastIndexByte(cur, '/')
		if sl <= 0 {
			return
		}
		cur = cur[:sl]
		t.dirs[cur] = struct{}{}
	}
}

func (t *testStateTree) Lstat(ctx context.Context, p string) (statefiles.EntryInfo, error) {
	if err := ctx.Err(); err != nil {
		return statefiles.EntryInfo{}, err
	}
	norm, err := cleanTestStatePath(p, true)
	if err != nil {
		return statefiles.EntryInfo{}, err
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	if norm == "" {
		return statefiles.EntryInfo{Name: "", Kind: statefiles.EntryDir}, nil
	}
	base := path.Base(norm)
	if data, ok := t.files[norm]; ok {
		return statefiles.EntryInfo{Name: base, Kind: statefiles.EntryRegular, Size: int64(len(data))}, nil
	}
	if _, ok := t.dirs[norm]; ok {
		return statefiles.EntryInfo{Name: base, Kind: statefiles.EntryDir}, nil
	}
	pfx := norm + "/"
	for k := range t.files {
		if strings.HasPrefix(k, pfx) {
			return statefiles.EntryInfo{Name: base, Kind: statefiles.EntryDir}, nil
		}
	}
	return statefiles.EntryInfo{}, fmt.Errorf("%w: %s", statefiles.ErrNoEntry, p)
}

func (t *testStateTree) ReadFile(ctx context.Context, p string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	norm, err := cleanTestStatePath(p, false)
	if err != nil {
		return nil, err
	}
	t.mu.RLock()
	data, ok := t.files[norm]
	t.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: %s", statefiles.ErrNoEntry, p)
	}
	return bytes.Clone(data), nil
}

func (t *testStateTree) ReadDir(ctx context.Context, p string) ([]statefiles.EntryInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	norm, err := cleanTestStatePath(p, true)
	if err != nil {
		return nil, err
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	pfx := ""
	if norm != "" {
		pfx = norm + "/"
		_, isDir := t.dirs[norm]
		hasChild := false
		for k := range t.files {
			if strings.HasPrefix(k, pfx) {
				hasChild = true
				break
			}
		}
		if !isDir && !hasChild {
			return nil, fmt.Errorf("%w: %s", statefiles.ErrNoEntry, p)
		}
	}
	children := make(map[string]statefiles.EntryInfo)
	for k, v := range t.files {
		rest, ok := strings.CutPrefix(k, pfx)
		if !ok || rest == "" {
			continue
		}
		if sl := strings.IndexByte(rest, '/'); sl >= 0 {
			children[rest[:sl]] = statefiles.EntryInfo{Name: rest[:sl], Kind: statefiles.EntryDir}
		} else {
			children[rest] = statefiles.EntryInfo{Name: rest, Kind: statefiles.EntryRegular, Size: int64(len(v))}
		}
	}
	for d := range t.dirs {
		rest, ok := strings.CutPrefix(d, pfx)
		if !ok || rest == "" {
			continue
		}
		name := rest
		if sl := strings.IndexByte(rest, '/'); sl >= 0 {
			name = rest[:sl]
		}
		if _, exists := children[name]; !exists {
			children[name] = statefiles.EntryInfo{Name: name, Kind: statefiles.EntryDir}
		}
	}
	out := make([]statefiles.EntryInfo, 0, len(children))
	for _, info := range children {
		out = append(out, info)
	}
	slices.SortFunc(out, func(a, b statefiles.EntryInfo) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

func (t *testStateTree) WriteFileAtomic(ctx context.Context, p string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	norm, err := cleanTestStatePath(p, false)
	if err != nil {
		return err
	}
	t.mu.Lock()
	t.addParentsLocked(norm)
	delete(t.dirs, norm)
	t.files[norm] = bytes.Clone(data)
	t.mu.Unlock()
	return nil
}

type testStateLock struct {
	tree      *testStateTree
	target    string
	lockPath  string
	buf       bytes.Buffer
	finalized bool
}

func (l *testStateLock) Write(p []byte) (int, error) {
	if l.finalized {
		return 0, errors.New("lock finalized")
	}
	return l.buf.Write(p)
}

func (l *testStateLock) Commit(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	l.tree.mu.Lock()
	defer l.tree.mu.Unlock()
	l.finalized = true
	delete(l.tree.locks, l.lockPath)
	l.tree.addParentsLocked(l.target)
	delete(l.tree.dirs, l.target)
	l.tree.files[l.target] = bytes.Clone(l.buf.Bytes())
	return nil
}

func (l *testStateLock) Rollback() error {
	l.tree.mu.Lock()
	defer l.tree.mu.Unlock()
	l.finalized = true
	delete(l.tree.locks, l.lockPath)
	return nil
}

func (t *testStateTree) AcquireLock(ctx context.Context, targetPath string, _ time.Duration) (statefiles.StateLock, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	norm, err := cleanTestStatePath(targetPath, false)
	if err != nil {
		return nil, err
	}
	lp := norm + ".lock"
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, held := t.locks[lp]; held {
		return nil, &statefiles.LockHeldError{Path: lp}
	}
	t.locks[lp] = struct{}{}
	return &testStateLock{tree: t, target: norm, lockPath: lp}, nil
}

func (t *testStateTree) MkdirAll(ctx context.Context, p string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	norm, err := cleanTestStatePath(p, true)
	if err != nil || norm == "" {
		return err
	}
	t.mu.Lock()
	t.addParentsLocked(norm)
	t.dirs[norm] = struct{}{}
	t.mu.Unlock()
	return nil
}

func (t *testStateTree) RemoveFile(ctx context.Context, p string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	norm, err := cleanTestStatePath(p, false)
	if err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.files[norm]; !ok {
		return fmt.Errorf("%w: %s", statefiles.ErrNoEntry, p)
	}
	delete(t.files, norm)
	return nil
}

func (t *testStateTree) RemoveDirAll(ctx context.Context, p string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	norm, err := cleanTestStatePath(p, false)
	if err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.files, norm)
	delete(t.dirs, norm)
	pfx := norm + "/"
	for k := range t.files {
		if strings.HasPrefix(k, pfx) {
			delete(t.files, k)
		}
	}
	for d := range t.dirs {
		if strings.HasPrefix(d, pfx) {
			delete(t.dirs, d)
		}
	}
	return nil
}

func (t *testStateTree) SyncDir(ctx context.Context, _ string) error { return ctx.Err() }

type testNativeStateSource struct {
	tree   *testStateTree
	format object.Format
	refs   reference.Reader
}

func newMemStateSource(refs reference.Reader) *testNativeStateSource {
	fmtUse := object.SHA1
	if f, ok := reference.UnwrapAs[object.Formatter](refs); ok && f.Format().Valid() {
		fmtUse = f.Format()
	}
	return &testNativeStateSource{
		tree:   newTestStateTree(),
		format: fmtUse,
		refs:   refs,
	}
}

func (s *testNativeStateSource) OpenWritableStateTree(ctx context.Context) (statefiles.WritableStateTree, io.Closer, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	return s.tree, io.NopCloser(strings.NewReader("")), nil
}

func (s *testNativeStateSource) OpenState() (statefiles.WritableStateTree, io.Closer, error) {
	return s.tree, io.NopCloser(strings.NewReader("")), nil
}

func (s *testNativeStateSource) ReadState(ctx context.Context) (worktree.OperationSummary, error) {
	return worktree.ReadNativeSummary(ctx, s.tree, s.refs, s.format)
}

func buildBenchWorktreeFixture(tb testing.TB, fileCount int) (*worktree.Worktree, object.Tree, object.Tree, reference.Name, reference.Name) {
	tb.Helper()
	ctx := context.Background()
	objs := newMemObjStore(object.SHA1)
	refs := newMemRefStore(object.SHA1)

	entries1 := make([]object.PathEntry, 0, fileCount)
	entries2 := make([]object.PathEntry, 0, fileCount)
	for i := range fileCount {
		p := fmt.Sprintf("pkg_%02d/sub_%02d/file_%04d.go", i/25, (i/5)%5, i)
		bl1, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent(fmt.Appendf(nil, "package p\nconst v1_%d = %d\n", i, i)))
		if err != nil {
			tb.Fatal(err)
		}
		entries1 = append(entries1, object.MustNewPathEntry(p, object.ModeRegular, bl1))
		bl2 := bl1
		if i%10 == 0 {
			bl2, err = object.NewBlob(ctx, object.SHA1, object.NewBytesContent(fmt.Appendf(nil, "package p\nconst v2_%d = %d\n", i, i*2)))
			if err != nil {
				tb.Fatal(err)
			}
		}
		entries2 = append(entries2, object.MustNewPathEntry(p, object.ModeRegular, bl2))
	}

	tr1, err := object.PutPaths(ctx, object.SHA1, nil, entries1...)
	if err != nil {
		tb.Fatal(err)
	}
	if err := objs.Persist(ctx, tr1); err != nil {
		tb.Fatal(err)
	}
	t1Obj, err := objs.Object(ctx, tr1.ID())
	if err != nil {
		tb.Fatal(err)
	}
	tree1 := t1Obj.(object.Tree)

	tr2, err := object.PutPaths(ctx, object.SHA1, nil, entries2...)
	if err != nil {
		tb.Fatal(err)
	}
	if err := objs.Persist(ctx, tr2); err != nil {
		tb.Fatal(err)
	}
	t2Obj, err := objs.Object(ctx, tr2.ID())
	if err != nil {
		tb.Fatal(err)
	}
	tree2 := t2Obj.(object.Tree)

	ident := object.Identity{
		Name:  "Bench",
		Email: "bench@example.com",
		When:  object.RecordedTime{Seconds: 1700000000},
	}
	c1, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree1,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("c1\n"),
	})
	if err != nil {
		tb.Fatal(err)
	}
	if err := objs.Persist(ctx, c1); err != nil {
		tb.Fatal(err)
	}
	c2, err := object.NewCommit(ctx, object.SHA1, object.CommitSpec{
		Tree:      tree2,
		Parents:   []object.Commit{c1},
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("c2\n"),
	})
	if err != nil {
		tb.Fatal(err)
	}
	if err := objs.Persist(ctx, c2); err != nil {
		tb.Fatal(err)
	}

	mainRef := reference.MustNewName("refs/heads/main")
	nextRef := reference.MustNewName("refs/heads/next")
	refs.putDirect(mainRef, c1.ID())
	refs.putDirect(nextRef, c2.ID())
	refs.putSymbolic(reference.MustNewName("HEAD"), mainRef)

	idx := index.New(object.SHA1)
	if err := idx.LoadTree(ctx, tree1); err != nil {
		tb.Fatal(err)
	}
	ws, err := worktree.NewTreeWorkspace(object.SHA1, tree1, objs)
	if err != nil {
		tb.Fatal(err)
	}
	idxStore := newMemIdxStore(object.SHA1, idx, true)
	wt, err := worktree.OpenWithOptions(objs, refs, ws, idxStore, worktree.Options{
		HeadRef: reference.MustNewName("HEAD"),
	})
	if err != nil {
		tb.Fatal(err)
	}
	return wt, tree1, tree2, mainRef, nextRef
}

type countingObjStore struct {
	*memObjStore
	objectReads   atomic.Int64
	persistCalls  atomic.Int64
	persistInputs atomic.Int64
}

func newCountingObjStore(inner *memObjStore) *countingObjStore {
	return &countingObjStore{memObjStore: inner}
}

func (c *countingObjStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	c.objectReads.Add(1)
	obj, err := c.memObjStore.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	return object.BindReader(obj, c), nil
}

func (c *countingObjStore) Persist(ctx context.Context, objs ...object.Object) error {
	c.persistCalls.Add(1)
	c.persistInputs.Add(int64(len(objs)))
	return c.memObjStore.Persist(ctx, objs...)
}
