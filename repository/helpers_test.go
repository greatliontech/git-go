package repository_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/partition"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/worktree"
)

func sampleID(format object.Format, seed byte) object.ID {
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

func sampleIdent(sec int64) object.Identity {
	return object.Identity{
		Name:  "Repo Tester",
		Email: "tester@example.com",
		When:  object.RecordedTime{Seconds: sec, OffsetMinutes: 0},
	}
}

func mustPersistBlob(ctx context.Context, s object.Persister, format object.Format, content string) object.Blob {
	b, err := object.NewBlob(ctx, format, object.NewStringContent(content))
	if err != nil {
		panic(err)
	}
	if s != nil {
		if err := s.Persist(ctx, b); err != nil {
			panic(err)
		}
	}
	return b
}

func mustPersistCommit(ctx context.Context, s object.Persister, format object.Format, msg string, parents ...object.Commit) object.Commit {
	blob := mustPersistBlob(ctx, s, format, "payload:"+msg)
	entry, err := object.NewEntry("README.md", object.ModeRegular, blob)
	if err != nil {
		panic(err)
	}
	tree, err := object.NewTree(ctx, format, []object.Entry{entry})
	if err != nil {
		panic(err)
	}
	commit, err := object.NewCommit(ctx, format, object.CommitSpec{
		Tree:      tree,
		Parents:   parents,
		Author:    sampleIdent(1700000000),
		Committer: sampleIdent(1700000000),
		Message:   object.NewStringContent(msg + "\n"),
	})
	if err != nil {
		panic(err)
	}
	if s != nil {
		if err := s.Persist(ctx, commit); err != nil {
			panic(err)
		}
	}
	return commit
}

func mustBuildIndexedPack(ctx context.Context, src object.Reader, ids ...object.ID) ([]byte, []pack.IndexEntry, object.ID) {
	res, err := pack.WriteSplit(ctx, src, ids, pack.DefaultWriteOptions())
	if err != nil {
		panic(err)
	}
	p := res.Packs[0]
	idx := make([]pack.IndexEntry, len(p.Entries))
	for i, e := range p.Entries {
		idx[i] = pack.IndexEntry{ID: e.ID, Offset: e.Offset, CRC32: e.CRC32, HasCRC32: true}
	}
	return p.PackBytes, idx, p.PackChecksum
}

func mustBuildPackBytes(ctx context.Context, src object.Reader, ids ...object.ID) []byte {
	raw, _, _ := mustBuildIndexedPack(ctx, src, ids...)
	return raw
}

type memObjRecord struct {
	kind object.Kind
	data []byte
}

type memObjStore struct {
	mu      sync.RWMutex
	format  object.Format
	objects map[object.ID]memObjRecord
	readErr error
	hasErr  error
}

var (
	_ object.Store   = (*memObjStore)(nil)
	_ object.Deleter = (*memObjStore)(nil)
)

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
	hErr := s.hasErr
	_, ok := s.objects[id]
	s.mu.RUnlock()
	if hErr != nil {
		return false, hErr
	}
	return ok, nil
}

