package transport_test

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/transport"
)

func testSHA1ID(seed byte) object.ID {
	var raw [object.SHA1RawSize]byte
	for i := range raw {
		raw[i] = seed + byte(i)
	}
	id, err := object.IDFromRawBytes(object.SHA1, raw[:])
	if err != nil {
		panic(err)
	}
	return id
}

func testSHA256ID(seed byte) object.ID {
	var raw [object.SHA256RawSize]byte
	for i := range raw {
		raw[i] = seed + byte(i)
	}
	id, err := object.IDFromRawBytes(object.SHA256, raw[:])
	if err != nil {
		panic(err)
	}
	return id
}

func testIDForFormat(format object.Format, seed byte) object.ID {
	if format == object.SHA256 {
		return testSHA256ID(seed)
	}
	return testSHA1ID(seed)
}

func mustPktData(s string) []byte {
	out, err := pktline.AppendDataPacket(nil, []byte(s))
	if err != nil {
		panic(err)
	}
	return out
}

func mustPktText(s string) []byte {
	out, err := pktline.AppendTextPacket(nil, s)
	if err != nil {
		panic(err)
	}
	return out
}

func mustPktControl(k pktline.Kind) []byte {
	out, err := pktline.AppendControlPacket(nil, k)
	if err != nil {
		panic(err)
	}
	return out
}

type memRefSource struct {
	mu   sync.RWMutex
	refs map[string]reference.Ref
}

func newMemRefSource() *memRefSource {
	return &memRefSource{refs: make(map[string]reference.Ref)}
}

func (m *memRefSource) Format() object.Format { return object.SHA1 }

func (m *memRefSource) Update(_ context.Context, _ reference.Batch) (reference.BatchResult, error) {
	return reference.BatchResult{}, errors.New("memRefSource is read-only")
}

func (m *memRefSource) putDirect(name string, id object.ID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rn := reference.MustNewName(name)
	m.refs[name] = reference.Ref{
		Name:      name,
		ValidName: rn,
		Value:     reference.MustDirect(id),
	}
}

func (m *memRefSource) putSymbolic(name, target string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rn := reference.MustNewName(name)
	tn := reference.MustNewName(target)
	m.refs[name] = reference.Ref{
		Name:      name,
		ValidName: rn,
		Value:     reference.MustSymbolic(tn),
	}
}

func (m *memRefSource) putBroken(name, detail string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refs[name] = reference.Ref{
		Name:         name,
		Broken:       true,
		BrokenDetail: detail,
	}
}

func (m *memRefSource) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if err := ctx.Err(); err != nil {
		return reference.Value{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	r, ok := m.refs[name.String()]
	if !ok {
		return reference.Value{}, fmt.Errorf("%w: %s", reference.ErrNotExist, name)
	}
	if r.Broken {
		return reference.Value{}, &reference.CorruptError{Location: r.Name, Detail: r.BrokenDetail}
	}
	return r.Value, nil
}

func (m *memRefSource) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.RLock()
	keys := make([]string, 0, len(m.refs))
	for k := range m.refs {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	items := make([]reference.Ref, 0, len(keys))
	for _, k := range keys {
		items = append(items, m.refs[k])
	}
	m.mu.RUnlock()

	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(item); err != nil {
			return err
		}
	}
	return nil
}

type memObjectReader struct {
	format object.Format
	mu     sync.RWMutex
	objs   map[object.ID]object.Object
}

func newMemObjectReader(format object.Format) *memObjectReader {
	return &memObjectReader{
		format: format,
		objs:   make(map[object.ID]object.Object),
	}
}

func (m *memObjectReader) Format() object.Format { return m.format }

func (m *memObjectReader) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if id.IsSet() && id.Format() != m.format {
		return false, &object.FormatMismatchError{Expected: m.format, Actual: id.Format(), ID: id}
	}
	m.mu.RLock()
	_, ok := m.objs[id]
	m.mu.RUnlock()
	return ok, nil
}

func (m *memObjectReader) Header(ctx context.Context, id object.ID) (object.Kind, uint64, error) {
	obj, err := m.Object(ctx, id)
	if err != nil {
		return object.KindInvalid, 0, err
	}
	sz, err := obj.Size(ctx)
	if err != nil {
		return object.KindInvalid, 0, err
	}
	return obj.Kind(), sz, nil
}

