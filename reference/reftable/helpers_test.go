package reftable

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// Golden .ref tables covering v1 SHA-1, v2 SHA-256, and multi-block index layouts.
const (
	// SHA-1 v1 table (350B): HEAD -> refs/heads/main, refs/heads/main -> 9a172ca...,
	// peeled tag refs/tags/v1.0.0 -> 8a94c08... ^ 9a172ca..., log entries with -0730 TZ.
	nativeSHA1V1Hex = "52454654010010000000000000000001000000000000000372000097002348454144000f726566732f68656164732f6d61696e0079726566732f68656164732f6d61696e019a172ca46a61bb60ca4e8eba3a917c11637f75a7055a746167732f76312e302e30028a94c08d8745f7df4dca634c71860565b1e2d80c9a172ca46a61bb60ca4e8eba3a917c11637f75a700001c00003300026700010478da63c8f470757461f80f017f19b08059e23a4bb21277279cf2ebdb6535b14630b9be74398f634aa2824f7e596a4e62722a7f624aa2436a45626e414eaa5e727e6eebca730f19feaa490199b999250a1a997999259989399a560a501617438363516a5ab17e466a624ab17e6e62661edd5dc0c0c2c050c5c0040098735989524546540100100000000000000000010000000000000003000000000000000000000000000000000000000000000000000000000000009700000000000000001315ff7e"

	// SHA-256 v2 table (407B, hash "s256"): HEAD -> refs/heads/main, refs/heads/main -> 20d020c...,
	// peeled tag refs/tags/v1.0.0 -> f19af59... ^ 20d020c..., log entries with -0730 TZ.
	nativeSHA256V2Hex = "52454654020010000000000000000001000000000000000373323536720000bf002348454144000f726566732f68656164732f6d61696e0079726566732f68656164732f6d61696e0120d020c382a49ac099a302187021ad6f553896274cd16ce3a5cd2c4155effa92055a746167732f76312e302e3002f19af59ef00b939554706a4ce2f99e4446ba822dc6f1628ce257ffd284145a4d20d020c382a49ac099a302187021ad6f553896274cd16ce3a5cd2c4155effa9200002000003700026700013478da63c8f470757461f80f017f190800850b0a879b96cc3a307331934481e2dafc508b69ea3e17731e2f3dabe318fafed7241ec79444059ffcb2d49cc4e454fec4944487d48ac4dc829c54bde4fcdcd695e71e32fc5593023273334b143432f3324b32137334ad14a02c2e8606c7a2d4b462fd8cd4c49462fddcc4ccbc41e33206160686490c4c009eb466dd5245465402001000000000000000000100000000000000037332353600000000000000000000000000000000000000000000000000000000000000bf000000000000000049d8e798"

	// SHA-1 v1 multi-block table (2547B, blockSize=180): 4 'r' blocks + 'r' index + 'o' block +
	// 12 'g' blocks + 2 sibling top-level 'g' index blocks, +0230 TZ, br-00..br-17 + main.
	nativeMultiBlockHex = "52454654010000b400000000000000010000000000000004720000ab002348454144000f726566732f68656164732f6d61696e008001726566732f68656164732f62722d30300365620a14fe35b07df7637ae28da1b4184145392c0f0931034b05e69ea673524f457f46b90c4f98683d69fb860f09320365620a14fe35b07df7637ae28da1b4184145392c0f0933034b05e69ea673524f457f46b90c4f98683d69fb8600001c0000330002000000000000000000720000a9008001726566732f68656164732f62722d30340365620a14fe35b07df7637ae28da1b4184145392c0f0935034b05e69ea673524f457f46b90c4f98683d69fb860f09360365620a14fe35b07df7637ae28da1b4184145392c0f0937034b05e69ea673524f457f46b90c4f98683d69fb860f09380365620a14fe35b07df7637ae28da1b4184145392c0f0939034b05e69ea673524f457f46b90c4f98683d69fb8600000400010000000000000000000000720000a9008001726566732f68656164732f62722d31300365620a14fe35b07df7637ae28da1b4184145392c0f0931034b05e69ea673524f457f46b90c4f98683d69fb860f09320365620a14fe35b07df7637ae28da1b4184145392c0f0933034b05e69ea673524f457f46b90c4f98683d69fb860f09340365620a14fe35b07df7637ae28da1b4184145392c0f0935034b05e69ea673524f457f46b90c4f98683d69fb860000040001000000000000000000000072000064008001726566732f68656164732f62722d31360365620a14fe35b07df7637ae28da1b4184145392c0f0937034b05e69ea673524f457f46b90c4f98683d69fb860b216d61696e024b05e69ea673524f457f46b90c4f98683d69fb860000040001000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000069000030008000726566732f68656164732f62722d3033000f083980340e10313581680b206d61696e831c00000400010000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000006f00002200144b0500803480348034001465620080348034803400000400000f0002670000ab78da63c8f470757461f80f017f5293b844fe996ea8fd9e5cf5a877e1160947574b1d6fd667f3961507f9bbd6bbede4f19f91619bf9bb8dd931259139d121a975e5b9870c0ccfb893f37373334bac14928db87838ff326001d84c46334514628a8246665e664966628e26d03c432e06061606460009193b3d670000a378da6368f02c4a4d2bd6cf484d4c29d64f2ad2353060f80f01bf19b080d4242e917fa61b6abf27573dea5db845c2d1d55287d931259139d121a975e5b9870c0ccf18b9f8030df11ae2cdfa6cdeb2e2207fd77ab79d3cfe33326c337fb76118c2c0c0c2c00800f2c03429670000a378da6368f02c4a4d2bd6cf484d4c29d64f2ad2353062f80f01bf19b080d4242e917fa61b6abf27573dea5db845c2d1d55287d931259139d121a975e5b9870c0ccf18b9f8038df11ae2cdfa6cdeb2e2207fd77ab79d3cfe33326c337fb76118c2c0c0c2c00800f46a342d670000a378da6368f02c4a4d2bd6cf484d4c29d64f2ad2353061f80f01bf19b080d4242e917fa61b6abf27573dea5db845c2d1d55287d931259139d121a975e5b9870c0ccf18b9f8034df11ae2cdfa6cdeb2e2207fd77ab79d3cfe33326c337fb76118c2c0c0c2c00800f6143431670000a378da6368f02c4a4d2bd6cf484d4c29d64f2ad2353063f80f01bf19b080d4242e917fa61b6abf27573dea5db845c2d1d55287d931259139d121a975e5b9870c0ccf18b9f803cdf11ae2cdfa6cdeb2e2207fd77ab79d3cfe33326c337fb76118c2c0c0c2c00800f7be3435670000a378da6368f02c4a4d2bd6cf484d4c29d64f2ad235b060f80f01bf19b080d4242e917fa61b6abf27573dea5db845c2d1d55287d931259139d121a975e5b9870c0ccf18b9f8032df11ae2cdfa6cdeb2e2207fd77ab79d3cfe33326c337fb76118c2c0c0c2c00800f9683439670000a378da6368f02c4a4d2bd6cf484d4c29d64f2ad2353460f80f01bf19b080d4242e917fa61b6abf27573dea5db845c2d1d55287d931259139d121a975e5b9870c0ccf18b9f8030df11ae2cdfa6cdeb2e2207fd77ab79d3cfe33326c337fb76118c2c0c0c2c00800f34e342a670000a378da6368f02c4a4d2bd6cf484d4c29d64f2ad2353462f80f01bf19b080d4242e917fa61b6abf27573dea5db845c2d1d55287d931259139d121a975e5b9870c0ccf18b9f8038df11ae2cdfa6cdeb2e2207fd77ab79d3cfe33326c337fb76118c2c0c0c2c00800f4f8342e670000a378da6368f02c4a4d2bd6cf484d4c29d64f2ad2353461f80f01bf19b080d4242e917fa61b6abf27573dea5db845c2d1d55287d931259139d121a975e5b9870c0ccf18b9f8034df11ae2cdfa6cdeb2e2207fd77ab79d3cfe33326c337fb76118c2c0c0c2c00800f6a23432670000a378da6368f02c4a4d2bd6cf484d4c29d64f2ad2353463f80f01bf19b080d4242e917fa61b6abf27573dea5db845c2d1d55287d931259139d121a975e5b9870c0ccf18b9f803cdf11ae2cdfa6cdeb2e2207fd77ab79d3cfe33326c337fb76118c2c0c0c2c00800f84c34366700006778da6368702c4a4d2bd6cf484d4c29d6cf4dcccc63f80f017f5293b844fe996ea8fd9e5cf5a877e1160947574b1d6fd667f3961507f9bbd6bbede4f19f91619bf9bb8dd931259139d121a975e5b9870c0ccfb893f37373334bac14928db8181858181801fe9829866700007178da6368702c4a4d2bd6cf484d4c29d6cf4dcccc63f80f017f19b080d4242e917fa61b6abf27573dea5db845c2d1d55287d931259139d121a975e5b9870c0ccf4493f37373334b143432f3324b32137334ad14920db91818581818014aeb2418690000ac00684845414400fffffffffffffffd8626008048726566732f68656164732f62722d303100fffffffffffffffb87220f503300fffffffffffffffb88100f503500fffffffffffffffb887e0f503700fffffffffffffffb896c0f503900fffffffffffffffb8a5a0e58313100fffffffffffffffb8b480f503300fffffffffffffffb8c360f503500fffffffffffffffb8d240f503700fffffffffffffffb8e12000004000015000200000000000000006900002b008040726566732f68656164732f6d61696e00fffffffffffffffc8f001708fd8f6c000004000152454654010000b40000000000000001000000000000000400000000000002d00000000000007082000000000000000000000000000003a600000000000008d09b81c43f"
)

