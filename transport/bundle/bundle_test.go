package bundle_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/transport/bundle"
	"github.com/greatliontech/stipulator/stipulate"
)

type bundleMemStore struct {
	mu   sync.RWMutex
	fmt  object.Format
	objs map[object.ID]object.Object
}

func newBundleMemStore(fmt object.Format) *bundleMemStore {
	return &bundleMemStore{fmt: fmt, objs: make(map[object.ID]object.Object)}
}

func (s *bundleMemStore) Format() object.Format { return s.fmt }

func (s *bundleMemStore) Has(_ context.Context, id object.ID) (bool, error) {
	s.mu.RLock()
	_, ok := s.objs[id]
	s.mu.RUnlock()
	return ok, nil
}

func (s *bundleMemStore) Object(_ context.Context, id object.ID) (object.Object, error) {
	s.mu.RLock()
	o, ok := s.objs[id]
	s.mu.RUnlock()
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return o, nil
}

func (s *bundleMemStore) Persist(ctx context.Context, objs ...object.Object) error {
	for _, obj := range objs {
		raw, err := object.ReadAll(ctx, obj)
		if err != nil {
			return err
		}
		stored, err := object.NewLazyObject(obj.ID(), obj.Kind(), object.NewBytesContent(raw), s)
		if err != nil {
			return err
		}
		s.mu.Lock()
		s.objs[obj.ID()] = stored
		s.mu.Unlock()
	}
	return nil
}

func (s *bundleMemStore) putRaw(ctx context.Context, kind object.Kind, payload []byte) object.ID {
	content := object.NewBytesContent(slices.Clone(payload))
	id, err := object.ComputeID(ctx, s.fmt, kind, content)
	if err != nil {
		panic(err)
	}
	lazy, err := object.NewLazyObject(id, kind, content, s)
	if err != nil {
		panic(err)
	}
	s.mu.Lock()
	s.objs[id] = lazy
	s.mu.Unlock()
	return id
}

func (s *bundleMemStore) putCommitChain(ctx context.Context, n int) []object.ID {
	ids := make([]object.ID, n)
	var parents []object.ID
	for i := range n {
		bID := s.putRaw(ctx, object.KindBlob, []byte(fmt.Sprintf("blob-%d\n", i)))
		var trBuf bytes.Buffer
		fmt.Fprintf(&trBuf, "%o file.txt\x00", uint32(object.ModeRegular))
		trBuf.Write(bID.RawBytes())
		tID := s.putRaw(ctx, object.KindTree, trBuf.Bytes())

		var cmBuf bytes.Buffer
		fmt.Fprintf(&cmBuf, "tree %s\n", tID)
		for _, p := range parents {
			fmt.Fprintf(&cmBuf, "parent %s\n", p)
		}
		sig := fmt.Sprintf("Bundle Author <b@example.com> %d +0000", 1700050000+i*10)
		fmt.Fprintf(&cmBuf, "author %s\ncommitter %s\n\ncommit %d\n", sig, sig, i)
		cID := s.putRaw(ctx, object.KindCommit, cmBuf.Bytes())
		ids[i] = cID
		parents = []object.ID{cID}
	}
	return ids
}

