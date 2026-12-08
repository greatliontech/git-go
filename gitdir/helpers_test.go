package gitdir_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/gitdir"
	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	corepack "github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/partition"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/stores/object/loose"
	"github.com/greatliontech/git-go/stores/object/pack"
	"github.com/greatliontech/git-go/stores/reference/files"
)

type testMemStore struct {
	format object.Format
	objs   map[object.ID]object.Object
}

func newTestMemStore(format object.Format) *testMemStore {
	return &testMemStore{format: format, objs: make(map[object.ID]object.Object)}
}
func (s *testMemStore) Format() object.Format { return s.format }
func (s *testMemStore) Has(_ context.Context, id object.ID) (bool, error) {
	_, ok := s.objs[id]
	return ok, nil
}
func (s *testMemStore) Object(_ context.Context, id object.ID) (object.Object, error) {
	if o, ok := s.objs[id]; ok {
		return o, nil
	}
	return nil, &object.MissingObjectError{ID: id}
}
func (s *testMemStore) ResolvePrefix(_ context.Context, _ string) (object.ID, error) {
	return object.ID{}, &object.MissingObjectError{}
}
func (s *testMemStore) Each(_ context.Context, fn func(object.ID) error) error {
	for id := range s.objs {
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}
func (s *testMemStore) Persist(ctx context.Context, objs ...object.Object) error {
	batch, err := object.CollectPersistBatch(ctx, s.format, s, nil, objs...)
	if err != nil {
		return err
	}
	for _, e := range batch {
		o, err := object.NewLazyObject(e.Object.ID(), e.Kind, object.NewBytesContent(e.Data), s)
		if err != nil {
			return err
		}
		s.objs[e.Object.ID()] = o
	}
	return nil
}

type fakeCollidingObject struct {
	id     object.ID
	format object.Format
	kind   object.Kind
	object.Content
}

func (f *fakeCollidingObject) ID() object.ID         { return f.id }
func (f *fakeCollidingObject) Format() object.Format { return f.format }
func (f *fakeCollidingObject) Kind() object.Kind     { return f.kind }

func openTestObjects(t testing.TB, ctx context.Context, objectsDir string, format object.Format) (*gitdir.ObjectStore, error) {
	t.Helper()
	opts := gitdir.DefaultObjectOptions()
	opts.CreateDirs = true
	st, err := gitdir.OpenObjects(ctx, objectsDir, format, opts)
	if err == nil {
		t.Cleanup(func() { _ = st.Close() })
	}
	return st, err
}

func openTestObjectsWithOptions(t testing.TB, ctx context.Context, objectsDir string, format object.Format, opts gitdir.ObjectOptions) (*gitdir.ObjectStore, error) {
	t.Helper()
	opts.CreateDirs = true
	st, err := gitdir.OpenObjects(ctx, objectsDir, format, opts)
	if err == nil {
		t.Cleanup(func() { _ = st.Close() })
	}
	return st, err
}

func writeTestLooseFile(ctx context.Context, objectsDir string, id object.ID, kind object.Kind, payload []byte, modTime time.Time) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	ls, err := objloose.Open(context.Background(), objectsDir, id.Format(), objloose.Options{CreateDir: true})
	if err != nil {
		return "", err
	}
	if err := ls.WriteObject(ctx, id, kind, payload, modTime); err != nil {
		return "", err
	}
	return objloose.ObjectPath(objectsDir, id)
}

type fsManualClock struct {
	mu   sync.Mutex
	now  time.Time
	step time.Duration
}

func newFSManualClock(t0 time.Time) *fsManualClock {
	return &fsManualClock{now: t0, step: time.Second}
}

func (c *fsManualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fsManualClock) Step() time.Duration { return c.step }

func (c *fsManualClock) Advance(d time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	return c.now
}

func fsTestIdent() object.Identity {
	return object.Identity{
		Name:  "Author",
		Email: "author@example.com",
		When:  object.RecordedTime{Seconds: 1700000000, OffsetMinutes: 0},
	}
}