func (m *memObjectReader) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if id.IsSet() && id.Format() != m.format {
		return nil, &object.FormatMismatchError{Expected: m.format, Actual: id.Format(), ID: id}
	}
	m.mu.RLock()
	obj, ok := m.objs[id]
	m.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: %s", object.ErrNotFound, id)
	}
	return obj, nil
}

type sliceContent []byte

func (s sliceContent) Size(_ context.Context) (uint64, error) {
	return uint64(len(s)), nil
}

func (s sliceContent) Open(_ context.Context) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(s)), nil
}

func (m *memObjectReader) putRaw(ctx context.Context, kind object.Kind, payload []byte) object.ID {
	content := sliceContent(slices.Clone(payload))
	id, err := object.ComputeID(ctx, m.format, kind, content)
	if err != nil {
		panic(err)
	}
	lazy, err := object.NewLazyObject(id, kind, content, m)
	if err != nil {
		panic(err)
	}
	m.mu.Lock()
	m.objs[id] = lazy
	m.mu.Unlock()
	return id
}

func (m *memObjectReader) putCommit(ctx context.Context) object.ID {
	treeID := m.putRaw(ctx, object.KindTree, nil)
	sig := "Test User <test@example.com> 1700000000 +0000"
	body := fmt.Sprintf("tree %s\nauthor %s\ncommitter %s\n\ninitial commit\n", treeID, sig, sig)
	return m.putRaw(ctx, object.KindCommit, []byte(body))
}

func (m *memObjectReader) putAnnotatedTag(ctx context.Context, targetID object.ID, targetKind object.Kind, tagName string) object.ID {
	sig := "Test User <test@example.com> 1700000000 +0000"
	body := fmt.Sprintf("object %s\ntype %s\ntag %s\ntagger %s\n\nannotated %s\n", targetID, targetKind, tagName, sig, tagName)
	return m.putRaw(ctx, object.KindTag, []byte(body))
}

type fakeRunningProcess struct {
	stdinPipe      *pktline.MemoryPipe
	peerStdin      *pktline.MemoryPipe
	stdoutPipe     *pktline.MemoryPipe
	peerStdout     *pktline.MemoryPipe
	mu             sync.Mutex
	stderrBuf      []byte
	exitCode       int
	waitErr        error
	waitCalls      int
	failSecondWait bool
	closed         bool
}

func newFakeRunningProcess(exitCode int, stderr []byte) *fakeRunningProcess {
	stdinClient, stdinProc := pktline.NewMemoryPipe()
	stdoutClient, stdoutProc := pktline.NewMemoryPipe()
	return &fakeRunningProcess{
		stdinPipe:  stdinClient,
		peerStdin:  stdinProc,
		stdoutPipe: stdoutClient,
		peerStdout: stdoutProc,
		stderrBuf:  slices.Clone(stderr),
		exitCode:   exitCode,
	}
}

func (p *fakeRunningProcess) Stdin() io.WriteCloser { return p.stdinPipe }
func (p *fakeRunningProcess) Stdout() io.ReadCloser { return p.stdoutPipe }
func (p *fakeRunningProcess) Stderr() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.stderrBuf)
}
func (p *fakeRunningProcess) Wait() (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.waitCalls++
	if p.failSecondWait && p.waitCalls > 1 {
		return -1, errors.New("Wait called more than once")
	}
	return p.exitCode, p.waitErr
}
func (p *fakeRunningProcess) Close() error {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	_ = p.stdinPipe.Close()
	_ = p.peerStdin.Close()
	_ = p.stdoutPipe.Close()
	_ = p.peerStdout.Close()
	return nil
}

type nopWriteCloserBuffer struct {
	bytes.Buffer
}

func (b *nopWriteCloserBuffer) Close() error { return nil }

type bufferedFakeRunningProcess struct {
	stdin     *nopWriteCloserBuffer
	stdout    io.ReadCloser
	stderrBuf []byte
	exitCode  int
	waitErr   error
}