func TestWriteBundleUnbundlePrerequisitesShallowRejectionAndReadOnlyPush(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-bundle-operations",
		"REQ-carrier-bundle-pack",
		"REQ-carrier-bundle-fetch",
		"REQ-carrier-bundle-no-shallow",
		"REQ-carrier-bundle-write",
		"REQ-carrier-bundle-write-format",
		"REQ-carrier-bundle-format-mismatch",
		"REQ-carrier-bundle-filter",
		"REQ-carrier-bundle-live",
	)

	ctx := context.Background()

	// 1. Push to an existing bundle is refused as CarrierFailure (`REQ-carrier-bundle-operations`)!
	if err := bundle.RefusePush(); !errors.Is(err, bundle.ErrCarrierFailure) {
		t.Fatalf("RefusePush() = %v, want ErrCarrierFailure", err)
	}

	for _, fmtKind := range []object.Format{object.SHA1, object.SHA256} {
		src := newBundleMemStore(fmtKind)
		chain := src.putCommitChain(ctx, 3)

		// Write incremental bundle (c1..c2 with prerequisite c0)!
		wOpts := bundle.DefaultWriteOptions()
		wOpts.Objects = src
		wOpts.Header = bundle.Header{
			Version:       bundle.VersionAuto,
			Format:        fmtKind,
			Prerequisites: []bundle.Prerequisite{{ID: chain[0], Comment: "base commit"}},
			Heads:         []bundle.Head{{ID: chain[2], Name: "refs/heads/main"}},
		}

		var bundleBytes bytes.Buffer
		wRes, err := bundle.WriteBundle(ctx, &bundleBytes, wOpts)
		if err != nil {
			t.Fatalf("[%s] WriteBundle: %v", fmtKind, err)
		}
		if !wRes.PackChecksum.IsSet() || wRes.BytesWritten != int64(bundleBytes.Len()) {
			t.Fatalf("[%s] unexpected WriteResult: %+v", fmtKind, wRes)
		}

		// 2. Unbundling into an empty store fails with ErrPrerequisiteMissing naming chain[0]!
		emptyDst := newBundleMemStore(fmtKind)
		uOpts := bundle.DefaultUnbundleOptions()
		uOpts.Format = fmtKind
		uOpts.Objects = emptyDst
		uOpts.Store = emptyDst
		var preErr *bundle.PrerequisiteMissingError
		if _, err := bundle.Unbundle(ctx, bytes.NewReader(bundleBytes.Bytes()), uOpts); !errors.As(err, &preErr) || !slices.Contains(preErr.MissingIDs, chain[0]) {
			t.Fatalf("[%s] expected PrerequisiteMissingError(%s), got %v", fmtKind, chain[0], err)
		}

		// 3. `REQ-carrier-bundle-no-shallow`: if receiver holds chain[1] ONLY as a shallow commit
		// whose parent chain[0] is missing (even when wrapped in shallow.WithBoundaries!),
		// a bundle with prerequisite chain[1] MUST still fail with ErrPrerequisiteMissing!
		inc2Opts := bundle.DefaultWriteOptions()
		inc2Opts.Objects = src
		inc2Opts.Header = bundle.Header{
			Version:       bundle.VersionAuto,
			Format:        fmtKind,
			Prerequisites: []bundle.Prerequisite{{ID: chain[1]}},
			Heads:         []bundle.Head{{ID: chain[2], Name: "refs/heads/main"}},
		}
		var inc2Bytes bytes.Buffer
		if _, err := bundle.WriteBundle(ctx, &inc2Bytes, inc2Opts); err != nil {
			t.Fatalf("[%s] WriteBundle(inc2): %v", fmtKind, err)
		}

		shallowLikeDst := newBundleMemStore(fmtKind)
		// Copy ONLY chain[1] + its tree + blob (WITHOUT parent chain[0]!) into shallowLikeDst.
		c1Obj, _ := src.Object(ctx, chain[1])
		_ = shallowLikeDst.Persist(ctx, c1Obj)
		t1Obj, _ := c1Obj.(object.Commit).Tree(ctx)
		_ = shallowLikeDst.Persist(ctx, t1Obj)
		t1Ents, _ := t1Obj.Entries(ctx)
		for _, e := range t1Ents {
			bObj, _ := src.Object(ctx, e.TargetID())
			_ = shallowLikeDst.Persist(ctx, bObj)
		}

		uShallowOpts := bundle.DefaultUnbundleOptions()
		uShallowOpts.Format = fmtKind
		uShallowOpts.Objects = shallow.WithBoundaries(shallowLikeDst, []object.ID{chain[1]})
		uShallowOpts.Store = shallowLikeDst
		if _, err := bundle.Unbundle(ctx, bytes.NewReader(inc2Bytes.Bytes()), uShallowOpts); !errors.As(err, &preErr) || !slices.Contains(preErr.MissingIDs, chain[0]) {
			t.Fatalf("[%s] shallow receiver missing parent %s must fail PrerequisiteMissingError, got %v", fmtKind, chain[0], err)
		}

		// 4. Populate complete chain[0] closure in receiver -> Unbundle succeeds and resolves delta bases!
		validDst := newBundleMemStore(fmtKind)
		c0Obj, _ := src.Object(ctx, chain[0])
		_ = validDst.Persist(ctx, c0Obj)
		t0Obj, _ := c0Obj.(object.Commit).Tree(ctx)
		_ = validDst.Persist(ctx, t0Obj)
		t0Ents, _ := t0Obj.Entries(ctx)
		for _, e := range t0Ents {
			bObj, _ := src.Object(ctx, e.TargetID())
			_ = validDst.Persist(ctx, bObj)
		}

		uValidOpts := bundle.DefaultUnbundleOptions()
		uValidOpts.Format = fmtKind
		uValidOpts.Objects = validDst
		uValidOpts.Store = validDst
		uRes, err := bundle.Unbundle(ctx, bytes.NewReader(bundleBytes.Bytes()), uValidOpts)
		if err != nil {
			t.Fatalf("[%s] Unbundle into valid receiver: %v", fmtKind, err)
		}
		if ok, _ := validDst.Has(ctx, chain[2]); !ok || uRes.Pack.PackChecksum != wRes.PackChecksum {
			t.Fatalf("[%s] missing unbundled head %s or checksum mismatch", fmtKind, chain[2])
		}

		// 5. Trailing garbage after the single pack fails with ErrInvalidBundle AND
		// leaves a fresh destination store untouched (`REQ-carrier-bundle-pack`)!
		freshTrailingDst := newBundleMemStore(fmtKind)
		_ = freshTrailingDst.Persist(ctx, c0Obj, t0Obj)
		for _, e := range t0Ents {
			bObj, _ := src.Object(ctx, e.TargetID())
			_ = freshTrailingDst.Persist(ctx, bObj)
		}
		uGarbageOpts := bundle.DefaultUnbundleOptions()
		uGarbageOpts.Format = fmtKind
		uGarbageOpts.Objects = freshTrailingDst
		uGarbageOpts.Store = freshTrailingDst
		withGarbage := append(slices.Clone(bundleBytes.Bytes()), []byte("EXTRA")...)
		if _, err := bundle.Unbundle(ctx, bytes.NewReader(withGarbage), uGarbageOpts); !errors.Is(err, bundle.ErrInvalidBundle) {
			t.Fatalf("[%s] expected ErrInvalidBundle on trailing bytes after pack, got %v", fmtKind, err)
		}
		if ok, _ := freshTrailingDst.Has(ctx, chain[2]); ok {
			t.Fatalf("[%s] Unbundle persisted objects into Store despite trailing bytes after pack!", fmtKind)
		}

		// 6. Decorated `Store` implementing `object.AnyUnwrapper` infers `Format` and detects format mismatch when `opts.Format == FormatUnset`.
		decDst := newBundleMemStore(fmtKind)
		_ = decDst.Persist(ctx, c0Obj, t0Obj)
		for _, e := range t0Ents {
			bObj, _ := src.Object(ctx, e.TargetID())
			_ = decDst.Persist(ctx, bObj)
		}
		uDecOpts := bundle.DefaultUnbundleOptions()
		uDecOpts.Objects = plainBundleReader{inner: decDst}
		uDecOpts.Store = unwrappedBundlePersister{inner: decDst}
		if _, err := bundle.Unbundle(ctx, bytes.NewReader(bundleBytes.Bytes()), uDecOpts); err != nil {
			t.Fatalf("[%s] Unbundle with decorated Store (FormatUnset): %v", fmtKind, err)
		}
		otherFmt := object.SHA256
		if fmtKind == object.SHA256 {
			otherFmt = object.SHA1
		}
		uMisOpts := uDecOpts
		uMisOpts.Store = unwrappedBundlePersister{inner: newBundleMemStore(otherFmt)}
		if _, err := bundle.Unbundle(ctx, bytes.NewReader(bundleBytes.Bytes()), uMisOpts); !errors.Is(err, object.ErrFormatMismatch) {
			t.Fatalf("[%s] expected ErrFormatMismatch from decorated Store, got %v", fmtKind, err)
		}
	}
}

