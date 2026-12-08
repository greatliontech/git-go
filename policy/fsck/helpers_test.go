package fsck_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/lib/zlibstream"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/midx"
	"github.com/greatliontech/git-go/object/multi"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/policy/fsck"
	"github.com/greatliontech/git-go/policy/refpolicy"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/revision/bitmap"
	"github.com/greatliontech/git-go/revision/commitgraph"
	"github.com/greatliontech/git-go/stores/index/mem"
	"github.com/greatliontech/git-go/stores/object/commitgraph"
	"github.com/greatliontech/git-go/stores/object/loose"
	"github.com/greatliontech/git-go/stores/object/mem"
	"github.com/greatliontech/git-go/stores/object/midx"
	"github.com/greatliontech/git-go/stores/object/pack"
	"github.com/greatliontech/git-go/stores/reference/files"
	"github.com/greatliontech/git-go/stores/reference/mem"
)

type memFsckEnv struct {
	objs *objmem.Store
	refs *refmem.Store
	idx  *idxmem.Store
}

func newMemFsckEnv(t *testing.T, format object.Format) *memFsckEnv {
	t.Helper()
	objs, storeErr := objmem.New(format, objmem.DefaultOptions())
	if storeErr != nil {
		t.Fatalf("objmem.New: %v", storeErr)
	}
	refs, storeErr2 := refmem.New(format, refmem.DefaultOptions())
	if storeErr2 != nil {
		t.Fatalf("refmem.New: %v", storeErr2)
	}
	idx, storeErr3 := idxmem.New(format, idxmem.Options{})
	if storeErr3 != nil {
		t.Fatalf("idxmem.New: %v", storeErr3)
	}
	return &memFsckEnv{
		objs: objs,
		refs: refs,
		idx:  idx,
	}
}

func (e *memFsckEnv) parts() fsck.Parts {
	return fsck.Parts{
		Format:       e.objs.Format(),
		LocalObjects: e.objs,
		References:   e.refs,
		Index:        e.idx,
	}
}

type stubPromisorStore struct {
	*objmem.Store
	promisorIDs []object.ID
	promisedIDs []object.ID
}

var _ promisor.Persister = (*stubPromisorStore)(nil)

func newStubPromisorStore(base *objmem.Store) *stubPromisorStore {
	return &stubPromisorStore{Store: base}
}

func (s *stubPromisorStore) PromisorObjects(ctx context.Context) ([]object.ID, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return object.NormalizeIDSet(s.promisorIDs), nil
}

func (s *stubPromisorStore) PromisedIDs(ctx context.Context) ([]object.ID, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return object.NormalizeIDSet(s.promisedIDs), nil
}

func (s *stubPromisorStore) PersistPromisor(ctx context.Context, objs ...object.Object) error {
	for _, obj := range objs {
		if err := s.Store.Persist(ctx, obj); err != nil {
			return err
		}
		s.promisorIDs = append(s.promisorIDs, obj.ID())
		links, err := object.Links(ctx, obj)
		if err == nil {
			for _, l := range links {
				has, _ := s.Store.Has(ctx, l.ID)
				if !has {
					s.promisedIDs = append(s.promisedIDs, l.ID)
				}
			}
		}
	}
	return nil
}