func publishBlobPack(t *testing.T, ctx context.Context, store *gitdir.ObjectStore, payloads []string, opts objpack.PackPublishOptions) (*objpack.Packfile, []object.Object) {
	t.Helper()
	memSrc := newTestMemStore(store.Format())
	var objs []object.Object
	var ids []object.ID
	for _, p := range payloads {
		b, err := object.NewBlob(ctx, store.Format(), object.NewStringContent(p))
		if err != nil {
			t.Fatalf("NewBlob: %v", err)
		}
		if err := memSrc.Persist(ctx, b); err != nil {
			t.Fatalf("memSrc.Persist: %v", err)
		}
		objs = append(objs, b)
		ids = append(ids, b.ID())
	}
	wRes, err := corepack.Write(ctx, memSrc, ids, corepack.DefaultWriteOptions())
	if err != nil {
		t.Fatalf("corepack.Write: %v", err)
	}
	pf, err := store.PublishPackBytes(ctx, wRes.PackBytes, opts)
	if err != nil {
		t.Fatalf("PublishPackBytes: %v", err)
	}
	return pf, objs
}

func mustLogStore(t testing.TB, s reference.Store) reflog.Store {
	t.Helper()
	ls, ok := reference.UnwrapAs[reflog.Store](s)
	if !ok {
		t.Fatalf("expected reflog.Store capability on %T", s)
	}
	return ls
}

func mustLogProps(t testing.TB, s reference.Store) reflog.PropertyReporter {
	t.Helper()
	pr, ok := reference.UnwrapAs[reflog.PropertyReporter](s)
	if !ok {
		t.Fatalf("expected reflog.PropertyReporter capability on %T", s)
	}
	return pr
}

func mustObjectIndex(t testing.TB, s reference.Store) reference.ObjectIndexReader {
	t.Helper()
	oi, ok := reference.UnwrapAs[reference.ObjectIndexReader](s)
	if !ok {
		t.Fatalf("expected reference.ObjectIndexReader capability on %T", s)
	}
	return oi
}

func mustPhysicalViewProvider(t testing.TB, s reference.Store) partition.PhysicalViewProvider {
	t.Helper()
	pvp, ok := reference.UnwrapAs[partition.PhysicalViewProvider](s)
	if !ok {
		t.Fatalf("expected partition.PhysicalViewProvider capability on %T", s)
	}
	return pvp
}

func testIsRootName(raw string) bool {
	if raw == "" || raw == "FETCH_HEAD" || raw == "MERGE_HEAD" {
		return false
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if (c < 'A' || c > 'Z') && c != '-' && c != '_' {
			return false
		}
	}
	switch raw {
	case "HEAD", "AUTO_MERGE", "BISECT_EXPECTED_REV",
		"NOTES_MERGE_PARTIAL", "NOTES_MERGE_REF", "MERGE_AUTOSTASH":
		return true
	default:
		return strings.HasSuffix(raw, "_HEAD")
	}
}

func testIsValidRefSyntax(raw string) bool {
	if raw == "" || strings.Contains(raw, "..") || strings.HasPrefix(raw, "/") || strings.HasSuffix(raw, "/") || strings.HasSuffix(raw, ".") {
		return false
	}
	for _, comp := range strings.Split(raw, "/") {
		if comp == "" || comp[0] == '.' || strings.HasSuffix(comp, ".lock") {
			return false
		}
	}
	return strings.Contains(raw, "/")
}

func testIsGitDirMember(relPath string, isDir bool) bool {
	if isDir {
		return relPath == "refs" || strings.HasPrefix(relPath, "refs/")
	}
	return strings.HasPrefix(relPath, "refs/") || testIsRootName(relPath)
}

func testIsSymlinkRefTarget(target string) bool {
	return strings.HasPrefix(target, "refs/")
}

func nativeVerifyRefName(name string, packed bool) bool {
	if packed {
		return testIsValidRefSyntax(name)
	}
	return testIsRootName(name) || testIsValidRefSyntax(name)
}

func retainNativeRefsDirs(rel string) bool {
	return rel == "refs" || (strings.HasPrefix(rel, "refs/") && strings.IndexByte(rel[len("refs/"):], '/') < 0)
}

func nativeFilesOptions() reffiles.Options {
	opts := reffiles.DefaultOptions()
	opts.MemberFilter = testIsGitDirMember
	opts.SymlinkTargetMatcher = testIsSymlinkRefTarget
	opts.VerifyRefName = nativeVerifyRefName
	opts.RetainEmptyDir = retainNativeRefsDirs
	return opts
}

type strictTestValidator struct{}

func newStrictTestValidator() reference.Validator {
	return strictTestValidator{}
}