type plainBundleReader struct {
	inner object.Reader
}

func (r plainBundleReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	return r.inner.Object(ctx, id)
}

type unwrappedBundlePersister struct {
	inner object.Persister
}

func (p unwrappedBundlePersister) Persist(ctx context.Context, objs ...object.Object) error {
	return p.inner.Persist(ctx, objs...)
}

func (p unwrappedBundlePersister) UnwrapDecorator() any { return p.inner }

type bundleStreamPubRecorder struct {
	dst         *bundleMemStore
	streamCalls int
}

func (r *bundleStreamPubRecorder) Format() object.Format { return r.dst.Format() }

func (r *bundleStreamPubRecorder) PublishPack(ctx context.Context, packBytes []byte, idxEntries []pack.IndexEntry, packChecksum object.ID, opts pack.PublishOptions) (string, error) {
	return r.PublishPackStream(ctx, bytes.NewReader(packBytes), idxEntries, packChecksum, opts)
}

func (r *bundleStreamPubRecorder) PublishPackStream(ctx context.Context, rd io.Reader, _ []pack.IndexEntry, packChecksum object.ID, _ pack.PublishOptions) (string, error) {
	raw, err := io.ReadAll(rd)
	if err != nil {
		return "", err
	}
	if _, err := pack.Ingest(ctx, r.dst.Format(), bytes.NewReader(raw), pack.IngestOptions{
		Store:               r.dst,
		MaxInputBytes:       16 << 20,
		MaxWholeObjectBytes: 16 << 20,
		MaxDeltaResultBytes: 16 << 20,
		MaxDeltaChainDepth:  500,
		MaxWorkspaceBytes:   16 << 20,
	}); err != nil {
		return "", err
	}
	r.streamCalls++
	return "pack-" + packChecksum.String(), nil
}