func mustHexBytes(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("hex.DecodeString: %v", err)
	}
	return b
}

func mustID(t *testing.T, format object.Format, h string) object.ID {
	t.Helper()
	id, err := object.ParseID(format, h)
	if err != nil {
		t.Fatalf("ParseID(%q): %v", h, err)
	}
	return id
}

func mustNullID(t *testing.T, format object.Format) object.ID {
	t.Helper()
	id, err := format.NullID()
	if err != nil {
		t.Fatalf("NullID(%v): %v", format, err)
	}
	return id
}

func testIdent(sec int64, offsetMin int16) object.Identity {
	return object.Identity{
		Name:  "Ada Lovelace",
		Email: "ada@example.com",
		When:  object.RecordedTime{Seconds: sec, OffsetMinutes: offsetMin},
	}
}

type mockGitPolicyValidator struct {
	allowOneLevel bool
}

func (m mockGitPolicyValidator) IncludeInScan(raw string) bool {
	return raw == "HEAD" || strings.HasPrefix(raw, "refs/")
}

func (m mockGitPolicyValidator) Validate(_ context.Context, req reference.ValidationRequest) error {
	checkName := func(raw string) error {
		if _, err := reference.NewName(raw); err != nil {
			return err
		}
		if strings.Contains(raw, "..") {
			return &reference.InvalidNameError{Name: raw, Reason: "contains .."}
		}
		if !m.allowOneLevel && !m.IncludeInScan(raw) {
			return &reference.InvalidNameError{Name: raw, Reason: "outside policy domain"}
		}
		return nil
	}
	if req.Op == reference.ValidateOpStoredTarget {
		return checkName(req.StoredTarget)
	}
	return checkName(req.OriginalName.String())
}