func (strictTestValidator) Validate(_ context.Context, req reference.ValidationRequest) error {
	checkMemberName := func(raw string) error {
		if !testIsRootName(raw) && (!strings.HasPrefix(raw, "refs/") || !testIsValidRefSyntax(raw)) {
			return &reference.InvalidNameError{Name: raw, Reason: "invalid reference name in test validator"}
		}
		return nil
	}
	switch req.Op {
	case reference.ValidateOpLookup, reference.ValidateOpHistory:
		return checkMemberName(req.OriginalName.String())
	case reference.ValidateOpUpdateOperand:
		if err := checkMemberName(req.OriginalName.String()); err != nil {
			return err
		}
		if req.New.Kind() == reference.UpdateSet && req.New.Value().IsSymbolic() {
			if err := checkMemberName(req.New.Value().Target().String()); err != nil {
				return &reference.InvalidNewValueError{
					Name:   req.OriginalName,
					Value:  req.New.Value(),
					Reason: "invalid symbolic target in test validator",
				}
			}
		}
		return nil
	case reference.ValidateOpStoredTarget:
		return checkMemberName(req.StoredTarget)
	case reference.ValidateOpUpdateTarget:
		if !req.TargetName.IsZero() {
			if err := checkMemberName(req.TargetName.String()); err != nil {
				return err
			}
		}
		if req.New.Kind() == reference.UpdateSet && req.New.Value().IsSymbolic() {
			if err := checkMemberName(req.New.Value().Target().String()); err != nil {
				return &reference.InvalidNewValueError{
					Name:   req.TargetName,
					Value:  req.New.Value(),
					Reason: "invalid symbolic target in test validator",
				}
			}
		}
		return nil
	default:
		return nil
	}
}

type nonMemberUpdateTestValidator struct{}

func newNonMemberUpdateTestValidator() reference.Validator {
	return nonMemberUpdateTestValidator{}
}

func (nonMemberUpdateTestValidator) AdmitsNonMemberOperands() bool  { return true }
func (nonMemberUpdateTestValidator) CompareResolvedOnNoDeref() bool { return true }
func (nonMemberUpdateTestValidator) IncludeInScan(raw string) bool {
	return strings.HasPrefix(raw, "refs/") || testIsRootName(raw)
}

func (nonMemberUpdateTestValidator) Validate(_ context.Context, req reference.ValidationRequest) error {
	checkSyntax := func(raw string) error {
		if raw == "" || strings.Contains(raw, "..") {
			return &reference.InvalidNameError{Name: raw, Reason: "invalid name syntax in test validator"}
		}
		return nil
	}
	switch req.Op {
	case reference.ValidateOpLookup, reference.ValidateOpHistory:
		return checkSyntax(req.OriginalName.String())
	case reference.ValidateOpUpdateOperand:
		if err := checkSyntax(req.OriginalName.String()); err != nil {
			return err
		}
		if req.New.Kind() == reference.UpdateSet && req.New.Value().IsSymbolic() {
			if err := checkSyntax(req.New.Value().Target().String()); err != nil {
				return &reference.InvalidNewValueError{
					Name:   req.OriginalName,
					Value:  req.New.Value(),
					Reason: "invalid symbolic target in test validator",
				}
			}
		}
		return nil
	case reference.ValidateOpStoredTarget:
		return checkSyntax(req.StoredTarget)
	case reference.ValidateOpUpdateTarget:
		if !req.TargetName.IsZero() {
			if err := checkSyntax(req.TargetName.String()); err != nil {
				return err
			}
		}
		if req.New.Kind() == reference.UpdateSet && req.New.Value().IsSymbolic() {
			if err := checkSyntax(req.New.Value().Target().String()); err != nil {
				return &reference.InvalidNewValueError{
					Name:   req.TargetName,
					Value:  req.New.Value(),
					Reason: "invalid symbolic target in test validator",
				}
			}
		}
		return nil
	default:
		return nil
	}
}

func sampleID(format object.Format, b byte) object.ID {
	raw := bytes.Repeat([]byte{b}, format.RawSize())
	id, err := object.IDFromRawBytes(format, raw)
	if err != nil {
		panic(err)
	}
	return id
}

func sampleIdent(sec int64) object.Identity {
	return object.Identity{
		Name:  "Test Author",
		Email: "author@example.com",
		When:  object.RecordedTime{Seconds: sec, OffsetMinutes: 120},
	}
}

