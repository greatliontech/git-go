package statefiles_test

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/greatliontech/git-go/merge/statefiles"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

type memNode struct {
	kind    statefiles.EntryKind
	content []byte
}

type memStateTree struct {
	nodes     map[string]memNode
	failPaths map[string]error
	heldLocks map[string]bool
	writeLog  []string
	calls     int
}

func newMemStateTree() *memStateTree {
	return &memStateTree{
		nodes: map[string]memNode{
			".": {kind: statefiles.EntryDir},
		},
		failPaths: make(map[string]error),
		heldLocks: make(map[string]bool),
	}
}

func cleanRelPath(p string) string {
	p = strings.TrimPrefix(p, "./")
	p = strings.TrimSuffix(p, "/")
	if p == "" {
		return "."
	}
	return p
}

func (t *memStateTree) ensureParentDirs(p string) {
	for {
		idx := strings.LastIndexByte(p, '/')
		if idx <= 0 {
			break
		}
		p = p[:idx]
		if _, exists := t.nodes[p]; !exists {
			t.nodes[p] = memNode{kind: statefiles.EntryDir}
		}
	}
}

func (t *memStateTree) putFile(path string, content string) {
	t.putBytes(path, []byte(content))
}

func (t *memStateTree) putBytes(path string, content []byte) {
	p := cleanRelPath(path)
	t.ensureParentDirs(p)
	t.nodes[p] = memNode{
		kind:    statefiles.EntryRegular,
		content: bytes.Clone(content),
	}
}

func (t *memStateTree) putDir(path string) {
	p := cleanRelPath(path)
	t.ensureParentDirs(p)
	t.nodes[p] = memNode{kind: statefiles.EntryDir}
}

func (t *memStateTree) putKind(path string, kind statefiles.EntryKind) {
	p := cleanRelPath(path)
	t.ensureParentDirs(p)
	t.nodes[p] = memNode{kind: kind}
}

func (t *memStateTree) failOn(path string, err error) {
	t.failPaths[cleanRelPath(path)] = err
}

func baseName(p string) string {
	if idx := strings.LastIndexByte(p, '/'); idx >= 0 {
		return p[idx+1:]
	}
	return p
}

func (t *memStateTree) Lstat(_ context.Context, path string) (statefiles.EntryInfo, error) {
	t.calls++
	p := cleanRelPath(path)
	if err, ok := t.failPaths[p]; ok {
		return statefiles.EntryInfo{}, err
	}
	n, ok := t.nodes[p]
	if !ok {
		return statefiles.EntryInfo{}, fmt.Errorf("%s: %w", path, statefiles.ErrNoEntry)
	}
	return statefiles.EntryInfo{
		Name: baseName(p),
		Kind: n.kind,
		Size: int64(len(n.content)),
	}, nil
}

func (t *memStateTree) ReadFile(_ context.Context, path string) ([]byte, error) {
	t.calls++
	p := cleanRelPath(path)
	if err, ok := t.failPaths[p]; ok {
		return nil, err
	}
	n, ok := t.nodes[p]
	if !ok {
		return nil, fmt.Errorf("%s: %w", path, statefiles.ErrNoEntry)
	}
	if n.kind != statefiles.EntryRegular {
		return nil, fmt.Errorf("%s is %s, not regular file", path, n.kind)
	}
	return bytes.Clone(n.content), nil
}

func (t *memStateTree) ReadDir(_ context.Context, path string) ([]statefiles.EntryInfo, error) {
	t.calls++
	p := cleanRelPath(path)
	if err, ok := t.failPaths[p]; ok {
		return nil, err
	}
	n, ok := t.nodes[p]
	if !ok {
		return nil, fmt.Errorf("%s: %w", path, statefiles.ErrNoEntry)
	}
	if n.kind != statefiles.EntryDir {
		return nil, fmt.Errorf("%s is %s, not directory", path, n.kind)
	}
	prefix := p + "/"
	if p == "." {
		prefix = ""
	}
	var out []statefiles.EntryInfo
	for k, child := range t.nodes {
		if k == "." || !strings.HasPrefix(k, prefix) {
			continue
		}
		rem := strings.TrimPrefix(k, prefix)
		if rem == "" || strings.IndexByte(rem, '/') >= 0 {
			continue
		}
		out = append(out, statefiles.EntryInfo{
			Name: rem,
			Kind: child.kind,
			Size: int64(len(child.content)),
		})
	}
	slices.SortFunc(out, func(a, b statefiles.EntryInfo) int {
		return strings.Compare(a.Name, b.Name)
	})
	return out, nil
}

type memStateLock struct {
	tree     *memStateTree
	target   string
	lockPath string
	buf      bytes.Buffer
	closed   bool
}

func (l *memStateLock) Write(p []byte) (int, error) {
	return l.buf.Write(p)
}

func (l *memStateLock) Commit(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !l.closed {
		l.closed = true
		delete(l.tree.heldLocks, l.lockPath)
		delete(l.tree.nodes, l.lockPath)
	}
	l.tree.putBytes(l.target, l.buf.Bytes())
	l.tree.writeLog = append(l.tree.writeLog, "commit:"+l.target)
	return nil
}

func (l *memStateLock) Rollback() error {
	if !l.closed {
		l.closed = true
		delete(l.tree.heldLocks, l.lockPath)
		delete(l.tree.nodes, l.lockPath)
	}
	return nil
}

func (t *memStateTree) WriteFileAtomic(ctx context.Context, path string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p := cleanRelPath(path)
	if err, ok := t.failPaths[p]; ok {
		return err
	}
	t.putBytes(p, data)
	t.writeLog = append(t.writeLog, "write:"+p)
	return nil
}

