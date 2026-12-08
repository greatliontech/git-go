package reffiles_test

import (
	"context"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/partition"
	"github.com/greatliontech/git-go/reference/reflog"
)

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

func mustExtraRoots(t testing.TB, s reference.Store) reference.ExtraRootSource {
	t.Helper()
	er, ok := reference.UnwrapAs[reference.ExtraRootSource](s)
	if !ok {
		t.Fatalf("expected reference.ExtraRootSource capability on %T", s)
	}
	return er
}

func mustPhysicalViewProvider(t testing.TB, s reference.Store) partition.PhysicalViewProvider {
	t.Helper()
	pvp, ok := reference.UnwrapAs[partition.PhysicalViewProvider](s)
	if !ok {
		t.Fatalf("expected partition.PhysicalViewProvider capability on %T", s)
	}
	return pvp
}

func hasTransferTemp(entries []os.DirEntry) bool {
	for _, de := range entries {
		if strings.HasPrefix(de.Name(), ".tmp-renamed-log-") && !strings.HasSuffix(de.Name(), ".lock") {
			return true
		}
	}
	return false
}

func oid(t testing.TB, format object.Format, hexChar byte) object.ID {
	t.Helper()
	id, err := object.ParseID(format, strings.Repeat(string(hexChar), format.HexSize()))
	if err != nil {
		t.Fatalf("ParseID: %v", err)
	}
	return id
}

func testIdent(sec int64) object.Identity {
	return object.Identity{
		Name:  "Files Tester",
		Email: "files@example.com",
		When:  object.RecordedTime{Seconds: sec, OffsetMinutes: 60},
	}
}

type fixedClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fixedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fixedClock) Step() time.Duration { return time.Nanosecond }