func initGitdirLayout(t *testing.T, backend gitdir.RefBackend) (commonDir, wt1Dir, wt2Dir string) {
	t.Helper()
	base := t.TempDir()
	commonDir = filepath.Join(base, "repo.git")
	wt1Dir = filepath.Join(commonDir, "worktrees", "wt1")
	wt2Dir = filepath.Join(commonDir, "worktrees", "wt2")

	for _, d := range []string{commonDir, wt1Dir, wt2Dir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
		if backend == gitdir.RefBackendReftable {
			if err := os.MkdirAll(filepath.Join(d, "reftable"), 0o755); err != nil {
				t.Fatalf("mkdir reftable %s: %v", d, err)
			}
			// Write native recognition stubs to verify REQ-reftable-dummy-files across views.
			if err := os.WriteFile(filepath.Join(d, "HEAD"), []byte("ref: refs/heads/.invalid\n"), 0o644); err != nil {
				t.Fatalf("write stub HEAD: %v", err)
			}
		} else {
			if err := os.MkdirAll(filepath.Join(d, "refs"), 0o755); err != nil {
				t.Fatalf("mkdir refs %s: %v", d, err)
			}
		}
	}
	return commonDir, wt1Dir, wt2Dir
}

func mustGitdirTestID(t testing.TB, format object.Format, hexStr string) object.ID {
	t.Helper()
	id, err := object.ParseID(format, hexStr)
	if err != nil {
		t.Fatalf("ParseID(%v, %q): %v", format, hexStr, err)
	}
	return id
}

type testObjectStore struct {
	format object.Format
	mu     sync.RWMutex
	objs   map[object.ID]object.Object
}

func newTestObjectStore(format object.Format) *testObjectStore {
	return &testObjectStore{
		format: format,
		objs:   make(map[object.ID]object.Object),
	}
}

func (s *testObjectStore) Format() object.Format {
	return s.format
}

func (s *testObjectStore) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.objs[id]
	return ok, nil
}

func (s *testObjectStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	obj, ok := s.objs[id]
	s.mu.RUnlock()
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return object.BindReader(obj, s), nil
}

func (s *testObjectStore) Persist(ctx context.Context, roots ...object.Object) error {
	batch, err := object.CollectPersistBatch(ctx, s.format, s, nil, roots...)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, entry := range batch {
		s.objs[entry.Object.ID()] = object.BindReader(entry.Object, s)
	}
	return nil
}

func buildTestTreeID(t testing.TB, store *testObjectStore, entries []index.Entry) object.ID {
	t.Helper()
	ctx := context.Background()
	idx := index.New(store.Format())
	for _, e := range entries {
		if err := idx.Set(e); err != nil {
			t.Fatalf("idx.Set(%s): %v", e.Path, err)
		}
	}
	rootTree, err := idx.BuildTree(ctx, store)
	if err != nil {
		t.Fatalf("BuildTree: %v", err)
	}
	return rootTree.ID()
}

type outcomeUnknownTree struct {
	filetree.Tree
	mu         sync.Mutex
	failTarget string
}

func (t *outcomeUnknownTree) setFailTarget(target string) {
	t.mu.Lock()
	t.failTarget = target
	t.mu.Unlock()
}

func (t *outcomeUnknownTree) PublishFile(ctx context.Context, path string, data []byte, opts filetree.WriteOptions) error {
	if err := t.Tree.PublishFile(ctx, path, data, opts); err != nil {
		return err
	}
	t.mu.Lock()
	fail := t.failTarget != "" && path == t.failTarget
	t.mu.Unlock()
	if fail {
		return &filetree.OutcomeUnknownError{
			Path:            path,
			RenameCompleted: true,
			Err:             errors.New("simulated post-rename directory sync failure"),
		}
	}
	return nil
}

type outcomeUnknownLock struct {
	filetree.FileLock
	parent *outcomeUnknownTree
	target string
}

func (l *outcomeUnknownLock) Commit() error {
	if err := l.FileLock.Commit(); err != nil {
		return err
	}
	l.parent.mu.Lock()
	fail := l.parent.failTarget != "" && l.target == l.parent.failTarget
	l.parent.mu.Unlock()
	if fail {
		return &filetree.OutcomeUnknownError{
			Path:            l.target,
			RenameCompleted: true,
			Err:             errors.New("simulated post-rename directory sync failure"),
		}
	}
	return nil
}

func (t *outcomeUnknownTree) LockFile(ctx context.Context, path string, opts filetree.LockOptions) (filetree.FileLock, error) {
	fl, err := t.Tree.LockFile(ctx, path, opts)
	if err != nil {
		return nil, err
	}
	return &outcomeUnknownLock{FileLock: fl, parent: t, target: path}, nil
}

func listSharedIndexNames(t testing.TB, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%q): %v", dir, err)
	}
	var names []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasPrefix(entry.Name(), "sharedindex.") {
			names = append(names, entry.Name())
		}
	}
	slices.Sort(names)
	return names
}

func realTempDir(t testing.TB) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks(TempDir): %v", err)
	}
	return real
}
