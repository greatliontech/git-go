package merge_test

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/worktree"
)

type memObjRecord struct {
	kind object.Kind
	data []byte
}

type memObjStore struct {
	mu          sync.RWMutex
	format      object.Format
	objects     map[object.ID]memObjRecord
	readErr     error
	hasErr      error
	persistErr  error
	writeCount  int
	batchCalls  int
	batchSeenID []object.ID
}

var _ object.Store = (*memObjStore)(nil)

func newMemObjStore(format object.Format) *memObjStore {
	return &memObjStore{
		format:  format,
		objects: make(map[object.ID]memObjRecord),
	}
}

func (s *memObjStore) Format() object.Format { return s.format }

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
	s.mu.RLock()
	ids := slices.Collect(maps.Keys(s.objects))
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
	s.mu.RLock()
	pErr := s.persistErr
	s.mu.RUnlock()
	if pErr != nil {
		return pErr
	}

	type staged struct {
		id   object.ID
		kind object.Kind
		data []byte
	}
	var batch []staged
	seen := make(map[object.ID]struct{})

	var collect func(obj object.Object, isRoot bool) error
	collect = func(obj object.Object, isRoot bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		id := obj.ID()
		if _, ok := seen[id]; ok {
			return nil
		}
		seen[id] = struct{}{}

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
				tr, tErr := typed.Tree(ctx)
				if tErr == nil && tr != nil {
					if err := collect(tr, false); err != nil {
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

		s.mu.RLock()
		_, held := s.objects[id]
		s.mu.RUnlock()
		if held && !isRoot {
			return nil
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
	s.writeCount += len(batch)
	for _, st := range batch {
		s.objects[st.id] = memObjRecord{kind: st.kind, data: st.data}
	}
	s.mu.Unlock()
	return nil
}

func (s *memObjStore) writes() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.writeCount
}

func (s *memObjStore) putRaw(id object.ID, kind object.Kind, data []byte) {
	s.mu.Lock()
	s.objects[id] = memObjRecord{kind: kind, data: bytes.Clone(data)}
	s.mu.Unlock()
}

type memRefShared struct {
	mu        sync.RWMutex
	format    object.Format
	refs      map[string]reference.Value
	lookupErr error
	updateErr error
}

type memRefBrick struct {
	shared    *memRefShared
	validator reference.Validator
}

var (
	_ reference.Store                 = (*memRefBrick)(nil)
	_ reference.PropertyReporter      = (*memRefBrick)(nil)
	_ reference.ValidatorBindable     = (*memRefBrick)(nil)
	_ reference.ValidatorReporter     = (*memRefBrick)(nil)
	_ reference.RawViewProvider       = (*memRefBrick)(nil)
	_ reference.StoreIdentityReporter = (*memRefBrick)(nil)
)

func newMemRefBrick(format object.Format) *memRefBrick {
	return &memRefBrick{
		shared: &memRefShared{
			format: format,
			refs:   make(map[string]reference.Value),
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

func (b *memRefBrick) setDirect(name string, id object.ID) {
	b.shared.mu.Lock()
	b.shared.refs[name] = reference.MustDirect(id)
	b.shared.mu.Unlock()
}

func (b *memRefBrick) setSymbolic(name, target string) {
	b.shared.mu.Lock()
	b.shared.refs[name] = reference.MustSymbolic(reference.MustNewName(target))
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
	var names []string
	vals := make(map[string]reference.Value, len(b.shared.refs))
	for k, v := range b.shared.refs {
		if strings.HasPrefix(k, prefix) {
			names = append(names, k)
			vals[k] = v
		}
	}
	b.shared.mu.RUnlock()
	slices.Sort(names)
	for _, raw := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, _ := reference.NewName(raw)
		if err := fn(reference.Ref{Name: raw, ValidName: n, Value: vals[raw]}); err != nil {
			return err
		}
	}
	return nil
}

func (b *memRefBrick) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	noBroken := func(string) (bool, error) { return false, nil }
	if err := reference.ValidateBatchOperandNames(context.WithoutCancel(ctx), batch.Updates, b.validator, noBroken); err != nil {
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
	b.shared.mu.RLock()
	uErr := b.shared.updateErr
	b.shared.mu.RUnlock()
	if uErr != nil {
		return reference.BatchResult{}, uErr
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

	existing := make(map[string]reference.SnapshotEntry, len(b.shared.refs))
	for k, v := range b.shared.refs {
		existing[k] = reference.SnapshotEntry{
			Value:            v,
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
			b.shared.refs[tStr] = out.Update.New.Value()
		case reference.UpdateDelete:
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

func newMemLogBackend() *memLogBackend {
	head := reference.MustNewName("HEAD")
	return &memLogBackend{
		props: reflog.Properties{
			Retention:     reflog.RetentionDeletedOnRefDelete,
			TrackedSymref: head,
		},
		histories: make(map[reference.Name][]reflog.Entry),
	}
}

func (m *memLogBackend) ReflogProperties() reflog.Properties { return m.props }

func (m *memLogBackend) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return slices.Clone(m.histories[name]), nil
}

func (m *memLogBackend) HasHistory(ctx context.Context, name reference.Name) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.histories[name]
	return ok, nil
}

func (m *memLogBackend) HistoryNames(ctx context.Context) ([]reference.Name, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.RLock()
	out := slices.Collect(maps.Keys(m.histories))
	m.mu.RUnlock()
	slices.SortFunc(out, func(a, b reference.Name) int { return strings.Compare(a.String(), b.String()) })
	return out, nil
}

func (m *memLogBackend) SetHistory(ctx context.Context, name reference.Name, newestFirst []reflog.Entry, exists bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !exists {
		delete(m.histories, name)
		return nil
	}
	m.histories[name] = slices.Clone(newestFirst)
	return nil
}

func newMemRefStore(format object.Format) (reference.Store, *memRefBrick, *memLogBackend) {
	brick := newMemRefBrick(format)
	logBack := newMemLogBackend()
	return reflog.Attach(brick, logBack), brick, logBack
}

type fileSpec struct {
	mode    object.Mode
	content string
	gitlink object.ID
}

func regFile(content string) fileSpec {
	return fileSpec{mode: object.ModeRegular, content: content}
}

func execFile(content string) fileSpec {
	return fileSpec{mode: object.ModeExecutable, content: content}
}

func symlinkFile(target string) fileSpec {
	return fileSpec{mode: object.ModeSymlink, content: target}
}

func gitlinkSpec(id object.ID) fileSpec {
	return fileSpec{mode: object.ModeGitlink, gitlink: id}
}

func mustTreeFromFiles(ctx context.Context, s *memObjStore, files map[string]fileSpec) object.Tree {
	format := s.Format()
	type dirNode struct {
		files map[string]object.Entry
		dirs  map[string]*dirNode
	}
	root := &dirNode{
		files: make(map[string]object.Entry),
		dirs:  make(map[string]*dirNode),
	}

	paths := slices.Collect(maps.Keys(files))
	slices.Sort(paths)
	for _, p := range paths {
		spec := files[p]
		parts := strings.Split(p, "/")
		cur := root
		for _, dirComp := range parts[:len(parts)-1] {
			next := cur.dirs[dirComp]
			if next == nil {
				next = &dirNode{
					files: make(map[string]object.Entry),
					dirs:  make(map[string]*dirNode),
				}
				cur.dirs[dirComp] = next
			}
			cur = next
		}
		leafName := parts[len(parts)-1]
		if spec.mode == object.ModeGitlink {
			gl, err := object.NewGitlink(format, leafName, spec.gitlink)
			if err != nil {
				panic(err)
			}
			cur.files[leafName] = gl
		} else {
			blob, err := object.NewBlob(ctx, format, object.NewStringContent(spec.content))
			if err != nil {
				panic(err)
			}
			if err := s.Persist(ctx, blob); err != nil {
				panic(err)
			}
			entry, err := object.NewEntry(leafName, spec.mode, blob)
			if err != nil {
				panic(err)
			}
			cur.files[leafName] = entry
		}
	}

	var buildDir func(n *dirNode) object.Tree
	buildDir = func(n *dirNode) object.Tree {
		var entries []object.Entry
		for _, e := range n.files {
			entries = append(entries, e)
		}
		dirNames := slices.Collect(maps.Keys(n.dirs))
		slices.Sort(dirNames)
		for _, dn := range dirNames {
			sub := buildDir(n.dirs[dn])
			entry, err := object.NewEntry(dn, object.ModeDir, sub)
			if err != nil {
				panic(err)
			}
			entries = append(entries, entry)
		}
		tr, err := object.NewTree(ctx, format, entries)
		if err != nil {
			panic(err)
		}
		if err := s.Persist(ctx, tr); err != nil {
			panic(err)
		}
		return object.BindReader(tr, s).(object.Tree)
	}
	res := buildDir(root)
	s.mu.Lock()
	s.writeCount = 0
	s.mu.Unlock()
	return res
}

func readTreeFlat(ctx context.Context, tr object.Tree) (map[string]fileSpec, error) {
	out := make(map[string]fileSpec)
	if tr == nil {
		return out, nil
	}
	var walk func(prefix string, cur object.Tree) error
	walk = func(prefix string, cur object.Tree) error {
		entries, err := cur.Entries(ctx)
		if err != nil {
			return err
		}
		for _, e := range entries {
			full := e.Name()
			if prefix != "" {
				full = prefix + "/" + e.Name()
			}
			if e.Mode() == object.ModeDir {
				subObj, ok := e.Object()
				if !ok {
					return errors.New("unbound tree entry")
				}
				if err := walk(full, subObj.(object.Tree)); err != nil {
					return err
				}
				continue
			}
			if e.Mode() == object.ModeGitlink {
				out[full] = gitlinkSpec(e.TargetID())
				continue
			}
			bObj, ok := e.Object()
			if !ok {
				return errors.New("unbound blob entry")
			}
			data, err := object.ReadAll(ctx, bObj)
			if err != nil {
				return err
			}
			out[full] = fileSpec{mode: e.Mode(), content: string(data)}
		}
		return nil
	}
	if err := walk("", tr); err != nil {
		return nil, err
	}
	return out, nil
}

func testIdent(name, email string, sec int64) object.Identity {
	return object.Identity{
		Name:  name,
		Email: email,
		When:  object.RecordedTime{Seconds: sec, OffsetMinutes: 0},
	}
}

func mustCommit(
	ctx context.Context,
	s *memObjStore,
	tree object.Tree,
	parents []object.Commit,
	msg string,
	sec int64,
) object.Commit {
	c, err := object.NewCommit(ctx, s.Format(), object.CommitSpec{
		Tree:      tree,
		Parents:   parents,
		Author:    testIdent("Alice", "alice@example.com", sec),
		Committer: testIdent("Alice", "alice@example.com", sec),
		Message:   object.NewStringContent(msg),
	})
	if err != nil {
		panic(err)
	}
	if err := s.Persist(ctx, c); err != nil {
		panic(err)
	}
	s.mu.Lock()
	s.writeCount = 0
	s.mu.Unlock()
	return object.BindReader(c, s).(object.Commit)
}

func sampleID(format object.Format, fill byte) object.ID {
	raw := bytes.Repeat([]byte{fill}, format.RawSize())
	if fill == 0 {
		raw[0] = 1
	}
	id, err := object.IDFromRawBytes(format, raw)
	if err != nil {
		panic(err)
	}
	return id
}

type singleWorktreeRegistry struct {
	main *worktree.Worktree
}

func (r *singleWorktreeRegistry) MainWorktree(ctx context.Context) (*worktree.Worktree, error) {
	return r.main, ctx.Err()
}

func (r *singleWorktreeRegistry) LinkedWorktrees(ctx context.Context) ([]*worktree.Worktree, error) {
	return nil, ctx.Err()
}

func mustMainWorktree(objs object.Store, refs reference.Store, headRef reference.Name) *worktree.Worktree {
	ws, err := worktree.NewTreeWorkspace(objs.Format(), nil, objs)
	if err != nil {
		panic(err)
	}
	wt, err := worktree.OpenWithOptions(objs, refs, ws, nil, worktree.Options{
		Path:    "/repo",
		HeadRef: headRef,
	})
	if err != nil {
		panic(err)
	}
	return wt
}
