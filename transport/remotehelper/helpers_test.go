package remotehelper_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/loose"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/promisor"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/transport/remotehelper"
)

type memObjStore struct {
	mu          sync.RWMutex
	format      object.Format
	objs        map[object.ID]object.Object
	promisorIDs map[object.ID]bool
	shallow     []object.ID
	packs       [][]byte
}

type failingPersister struct {
	err error
}

func (p failingPersister) Persist(_ context.Context, _ ...object.Object) error {
	return p.err
}

func newMemObjStore(format object.Format) *memObjStore {
	return &memObjStore{
		format:      format,
		objs:        make(map[object.ID]object.Object),
		promisorIDs: make(map[object.ID]bool),
	}
}

func (s *memObjStore) Format() object.Format { return s.format }

func (s *memObjStore) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return false, err
	}
	s.mu.RLock()
	_, ok := s.objs[id]
	s.mu.RUnlock()
	return ok, nil
}

func (s *memObjStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return nil, err
	}
	s.mu.RLock()
	obj, ok := s.objs[id]
	s.mu.RUnlock()
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return obj, nil
}

func (s *memObjStore) Persist(ctx context.Context, objs ...object.Object) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var staged []object.Object
	for _, o := range objs {
		raw, err := object.ReadAll(ctx, o)
		if err != nil {
			return err
		}
		lazy, err := object.NewLazyObject(o.ID(), o.Kind(), object.NewBytesContent(raw), s)
		if err != nil {
			return err
		}
		staged = append(staged, lazy)
	}
	s.mu.Lock()
	for _, o := range staged {
		s.objs[o.ID()] = o
	}
	s.mu.Unlock()
	return nil
}

func (s *memObjStore) PersistPromisor(ctx context.Context, objs ...object.Object) error {
	if err := s.Persist(ctx, objs...); err != nil {
		return err
	}
	s.mu.Lock()
	for _, o := range objs {
		s.promisorIDs[o.ID()] = true
	}
	s.mu.Unlock()
	return nil
}

func (s *memObjStore) IsPromisorObject(_ context.Context, id object.ID) (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.promisorIDs[id], nil
}

func (s *memObjStore) PromisorObjects(_ context.Context) ([]object.ID, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]object.ID, 0, len(s.promisorIDs))
	for id := range s.promisorIDs {
		out = append(out, id)
	}
	object.SortIDs(out)
	return out, nil
}

func (s *memObjStore) PromisedIDs(_ context.Context) ([]object.ID, error) {
	return nil, nil
}

func (s *memObjStore) ShallowBoundary(_ context.Context) ([]object.ID, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.shallow), nil
}