type errReaderAt struct{ err error }

func (e errReaderAt) ReadAt([]byte, int64) (int, error) { return 0, e.err }

func byteOID(format object.Format, seed byte) object.ID {
	raw := make([]byte, format.RawSize())
	for i := range raw {
		raw[i] = seed + byte(i*7+1)
	}
	id, err := object.IDFromRawBytes(format, raw)
	if err != nil {
		panic(err)
	}
	return id
}

func mustDirectPeeled(id, peeled object.ID) reference.Value {
	v, err := reference.NewDirectPeeled(id, peeled)
	if err != nil {
		panic(err)
	}
	return v
}

type testCoordHold struct {
	active atomic.Bool
	owner  reference.StoreID
}

func (h *testCoordHold) Active() bool { return h.active.Load() }

func (h *testCoordHold) ValidateForStore(owner reference.StoreID) error {
	if h.owner != owner {
		return &reference.LockHeldError{Resource: "wrong-owner"}
	}
	if !h.active.Load() {
		return &reference.LockHeldError{Resource: "expired-hold"}
	}
	return nil
}

type memHostEntry struct {
	kind HostEntryKind
	data []byte
}

// memStackHost is a concurrency-safe pure in-memory StackHost for exercising
// StackStore, compaction, history, transfer, and cross-stack overlay engines
// without OS filesystem imports.
type memStackHost struct {
	stackPath   string
	stackLockCh chan struct{}

	mu              sync.Mutex
	entries         map[string]memHostEntry
	tableLocks      map[string]struct{}
	openCounts      map[string]int
	totalOpens      int
	busyOnUnlink    bool
	tempSeq         uint64
	storeIdentity   reference.StoreID
	readListHook    func() ([]byte, bool, error)
	openTableErr    map[string]error
	closeTableErr   map[string]error
	listEntriesErr  error
	commitUnknown   error
	unlinkErr       map[string]error
	syncDirErr      error
	beforeRecheckFn func()
	onAcquireLock   func()
}