func (s *memObjStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return nil, err
	}
	s.mu.RLock()
	rErr := s.readErr
	rec, ok := s.objects[id]
	s.mu.RUnlock()
	if rErr != nil {
		return nil, rErr
	}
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
	for _, o := range objs {
		if o == nil {
			panic("memObjStore: nil object.Object in Persist")
		}
		if !o.Format().Valid() {
			return &object.InvalidIDError{Format: o.Format()}
		}
		if o.Format() != s.format {
			return &object.FormatMismatchError{Expected: s.format, Actual: o.Format(), ID: o.ID()}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	type staged struct {
		id   object.ID
		kind object.Kind
		data []byte
	}
	var batch []staged
	seen := make(map[object.ID]bool)
	var collect func(obj object.Object, isRoot bool) error
	collect = func(obj object.Object, isRoot bool) error {
		id := obj.ID()
		if seen[id] {
			return nil
		}
		held, err := s.Has(ctx, id)
		if err != nil {
			return err
		}
		if held {
			seen[id] = true
			return nil
		}
		seen[id] = true
		if object.HasBoundLinks(obj) {
			switch typed := obj.(type) {
			case object.Tree:
				entries, eErr := typed.Entries(ctx)
				if eErr != nil && (isRoot || object.HasInMemoryPayload(obj)) {
					return eErr
				}
				for _, e := range entries {
					if child, ok := e.Object(); ok && child != nil {
						if err := collect(child, false); err != nil {
							return err
						}
					}
				}
			case object.Commit:
				tree, tErr := typed.Tree(ctx)
				if tErr == nil && tree != nil {
					if err := collect(tree, false); err != nil {
						return err
					}
				} else if tErr != nil && (isRoot || object.HasInMemoryPayload(obj)) {
					return tErr
				}
				parents, pErr := typed.Parents(ctx)
				if pErr == nil {
					for _, p := range parents {
						if p != nil {
							if err := collect(p, false); err != nil {
								return err
							}
						}
					}
				}
			case object.Tag:
				target, tErr := typed.Target(ctx)
				if tErr == nil && target != nil {
					if err := collect(target, false); err != nil {
						return err
					}
				}
			}
		}
		data, rErr := object.ReadAll(ctx, obj)
		if rErr != nil {
			if !isRoot && !object.HasInMemoryPayload(obj) && errors.Is(rErr, object.ErrNotFound) {
				return nil
			}
			return rErr
		}
		computed, cErr := object.ComputeID(ctx, s.format, obj.Kind(), object.NewBytesContent(data))
		if cErr != nil {
			return cErr
		}
		if computed != id {
			return &object.CorruptError{ID: id, Detail: "digest mismatch"}
		}
		batch = append(batch, staged{id: id, kind: obj.Kind(), data: bytes.Clone(data)})
		return nil
	}

	for _, root := range objs {
		if err := collect(root, true); err != nil {
			return err
		}
	}
	s.mu.Lock()
	for _, st := range batch {
		s.objects[st.id] = memObjRecord{kind: st.kind, data: st.data}
	}
	s.mu.Unlock()
	return nil
}

func (s *memObjStore) Delete(ctx context.Context, ids ...object.ID) error {
	for _, id := range ids {
		if err := object.ValidateLookupID(s.format, id); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	for _, id := range ids {
		delete(s.objects, id)
	}
	s.mu.Unlock()
	return nil
}

type memRefShared struct {
	mu                  sync.RWMutex
	format              object.Format
	refs                map[string]reference.Value
	broken              map[string]string
	extraRoots          []object.ID
	declaredWT          bool
	declaredWTErr       error
	lookupErr           error
	eachErr             error
	onBeforeUpdateWrite func()
}

type memRefBrick struct {
	shared    *memRefShared
	validator reference.Validator
}

var (
	_ reference.Store                    = (*memRefBrick)(nil)
	_ reference.PropertyReporter         = (*memRefBrick)(nil)
	_ reference.ValidatorBindable        = (*memRefBrick)(nil)
	_ reference.ValidatorReporter        = (*memRefBrick)(nil)
	_ reference.RawViewProvider          = (*memRefBrick)(nil)
	_ reference.StoreIdentityReporter    = (*memRefBrick)(nil)
	_ reference.ExtraRootSource          = (*memRefBrick)(nil)
	_ repository.WorktreeStorageReporter = (*memRefBrick)(nil)
)

func newMemRefBrick(format object.Format) *memRefBrick {
	return &memRefBrick{
		shared: &memRefShared{
			format: format,
			refs:   make(map[string]reference.Value),
			broken: make(map[string]string),
		},
	}
}

func (b *memRefBrick) Format() object.Format { return b.shared.format }

func (b *memRefBrick) Properties() reference.StoreProperties {
	return reference.StoreProperties{
		AtomicScope:  reference.AtomicWholeStore,
		ScanSnapshot: true,
	}
}

func (b *memRefBrick) Validator() reference.Validator { return b.validator }

func (b *memRefBrick) WithValidator(v reference.Validator) reference.Store {
	return &memRefBrick{shared: b.shared, validator: v}
}

func (b *memRefBrick) RawStore() reference.Store {
	return &memRefBrick{shared: b.shared, validator: nil}
}

func (b *memRefBrick) StoreIdentity() reference.StoreID { return reference.StoreIDFrom(b.shared) }

func (b *memRefBrick) HasDeclaredWorktrees() (bool, error) {
	b.shared.mu.RLock()
	defer b.shared.mu.RUnlock()
	return b.shared.declaredWT, b.shared.declaredWTErr
}

func (b *memRefBrick) ExtraRoots(ctx context.Context) ([]object.ID, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.shared.mu.RLock()
	defer b.shared.mu.RUnlock()
	return slices.Clone(b.shared.extraRoots), nil
}

func (b *memRefBrick) setDirect(name reference.Name, id object.ID) {
	b.shared.mu.Lock()
	b.shared.refs[name.String()] = reference.MustDirect(id)
	b.shared.mu.Unlock()
}

func (b *memRefBrick) setSymbolic(name, target reference.Name) {
	b.shared.mu.Lock()
	b.shared.refs[name.String()] = reference.MustSymbolic(target)
	b.shared.mu.Unlock()
}

func (b *memRefBrick) setBroken(rawName, detail string) {
	b.shared.mu.Lock()
	b.shared.broken[rawName] = detail
	b.shared.mu.Unlock()
}

func (b *memRefBrick) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if b.validator != nil {
		return reference.LookupValidated(ctx, b.RawStore(), b.validator, name)
	}
	if _, err := reference.NewName(name.String()); err != nil {
		return reference.Value{}, err
	}
	if err := ctx.Err(); err != nil {
		return reference.Value{}, err
	}
	b.shared.mu.RLock()
	defer b.shared.mu.RUnlock()
	if b.shared.lookupErr != nil {
		return reference.Value{}, b.shared.lookupErr
	}
	if detail, isBroken := b.shared.broken[name.String()]; isBroken {
		return reference.Value{}, &reference.CorruptError{Location: name.String(), Detail: detail}
	}
	v, ok := b.shared.refs[name.String()]
	if !ok {
		return reference.Value{}, &reference.NotExistError{Name: name}
	}
	return v, nil
}

func (b *memRefBrick) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if b.validator != nil {
		return reference.EachValidated(ctx, b.RawStore(), b.validator, prefix, fn)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	b.shared.mu.RLock()
	if b.shared.eachErr != nil {
		e := b.shared.eachErr
		b.shared.mu.RUnlock()
		return e
	}
	var names []string
	vals := make(map[string]reference.Value, len(b.shared.refs))
	for k, v := range b.shared.refs {
		if strings.HasPrefix(k, prefix) {
			names = append(names, k)
			vals[k] = v
		}
	}
	broken := make(map[string]string, len(b.shared.broken))
	for k, d := range b.shared.broken {
		if strings.HasPrefix(k, prefix) {
			names = append(names, k)
			broken[k] = d
		}
	}
	b.shared.mu.RUnlock()
	slices.Sort(names)
	names = slices.Compact(names)
	for _, raw := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		if detail, isBroken := broken[raw]; isBroken {
			if err := fn(reference.Ref{Name: raw, Broken: true, BrokenDetail: detail}); err != nil {
				return err
			}
			continue
		}
		n, _ := reference.NewName(raw)
		if err := fn(reference.Ref{Name: raw, ValidName: n, Value: vals[raw]}); err != nil {
			return err
		}
	}
	return nil
}