func (s *memObjStore) ChangeShallow(ctx context.Context, opts shallow.ChangeOptions) (shallow.ChangeResult, error) {
	if err := ctx.Err(); err != nil {
		return shallow.ChangeResult{}, err
	}
	s.mu.Lock()
	prev := object.NormalizeIDSet(s.shallow)
	s.mu.Unlock()
	exp := object.NormalizeIDSet(opts.Expected)
	if !slices.Equal(prev, exp) {
		return shallow.ChangeResult{}, fmt.Errorf("shallow boundary mismatch: got %v, want %v", prev, exp)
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
	s.shallow = slices.Clone(next)
	s.mu.Unlock()
	return shallow.ChangeResult{Previous: prev, Boundary: next}, nil
}

func (s *memObjStore) PublishPack(
	ctx context.Context,
	packBytes []byte,
	idxEntries []pack.IndexEntry,
	checksum object.ID,
	_ pack.PublishOptions,
) (string, error) {
	idxBytes, err := pack.EncodeIndexV2(s.format, idxEntries, checksum)
	if err != nil {
		return "", err
	}
	idxView, err := pack.OpenIndexView(s.format, idxBytes)
	if err != nil {
		return "", err
	}
	ip, err := pack.OpenIndexedPack(bytes.NewReader(packBytes), int64(len(packBytes)), idxView, pack.DefaultIndexedPackOptions())
	if err != nil {
		return "", err
	}
	defer func() { _ = ip.Close() }()
	for _, ent := range idxEntries {
		obj, oErr := ip.Object(ctx, ent.ID)
		if oErr != nil {
			return "", oErr
		}
		if pErr := s.Persist(ctx, obj); pErr != nil {
			return "", pErr
		}
	}
	s.mu.Lock()
	s.packs = append(s.packs, slices.Clone(packBytes))
	s.mu.Unlock()
	return "pack-" + checksum.String(), nil
}

var (
	_ object.Reader             = (*memObjStore)(nil)
	_ object.Checker            = (*memObjStore)(nil)
	_ object.Persister          = (*memObjStore)(nil)
	_ promisor.Persister        = (*memObjStore)(nil)
	_ shallow.Store             = (*memObjStore)(nil)
	_ pack.IndexedPackPublisher = (*memObjStore)(nil)
)

func putBlob(ctx context.Context, s *memObjStore, content string) object.Blob {
	b, err := object.NewBlob(ctx, s.format, object.NewBytesContent([]byte(content)))
	if err != nil {
		panic(err)
	}
	if err := s.Persist(ctx, b); err != nil {
		panic(err)
	}
	return b
}

func putCommitWithFile(ctx context.Context, s *memObjStore, fileName, fileContent string, parents []object.Commit, msg string) object.Commit {
	blob := putBlob(ctx, s, fileContent)
	ent, err := object.NewEntry(fileName, object.ModeRegular, blob)
	if err != nil {
		panic(err)
	}
	tr, err := object.NewTree(ctx, s.format, []object.Entry{ent})
	if err != nil {
		panic(err)
	}
	if err := s.Persist(ctx, tr); err != nil {
		panic(err)
	}
	ident := object.Identity{
		Name:  "Test Author",
		Email: "author@example.com",
		When:  object.RecordedTime{Seconds: 1700000000},
	}
	cm, err := object.NewCommit(ctx, s.format, object.CommitSpec{
		Tree:      tr,
		Parents:   parents,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent(msg),
	})
	if err != nil {
		panic(err)
	}
	if err := s.Persist(ctx, cm); err != nil {
		panic(err)
	}
	return object.BindReader(cm, s).(object.Commit)
}

func buildSelfContainedPackAndIdx(ctx context.Context, format object.Format, src object.Reader, ids []object.ID, v1Idx bool) ([]byte, []byte, object.ID) {
	wRes, err := pack.Write(ctx, src, ids, pack.DefaultWriteOptions())
	if err != nil {
		panic(err)
	}
	ing, err := pack.Ingest(ctx, format, bytes.NewReader(wRes.PackBytes), pack.IngestOptions{
		RecordEntries: true,
	})
	if err != nil {
		panic(err)
	}
	idxEntries := make([]pack.IndexEntry, len(ing.Entries))
	for i, e := range ing.Entries {
		idxEntries[i] = pack.IndexEntry{
			ID:       e.ID,
			Offset:   e.Offset,
			CRC32:    e.CRC32,
			HasCRC32: !v1Idx,
		}
	}
	var idxBytes []byte
	if v1Idx {
		idxBytes, err = pack.EncodeIndexV1(format, idxEntries, ing.PackChecksum)
	} else {
		idxBytes, err = pack.EncodeIndexV2(format, idxEntries, ing.PackChecksum)
	}
	if err != nil {
		panic(err)
	}
	return wRes.PackBytes, idxBytes, ing.PackChecksum
}

func encodeLooseObjectBytes(ctx context.Context, obj object.Object) []byte {
	raw, err := object.ReadAll(ctx, obj)
	if err != nil {
		panic(err)
	}
	enc, err := loose.EncodeBytes(obj.Kind(), raw)
	if err != nil {
		panic(err)
	}
	return enc
}

type memRefStore struct {
	mu      sync.RWMutex
	refs    map[string]reference.Value
	reasons map[string]string
}

func newMemRefStore() *memRefStore {
	return &memRefStore{
		refs:    make(map[string]reference.Value),
		reasons: make(map[string]string),
	}
}

func (r *memRefStore) Lookup(_ context.Context, name reference.Name) (reference.Value, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	v, ok := r.refs[name.String()]
	if !ok {
		return reference.Value{}, &reference.NotExistError{Name: name}
	}
	return v, nil
}

func (r *memRefStore) Each(_ context.Context, prefix string, fn func(reference.Ref) error) error {
	r.mu.RLock()
	keys := make([]string, 0, len(r.refs))
	for k := range r.refs {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	snap := make([]reference.Ref, 0, len(keys))
	for _, k := range keys {
		rn, _ := reference.NewName(k)
		snap = append(snap, reference.Ref{Name: k, ValidName: rn, Value: r.refs[k]})
	}
	r.mu.RUnlock()
	for _, item := range snap {
		if err := fn(item); err != nil {
			return err
		}
	}
	return nil
}

func (r *memRefStore) Update(_ context.Context, batch reference.Batch) (reference.BatchResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	outcomes := make([]reference.UpdateOutcome, len(batch.Updates))
	for i, u := range batch.Updates {
		cur, exists := r.refs[u.Name.String()]
		switch u.Old.Kind() {
		case reference.ExpectAbsent:
			if exists {
				outcomes[i] = reference.UpdateOutcome{Index: i, Update: u, Target: u.Name, Applied: false, Rejected: true}
				return reference.BatchResult{Outcomes: outcomes}, nil
			}
		case reference.ExpectDirect:
			if !exists || !cur.IsDirect() || cur.TargetID() != u.Old.ID() {
				outcomes[i] = reference.UpdateOutcome{Index: i, Update: u, Target: u.Name, Applied: false, Rejected: true}
				return reference.BatchResult{Outcomes: outcomes}, nil
			}
		case reference.ExpectSymbolic:
			if !exists || !cur.IsSymbolic() || cur.Target() != u.Old.Target() {
				outcomes[i] = reference.UpdateOutcome{Index: i, Update: u, Target: u.Name, Applied: false, Rejected: true}
				return reference.BatchResult{Outcomes: outcomes}, nil
			}
		}
		if u.New.Kind() == reference.UpdateDelete {
			delete(r.refs, u.Name.String())
		} else {
			r.refs[u.Name.String()] = u.New.Value()
		}
		outcomes[i] = reference.UpdateOutcome{Index: i, Update: u, Target: u.Name, Applied: true}
	}
	return reference.BatchResult{Outcomes: outcomes}, nil
}

func (r *memRefStore) UpdateWithLog(ctx context.Context, batch reflog.Batch) (reflog.BatchResult, error) {
	refRes, err := r.Update(ctx, reflog.ToRefBatch(batch))
	out := reflog.FromRefBatchResult(refRes)
	if err != nil {
		return out, err
	}
	r.mu.Lock()
	for i, u := range batch.Updates {
		if logIn, hasLog := u.Log.Get(); out.Outcomes[i].Applied && hasLog {
			r.reasons[u.Name.String()] = logIn.Message
		}
	}
	r.mu.Unlock()
	return out, nil
}

type memMarksAuthority struct {
	mu      sync.Mutex
	allowed map[string]string // advertised -> resolvedKey
	files   map[string]map[uint64]object.ID
}

func newMemMarksAuthority(paths ...string) *memMarksAuthority {
	allowed := make(map[string]string, len(paths))
	for _, p := range paths {
		allowed[p] = p
	}
	return &memMarksAuthority{
		allowed: allowed,
		files:   make(map[string]map[uint64]object.ID),
	}
}

func (m *memMarksAuthority) ResolveMarksPath(_ context.Context, advertisedPath string, _ bool) (string, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key, ok := m.allowed[advertisedPath]
	if !ok {
		return "", "", &remotehelper.HelperFailureError{
			Phase:  "marks",
			Record: advertisedPath,
			Reason: "marks path denied by test authority",
		}
	}
	return key, key, nil
}

func (m *memMarksAuthority) LoadMarks(_ context.Context, resolvedKey string, _ object.Format) (map[uint64]object.ID, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	stored, ok := m.files[resolvedKey]
	if !ok {
		return nil, false, nil
	}
	return maps.Clone(stored), true, nil
}

func (m *memMarksAuthority) SaveMarks(_ context.Context, resolvedKey string, _ object.Format, marks map[uint64]object.ID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.files[resolvedKey] = maps.Clone(marks)
	return nil
}

type mockQuarantineSession struct {
	mu            sync.Mutex
	workDir       string
	privGitDir    string
	receipt       remotehelper.DirectoryQuarantineReceipt
	appliedConfig []remotehelper.HelperConfigChange
	applyCalls    int
	discarded     bool
}

func (q *mockQuarantineSession) WorkingDir() string    { return q.workDir }
func (q *mockQuarantineSession) PrivateGitDir() string { return q.privGitDir }
func (q *mockQuarantineSession) Environment(baseEnv []string) []string {
	out := slices.Clone(baseEnv)
	out = append(out,
		"GIT_DIR="+q.privGitDir,
		"GIT_COMMON_DIR="+q.privGitDir,
		"GIT_OBJECT_DIRECTORY="+q.privGitDir+"/quarantine-objects",
		"GIT_QUARANTINE_PATH="+q.privGitDir+"/quarantine-objects",
	)
	return out
}

func (q *mockQuarantineSession) InspectReceipt(_ context.Context, _ remotehelper.VerificationBounds) (remotehelper.DirectoryQuarantineReceipt, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.receipt, nil
}

func (q *mockQuarantineSession) ApplyConfigChanges(_ context.Context) ([]remotehelper.HelperConfigChange, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.applyCalls++
	q.appliedConfig = slices.Clone(q.receipt.ConfigChanges)
	return slices.Clone(q.receipt.ConfigChanges), nil
}

func (q *mockQuarantineSession) Discard() error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.discarded = true
	return nil
}

type scriptedProcess struct {
	stdinClient  *pktline.MemoryPipe
	stdinServer  *pktline.MemoryPipe
	stdoutClient *pktline.MemoryPipe
	stdoutServer *pktline.MemoryPipe
	mu           sync.Mutex
	stderr       []byte
	exitCode     int
	waitErr      error
	doneCh       chan struct{}
}

func startScriptedProcess(
	t testing.TB,
	exitCode int,
	stderr string,
	handler func(r *bufio.Reader, rawR io.Reader, w io.Writer) int,
) *scriptedProcess {
	t.Helper()
	inC, inS := pktline.NewMemoryPipe()
	outC, outS := pktline.NewMemoryPipe()
	sp := &scriptedProcess{
		stdinClient:  inC,
		stdinServer:  inS,
		stdoutClient: outC,
		stdoutServer: outS,
		stderr:       []byte(stderr),
		exitCode:     exitCode,
		doneCh:       make(chan struct{}),
	}
	startedCh := make(chan struct{})
	go func() {
		close(startedCh)
		defer close(sp.doneCh)
		defer func() { _ = outS.Close() }()
		defer func() { _ = inS.Close() }()
		br := bufio.NewReader(inS)
		code := handler(br, inS, outS)
		sp.mu.Lock()
		if sp.exitCode == 0 && code != 0 {
			sp.exitCode = code
		}
		sp.mu.Unlock()
	}()
	<-startedCh
	t.Cleanup(func() {
		_ = sp.Close()
	})
	return sp
}

func (p *scriptedProcess) Stdin() io.WriteCloser { return p.stdinClient }
func (p *scriptedProcess) Stdout() io.ReadCloser { return p.stdoutClient }
func (p *scriptedProcess) Stderr() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.stderr)
}
func (p *scriptedProcess) Wait() (int, error) {
	<-p.doneCh
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.exitCode, p.waitErr
}
func (p *scriptedProcess) Close() error {
	_ = p.stdinClient.Close()
	_ = p.stdoutClient.Close()
	_ = p.stdinServer.Close()
	_ = p.stdoutServer.Close()
	<-p.doneCh
	return nil
}

func allowAllPrograms() transport.ProgramAuthorizer {
	return transport.ProgramAuthorizerFunc(func(_ context.Context, _ transport.ProcessRequest) (bool, error) {
		return true, nil
	})
}

func denyAllPrograms() transport.ProgramAuthorizer {
	return transport.ProgramAuthorizerFunc(func(_ context.Context, _ transport.ProcessRequest) (bool, error) {
		return false, nil
	})
}

func isErrHelperFailure(err error) bool {
	return errors.Is(err, remotehelper.ErrHelperFailure)
}
