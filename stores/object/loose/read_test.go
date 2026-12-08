package objloose

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/filetree"
	"github.com/greatliontech/git-go/object"
)

func TestLooseReadHeaderStreamAndInventory(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "objects")
	s, err := Open(context.Background(), dir, object.SHA1, Options{CreateDir: true})
	if err != nil {
		t.Fatal(err)
	}

	b, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("read-unit\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Persist(ctx, b); err != nil {
		t.Fatal(err)
	}

	kind, sz, err := s.ReadHeader(ctx, b.ID())
	if err != nil || kind != object.KindBlob || sz != 10 {
		t.Fatalf("ReadHeader = (%v, %d, %v)", kind, sz, err)
	}
	p, err := ObjectPath(dir, b.ID())
	if err != nil {
		t.Fatal(err)
	}
	rc, err := OpenFileStream(ctx, p, b.ID(), object.KindBlob, sz, false)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || string(data) != "read-unit\n" {
		t.Fatalf("OpenFileStream = (%q, %v)", data, err)
	}

	ids, mtimes, err := s.ScanInventory(ctx)
	if err != nil || len(ids) != 1 || ids[0] != b.ID() || mtimes[b.ID()].Equal(time.Time{}) {
		t.Fatalf("ScanInventory = (%v, %v, %v)", ids, mtimes, err)
	}
	if _, err := s.CountShard(ctx, "zz"); !errors.Is(err, object.ErrInvalidPrefix) {
		t.Fatalf("CountShard(zz) = %v, want ErrInvalidPrefix", err)
	}
}