func persistRawObject(t *testing.T, store object.Persister, format object.Format, kind object.Kind, payload []byte) object.ID {
	t.Helper()
	ctx := context.Background()
	hdr, err := object.FormatObjectHeader(kind, uint64(len(payload)))
	if err != nil {
		t.Fatal(err)
	}
	h, err := object.NewRawHasher(format)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = h.Write(hdr)
	_, _ = h.Write(payload)
	id, err := h.SumID()
	if err != nil {
		t.Fatal(err)
	}
	obj, err := object.NewLazyObject(id, kind, object.NewBytesContent(payload), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Persist(ctx, obj); err != nil {
		t.Fatal(err)
	}
	return id
}

func buildRawTreeEntry(modeOctal, name string, id object.ID) []byte {
	var out []byte
	out = append(out, modeOctal...)
	out = append(out, ' ')
	out = append(out, name...)
	out = append(out, 0)
	out = append(out, id.RawBytes()...)
	return out
}

func persistValidCommit(t *testing.T, store object.Persister, format object.Format, treeID object.ID, parents []object.ID, msg string) object.ID {
	t.Helper()
	var buf []byte
	buf = append(buf, fmt.Sprintf("tree %s\n", treeID)...)
	for _, p := range parents {
		buf = append(buf, fmt.Sprintf("parent %s\n", p)...)
	}
	buf = append(buf, "author Ada Lovelace <ada@example.com> 1700000000 +0000\n"...)
	buf = append(buf, "committer Ada Lovelace <ada@example.com> 1700000000 +0000\n\n"...)
	buf = append(buf, msg...)
	return persistRawObject(t, store, format, object.KindCommit, buf)
}

func setDirectRef(t *testing.T, refs reference.Updater, rawName string, id object.ID) {
	t.Helper()
	name := reference.MustNewName(rawName)
	val, err := reference.NewDirect(id)
	if err != nil {
		t.Fatal(err)
	}
	_, err = refs.Update(context.Background(), reference.Batch{
		Updates: []reference.Update{{Name: name, New: reference.SetValue(val)}},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func setSymRef(t *testing.T, refs reference.Updater, rawName, target string) {
	t.Helper()
	name := reference.MustNewName(rawName)
	val, err := reference.NewSymbolic(reference.MustNewName(target))
	if err != nil {
		t.Fatal(err)
	}
	_, err = refs.Update(context.Background(), reference.Batch{
		Updates: []reference.Update{{Name: name, New: reference.SetValue(val)}},
	})
	if err != nil {
		t.Fatal(err)
	}
}

type corruptStreamReader struct {
	base       object.Reader
	corruptIDs map[object.ID]error
	badBodyIDs map[object.ID][]byte
	failAtID   object.ID
	failErr    error
}

func (r *corruptStreamReader) Format() object.Format {
	if f, ok := object.UnwrapAs[object.Formatter](r.base); ok {
		return f.Format()
	}
	return object.SHA1
}

func (r *corruptStreamReader) Each(ctx context.Context, fn func(object.ID) error) error {
	sc, ok := object.UnwrapAs[object.Scanner](r.base)
	if !ok {
		return errors.New("missing scanner")
	}
	return sc.Each(ctx, fn)
}

func (r *corruptStreamReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if r.failErr != nil && id == r.failAtID {
		return nil, r.failErr
	}
	if err, ok := r.corruptIDs[id]; ok {
		return nil, err
	}
	obj, err := r.base.Object(ctx, id)
	if err != nil {
		return nil, err
	}
	if badPayload, ok := r.badBodyIDs[id]; ok {
		sz, sErr := obj.Size(ctx)
		if sErr != nil {
			return nil, sErr
		}
		return object.NewLazyObject(id, obj.Kind(), fixedSizeContent{size: sz, data: badPayload}, r)
	}
	return obj, nil
}

type fixedSizeContent struct {
	size uint64
	data []byte
}

func (c fixedSizeContent) Size(context.Context) (uint64, error) {
	return c.size, nil
}

func (c fixedSizeContent) Open(context.Context) (io.ReadCloser, error) {
	return io.NopCloser(bytesReader(c.data)), nil
}

type byteSliceReader struct {
	data []byte
	pos  int
}

func bytesReader(b []byte) io.Reader { return &byteSliceReader{data: b} }

func (r *byteSliceReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.pos:])
	r.pos += n
	return n, nil
}

func zlibCompress(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw, err := zlibstream.NewWriterLevel(&buf, zlibstream.DefaultCompression)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type brickDirSource struct {
	*multi.Union
	objectsDir string
	altDirs    []string
	format     object.Format
	loose      *objloose.Store
	packs      *objpack.Store
	midx       *objmidx.Store
	authReader object.Reader
}

func openBrickDirSource(t *testing.T, objectsDir string, altSources []*brickDirSource, format object.Format) *brickDirSource {
	t.Helper()
	ctx := context.Background()
	packDir := filepath.Join(objectsDir, "pack")
	if err := os.MkdirAll(packDir, 0o755); err != nil {
		t.Fatal(err)
	}
	looseSt, err := objloose.Open(ctx, objectsDir, format, objloose.Options{})
	if err != nil {
		t.Fatal(err)
	}
	packSt, err := objpack.Open(context.Background(), packDir, format, objpack.Options{
		RequirePackForIdx: true,
		IgnoreCorruptRev:  true,
		LexicalOrder:      true,
		ReadReverseIndex:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	midxSt, err := objmidx.Open(context.Background(), packDir, format, packSt, objmidx.Options{})
	if err != nil {
		t.Fatal(err)
	}
	localUnion, err := multi.NewUnion(format, looseSt, midxSt, packSt)
	if err != nil {
		t.Fatal(err)
	}
	var altDirs []string
	authTiers := []multi.ReadTier{localUnion}
	for _, alt := range altSources {
		altDirs = append(altDirs, alt.objectsDir)
		authTiers = append(authTiers, alt.Union)
	}
	authUnion, err := multi.NewUnion(format, authTiers...)
	if err != nil {
		t.Fatal(err)
	}
	b := &brickDirSource{
		Union:      localUnion,
		objectsDir: objectsDir,
		altDirs:    altDirs,
		format:     format,
		loose:      looseSt,
		packs:      packSt,
		midx:       midxSt,
		authReader: authUnion,
	}
	t.Cleanup(func() {
		_ = packSt.Close()
	})
	return b
}

func (b *brickDirSource) Persist(ctx context.Context, objs ...object.Object) error {
	return b.loose.Persist(ctx, objs...)
}

func (b *brickDirSource) PublishPackBytes(ctx context.Context, packBytes []byte, opts objpack.PackPublishOptions) error {
	_, err := b.packs.PublishPackBytes(ctx, packBytes, opts)
	return err
}

func (b *brickDirSource) WriteMIDX(ctx context.Context, opts midx.CandidateWriteOptions) error {
	_, err := b.midx.WriteWithSubject(ctx, opts, "brick-test")
	return err
}

func (b *brickDirSource) WriteBitmap(ctx context.Context) (string, error) {
	res, err := b.midx.WriteActiveBitmap(ctx, b.authReader, objmidx.DefaultBitmapWriteOptions())
	if err != nil {
		return "", err
	}
	return res.Path, nil
}

func (b *brickDirSource) WriteCommitGraph(ctx context.Context, opts objcommitgraph.WriteOptions) error {
	cg, err := objcommitgraph.Open(ctx, b.objectsDir, b.altDirs, b.format, b.authReader, nil, objcommitgraph.Options{
		CreateParents:         true,
		DeferInitialDiscovery: true,
	})
	if err != nil {
		return err
	}
	defer func() { _ = cg.Close() }()
	_, err = cg.Write(ctx, opts)
	return err
}

func (b *brickDirSource) VerifyPhysical(ctx context.Context) (object.VerifyReport, error) {
	return b.Union.VerifyPhysical(ctx)
}

func (b *brickDirSource) VerifyPhysicalWithOptions(ctx context.Context, opts object.VerifyOptions) (object.VerifyReport, error) {
	return b.Union.VerifyPhysicalWithOptions(ctx, opts)
}

func (b *brickDirSource) VerifyMIDX(ctx context.Context) (object.VerifyReport, error) {
	return b.midx.VerifyMIDX(ctx)
}

func (b *brickDirSource) VerifyCommitGraph(ctx context.Context, opts commitgraph.VerifyOptions) (commitgraph.VerifyReport, error) {
	cg, err := objcommitgraph.Open(ctx, b.objectsDir, b.altDirs, b.format, b.authReader, nil, objcommitgraph.Options{
		DeferInitialDiscovery: true,
	})
	if err != nil {
		return commitgraph.VerifyReport{}, err
	}
	defer func() { _ = cg.Close() }()
	return cg.VerifyLocal(ctx, opts)
}

func (b *brickDirSource) VerifyBitmaps(ctx context.Context) (bitmap.VerifyReport, error) {
	var examined []string
	var findings []bitmap.Finding
	mRep, err := b.midx.VerifyActiveBitmap(ctx, b.authReader, objmidx.DefaultBitmapVerifyOptions())
	if err != nil {
		return bitmap.VerifyReport{}, err
	}
	if !mRep.Absent {
		examined = append(examined, mRep.ExaminedFiles...)
		findings = append(findings, mRep.Findings...)
	}
	pRep, pErr := b.packs.VerifyAllBitmaps(ctx, b.authReader, objpack.DefaultBitmapVerifyOptions())
	if pErr != nil {
		return bitmap.VerifyReport{}, pErr
	}
	if !pRep.Absent {
		examined = append(examined, pRep.ExaminedFiles...)
		findings = append(findings, pRep.Findings...)
	}
	return bitmap.VerifyReport{
		Absent:        len(examined) == 0 && len(findings) == 0,
		ExaminedFiles: examined,
		Findings:      findings,
	}, nil
}

func assertPanics(t *testing.T, label string, fn func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatalf("%s: expected panic", label)
		}
	}()
	fn()
}

func hexID(t *testing.T, format object.Format, ch byte) object.ID {
	t.Helper()
	id, err := object.ParseID(format, strings.Repeat(string(ch), format.HexSize()))
	if err != nil {
		t.Fatalf("ParseID: %v", err)
	}
	return id
}

func sampleID(format object.Format, fill byte) object.ID {
	raw := make([]byte, format.RawSize())
	for i := range raw {
		raw[i] = fill + byte(i)
	}
	id, err := object.IDFromRawBytes(format, raw)
	if err != nil {
		panic(err)
	}
	return id
}

func nativeVerifyRefName(name string, packed bool) bool {
	if packed {
		return refpolicy.IsValidPackedRefName(name)
	}
	return refpolicy.IsRootName(name) || refpolicy.IsValidNativeRefSyntax(name, false)
}

func isGitDirMetadata(rel string, _ bool) bool {
	return refpolicy.IsGitDirMetadataPath(rel)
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

func nativeFilesOptions() reffiles.Options {
	opts := reffiles.DefaultOptions()
	opts.IgnorePath = isGitDirMetadata
	opts.MemberFilter = refpolicy.IsGitDirMember
	opts.SymlinkTargetMatcher = refpolicy.IsSymlinkRefTarget
	opts.VerifyRefName = nativeVerifyRefName
	return opts
}

func initWorktreeRefLayout(t *testing.T, reftableBackend bool) (commonDir, wt1Dir, wt2Dir string) {
	t.Helper()
	root := t.TempDir()
	commonDir = filepath.Join(root, "common.git")
	wt1Dir = filepath.Join(commonDir, "worktrees", "wt1")
	wt2Dir = filepath.Join(commonDir, "worktrees", "wt2")
	for _, d := range []string{commonDir, wt1Dir, wt2Dir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if reftableBackend {
			if err := os.MkdirAll(filepath.Join(d, "reftable"), 0o755); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := os.MkdirAll(filepath.Join(d, "refs"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	return commonDir, wt1Dir, wt2Dir
}

type cancelAfterNContext struct {
	context.Context
	allowLeft atomic.Int32
}

func (c *cancelAfterNContext) Err() error {
	if c.allowLeft.Add(-1) < 0 {
		return context.Canceled
	}
	return c.Context.Err()
}

type minimalStore struct {
	format  object.Format
	refs    map[string]reference.Ref
	eachErr error
}

func (m *minimalStore) Format() object.Format { return m.format }

func (m *minimalStore) Lookup(_ context.Context, n reference.Name) (reference.Value, error) {
	r, ok := m.refs[n.String()]
	if !ok {
		return reference.Value{}, &reference.NotExistError{Name: n}
	}
	if r.Broken {
		return reference.Value{}, &reference.CorruptError{Location: n.String(), Detail: r.BrokenDetail}
	}
	return r.Value, nil
}

func (m *minimalStore) Each(_ context.Context, prefix string, fn func(reference.Ref) error) error {
	if m.eachErr != nil {
		return m.eachErr
	}
	keys := make([]string, 0, len(m.refs))
	for k := range m.refs {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	for _, k := range keys {
		if err := fn(m.refs[k]); err != nil {
			return err
		}
	}
	return nil
}

func (m *minimalStore) Update(_ context.Context, _ reference.Batch) (reference.BatchResult, error) {
	return reference.BatchResult{}, nil
}

type rawProviderStore struct {
	filtered *minimalStore
	raw      *minimalStore
}

func (s *rawProviderStore) Format() object.Format { return s.filtered.Format() }
func (s *rawProviderStore) Lookup(ctx context.Context, n reference.Name) (reference.Value, error) {
	return s.filtered.Lookup(ctx, n)
}
func (s *rawProviderStore) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return s.filtered.Each(ctx, prefix, fn)
}
func (s *rawProviderStore) Update(ctx context.Context, b reference.Batch) (reference.BatchResult, error) {
	return s.filtered.Update(ctx, b)
}
func (s *rawProviderStore) RawStore() reference.Store { return s.raw }

type bindableOnlyStore struct {
	filtered   *minimalStore
	raw        *minimalStore
	unbound    bool
	unbindHits *int
}

func (s *bindableOnlyStore) active() *minimalStore {
	if s.unbound {
		return s.raw
	}
	return s.filtered
}

func (s *bindableOnlyStore) Format() object.Format { return s.active().Format() }
func (s *bindableOnlyStore) Lookup(ctx context.Context, n reference.Name) (reference.Value, error) {
	return s.active().Lookup(ctx, n)
}
func (s *bindableOnlyStore) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return s.active().Each(ctx, prefix, fn)
}
func (s *bindableOnlyStore) Update(ctx context.Context, b reference.Batch) (reference.BatchResult, error) {
	return s.active().Update(ctx, b)
}
func (s *bindableOnlyStore) WithValidator(v reference.Validator) reference.Store {
	if s.unbindHits != nil && v == nil {
		*s.unbindHits++
	}
	return &bindableOnlyStore{
		filtered:   s.filtered,
		raw:        s.raw,
		unbound:    v == nil,
		unbindHits: s.unbindHits,
	}
}

type testWrappedStore struct {
	reference.StoreDecorator
	v reference.Validator
}

func wrapStoreForTest(base reference.Store, v reference.Validator) reference.Store {
	if v == nil {
		return base
	}
	if vb, ok := base.(reference.ValidatorBindable); ok {
		return vb.WithValidator(v)
	}
	return &testWrappedStore{StoreDecorator: reference.StoreDecorator{Base: base}, v: v}
}

func (s *testWrappedStore) WithValidator(v reference.Validator) reference.Store {
	if v == nil {
		return s.Base
	}
	return wrapStoreForTest(s.Base, v)
}

type midCancelAbortStore struct {
	entries    []reference.Ref
	cancelAt   int
	cancelFunc context.CancelFunc
	abortErr   error
}

func (s *midCancelAbortStore) Format() object.Format { return object.SHA1 }
func (s *midCancelAbortStore) Lookup(context.Context, reference.Name) (reference.Value, error) {
	return reference.Value{}, reference.ErrNotExist
}
func (s *midCancelAbortStore) Update(context.Context, reference.Batch) (reference.BatchResult, error) {
	return reference.BatchResult{}, nil
}
func (s *midCancelAbortStore) Each(_ context.Context, _ string, fn func(reference.Ref) error) error {
	for i, e := range s.entries {
		if i == s.cancelAt && s.cancelFunc != nil {
			s.cancelFunc()
		}
		if err := fn(e); err != nil {
			return err
		}
		if i == s.cancelAt && s.abortErr != nil {
			return s.abortErr
		}
	}
	return nil
}