func (b *memRefBrick) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	isBrokenProbe := func(raw string) (bool, error) {
		b.shared.mu.RLock()
		_, isBroken := b.shared.broken[raw]
		b.shared.mu.RUnlock()
		return isBroken, nil
	}
	if err := reference.ValidateBatchOperandNames(context.WithoutCancel(ctx), batch.Updates, b.validator, isBrokenProbe); err != nil {
		return reference.BatchResult{}, err
	}
	if !batch.Partial || ctx.Err() != nil {
		for i, u := range batch.Updates {
			if err := reference.CheckBatchNewValue(context.WithoutCancel(ctx), b.shared.format, u, reference.Name{}, false, true, i, nil); err != nil {
				return reference.BatchResult{}, err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return reference.BatchResult{}, err
	}

	var sess *reference.TransactionSession
	sess, ctx = reference.EnsureTransactionSession(ctx, batch)
	if prepRes, prepErr := sess.Preparing(ctx, "Update"); prepErr != nil {
		return prepRes, prepErr
	}

	b.shared.mu.Lock()
	locked := true
	release := func() {
		if locked {
			locked = false
			b.shared.mu.Unlock()
		}
	}
	defer release()

	if b.shared.onBeforeUpdateWrite != nil {
		b.shared.onBeforeUpdateWrite()
	}

	existing := make(map[string]reference.SnapshotEntry, len(b.shared.refs)+len(b.shared.broken))
	for k, v := range b.shared.refs {
		existing[k] = reference.SnapshotEntry{
			Value:            v,
			ExcludedFromEach: !reference.IncludeInScan(b.validator, k),
		}
	}
	for k, d := range b.shared.broken {
		existing[k] = reference.SnapshotEntry{
			Broken:           true,
			BrokenDetail:     d,
			ExcludedFromEach: !reference.IncludeInScan(b.validator, k),
		}
	}

	planned, planErr := reference.PlanBatch(ctx, b.shared.format, b.Properties(), existing, batch, b.validator)
	if planErr != nil {
		release()
		noteErr := sess.AbortInitial(ctx)
		return reference.BatchResult{Profile: planned.Profile, NotificationErr: noteErr}, planErr
	}

	var locks []string
	for _, out := range planned.Outcomes {
		if out.Applied {
			locks = append(locks, out.Target.String())
		}
	}
	if prepRes, prepErr := sess.Prepared(ctx, planned.TxUpdates, locks, nil, "Update", release); prepErr != nil {
		prepRes.Profile = planned.Profile
		return prepRes, prepErr
	}

	for _, out := range planned.Outcomes {
		if !out.Applied {
			continue
		}
		tStr := out.Target.String()
		switch out.Update.New.Kind() {
		case reference.UpdateSet:
			delete(b.shared.broken, tStr)
			b.shared.refs[tStr] = out.Update.New.Value()
		case reference.UpdateDelete:
			delete(b.shared.broken, tStr)
			delete(b.shared.refs, tStr)
		}
	}
	release()
	noteErr := sess.Commit(ctx, planned.TxUpdates)
	return reference.BatchResult{
		Profile:         planned.Profile,
		Outcomes:        planned.Outcomes,
		Effects:         planned.Effects,
		NotificationErr: noteErr,
	}, nil
}

type memLogBackend struct {
	mu        sync.RWMutex
	props     reflog.Properties
	histories map[reference.Name][]reflog.Entry
}

func newMemLogBackend(props reflog.Properties) *memLogBackend {
	return &memLogBackend{
		props:     props,
		histories: make(map[reference.Name][]reflog.Entry),
	}
}

func (l *memLogBackend) ReflogProperties() reflog.Properties {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.props
}

func (l *memLogBackend) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	return slices.Clone(l.histories[name]), nil
}