func TestCountShard(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Unlinked objectsDir surfaces StorageFailureError rather than turning into zero.
	vanishedDir := filepath.Join(t.TempDir(), "vanished-objects")
	missingStore, err := Open(context.Background(), vanishedDir, object.SHA1, Options{CreateDir: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(vanishedDir); err != nil {
		t.Fatal(err)
	}
	if _, err := missingStore.CountShard(ctx, "17"); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("CountShard on missing objectsDir = %v, want ErrStorageFailure", err)
	}

	dir := filepath.Join(t.TempDir(), "objects")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := Open(context.Background(), dir, object.SHA1, Options{CreateDir: true})
	if err != nil {
		t.Fatal(err)
	}

	// Invalid shard names are rejected ahead of context cancellation and preserve caller Prefix verbatim.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	for _, bad := range []string{"", "1", "177", "zz", "ZZ", "-1"} {
		_, err := s.CountShard(cctx, bad)
		var pfxErr *object.InvalidPrefixError
		if !errors.As(err, &pfxErr) {
			t.Fatalf("CountShard(cancelled, %q) = %v, want *InvalidPrefixError", bad, err)
		}
		if pfxErr.Prefix != bad || pfxErr.Format != object.SHA1 {
			t.Fatalf("InvalidPrefixError = %+v, want Prefix=%q Format=SHA1", pfxErr, bad)
		}
	}

	// Absent shard directory contributes 0 without error and without creating the shard directory on disk.
	absentShardPath := filepath.Join(dir, "ab")
	if n, err := s.CountShard(ctx, "ab"); err != nil || n != 0 {
		t.Fatalf("CountShard(absent ab) = (%d, %v), want (0, nil)", n, err)
	}
	if _, err := os.Stat(absentShardPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("absent shard directory created or unexpected stat err = %v", err)
	}

	// Non-ErrNotExist os.ReadDir failure (e.g. shard path is a regular file -> ENOTDIR)
	// surfaces StorageFailureError rather than turning into zero.
	badShardFile := filepath.Join(dir, "cd")
	if err := os.WriteFile(badShardFile, []byte("not-a-dir"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CountShard(ctx, "cd"); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("CountShard(ENOTDIR shard cd) = %v, want ErrStorageFailure", err)
	}

	// Populate shard "ab" with valid loose suffixes (containing corrupt/non-zlib bytes and
	// 0000 permissions to prove CountShard never opens file contents), plus non-matching noise.
	shardAB := filepath.Join(dir, "ab")
	if err := os.MkdirAll(shardAB, 0o755); err != nil {
		t.Fatal(err)
	}
	valid1 := filepath.Join(shardAB, strings.Repeat("0", 38))
	valid2 := filepath.Join(shardAB, strings.Repeat("f", 38))
	if err := os.WriteFile(valid1, []byte("not-zlib-at-all"), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(valid1, 0o600) })
	if err := os.WriteFile(valid2, []byte("also-corrupt"), 0o444); err != nil {
		t.Fatal(err)
	}
	fixedMtime := time.Date(2024, 3, 15, 10, 0, 0, 0, time.UTC)
	if err := os.Chtimes(valid2, fixedMtime, fixedMtime); err != nil {
		t.Fatal(err)
	}
	// Non-matching entries: directory with valid 38-hex name, tmp file, uppercase hex, wrong length.
	if err := os.MkdirAll(filepath.Join(shardAB, strings.Repeat("1", 38)), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, noise := range []string{
		"tmp_obj_abc123",
		strings.Repeat("A", 38),
		strings.Repeat("2", 37),
		strings.Repeat("3", 39),
	} {
		if err := os.WriteFile(filepath.Join(shardAB, noise), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Caller-selected shard works case-insensitively on the shard selector ("AB" -> "ab")
	// and leaves existing file modification times untouched.
	for _, sel := range []string{"ab", "AB"} {
		n, err := s.CountShard(ctx, sel)
		if err != nil || n != 2 {
			t.Fatalf("CountShard(%q) = (%d, %v), want (2, nil)", sel, n, err)
		}
	}
	fiAfter, err := os.Stat(valid2)
	if err != nil || !fiAfter.ModTime().Equal(fixedMtime) {
		t.Fatalf("valid2 mtime after CountShard = %v (err=%v), want %v", fiAfter.ModTime(), err, fixedMtime)
	}
	if n, err := s.CountShard(ctx, "00"); err != nil || n != 0 {
		t.Fatalf("CountShard(00) = (%d, %v), want (0, nil)", n, err)
	}

	// Cancelled context with valid shard fails promptly.
	if _, err := s.CountShard(cctx, "ab"); !errors.Is(err, context.Canceled) {
		t.Fatalf("CountShard(cancelled) = %v, want context.Canceled", err)
	}

	// SHA-256 loose store counts 62-hex suffixes (2 files) and ignores 38-hex SHA-1 suffixes (1 file).
	dir256 := filepath.Join(t.TempDir(), "objects256")
	s256, err := Open(context.Background(), dir256, object.SHA256, Options{CreateDir: true})
	if err != nil {
		t.Fatal(err)
	}
	shard256 := filepath.Join(dir256, "ef")
	if err := os.MkdirAll(shard256, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shard256, strings.Repeat("a", 62)), []byte("corrupt-sha256-1"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shard256, strings.Repeat("c", 62)), []byte("corrupt-sha256-2"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shard256, strings.Repeat("b", 38)), []byte("sha1-len"), 0o644); err != nil {
		t.Fatal(err)
	}
	if n, err := s256.CountShard(ctx, "ef"); err != nil || n != 2 {
		t.Fatalf("SHA256 CountShard(ef) = (%d, %v), want (2, nil)", n, err)
	}
}

func TestScanLooseAndMissingRootDir(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "objects")
	s, err := Open(context.Background(), dir, object.SHA1, Options{CreateDir: true})
	if err != nil {
		t.Fatal(err)
	}
	b, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("scan-loose\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Persist(ctx, b); err != nil {
		t.Fatal(err)
	}
	mtimes, err := s.ScanLoose(ctx)
	if err != nil || len(mtimes) != 1 {
		t.Fatalf("ScanLoose = %v, %v; want 1 entry", mtimes, err)
	}
	if _, ok := mtimes[b.ID()]; !ok {
		t.Fatalf("ScanLoose missing %s", b.ID())
	}

	// Removing objectsDir causes ScanLoose to surface StorageFailureError.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ScanLoose(ctx); !errors.Is(err, object.ErrStorageFailure) {
		t.Fatalf("ScanLoose on removed dir = %v, want ErrStorageFailure", err)
	}
}

func TestCountLooseUpToEarlyStopAndExact(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "objects")
	s, err := Open(context.Background(), dir, object.SHA1, Options{CreateDir: true})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		b, bErr := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte{byte(i), 0x42}))
		if bErr != nil {
			t.Fatal(bErr)
		}
		if pErr := s.Persist(ctx, b); pErr != nil {
			t.Fatal(pErr)
		}
	}

	cntEarly, stopped, err := s.CountLooseUpTo(ctx, 3)
	if err != nil || cntEarly != 3 || !stopped {
		t.Fatalf("CountLooseUpTo(3) = (%d, %v, %v), want (3, true, nil)", cntEarly, stopped, err)
	}

	cntExact, stoppedExact, err := s.CountLooseUpTo(ctx, 10)
	if err != nil || cntExact != 5 || stoppedExact {
		t.Fatalf("CountLooseUpTo(10) = (%d, %v, %v), want (5, false, nil)", cntExact, stoppedExact, err)
	}
}

type lstatCountingTree struct {
	filetree.Tree
	lstats atomic.Int64
}