func (c *fixedClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type setObjectChecker map[object.ID]bool

func (m setObjectChecker) Has(_ context.Context, id object.ID) (bool, error) {
	return m[id], nil
}

type stepCoordHold struct {
	owner     reference.StoreID
	allowLeft atomic.Int32
	calls     atomic.Int32
}

func (h *stepCoordHold) Active() bool {
	h.calls.Add(1)
	return h.allowLeft.Add(-1) >= 0
}

func (h *stepCoordHold) ValidateForStore(owner reference.StoreID) error {
	if h.owner != owner {
		return &reference.LockHeldError{Path: "wrong-owner"}
	}
	return nil
}

func testIsRootName(raw string) bool {
	switch raw {
	case "HEAD", "AUTO_MERGE", "ORIG_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "BISECT_EXPECTED_REV":
		return true
	default:
		return false
	}
}

func testIsValidRefSyntax(raw string, allowOnelevel bool) bool {
	if raw == "" || strings.HasPrefix(raw, "/") || strings.HasSuffix(raw, "/") || strings.HasSuffix(raw, ".") {
		return false
	}
	if strings.Contains(raw, "//") || strings.Contains(raw, "..") || strings.Contains(raw, "@{") {
		return false
	}
	if !allowOnelevel && !strings.Contains(raw, "/") {
		return false
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c <= 0x20 || c == 0x7f {
			return false
		}
		switch c {
		case '~', '^', ':', '?', '*', '[', '\\':
			return false
		}
	}
	for _, comp := range strings.Split(raw, "/") {
		if comp == "" || comp[0] == '.' || strings.HasSuffix(comp, ".lock") {
			return false
		}
	}
	return true
}

func testIsValidRefName(raw string) bool {
	if testIsRootName(raw) {
		return true
	}
	return strings.HasPrefix(raw, "refs/") && testIsValidRefSyntax(raw, false)
}

func isGitDirMetadataPath(relPath string) bool {
	if relPath == "" {
		return false
	}
	top := relPath
	if slash := strings.IndexByte(relPath, '/'); slash >= 0 {
		top = relPath[:slash]
	}
	if strings.HasPrefix(top, "sharedindex.") {
		return true
	}
	switch top {
	case "objects", "reftable", "worktrees", "logs", "info", "hooks",
		"modules", "branches", "rr-cache", "svn", "rebase-merge",
		"rebase-apply", "sequencer", "lost-found", "remotes",
		"NOTES_MERGE_WORKTREE", "fsmonitor--daemon", "fsmonitor--daemon.ipc",
		"config", "config.worktree", "index", "packed-refs", "shallow",
		"commondir", "gitdir", "description", "locked", "gc.pid", "gc.log",
		"common", "FETCH_HEAD", "MERGE_HEAD", "MERGE_RR", "MERGE_MODE",
		"MERGE_MSG", "SQUASH_MSG", "COMMIT_EDITMSG", "TAG_EDITMSG",
		"NOTES_EDITMSG", "EDIT_DESCRIPTION",
		"BISECT_LOG", "BISECT_START", "BISECT_NAMES", "BISECT_TERMS",
		"BISECT_ANCESTORS_OK", "BISECT_RUN", "BISECT_FIRST_PARENT",
		"BISECT_RESET_WHEN_FOUND":
		return true
	default:
		return false
	}
}

func isWorktreePrivateName(n reference.Name) bool {
	raw := n.String()
	if strings.HasPrefix(raw, "refs/worktree/") ||
		strings.HasPrefix(raw, "refs/bisect/") ||
		strings.HasPrefix(raw, "refs/rewritten/") {
		return true
	}
	if raw == "" {
		return false
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if (c < 'A' || c > 'Z') && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

func testIsGitDirMember(relPath string, isDir bool) bool {
	if isGitDirMetadataPath(relPath) {
		return false
	}
	if isDir {
		return relPath == "refs" || strings.HasPrefix(relPath, "refs/")
	}
	return relPath == "HEAD" || strings.HasPrefix(relPath, "refs/")
}

func testIsSymlinkRefTarget(linkText string) bool {
	return strings.HasPrefix(linkText, "refs/") && testIsValidRefSyntax(linkText, false)
}

func testVerifyRefName(name string, packed bool) bool {
	if packed {
		return strings.HasPrefix(name, "refs/") && testIsValidRefSyntax(name, false)
	}
	return testIsRootName(name) || (strings.HasPrefix(name, "refs/") && testIsValidRefSyntax(name, false))
}

type testDefaultValidator struct{}

func (testDefaultValidator) IncludeInScan(raw string) bool {
	return raw == "HEAD" || strings.HasPrefix(raw, "refs/")
}

func (testDefaultValidator) Validate(_ context.Context, req reference.ValidationRequest) error {
	switch req.Op {
	case reference.ValidateOpLookup, reference.ValidateOpHistory:
		if !testIsValidRefName(req.OriginalName.String()) {
			return &reference.InvalidNameError{Name: req.OriginalName.String(), Reason: "invalid ref name"}
		}
	case reference.ValidateOpStoredTarget:
		if !strings.HasPrefix(req.StoredTarget, "refs/") || !testIsValidRefSyntax(req.StoredTarget, false) {
			return &reference.CorruptError{Location: req.OriginalName.String(), Detail: "invalid symbolic target"}
		}
	case reference.ValidateOpUpdateOperand:
		if !testIsValidRefName(req.OriginalName.String()) {
			return &reference.InvalidNameError{Name: req.OriginalName.String(), Reason: "invalid ref name"}
		}
		if req.New.Kind() == reference.UpdateSet && req.New.Value().IsSymbolic() {
			target := req.New.Value().Target().String()
			if !strings.HasPrefix(target, "refs/") || !testIsValidRefSyntax(target, false) {
				return &reference.InvalidNewValueError{
					Name:   req.OriginalName,
					Value:  req.New.Value(),
					Reason: "invalid symbolic target",
				}
			}
		}
	case reference.ValidateOpUpdateTarget:
		if !req.TargetName.IsZero() && !testIsValidRefName(req.TargetName.String()) {
			return &reference.InvalidNameError{Name: req.TargetName.String(), Reason: "invalid target ref name"}
		}
	}
	return nil
}

type testNativeUpdateRefValidator struct{}

func (testNativeUpdateRefValidator) AdmitsNonMemberOperands() bool  { return true }
func (testNativeUpdateRefValidator) CompareResolvedOnNoDeref() bool { return true }
func (testNativeUpdateRefValidator) IncludeInScan(raw string) bool {
	return raw == "HEAD" || strings.HasPrefix(raw, "refs/")
}

func (testNativeUpdateRefValidator) checkName(raw string) error {
	if isGitDirMetadataPath(raw) {
		return &reference.InvalidNameError{Name: raw, Reason: "protected metadata path"}
	}
	if !testIsValidRefSyntax(raw, true) {
		return &reference.InvalidNameError{Name: raw, Reason: "invalid ref syntax"}
	}
	return nil
}

func (v testNativeUpdateRefValidator) Validate(_ context.Context, req reference.ValidationRequest) error {
	switch req.Op {
	case reference.ValidateOpLookup, reference.ValidateOpHistory:
		return v.checkName(req.OriginalName.String())
	case reference.ValidateOpStoredTarget:
		if err := v.checkName(req.StoredTarget); err != nil {
			return &reference.CorruptError{Location: req.OriginalName.String(), Detail: err.Error()}
		}
	case reference.ValidateOpUpdateOperand:
		if err := v.checkName(req.OriginalName.String()); err != nil {
			return err
		}
		if req.New.Kind() == reference.UpdateSet && req.New.Value().IsSymbolic() {
			if err := v.checkName(req.New.Value().Target().String()); err != nil {
				return &reference.InvalidNewValueError{
					Name:   req.OriginalName,
					Value:  req.New.Value(),
					Reason: err.Error(),
				}
			}
		}
	case reference.ValidateOpUpdateTarget:
		if !req.TargetName.IsZero() {
			return v.checkName(req.TargetName.String())
		}
	}
	return nil
}

type rejectHeadHistoryValidator struct{}

func (rejectHeadHistoryValidator) Validate(_ context.Context, req reference.ValidationRequest) error {
	if req.Op == reference.ValidateOpHistory && req.OriginalName.String() == "HEAD" {
		return &reference.InvalidNameError{Name: "HEAD", Reason: "rejected by custom history validator"}
	}
	if !req.OriginalName.IsZero() && !testIsValidRefName(req.OriginalName.String()) {
		return &reference.InvalidNameError{Name: req.OriginalName.String(), Reason: "invalid ref name"}
	}
	return nil
}

type objectCheckerFunc func(context.Context, object.ID) (bool, error)

func (f objectCheckerFunc) Has(ctx context.Context, id object.ID) (bool, error) { return f(ctx, id) }

type fenceSwapHold struct {
	owner    reference.StoreID
	lockPath string
}

func (h *fenceSwapHold) Active() bool {
	if _, err := os.Lstat(h.lockPath); err == nil {
		_ = os.Remove(h.lockPath)
		_ = os.WriteFile(h.lockPath, []byte("intruder\n"), 0o644)
	}
	return true
}

func (h *fenceSwapHold) ValidateForStore(owner reference.StoreID) error {
	if h.owner != owner {
		return &reference.LockHeldError{Resource: "wrong-owner"}
	}
	return nil
}

// caseFoldTree wraps an in-memory filetree.Tree with case-preserving,
// case-insensitive path resolution matching APFS/NTFS semantics on all platforms.
type caseFoldTree struct {
	mu  sync.Mutex
	mem *filetree.MemTree
}

func newCaseFoldTree() *caseFoldTree {
	return &caseFoldTree{mem: filetree.NewMem(filetree.MemOptions{})}
}

// resolveLocked resolves each path component case-insensitively against existing
// entries in t.mem while preserving the caller's casing for non-existent tails.
func (t *caseFoldTree) resolveLocked(ctx context.Context, path string) string {
	if path == "" || path == "." {
		return path
	}
	parts := strings.Split(path, "/")
	cur := ""
	for i, comp := range parts {
		entries, err := t.mem.ReadDir(ctx, cur)
		if err != nil {
			rest := strings.Join(parts[i:], "/")
			if cur == "" {
				return rest
			}
			return cur + "/" + rest
		}
		matched := ""
		for _, ent := range entries {
			if ent.Name == comp {
				matched = ent.Name
				break
			}
		}
		if matched == "" {
			for _, ent := range entries {
				if strings.EqualFold(ent.Name, comp) {
					matched = ent.Name
					break
				}
			}
		}
		if matched == "" {
			rest := strings.Join(parts[i:], "/")
			if cur == "" {
				return rest
			}
			return cur + "/" + rest
		}
		if cur == "" {
			cur = matched
		} else {
			cur = cur + "/" + matched
		}
	}
	return cur
}

func (t *caseFoldTree) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.mem.Close()
}

func (t *caseFoldTree) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.mem.Open(ctx, t.resolveLocked(ctx, path))
}

func (t *caseFoldTree) Lstat(ctx context.Context, path string) (filetree.EntryInfo, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.mem.Lstat(ctx, t.resolveLocked(ctx, path))
}

func (t *caseFoldTree) ReadFile(ctx context.Context, path string) ([]byte, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.mem.ReadFile(ctx, t.resolveLocked(ctx, path))
}

func (t *caseFoldTree) Readlink(ctx context.Context, path string) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.mem.Readlink(ctx, t.resolveLocked(ctx, path))
}