func newBufferedFakeRunningProcess(stdoutBytes, stderrBytes []byte, exitCode int) *bufferedFakeRunningProcess {
	return &bufferedFakeRunningProcess{
		stdin:     &nopWriteCloserBuffer{},
		stdout:    io.NopCloser(bytes.NewReader(slices.Clone(stdoutBytes))),
		stderrBuf: slices.Clone(stderrBytes),
		exitCode:  exitCode,
	}
}

func (p *bufferedFakeRunningProcess) Stdin() io.WriteCloser { return p.stdin }
func (p *bufferedFakeRunningProcess) Stdout() io.ReadCloser { return p.stdout }
func (p *bufferedFakeRunningProcess) Stderr() []byte        { return slices.Clone(p.stderrBuf) }
func (p *bufferedFakeRunningProcess) Wait() (int, error)    { return p.exitCode, p.waitErr }
func (p *bufferedFakeRunningProcess) Close() error          { return nil }

type eventCollector struct {
	mu     sync.Mutex
	events []transport.Event
}

func (c *eventCollector) OnEvent(ev transport.Event) {
	c.mu.Lock()
	ev.Message = slices.Clone(ev.Message)
	c.events = append(c.events, ev)
	c.mu.Unlock()
}

func (c *eventCollector) snapshot() []transport.Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]transport.Event, len(c.events))
	copy(out, c.events)
	return out
}

func generateSelfSignedCert() (tls.Certificate, *x509.CertPool, []byte) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
		DNSNames:              []string{"localhost", "example.test"},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		panic(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		panic(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	tlsCert := tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
		Leaf:        leaf,
	}
	return tlsCert, pool, slices.Clone(leaf.RawSubjectPublicKeyInfo)
}

type blockingNeverReader struct {
	unblock chan struct{}
}

func newBlockingNeverReader() *blockingNeverReader {
	return &blockingNeverReader{unblock: make(chan struct{})}
}

func (b *blockingNeverReader) Read(_ []byte) (int, error) {
	<-b.unblock
	return 0, io.EOF
}

func (b *blockingNeverReader) Close() error {
	select {
	case <-b.unblock:
	default:
		close(b.unblock)
	}
	return nil
}

func buildMinimalEmptyPack(format object.Format) []byte {
	var buf bytes.Buffer
	buf.WriteString("PACK")
	buf.Write([]byte{0, 0, 0, 2, 0, 0, 0, 0})
	hasher, err := object.NewRawHasher(cmp.Or(format, object.SHA1))
	if err != nil {
		panic(err)
	}
	_, _ = hasher.Write(buf.Bytes())
	sumID, err := hasher.SumID()
	if err != nil {
		panic(err)
	}
	buf.Write(sumID.RawBytes())
	return buf.Bytes()
}

type servingTestRepo struct {
	format object.Format
	objs   *servingMemObjectStore
	refs   *servingMemRefStore
}

func newServingTestRepo(format object.Format) *servingTestRepo {
	return &servingTestRepo{
		format: format,
		objs:   newServingMemObjectStore(format),
		refs:   newServingMemRefStore(format),
	}
}

type publishedPackRecord struct {
	PackBytes    []byte
	IndexEntries []pack.IndexEntry
	PackChecksum object.ID
	Options      pack.PublishOptions
}

type servingMemObjectStore struct {
	*memObjectReader
	persistedCount   int
	publishedPacks   []publishedPackRecord
	enablePublisher  bool
	failPublishErr   error
	failPersistErr   error
	shallowBoundary  []object.ID
	shallowChangeErr error
}

func newServingMemObjectStore(format object.Format) *servingMemObjectStore {
	return &servingMemObjectStore{
		memObjectReader: newMemObjectReader(format),
	}
}

func (s *servingMemObjectStore) Persist(ctx context.Context, objs ...object.Object) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	if s.failPersistErr != nil {
		err := s.failPersistErr
		s.mu.Unlock()
		return err
	}
	s.mu.Unlock()
	for _, o := range objs {
		raw, err := object.ReadAll(ctx, o)
		if err != nil {
			return err
		}
		id := s.putRaw(ctx, o.Kind(), raw)
		if id != o.ID() {
			return &object.CorruptError{ID: o.ID(), Detail: "persisted digest mismatch"}
		}
		s.mu.Lock()
		s.persistedCount++
		s.mu.Unlock()
	}
	return nil
}