func (t *lstatCountingTree) Lstat(ctx context.Context, path string) (filetree.EntryInfo, error) {
	t.lstats.Add(1)
	return t.Tree.Lstat(ctx, path)
}

func (t *lstatCountingTree) ReadDir(ctx context.Context, path string) ([]filetree.EntryInfo, error) {
	entries, err := t.Tree.ReadDir(ctx, path)
	if err != nil {
		return nil, err
	}
	// Reverse directory listing to verify Each sorts IDs even on unsorted filetree.Tree backends.
	slices.Reverse(entries)
	return entries, nil
}

func TestEachVisitsSortedWithoutPerObjectLstat(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	spy := &lstatCountingTree{Tree: filetree.NewMem(filetree.MemOptions{})}
	s, err := OpenTree(ctx, spy, object.SHA1, DefaultOptions())
	if err != nil {
		t.Fatalf("OpenTree: %v", err)
	}

	var want []object.ID
	for i := range 8 {
		b, err := object.NewBlob(ctx, object.SHA1, object.NewBytesContent([]byte{byte(i), 'l', 'o', 'o', 's', 'e'}))
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Persist(ctx, b); err != nil {
			t.Fatalf("Persist(%d): %v", i, err)
		}
		want = append(want, b.ID())
	}
	// Place two valid loose IDs inside the same shard ("ab/") so reversed ReadDir produces
	// out-of-order intra-shard entries unless Each sorts ids canonically.
	for _, hexID := range []string{
		"ab" + strings.Repeat("1", 38),
		"ab" + strings.Repeat("f", 38),
	} {
		id, err := object.ParseID(object.SHA1, hexID)
		if err != nil {
			t.Fatal(err)
		}
		if err := spy.Tree.PublishFile(ctx, hexID[:2]+"/"+hexID[2:], []byte("placeholder"), filetree.WriteOptions{CreateParents: true}); err != nil {
			t.Fatal(err)
		}
		want = append(want, id)
	}
	object.SortIDs(want)

	spy.lstats.Store(0)
	var got []object.ID
	if err := s.Each(ctx, func(id object.ID) error {
		got = append(got, id)
		return nil
	}); err != nil {
		t.Fatalf("Each: %v", err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Each = %v, want %v", got, want)
	}
	if n := spy.lstats.Load(); n != 0 {
		t.Fatalf("Each executed %d Lstat calls, want 0", n)
	}

	// Verify walkShards(ctx, false, ...) passes empty path and nil modTime callback on both OpenTree and OS Open.
	if err := s.walkShards(ctx, false, func(_ object.ID, fullPath string, modTime func() (time.Time, bool, error)) error {
		if fullPath != "" || modTime != nil {
			t.Fatalf("OpenTree walkShards(needMeta=false) passed fullPath=%q modTime=%v, want empty/nil", fullPath, modTime != nil)
		}
		return nil
	}); err != nil {
		t.Fatalf("OpenTree walkShards(false): %v", err)
	}

	osDir := filepath.Join(t.TempDir(), "objects")
	osStore, err := Open(ctx, osDir, object.SHA1, Options{CreateDir: true})
	if err != nil {
		t.Fatal(err)
	}
	bOS, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("os-each-no-lstat\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := osStore.Persist(ctx, bOS); err != nil {
		t.Fatal(err)
	}
	if err := osStore.walkShards(ctx, false, func(id object.ID, fullPath string, modTime func() (time.Time, bool, error)) error {
		if id != bOS.ID() || fullPath != "" || modTime != nil {
			t.Fatalf("OS walkShards(needMeta=false) = (%s, %q, modTime=%v)", id, fullPath, modTime != nil)
		}
		return nil
	}); err != nil {
		t.Fatalf("OS walkShards(false): %v", err)
	}

	// On non-root POSIX hosts whose filesystem populates d_type (DT_REG) in getdents,
	// removing search (+x) permission on a shard directory (0o444) allows os.ReadDir
	// while causing per-object lstat (ent.Info() in ScanInventory) to fail with EACCES,
	// proving OS Each executes zero per-object lstat syscalls. Probe 0o444 ReadDir first
	// so filesystems returning DT_UNKNOWN (requiring lstat inside os.ReadDir) do not
	// false-fail.
	if runtime.GOOS != "windows" && os.Geteuid() > 0 {
		probeDir := filepath.Join(t.TempDir(), "dtype-probe")
		if err := os.MkdirAll(probeDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(probeDir, "entry"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(probeDir, 0o444); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(probeDir, 0o755) })
		if probeEnts, probeErr := os.ReadDir(probeDir); probeErr == nil && len(probeEnts) == 1 && !probeEnts[0].IsDir() {
			shardDir := filepath.Join(osDir, bOS.ID().String()[:2])
			if err := os.Chmod(shardDir, 0o444); err != nil {
				t.Fatalf("Chmod(0444): %v", err)
			}
			t.Cleanup(func() { _ = os.Chmod(shardDir, 0o755) })
			if _, _, err := osStore.ScanInventory(ctx); !errors.Is(err, object.ErrStorageFailure) {
				t.Fatalf("ScanInventory on non-searchable shard = %v, want ErrStorageFailure", err)
			}
			var osGot []object.ID
			if err := osStore.Each(ctx, func(id object.ID) error {
				osGot = append(osGot, id)
				return nil
			}); err != nil {
				t.Fatalf("OS Each on non-searchable shard failed (unexpected lstat): %v", err)
			}
			if !slices.Equal(osGot, []object.ID{bOS.ID()}) {
				t.Fatalf("OS Each = %v, want [%s]", osGot, bOS.ID())
			}
		}
	}

	// OpenFileStream uses delete-shared reads so concurrent hardlink-breaking UpdateAge
	// and DeleteLoose succeed while an open stream still reads its original payload cleanly.
	streamStoreDir := filepath.Join(t.TempDir(), "stream-objects")
	streamStore, err := Open(ctx, streamStoreDir, object.SHA1, Options{CreateDir: true})
	if err != nil {
		t.Fatal(err)
	}
	bStream, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("concurrent-stream-payload\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := streamStore.Persist(ctx, bStream); err != nil {
		t.Fatal(err)
	}
	loosePath, err := ObjectPath(streamStoreDir, bStream.ID())
	if err != nil {
		t.Fatal(err)
	}
	hardPeer := filepath.Join(t.TempDir(), "peer-loose")
	if err := os.Link(loosePath, hardPeer); err == nil {
		rc, oErr := OpenFileStream(ctx, loosePath, bStream.ID(), object.KindBlob, uint64(len("concurrent-stream-payload\n")), false)
		if oErr != nil {
			t.Fatalf("OpenFileStream: %v", oErr)
		}
		if uErr := streamStore.UpdateAge(ctx, bStream.ID(), time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)); uErr != nil {
			_ = rc.Close()
			t.Fatalf("UpdateAge(hardlinked) while stream open: %v", uErr)
		}
		if _, dErr := streamStore.DeleteLoose(ctx, bStream.ID()); dErr != nil {
			_ = rc.Close()
			t.Fatalf("DeleteLoose while stream open: %v", dErr)
		}
		payload, rErr := io.ReadAll(rc)
		_ = rc.Close()
		if rErr != nil || string(payload) != "concurrent-stream-payload\n" {
			t.Fatalf("ReadAll(open stream) after concurrent replace+delete = (%q, %v)", payload, rErr)
		}
	}
}