func (t *caseFoldTree) ReadDir(ctx context.Context, path string) ([]filetree.EntryInfo, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.mem.ReadDir(ctx, t.resolveLocked(ctx, path))
}

func (t *caseFoldTree) SetModTime(ctx context.Context, path string, modTime time.Time) (time.Time, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.mem.SetModTime(ctx, t.resolveLocked(ctx, path), modTime)
}

func (t *caseFoldTree) AddFile(ctx context.Context, path string, data []byte, opts filetree.WriteOptions) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.mem.AddFile(ctx, t.resolveLocked(ctx, path), data, opts)
}

func (t *caseFoldTree) WriteStream(ctx context.Context, path string, r io.Reader, opts filetree.WriteOptions) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.mem.WriteStream(ctx, t.resolveLocked(ctx, path), r, opts)
}

func (t *caseFoldTree) PublishFile(ctx context.Context, path string, data []byte, opts filetree.WriteOptions) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.mem.PublishFile(ctx, t.resolveLocked(ctx, path), data, opts)
}

func (t *caseFoldTree) PublishStream(ctx context.Context, path string, r io.Reader, opts filetree.WriteOptions) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.mem.PublishStream(ctx, t.resolveLocked(ctx, path), r, opts)
}

func (t *caseFoldTree) LockFile(ctx context.Context, path string, opts filetree.LockOptions) (filetree.FileLock, error) {
	t.mu.Lock()
	resLock := t.resolveLocked(ctx, path+".lock")
	target := strings.TrimSuffix(resLock, ".lock")
	if _, lErr := t.mem.Lstat(ctx, resLock); lErr != nil {
		// If the lock file does not already exist, resolve the target path itself
		// so locking Foo while directory foo/ exists triggers ErrEntryExists just
		// like APFS/NTFS OSTree.
		resPath := t.resolveLocked(ctx, path)
		if info, err := t.mem.Lstat(ctx, resPath); err == nil && info.Kind == filetree.KindDirectory {
			target = resPath
		}
	}
	if opts.WaitBound == 0 {
		defer t.mu.Unlock()
		return t.mem.LockFile(ctx, target, opts)
	}
	t.mu.Unlock()
	return t.mem.LockFile(ctx, target, opts)
}

func (t *caseFoldTree) PutSymlink(ctx context.Context, path, target string, replace bool) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.mem.PutSymlink(ctx, t.resolveLocked(ctx, path), target, replace)
}

func (t *caseFoldTree) MkdirAll(ctx context.Context, path string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.mem.MkdirAll(ctx, t.resolveLocked(ctx, path))
}

func (t *caseFoldTree) Remove(ctx context.Context, path string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.mem.Remove(ctx, t.resolveLocked(ctx, path))
}

func (t *caseFoldTree) Rename(ctx context.Context, srcPath, dstPath string, replace bool) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.mem.Rename(ctx, t.resolveLocked(ctx, srcPath), t.resolveLocked(ctx, dstPath), replace)
}

var (
	_ filetree.Tree    = (*caseFoldTree)(nil)
	_ filetree.Renamer = (*caseFoldTree)(nil)
)