func (s *servingMemObjectStore) PublishPack(
	ctx context.Context,
	packBytes []byte,
	idxEntries []pack.IndexEntry,
	checksum object.ID,
	opts pack.PublishOptions,
) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	s.mu.Lock()
	if !s.enablePublisher {
		s.mu.Unlock()
		return "", &object.CapabilityUnavailableError{Capability: "PackPublisher", Subject: "servingMemObjectStore"}
	}
	if s.failPublishErr != nil {
		err := s.failPublishErr
		s.mu.Unlock()
		return "", err
	}
	rec := publishedPackRecord{
		PackBytes:    slices.Clone(packBytes),
		IndexEntries: slices.Clone(idxEntries),
		PackChecksum: checksum,
		Options:      opts,
	}
	s.publishedPacks = append(s.publishedPacks, rec)
	packName := fmt.Sprintf("pack-%s", checksum)
	s.mu.Unlock()

	_, err := s.ingestPublishedPackBytes(ctx, cmp.Or(s.format, checksum.Format()), packBytes, idxEntries, checksum)
	if err != nil {
		return "", err
	}
	return packName, nil
}

func (s *servingMemObjectStore) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	if err := ctx.Err(); err != nil {
		return object.ID{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var matched object.ID
	count := 0
	for id := range s.objs {
		if object.MatchesPrefix(id, hexPrefix) {
			matched = id
			count++
		}
	}
	if count == 0 {
		return object.ID{}, object.ErrNotFound
	}
	if count > 1 {
		return object.ID{}, object.ErrAmbiguousPrefix
	}
	return matched, nil
}

func (s *servingMemObjectStore) Each(ctx context.Context, fn func(object.ID) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.RLock()
	ids := make([]object.ID, 0, len(s.objs))
	for id := range s.objs {
		ids = append(ids, id)
	}
	s.mu.RUnlock()
	object.SortIDs(ids)
	for _, id := range ids {
		if err := fn(id); err != nil {
			return err
		}
	}
	return nil
}

func (s *servingMemObjectStore) ingestPublishedPackBytes(ctx context.Context, format object.Format, packBytes []byte, entries []pack.IndexEntry, checksum object.ID) (int, error) {
	idxBytes, err := encodeIndexForTest(format, entries, checksum)
	if err != nil {
		return 0, err
	}
	return storeIndexedPackIntoMem(ctx, s.memObjectReader, format, packBytes, idxBytes, entries)
}

func (s *servingMemObjectStore) ShallowBoundary(ctx context.Context) ([]object.ID, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return object.NormalizeIDSet(s.shallowBoundary), nil
}

func (s *servingMemObjectStore) putBlob(ctx context.Context, content string) object.ID {
	return s.putRaw(ctx, object.KindBlob, []byte(content))
}

type treeEntrySpec struct {
	mode object.Mode
	name string
	id   object.ID
}

func (s *servingMemObjectStore) putTreeEntries(ctx context.Context, specs ...treeEntrySpec) object.ID {
	cloned := slices.Clone(specs)
	slices.SortFunc(cloned, func(a, b treeEntrySpec) int {
		na, nb := a.name, b.name
		if a.mode == object.ModeDir {
			na += "/"
		}
		if b.mode == object.ModeDir {
			nb += "/"
		}
		return strings.Compare(na, nb)
	})
	var buf bytes.Buffer
	for _, sp := range cloned {
		fmt.Fprintf(&buf, "%o %s\x00", uint32(sp.mode), sp.name)
		buf.Write(sp.id.RawBytes())
	}
	return s.putRaw(ctx, object.KindTree, buf.Bytes())
}

func (s *servingMemObjectStore) putCommitFull(ctx context.Context, treeID object.ID, parents []object.ID, ts int64, msg string) object.ID {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "tree %s\n", treeID)
	for _, p := range parents {
		fmt.Fprintf(&buf, "parent %s\n", p)
	}
	sig := fmt.Sprintf("Test User <test@example.com> %d +0000", ts)
	fmt.Fprintf(&buf, "author %s\ncommitter %s\n\n%s", sig, sig, msg)
	return s.putRaw(ctx, object.KindCommit, buf.Bytes())
}