func (l *memLogBackend) HasHistory(ctx context.Context, name reference.Name) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	_, ok := l.histories[name]
	return ok, nil
}

func (l *memLogBackend) HistoryNames(ctx context.Context) ([]reference.Name, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	l.mu.RLock()
	names := make([]reference.Name, 0, len(l.histories))
	for k := range l.histories {
		names = append(names, k)
	}
	l.mu.RUnlock()
	slices.SortFunc(names, reference.Compare)
	return names, nil
}

func (l *memLogBackend) SetHistory(ctx context.Context, name reference.Name, newestFirst []reflog.Entry, exists bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !exists {
		delete(l.histories, name)
		return nil
	}
	l.histories[name] = slices.Clone(newestFirst)
	return nil
}

func newMemRefStoreWithLog(format object.Format) (reference.Store, *memRefBrick, *memLogBackend) {
	head := reference.MustNewName("HEAD")
	brick := newMemRefBrick(format)
	logBack := newMemLogBackend(reflog.Properties{
		Retention:     reflog.RetentionDeletedOnRefDelete,
		TrackedSymref: head,
	})
	return reflog.AttachWithOptions(brick, logBack, reflog.AttachOptions{LockTimeout: -1}), brick, logBack
}

func privateRefMatcher() pattern.Matcher {
	return pattern.Func(func(raw string) bool {
		if raw == "HEAD" || raw == "ORIG_HEAD" || raw == "CHERRY_PICK_HEAD" || raw == "MERGE_HEAD" {
			return true
		}
		return strings.HasPrefix(raw, "refs/worktree/") ||
			strings.HasPrefix(raw, "refs/bisect/") ||
			strings.HasPrefix(raw, "refs/rewritten/")
	})
}

func newLinkedWorktreeRefStore(format object.Format, shared reference.Store) (reference.Store, *memRefBrick, *memLogBackend) {
	privStore, privBrick, privLog := newMemRefStoreWithLog(format)
	part := partition.New(shared, partition.Options{
		Private:      privStore,
		PrivateNames: privateRefMatcher(),
	})
	return part, privBrick, privLog
}

type memWorktreeRegistry struct {
	mu        sync.RWMutex
	main      *worktree.Worktree
	linked    []*worktree.Worktree
	mainErr   error
	linkedErr error
}

var _ repository.WorktreeRegistry = (*memWorktreeRegistry)(nil)

func (r *memWorktreeRegistry) MainWorktree(ctx context.Context) (*worktree.Worktree, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.mainErr != nil {
		return nil, r.mainErr
	}
	return r.main, nil
}

func (r *memWorktreeRegistry) LinkedWorktrees(ctx context.Context) ([]*worktree.Worktree, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.linkedErr != nil {
		return nil, r.linkedErr
	}
	return slices.Clone(r.linked), nil
}

type memIdxStore struct {
	mu     sync.Mutex
	format object.Format
	snap   index.Snapshot
}

var _ index.Store = (*memIdxStore)(nil)