func (t *memStateTree) AcquireLock(ctx context.Context, targetPath string, _ time.Duration) (statefiles.StateLock, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p := cleanRelPath(targetPath)
	lp := p + ".lock"
	if err, ok := t.failPaths[lp]; ok {
		return nil, err
	}
	if t.heldLocks[lp] {
		return nil, &statefiles.LockHeldError{Path: lp}
	}
	t.heldLocks[lp] = true
	t.putBytes(lp, nil)
	t.writeLog = append(t.writeLog, "lock:"+lp)
	return &memStateLock{tree: t, target: p, lockPath: lp}, nil
}

func (t *memStateTree) MkdirAll(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p := cleanRelPath(path)
	if err, ok := t.failPaths[p]; ok {
		return err
	}
	t.putDir(p)
	t.writeLog = append(t.writeLog, "mkdir:"+p)
	return nil
}

func (t *memStateTree) RemoveFile(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p := cleanRelPath(path)
	if err, ok := t.failPaths[p]; ok {
		return err
	}
	n, ok := t.nodes[p]
	if !ok {
		return fmt.Errorf("%s: %w", path, statefiles.ErrNoEntry)
	}
	if n.kind == statefiles.EntryDir {
		return fmt.Errorf("%s is a directory", path)
	}
	delete(t.nodes, p)
	t.writeLog = append(t.writeLog, "rm:"+p)
	return nil
}

func (t *memStateTree) RemoveDirAll(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p := cleanRelPath(path)
	if err, ok := t.failPaths[p]; ok {
		return err
	}
	if p == "." {
		return fmt.Errorf("refusing RemoveDirAll(\".\")")
	}
	prefix := p + "/"
	for k := range t.nodes {
		if k == p || strings.HasPrefix(k, prefix) {
			delete(t.nodes, k)
		}
	}
	t.writeLog = append(t.writeLog, "rmdir:"+p)
	return nil
}

func (t *memStateTree) SyncDir(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p := cleanRelPath(path)
	if err, ok := t.failPaths[p]; ok {
		return err
	}
	t.writeLog = append(t.writeLog, "sync:"+p)
	return nil
}

type memRefStore struct {
	format    object.Format
	refs      map[string]reference.Value
	failNames map[string]error
	validator reference.Validator
	calls     int
}

func newMemRefStore(format object.Format) *memRefStore {
	return &memRefStore{
		format:    format,
		refs:      make(map[string]reference.Value),
		failNames: make(map[string]error),
	}
}

func (s *memRefStore) Format() object.Format { return s.format }

func (s *memRefStore) putDirect(name string, id object.ID) {
	s.refs[name] = reference.MustDirect(id)
}

func (s *memRefStore) putSymbolic(name, target string) {
	s.refs[name] = reference.MustSymbolic(reference.MustNewName(target))
}

func (s *memRefStore) failLookup(name string, err error) {
	s.failNames[name] = err
}

func (s *memRefStore) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	s.calls++
	if s.validator != nil {
		if err := s.validator.Validate(ctx, reference.ValidationRequest{
			Op:           reference.ValidateOpLookup,
			OriginalName: name,
		}); err != nil {
			return reference.Value{}, err
		}
	}
	if err, ok := s.failNames[name.String()]; ok {
		return reference.Value{}, err
	}
	v, ok := s.refs[name.String()]
	if !ok {
		return reference.Value{}, &reference.NotExistError{Name: name}
	}
	return v, nil
}

func (s *memRefStore) Each(_ context.Context, prefix string, fn func(reference.Ref) error) error {
	var names []string
	for k := range s.refs {
		if strings.HasPrefix(k, prefix) {
			names = append(names, k)
		}
	}
	slices.Sort(names)
	for _, k := range names {
		if err := fn(reference.Ref{
			Name:      k,
			ValidName: reference.RawName(k),
			Value:     s.refs[k],
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *memRefStore) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	if err := ctx.Err(); err != nil {
		return reference.BatchResult{}, err
	}
	outcomes := make([]reference.UpdateOutcome, len(batch.Updates))
	for i, u := range batch.Updates {
		nameStr := u.Name.String()
		if err, ok := s.failNames[nameStr]; ok {
			return reference.BatchResult{}, err
		}
		targetName := u.Name
		if !u.NoDeref {
			if existing, ok := s.refs[nameStr]; ok && existing.IsSymbolic() {
				targetName = existing.Target()
			}
		}
		switch u.New.Kind() {
		case reference.UpdateSet:
			s.refs[targetName.String()] = u.New.Value()
		case reference.UpdateDelete:
			delete(s.refs, targetName.String())
		}
		outcomes[i] = reference.UpdateOutcome{
			Update:  u,
			Target:  targetName,
			Applied: true,
		}
	}
	return reference.BatchResult{Outcomes: outcomes}, nil
}

func (s *memRefStore) WithValidator(v reference.Validator) reference.Store {
	cp := *s
	cp.validator = v
	return &cp
}

func (s *memRefStore) RawStore() reference.Store {
	if s.validator == nil {
		return s
	}
	cp := *s
	cp.validator = nil
	return &cp
}

func testID(format object.Format, seed byte) object.ID {
	raw := make([]byte, format.RawSize())
	for i := range raw {
		raw[i] = seed + byte(i)
	}
	if seed == 0 {
		raw[0] = 1
	}
	id, err := object.IDFromRawBytes(format, raw)
	if err != nil {
		panic(err)
	}
	return id
}

func idLine(id object.ID) string {
	return id.String() + "\n"
}