type servingMemRefStore struct {
	*memRefSource
	format     object.Format
	storeID    reference.StoreID
	batches    []reference.Batch
	logs       map[string][]reflog.Entry
	failUpdate error
}

func newServingMemRefStore(format object.Format) *servingMemRefStore {
	return &servingMemRefStore{
		memRefSource: newMemRefSource(),
		format:       format,
		storeID:      reference.NewStoreID(),
		logs:         make(map[string][]reflog.Entry),
	}
}

func (s *servingMemRefStore) Format() object.Format            { return s.format }
func (s *servingMemRefStore) StoreIdentity() reference.StoreID { return s.storeID }

func (s *servingMemRefStore) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	if err := ctx.Err(); err != nil {
		return reference.BatchResult{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	s.batches = append(s.batches, reference.Batch{
		Updates: slices.Clone(batch.Updates),
		Partial: batch.Partial,
	})
	if s.failUpdate != nil {
		return reference.BatchResult{}, s.failUpdate
	}

	outcomes := make([]reference.UpdateOutcome, len(batch.Updates))
	// Validate all expectations first when !batch.Partial!
	for i, u := range batch.Updates {
		cur, exists := s.refs[u.Name.String()]
		if exists && !u.NoDeref && cur.Value.IsSymbolic() {
			return reference.BatchResult{}, &reference.ExpectedSymbolicError{Name: u.Name}
		}
		switch u.Old.Kind() {
		case reference.ExpectAbsent:
			if exists {
				err := &reference.AlreadyExistsError{Name: u.Name, Found: cur.Value}
				outcomes[i] = reference.UpdateOutcome{Index: i, Update: u, Target: u.Name, Rejected: true, Kind: reference.ErrAlreadyExists, Found: cur.Value, HasFound: true, Err: err}
				if !batch.Partial {
					return reference.BatchResult{Outcomes: outcomes}, err
				}
			}
		case reference.ExpectDirect:
			if !exists || !cur.Value.IsDirect() || cur.Value.TargetID() != u.Old.ID() {
				var found reference.Value
				if exists {
					found = cur.Value
				}
				err := &reference.WrongOldValueError{Name: u.Name, Expected: u.Old, Found: found}
				outcomes[i] = reference.UpdateOutcome{Index: i, Update: u, Target: u.Name, Rejected: true, Kind: reference.ErrWrongOldValue, Found: found, HasFound: exists, Err: err}
				if !batch.Partial {
					return reference.BatchResult{Outcomes: outcomes}, err
				}
			}
		case reference.ExpectSymbolic:
			if !exists || !cur.Value.IsSymbolic() || cur.Value.Target() != u.Old.Target() {
				var found reference.Value
				if exists {
					found = cur.Value
				}
				err := &reference.WrongOldValueError{Name: u.Name, Expected: u.Old, Found: found}
				outcomes[i] = reference.UpdateOutcome{Index: i, Update: u, Target: u.Name, Rejected: true, Kind: reference.ErrWrongOldValue, Found: found, HasFound: exists, Err: err}
				if !batch.Partial {
					return reference.BatchResult{Outcomes: outcomes}, err
				}
			}
		}
	}

	for i, u := range batch.Updates {
		if outcomes[i].Rejected {
			continue
		}
		switch u.New.Kind() {
		case reference.UpdateDelete:
			delete(s.refs, u.Name.String())
		case reference.UpdateSet:
			s.refs[u.Name.String()] = reference.Ref{
				Name:      u.Name.String(),
				ValidName: u.Name,
				Value:     u.New.Value(),
			}
		}
		outcomes[i] = reference.UpdateOutcome{
			Index:   i,
			Update:  u,
			Target:  u.Name,
			Applied: true,
		}
	}
	return reference.BatchResult{Outcomes: outcomes}, nil
}

func (s *servingMemRefStore) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.logs[name.String()]), nil
}

func (s *servingMemRefStore) AppendHistory(ctx context.Context, req reflog.AppendRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := reflog.Entry{
		OldID:     req.OldID,
		NewID:     req.NewID,
		Committer: req.Committer,
		Message:   req.Message,
	}
	s.logs[req.Name.String()] = slices.Insert(s.logs[req.Name.String()], 0, entry)
	return nil
}