var (
	_ StackHost             = (*memStackHost)(nil)
	_ CompactionRecheckHook = (*memStackHost)(nil)
)

func newMemStackHost(stackPath string) *memStackHost {
	if stackPath == "" {
		stackPath = "/mem/reftable"
	}
	return &memStackHost{
		stackPath:     stackPath,
		stackLockCh:   make(chan struct{}, 1),
		entries:       make(map[string]memHostEntry),
		tableLocks:    make(map[string]struct{}),
		openCounts:    make(map[string]int),
		openTableErr:  make(map[string]error),
		closeTableErr: make(map[string]error),
		unlinkErr:     make(map[string]error),
	}
}

func (h *memStackHost) StackPath() string          { return h.stackPath }
func (h *memStackHost) TablesListPath() string     { return h.stackPath + "/tables.list" }
func (h *memStackHost) TablesListLockPath() string { return h.stackPath + "/tables.list.lock" }
func (h *memStackHost) TablePath(name string) string {
	return h.stackPath + "/" + name
}

func (h *memStackHost) StoreIdentity() reference.StoreID {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.storeIdentity.IsSet() {
		return h.storeIdentity
	}
	return reference.StoreIDFrom(h)
}

func (h *memStackHost) BeforeCompactionRecheck() {
	h.mu.Lock()
	fn := h.beforeRecheckFn
	h.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (h *memStackHost) putEntry(name string, kind HostEntryKind, data []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.entries[name] = memHostEntry{kind: kind, data: slices.Clone(data)}
}

func (h *memStackHost) ReadTablesList(ctx context.Context) ([]byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	h.mu.Lock()
	hook := h.readListHook
	if hook == nil {
		ent, ok := h.entries["tables.list"]
		if !ok {
			h.mu.Unlock()
			return nil, false, nil
		}
		cp := slices.Clone(ent.data)
		h.mu.Unlock()
		return cp, true, nil
	}
	h.mu.Unlock()
	return hook()
}

type memHostTable struct {
	host   *memStackHost
	name   string
	reader *bytes.Reader
	size   int64
	once   sync.Once
}

func (t *memHostTable) ReadAt(p []byte, off int64) (int, error) {
	return t.reader.ReadAt(p, off)
}

func (t *memHostTable) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return t.reader.ReadAt(p, off)
}

func (t *memHostTable) Size() int64 { return t.size }

func (t *memHostTable) Close() error {
	var err error
	t.once.Do(func() {
		t.host.mu.Lock()
		if c := t.host.openCounts[t.name]; c <= 1 {
			delete(t.host.openCounts, t.name)
		} else {
			t.host.openCounts[t.name] = c - 1
		}
		err = t.host.closeTableErr[t.name]
		t.host.mu.Unlock()
	})
	return err
}