func TestUnbundleStreamPublisherAndDefaultDeltaDepth(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	if got := bundle.DefaultUnbundleOptions().MaxDeltaChainDepth; got != 500 {
		t.Fatalf("DefaultUnbundleOptions().MaxDeltaChainDepth = %d, want 500", got)
	}

	src := newBundleMemStore(object.SHA1)
	chain := src.putCommitChain(ctx, 3)
	var bundleBuf bytes.Buffer
	wOpts := bundle.DefaultWriteOptions()
	wOpts.Header = bundle.Header{
		Version: bundle.Version2,
		Format:  object.SHA1,
		Heads:   []bundle.Head{{ID: chain[2], Name: "refs/heads/main"}},
	}
	wOpts.Objects = src
	if _, err := bundle.WriteBundle(ctx, &bundleBuf, wOpts); err != nil {
		t.Fatalf("WriteBundle: %v", err)
	}

	// Trailing garbage MUST reject BEFORE calling Publisher.PublishPackStream!
	dst := newBundleMemStore(object.SHA1)
	pub := &bundleStreamPubRecorder{dst: dst}
	uOpts := bundle.DefaultUnbundleOptions()
	uOpts.Publisher = pub
	withTrailing := append(slices.Clone(bundleBuf.Bytes()), []byte("TRAILING")...)
	if _, err := bundle.Unbundle(ctx, bytes.NewReader(withTrailing), uOpts); !errors.Is(err, bundle.ErrInvalidBundle) {
		t.Fatalf("Unbundle with trailing garbage = %v, want ErrInvalidBundle", err)
	}
	if pub.streamCalls != 0 {
		t.Fatalf("Publisher.PublishPackStream called %d times despite trailing bytes!", pub.streamCalls)
	}

	// Valid seekable bundle publishes via PackStreamPublisher with Store == nil!
	uRes, err := bundle.Unbundle(ctx, bytes.NewReader(bundleBuf.Bytes()), uOpts)
	if err != nil {
		t.Fatalf("Unbundle via Publisher: %v", err)
	}
	if pub.streamCalls != 1 || uRes.PublishedPackName == "" {
		t.Fatalf("Unbundle via Publisher: streamCalls=%d packName=%q, want 1 and non-empty", pub.streamCalls, uRes.PublishedPackName)
	}
	if has, _ := dst.Has(ctx, chain[2]); !has {
		t.Fatal("expected unbundled head commit in Publisher destination")
	}

	// Non-seekable io.Reader + Publisher + FixedThinDest with default FixThin=false (both full and thin incremental bundles)
	// must publish non-empty completed packs and truncate FixedThinDest back to 0 on both error and success!
	scratch := &bundleScratchBuf{}
	nonSeekDst := newBundleMemStore(object.SHA1)
	nonSeekPub := &bundleStreamPubRecorder{dst: nonSeekDst}
	nsOpts := bundle.DefaultUnbundleOptions()
	nsOpts.Publisher = nonSeekPub
	nsOpts.FixedThinDest = scratch
	if _, err := bundle.Unbundle(ctx, bytes.NewBuffer(slices.Clone(withTrailing)), nsOpts); !errors.Is(err, bundle.ErrInvalidBundle) {
		t.Fatalf("non-seekable trailing garbage = %v, want ErrInvalidBundle", err)
	}
	if len(scratch.buf) != 0 {
		t.Fatalf("FixedThinDest not truncated on trailing error: len=%d", len(scratch.buf))
	}
	nsRes, err := bundle.Unbundle(ctx, bytes.NewBuffer(slices.Clone(bundleBuf.Bytes())), nsOpts)
	if err != nil || nonSeekPub.streamCalls != 1 || nsRes.PublishedPackName == "" {
		t.Fatalf("non-seekable FixedThinDest Unbundle = (%+v, %v), calls=%d", nsRes, err, nonSeekPub.streamCalls)
	}
	if len(scratch.buf) != 0 {
		t.Fatalf("FixedThinDest not truncated after publication: len=%d", len(scratch.buf))
	}
	if has, _ := nonSeekDst.Has(ctx, chain[2]); !has {
		t.Fatal("expected unbundled head commit in nonSeekDst")
	}

	// Incremental prerequisite bundle over non-seekable io.Reader + Publisher + FixedThinDest!
	var incBuf bytes.Buffer
	incW := bundle.DefaultWriteOptions()
	incW.Header = bundle.Header{
		Version:       bundle.Version2,
		Format:        object.SHA1,
		Prerequisites: []bundle.Prerequisite{{ID: chain[0]}},
		Heads:         []bundle.Head{{ID: chain[2], Name: "refs/heads/main"}},
	}
	incW.Objects = src
	if _, err := bundle.WriteBundle(ctx, &incBuf, incW); err != nil {
		t.Fatalf("WriteBundle incremental: %v", err)
	}
	incDst := newBundleMemStore(object.SHA1)
	// Seed prerequisite closure (chain[0] + its tree + blob) into incDst.
	c0Obj, _ := src.Object(ctx, chain[0])
	c0 := object.BindReader(c0Obj, src).(object.Commit)
	t0, _ := c0.Tree(ctx)
	t0Ents, _ := t0.Entries(ctx)
	b0, _ := src.Object(ctx, t0Ents[0].TargetID())
	_ = incDst.Persist(ctx, b0, t0, c0Obj)
	incPub := &bundleStreamPubRecorder{dst: incDst}
	incOpts := bundle.DefaultUnbundleOptions()
	incOpts.Objects = incDst
	incOpts.Publisher = incPub
	incOpts.FixedThinDest = scratch
	if _, err := bundle.Unbundle(ctx, bytes.NewBuffer(incBuf.Bytes()), incOpts); err != nil {
		t.Fatalf("incremental non-seekable FixedThinDest Unbundle: %v", err)
	}
	if len(scratch.buf) != 0 {
		t.Fatalf("FixedThinDest not truncated after incremental publication: len=%d", len(scratch.buf))
	}
	if has, _ := incDst.Has(ctx, chain[2]); !has {
		t.Fatal("expected incremental head commit in incDst")
	}
}

type bundleScratchBuf struct {
	buf []byte
}

func (m *bundleScratchBuf) WriteAt(p []byte, off int64) (int, error) {
	end := int(off) + len(p)
	if end > len(m.buf) {
		grown := make([]byte, end)
		copy(grown, m.buf)
		m.buf = grown
	}
	copy(m.buf[int(off):end], p)
	return len(p), nil
}

func (m *bundleScratchBuf) ReadAt(p []byte, off int64) (int, error) {
	if int(off) >= len(m.buf) {
		return 0, io.EOF
	}
	n := copy(p, m.buf[int(off):])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (m *bundleScratchBuf) Truncate(size int64) error {
	if int(size) <= len(m.buf) {
		m.buf = m.buf[:int(size)]
	} else {
		grown := make([]byte, int(size))
		copy(grown, m.buf)
		m.buf = grown
	}
	return nil
}