func (s *servingMemRefStore) UpdateWithLog(ctx context.Context, batch reflog.Batch) (reflog.BatchResult, error) {
	nullID, _ := s.format.NullID()
	s.mu.RLock()
	oldIDs := make([]object.ID, len(batch.Updates))
	for i, u := range batch.Updates {
		if cur, ok := s.refs[u.Name.String()]; ok && cur.Value.IsDirect() {
			oldIDs[i] = cur.Value.TargetID()
		} else {
			oldIDs[i] = nullID
		}
	}
	s.mu.RUnlock()

	refRes, err := s.Update(ctx, reflog.ToRefBatch(batch))
	out := reflog.FromRefBatchResult(refRes)
	if err != nil {
		return out, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, u := range batch.Updates {
		logIn, hasLog := u.Log.Get()
		if !out.Outcomes[i].Applied || !hasLog {
			continue
		}
		newID := nullID
		if u.New.Kind() == reference.UpdateSet && u.New.Value().IsDirect() {
			newID = u.New.Value().TargetID()
		}
		entry := reflog.Entry{
			OldID:     oldIDs[i],
			NewID:     newID,
			Committer: logIn.Committer,
			Message:   logIn.Message,
		}
		s.logs[u.Name.String()] = slices.Insert(s.logs[u.Name.String()], 0, entry)
	}
	return out, nil
}

func encodeIndexForTest(format object.Format, entries []pack.IndexEntry, checksum object.ID) ([]byte, error) {
	return pack.EncodeIndexV2(format, entries, checksum)
}

func storeIndexedPackIntoMem(ctx context.Context, dst *memObjectReader, format object.Format, packBytes, idxBytes []byte, entries []pack.IndexEntry) (int, error) {
	idxView, err := pack.OpenIndexView(format, idxBytes)
	if err != nil {
		return 0, err
	}
	ip, err := pack.OpenIndexedPack(bytes.NewReader(packBytes), int64(len(packBytes)), idxView, pack.DefaultIndexedPackOptions())
	if err != nil {
		return 0, err
	}
	defer func() { _ = ip.Close() }()

	for _, ent := range entries {
		obj, err := ip.Object(ctx, ent.ID)
		if err != nil {
			return 0, err
		}
		raw, err := object.ReadAll(ctx, obj)
		if err != nil {
			return 0, err
		}
		dst.putRaw(ctx, obj.Kind(), raw)
	}
	return len(entries), nil
}

func (s *servingMemObjectStore) ChangeShallow(ctx context.Context, opts shallow.ChangeOptions) (shallow.ChangeResult, error) {
	if err := ctx.Err(); err != nil {
		return shallow.ChangeResult{}, err
	}
	s.mu.Lock()
	if s.shallowChangeErr != nil {
		err := s.shallowChangeErr
		s.mu.Unlock()
		return shallow.ChangeResult{}, err
	}
	prev := object.NormalizeIDSet(s.shallowBoundary)
	s.mu.Unlock()

	exp := object.NormalizeIDSet(opts.Expected)
	if !slices.Equal(prev, exp) {
		return shallow.ChangeResult{}, fmt.Errorf("shallow mismatch: got %v, want %v", prev, exp)
	}
	if opts.Persist != nil {
		if err := opts.Persist(ctx, s); err != nil {
			return shallow.ChangeResult{}, err
		}
	}
	if len(opts.Objects) > 0 {
		if err := s.Persist(ctx, opts.Objects...); err != nil {
			return shallow.ChangeResult{}, err
		}
	}
	next := object.NormalizeIDSet(opts.Replacement)
	s.mu.Lock()
	s.shallowBoundary = slices.Clone(next)
	s.mu.Unlock()
	return shallow.ChangeResult{
		Previous: prev,
		Boundary: next,
	}, nil
}

func buildTestPackBytes(ctx context.Context, src object.Reader, ids []object.ID, receiverHas []object.ID) []byte {
	wOpts := pack.DefaultWriteOptions()
	if len(receiverHas) > 0 {
		wOpts.AllowThin = true
		wOpts.ReceiverHasIDs = slices.Clone(receiverHas)
	}
	wRes, err := pack.Write(ctx, src, ids, wOpts)
	if err != nil {
		panic(err)
	}
	return wRes.PackBytes
}