func (h *memStackHost) OpenTableFile(ctx context.Context, name string) (HostTable, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if err, ok := h.openTableErr[name]; ok && err != nil {
		return nil, err
	}
	ent, ok := h.entries[name]
	if !ok {
		return nil, &fs.PathError{Op: "open", Path: h.TablePath(name), Err: fs.ErrNotExist}
	}
	if ent.kind != HostEntryRegular {
		return nil, &reference.StorageFailureError{Path: h.TablePath(name), Op: "open-table", Err: errors.New("not a regular file")}
	}
	h.openCounts[name]++
	h.totalOpens++
	return &memHostTable{
		host:   h,
		name:   name,
		reader: bytes.NewReader(ent.data),
		size:   int64(len(ent.data)),
	}, nil
}

func (h *memStackHost) ListEntries(ctx context.Context) ([]HostDirEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.listEntriesErr != nil {
		return nil, h.listEntriesErr
	}
	out := make([]HostDirEntry, 0, len(h.entries)+len(h.tableLocks))
	for name, ent := range h.entries {
		out = append(out, HostDirEntry{
			Name: name,
			Kind: ent.kind,
			Size: int64(len(ent.data)),
		})
	}
	slices.SortFunc(out, func(a, b HostDirEntry) int {
		return strings.Compare(a.Name, b.Name)
	})
	return out, nil
}

func (h *memStackHost) StatEntry(ctx context.Context, name string) (HostDirEntry, bool, error) {
	if err := ctx.Err(); err != nil {
		return HostDirEntry{}, false, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	ent, ok := h.entries[name]
	if !ok {
		return HostDirEntry{}, false, nil
	}
	return HostDirEntry{Name: name, Kind: ent.kind, Size: int64(len(ent.data))}, true, nil
}

func (h *memStackHost) HasTableLock(ctx context.Context, tableName string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	_, locked := h.tableLocks[tableName]
	if locked {
		return true, nil
	}
	_, fileExists := h.entries[tableName+".lock"]
	return fileExists, nil
}

type memStackLock struct {
	host     *memStackHost
	released bool
}

func (l *memStackLock) LockPath() string { return l.host.TablesListLockPath() }

func (l *memStackLock) PublishTable(
	ctx context.Context,
	minUpdateIndex, maxUpdateIndex uint64,
	curNames []string,
	tableBytes []byte,
	beforeCommit func() error,
) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	tableName, err := AllocRandomTableName(l.host.stackPath, minUpdateIndex, maxUpdateIndex, func(cand string) (bool, error) {
		l.host.mu.Lock()
		_, exists := l.host.entries[cand]
		l.host.mu.Unlock()
		return exists, nil
	})
	if err != nil {
		return "", err
	}
	l.host.putEntry(tableName, HostEntryRegular, tableBytes)
	if beforeCommit != nil {
		if bErr := beforeCommit(); bErr != nil {
			l.host.mu.Lock()
			delete(l.host.entries, tableName)
			l.host.mu.Unlock()
			return "", bErr
		}
	}
	nextNames := make([]string, len(curNames)+1)
	copy(nextNames, curNames)
	nextNames[len(curNames)] = tableName
	listBytes, err := FormatTablesList(nextNames)
	if err != nil {
		l.host.mu.Lock()
		delete(l.host.entries, tableName)
		l.host.mu.Unlock()
		return "", err
	}
	if _, cErr := l.CommitTablesList(ctx, listBytes); cErr != nil {
		l.host.mu.Lock()
		delete(l.host.entries, tableName)
		l.host.mu.Unlock()
		return "", cErr
	}
	return tableName, nil
}

func (l *memStackLock) CommitTablesList(ctx context.Context, listBytes []byte) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	l.host.mu.Lock()
	if l.released {
		l.host.mu.Unlock()
		return false, errors.New("memStackLock already released")
	}
	if l.host.commitUnknown != nil {
		err := l.host.commitUnknown
		l.released = true
		delete(l.host.entries, "tables.list.lock")
		l.host.mu.Unlock()
		<-l.host.stackLockCh
		return true, err
	}
	l.host.entries["tables.list"] = memHostEntry{kind: HostEntryRegular, data: slices.Clone(listBytes)}
	delete(l.host.entries, "tables.list.lock")
	l.released = true
	l.host.mu.Unlock()
	<-l.host.stackLockCh
	return false, nil
}

func (l *memStackLock) Rollback() error {
	l.host.mu.Lock()
	if l.released {
		l.host.mu.Unlock()
		return nil
	}
	delete(l.host.entries, "tables.list.lock")
	l.released = true
	l.host.mu.Unlock()
	<-l.host.stackLockCh
	return nil
}