func newMemIdxStore(format object.Format, idx *index.Index, present bool) *memIdxStore {
	var cloned *index.Index
	if idx != nil {
		cloned = idx.Clone()
	}
	return &memIdxStore{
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
	s.snap = index.Snapshot{Index: next.Clone(), Present: true}
	return index.Snapshot{Index: s.snap.Index.Clone(), Present: true}, nil
}

type memIdxLease struct {
	store *memIdxStore
	snap  index.Snapshot
}

func (l *memIdxLease) Snapshot() index.Snapshot { return l.snap }

func (l *memIdxLease) Commit(ctx context.Context, next *index.Index) (index.Snapshot, error) {
	return l.store.ReplaceIndex(ctx, l.snap, next)
}

func (l *memIdxLease) Rollback() error { return nil }

func (s *memIdxStore) LockIndex(ctx context.Context, _ time.Duration) (index.Lease, error) {
	snap, err := s.ReadIndex(ctx)
	if err != nil {
		return nil, err
	}
	return &memIdxLease{store: s, snap: snap}, nil
}

func (s *memIdxStore) Close() error { return nil }

func mustOpenWorktree(
	objs object.Store,
	refs reference.Store,
	id, path string,
	idx *index.Index,
	state worktree.StateSource,
) *worktree.Worktree {
	ws, err := worktree.NewTreeWorkspace(objs.Format(), nil, objs)
	if err != nil {
		panic(err)
	}
	var idxStore index.Store
	if idx != nil {
		idxStore = newMemIdxStore(objs.Format(), idx, true)
	}
	wt, err := worktree.OpenWithOptions(objs, refs, ws, idxStore, worktree.Options{
		ID:      id,
		Path:    path,
		HeadRef: reference.MustNewName("HEAD"),
		State:   state,
	})
	if err != nil {
		panic(err)
	}
	return wt
}

func branchCommitKindRule(target reference.Name) (object.Kind, bool) {
	if strings.HasPrefix(target.String(), "refs/heads/") {
		return object.KindCommit, true
	}
	return 0, false
}

type memShallowPackObjStore struct {
	*memObjStore
	mu             sync.Mutex
	boundary       []object.ID
	publishedPacks int
}

var (
	_ shallow.Store             = (*memShallowPackObjStore)(nil)
	_ pack.IndexedPackPublisher = (*memShallowPackObjStore)(nil)
)

func newMemShallowPackObjStore(format object.Format) *memShallowPackObjStore {
	return &memShallowPackObjStore{
		memObjStore: newMemObjStore(format),
	}
}

func (s *memShallowPackObjStore) ShallowBoundary(ctx context.Context) ([]object.ID, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.boundary), nil
}

func (s *memShallowPackObjStore) ChangeShallow(ctx context.Context, opts shallow.ChangeOptions) (shallow.ChangeResult, error) {
	if err := shallow.AdmitChangeOptions(ctx, s.Format(), opts); err != nil {
		return shallow.ChangeResult{}, err
	}
	if len(opts.Objects) > 0 {
		if err := s.Persist(ctx, opts.Objects...); err != nil {
			return shallow.ChangeResult{}, err
		}
	}
	if opts.Persist != nil {
		if err := opts.Persist(ctx, s.memObjStore); err != nil {
			return shallow.ChangeResult{}, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := slices.Clone(s.boundary)
	s.boundary = object.NormalizeIDSet(opts.Replacement)
	return shallow.ChangeResult{
		Previous: prev,
		Boundary: slices.Clone(s.boundary),
	}, nil
}

func (s *memShallowPackObjStore) PublishPack(
	ctx context.Context,
	packBytes []byte,
	idxEntries []pack.IndexEntry,
	packChecksum object.ID,
	_ pack.PublishOptions,
) (string, error) {
	if !packChecksum.IsSet() || !packChecksum.Format().Valid() {
		return "", &object.InvalidIDError{Format: packChecksum.Format()}
	}
	ingRes, err := pack.Ingest(ctx, s.Format(), bytes.NewReader(packBytes), pack.IngestOptions{
		Store:         s.memObjStore,
		RecordEntries: true,
	})
	if err != nil {
		return "", err
	}
	if packChecksum != ingRes.PackChecksum || !pack.IndexEntriesMatchReceived(idxEntries, ingRes.Entries) {
		return "", &pack.InvalidError{Reason: "checksum or index mismatch"}
	}
	s.mu.Lock()
	s.publishedPacks++
	n := s.publishedPacks
	s.mu.Unlock()
	return "pack-" + string(rune('0'+n)), nil
}