func TestLooseStoreOpenObjectSizedOSAndTree(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	osStore, err := Open(ctx, filepath.Join(t.TempDir(), "objects"), object.SHA1, Options{CreateDir: true})
	if err != nil {
		t.Fatal(err)
	}
	treeStore, err := OpenTree(ctx, filetree.NewMem(filetree.MemOptions{}), object.SHA1, Options{CreateDir: true})
	if err != nil {
		t.Fatal(err)
	}

	b, err := object.NewBlob(ctx, object.SHA1, object.NewStringContent("loose-open-object-sized\n"))
	if err != nil {
		t.Fatal(err)
	}
	missing, _ := object.NewBlob(ctx, object.SHA1, object.NewStringContent("loose-missing\n"))
	wrongFmt, _ := object.NewBlob(ctx, object.SHA256, object.NewStringContent("loose-sha256\n"))

	for _, st := range []*Store{osStore, treeStore} {
		if err := st.Persist(ctx, b); err != nil {
			t.Fatal(err)
		}
		kind, sz, rc, err := st.OpenObjectSized(ctx, b.ID())
		if err != nil || kind != object.KindBlob || sz != uint64(len("loose-open-object-sized\n")) {
			t.Fatalf("OpenObjectSized = (%v, %d, %v)", kind, sz, err)
		}
		got, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil || string(got) != "loose-open-object-sized\n" {
			t.Fatalf("OpenObjectSized ReadAll = (%q, %v)", got, err)
		}
		if _, _, _, err := st.OpenObjectSized(ctx, missing.ID()); !errors.Is(err, object.ErrNotFound) {
			t.Fatalf("OpenObjectSized(missing) = %v, want ErrNotFound", err)
		}
		if _, _, _, err := st.OpenObjectSized(ctx, wrongFmt.ID()); !errors.Is(err, object.ErrFormatMismatch) {
			t.Fatalf("OpenObjectSized(wrongFmt) = %v, want ErrFormatMismatch", err)
		}
	}
}