func (h *memStackHost) AcquireStackLock(ctx context.Context, waitBound time.Duration) (StackLock, error) {
	if _, err := reference.AcquireChannelLock(
		ctx,
		h.stackLockCh,
		waitBound,
		"tables.list",
		h.TablesListLockPath(),
	); err != nil {
		return nil, err
	}
	h.mu.Lock()
	h.entries["tables.list.lock"] = memHostEntry{kind: HostEntryRegular}
	onAcquire := h.onAcquireLock
	h.mu.Unlock()
	if onAcquire != nil {
		onAcquire()
	}
	return &memStackLock{host: h}, nil
}

type memTableLock struct {
	host *memStackHost
	name string
	once sync.Once
}

func (l *memTableLock) Release() error {
	l.once.Do(func() {
		l.host.mu.Lock()
		delete(l.host.tableLocks, l.name)
		delete(l.host.entries, l.name+".lock")
		l.host.mu.Unlock()
	})
	return nil
}

func (h *memStackHost) AcquireTableLock(ctx context.Context, tableName string, _ time.Duration) (TableLock, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lockName := tableName + ".lock"
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, busy := h.tableLocks[tableName]; busy {
		return nil, &reference.LockHeldError{
			Path:     h.TablePath(lockName),
			Resource: "reftable-table",
		}
	}
	if _, exists := h.entries[lockName]; exists {
		return nil, &reference.LockHeldError{
			Path:     h.TablePath(lockName),
			Resource: "reftable-table",
		}
	}
	h.tableLocks[tableName] = struct{}{}
	h.entries[lockName] = memHostEntry{kind: HostEntryRegular}
	return &memTableLock{host: h, name: tableName}, nil
}

type memStagedTable struct {
	host     *memStackHost
	tempName string
	data     []byte
	cleaned  bool
}

func (s *memStagedTable) Publish(ctx context.Context, minUpdateIndex, maxUpdateIndex uint64) (string, func(), error) {
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	tableName, err := AllocRandomTableName(s.host.stackPath, minUpdateIndex, maxUpdateIndex, func(cand string) (bool, error) {
		s.host.mu.Lock()
		_, exists := s.host.entries[cand]
		s.host.mu.Unlock()
		return exists, nil
	})
	if err != nil {
		return "", nil, err
	}
	s.host.mu.Lock()
	delete(s.host.entries, s.tempName)
	s.host.entries[tableName] = memHostEntry{kind: HostEntryRegular, data: slices.Clone(s.data)}
	s.cleaned = true
	s.host.mu.Unlock()
	discard := func() {
		s.host.mu.Lock()
		delete(s.host.entries, tableName)
		s.host.mu.Unlock()
	}
	return tableName, discard, nil
}

func (s *memStagedTable) Cleanup() error {
	s.host.mu.Lock()
	if !s.cleaned {
		delete(s.host.entries, s.tempName)
		s.cleaned = true
	}
	s.host.mu.Unlock()
	return nil
}

func (h *memStackHost) StageTable(ctx context.Context, tableBytes []byte) (StagedTable, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	h.mu.Lock()
	h.tempSeq++
	tempName := fmt.Sprintf(".tmp_reftable_%d", h.tempSeq)
	cp := slices.Clone(tableBytes)
	h.entries[tempName] = memHostEntry{kind: HostEntryRegular, data: cp}
	h.mu.Unlock()
	return &memStagedTable{host: h, tempName: tempName, data: cp}, nil
}

func (h *memStackHost) UnlinkTable(name string) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err, ok := h.unlinkErr[name]; ok && err != nil {
		return errors.Is(err, ErrOpenReaderBusy), err
	}
	if h.busyOnUnlink && h.openCounts[name] > 0 {
		return true, ErrOpenReaderBusy
	}
	if _, ok := h.entries[name]; !ok {
		return false, &fs.PathError{Op: "unlink", Path: h.TablePath(name), Err: fs.ErrNotExist}
	}
	delete(h.entries, name)
	return false, nil
}

func (h *memStackHost) SyncStackDir() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.syncDirErr
}
