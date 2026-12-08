package remote_test

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
	"github.com/greatliontech/git-go/object/shallow"
	"github.com/greatliontech/git-go/pattern"
	"github.com/greatliontech/git-go/pattern/wildmatch"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"github.com/greatliontech/git-go/repository"
	"github.com/greatliontech/git-go/syntax/refspec"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/git-go/worktree"
)

func testWildmatchCompiler() pattern.GlobCompiler {
	return wildmatch.Compiler()
}

func mustParseSpec(t *testing.T, raw string, mode refspec.Mode, fmt object.Format) refspec.Spec {
	t.Helper()
	s, err := refspec.Parse(raw, mode, fmt)
	if err != nil {
		t.Fatalf("refspec.Parse(%q, %v): %v", raw, mode, err)
	}
	return s
}

type sliceContent []byte

func (s sliceContent) Size(_ context.Context) (uint64, error) {
	return uint64(len(s)), nil
}

func (s sliceContent) Open(_ context.Context) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(s)), nil
}

type treeEntrySpec struct {
	mode object.Mode
	name string
	id   object.ID
}

type testMemObjectStore struct {
	mu              sync.RWMutex
	format          object.Format
	objs            map[object.ID]object.Object
	shallowBounds   []object.ID
	publishedPacks  []string
	enablePublisher bool
}

func newTestMemObjectStore(format object.Format) *testMemObjectStore {
	return &testMemObjectStore{
		format:          format,
		objs:            make(map[object.ID]object.Object),
		enablePublisher: true,
	}
}

func (s *testMemObjectStore) Format() object.Format { return s.format }

func (s *testMemObjectStore) Has(ctx context.Context, id object.ID) (bool, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return false, err
	}
	s.mu.RLock()
	_, ok := s.objs[id]
	s.mu.RUnlock()
	return ok, nil
}

func (s *testMemObjectStore) Object(ctx context.Context, id object.ID) (object.Object, error) {
	if err := object.AdmitLookup(ctx, s.format, id); err != nil {
		return nil, err
	}
	s.mu.RLock()
	o, ok := s.objs[id]
	s.mu.RUnlock()
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return object.BindReader(o, s), nil
}

func (s *testMemObjectStore) ResolvePrefix(ctx context.Context, hexPrefix string) (object.ID, error) {
	norm, err := object.AdmitResolvePrefix(ctx, s.format, 0, hexPrefix)
	if err != nil {
		return object.ID{}, err
	}
	s.mu.RLock()
	var matches []object.ID
	for id := range s.objs {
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

func (s *testMemObjectStore) Each(ctx context.Context, fn func(object.ID) error) error {
	s.mu.RLock()
	ids := slices.Collect(maps.Keys(s.objs))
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

func (s *testMemObjectStore) putRaw(ctx context.Context, kind object.Kind, payload []byte) object.ID {
	content := sliceContent(slices.Clone(payload))
	id, err := object.ComputeID(ctx, s.format, kind, content)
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

func (s *testMemObjectStore) Persist(ctx context.Context, objs ...object.Object) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, o := range objs {
		raw, err := object.ReadAll(ctx, o)
		if err != nil {
			return err
		}
		id := s.putRaw(ctx, o.Kind(), raw)
		if id != o.ID() {
			return &object.CorruptError{ID: o.ID(), Detail: "persisted digest mismatch"}
		}
	}
	return nil
}

func (s *testMemObjectStore) Delete(_ context.Context, ids ...object.ID) error {
	s.mu.Lock()
	for _, id := range ids {
		delete(s.objs, id)
	}
	s.mu.Unlock()
	return nil
}

func (s *testMemObjectStore) ShallowBoundary(ctx context.Context) ([]object.ID, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return object.NormalizeIDSet(s.shallowBounds), nil
}

func (s *testMemObjectStore) ChangeShallow(ctx context.Context, opts shallow.ChangeOptions) (shallow.ChangeResult, error) {
	if err := ctx.Err(); err != nil {
		return shallow.ChangeResult{}, err
	}
	s.mu.Lock()
	prev := object.NormalizeIDSet(s.shallowBounds)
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
	s.shallowBounds = slices.Clone(next)
	s.mu.Unlock()
	return shallow.ChangeResult{Previous: prev, Boundary: next}, nil
}

func (s *testMemObjectStore) PublishPack(
	ctx context.Context,
	packBytes []byte,
	idxEntries []pack.IndexEntry,
	checksum object.ID,
	opts pack.PublishOptions,
) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	s.mu.RLock()
	enabled := s.enablePublisher
	s.mu.RUnlock()
	if !enabled {
		return "", &object.CapabilityUnavailableError{Capability: "PackPublisher", Subject: "testMemObjectStore"}
	}
	fmtUse := cmp.Or(s.format, checksum.Format())
	idxBytes, err := pack.EncodeIndexV2(fmtUse, idxEntries, checksum)
	if err != nil {
		return "", err
	}
	idxView, err := pack.OpenIndexView(fmtUse, idxBytes)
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
		raw, rErr := object.ReadAll(ctx, obj)
		if rErr != nil {
			return "", rErr
		}
		s.putRaw(ctx, obj.Kind(), raw)
	}
	name := "pack-" + checksum.String()
	s.mu.Lock()
	s.publishedPacks = append(s.publishedPacks, name)
	s.mu.Unlock()
	return name, nil
}

func (s *testMemObjectStore) putBlob(ctx context.Context, data string) object.ID {
	return s.putRaw(ctx, object.KindBlob, []byte(data))
}

func (s *testMemObjectStore) putTreeEntries(ctx context.Context, specs ...treeEntrySpec) object.ID {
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

func (s *testMemObjectStore) putCommit(ctx context.Context, treeID object.ID, parents []object.ID, sec int64, msg string) object.ID {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "tree %s\n", treeID)
	for _, p := range parents {
		fmt.Fprintf(&buf, "parent %s\n", p)
	}
	sig := fmt.Sprintf("Tester <tester@example.com> %d +0000", sec)
	fmt.Fprintf(&buf, "author %s\ncommitter %s\n\n%s", sig, sig, msg)
	return s.putRaw(ctx, object.KindCommit, buf.Bytes())
}

func (s *testMemObjectStore) putAnnotatedTag(ctx context.Context, target object.ID, targetKind object.Kind, tagName string) object.ID {
	sig := "Tagger <tagger@example.com> 1700001000 +0000"
	body := fmt.Sprintf("object %s\ntype %s\ntag %s\ntagger %s\n\ntag %s\n", target, targetKind, tagName, sig, tagName)
	return s.putRaw(ctx, object.KindTag, []byte(body))
}

type testMemRefStore struct {
	mu      sync.RWMutex
	format  object.Format
	storeID reference.StoreID
	refs    map[string]reference.Ref
	logs    map[string][]reflog.Entry
}

func newTestMemRefStoreForFormat(format object.Format) *testMemRefStore {
	return &testMemRefStore{
		format:  format,
		storeID: reference.NewStoreID(),
		refs:    make(map[string]reference.Ref),
		logs:    make(map[string][]reflog.Entry),
	}
}

func newTestMemRefStore() *testMemRefStore {
	return newTestMemRefStoreForFormat(object.SHA1)
}

func (r *testMemRefStore) Format() object.Format            { return r.format }
func (r *testMemRefStore) StoreIdentity() reference.StoreID { return r.storeID }

func (r *testMemRefStore) putDirect(name string, id object.ID) {
	rn := reference.MustNewName(name)
	r.mu.Lock()
	r.refs[name] = reference.Ref{
		Name:      name,
		ValidName: rn,
		Value:     reference.MustDirect(id),
	}
	r.mu.Unlock()
}

func (r *testMemRefStore) putDirectPeeled(name string, id, peeled object.ID) {
	rn := reference.MustNewName(name)
	v, err := reference.NewDirectPeeled(id, peeled)
	if err != nil {
		panic(err)
	}
	r.mu.Lock()
	r.refs[name] = reference.Ref{
		Name:          name,
		ValidName:     rn,
		Value:         v,
		PeelCertified: true,
	}
	r.mu.Unlock()
}

func (r *testMemRefStore) putSymbolic(name, target string) {
	rn := reference.MustNewName(name)
	r.mu.Lock()
	r.refs[name] = reference.Ref{
		Name:      name,
		ValidName: rn,
		Value:     reference.MustSymbolic(reference.MustNewName(target)),
	}
	r.mu.Unlock()
}

func (r *testMemRefStore) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if err := ctx.Err(); err != nil {
		return reference.Value{}, err
	}
	r.mu.RLock()
	ent, ok := r.refs[name.String()]
	r.mu.RUnlock()
	if !ok {
		return reference.Value{}, fmt.Errorf("%w: %s", reference.ErrNotExist, name)
	}
	return ent.Value, nil
}

func (r *testMemRefStore) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.RLock()
	names := slices.Collect(maps.Keys(r.refs))
	vals := maps.Clone(r.refs)
	r.mu.RUnlock()
	slices.Sort(names)
	for _, n := range names {
		if prefix != "" && !strings.HasPrefix(n, prefix) {
			continue
		}
		if err := fn(vals[n]); err != nil {
			return err
		}
	}
	return nil
}

func (r *testMemRefStore) EachPeeled(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return r.Each(ctx, prefix, fn)
}

func (r *testMemRefStore) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	if err := ctx.Err(); err != nil {
		return reference.BatchResult{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	outcomes := make([]reference.UpdateOutcome, len(batch.Updates))
	for i, u := range batch.Updates {
		cur, exists := r.refs[u.Name.String()]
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
			delete(r.refs, u.Name.String())
		case reference.UpdateSet:
			r.refs[u.Name.String()] = reference.Ref{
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

func (r *testMemRefStore) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.Clone(r.logs[name.String()]), nil
}

func (r *testMemRefStore) UpdateWithLog(ctx context.Context, batch reflog.Batch) (reflog.BatchResult, error) {
	nullID, _ := r.format.NullID()
	r.mu.RLock()
	oldIDs := make([]object.ID, len(batch.Updates))
	for i, u := range batch.Updates {
		if cur, ok := r.refs[u.Name.String()]; ok && cur.Value.IsDirect() {
			oldIDs[i] = cur.Value.TargetID()
		} else {
			oldIDs[i] = nullID
		}
	}
	r.mu.RUnlock()

	refRes, err := r.Update(ctx, reflog.ToRefBatch(batch))
	out := reflog.FromRefBatchResult(refRes)
	if err != nil {
		return out, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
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
		r.logs[u.Name.String()] = slices.Insert(r.logs[u.Name.String()], 0, entry)
	}
	return out, nil
}

type testWorktreeRegistry struct {
	main   *worktree.Worktree
	linked []*worktree.Worktree
}

func (r *testWorktreeRegistry) MainWorktree(ctx context.Context) (*worktree.Worktree, error) {
	return r.main, ctx.Err()
}

func (r *testWorktreeRegistry) LinkedWorktrees(ctx context.Context) ([]*worktree.Worktree, error) {
	return slices.Clone(r.linked), ctx.Err()
}

func newTestWorktreeRegistry(objs object.Store, refs reference.Store) repository.WorktreeRegistry {
	ws, err := worktree.NewTreeWorkspace(objs.Format(), nil, objs)
	if err != nil {
		panic(err)
	}
	wt, err := worktree.OpenWithOptions(objs, refs, ws, nil, worktree.Options{
		ID:      "main",
		Path:    "/repo",
		HeadRef: reference.MustNewName("HEAD"),
	})
	if err != nil {
		panic(err)
	}
	return &testWorktreeRegistry{main: wt}
}

type testRepo struct {
	format object.Format
	objs   *testMemObjectStore
	refs   *testMemRefStore
}

func newTestRepo(format object.Format) *testRepo {
	return &testRepo{
		format: format,
		objs:   newTestMemObjectStore(format),
		refs:   newTestMemRefStoreForFormat(format),
	}
}

func newInMemUploadAndReceivePeer(t *testing.T, srv *testRepo, ver transport.ProtocolVersion) (string, transport.DialOptions) {
	t.Helper()
	upOpts := transport.DefaultUploadPackOptions()
	upOpts.Format = srv.format
	upOpts.Objects = srv.objs
	upOpts.References = srv.refs
	upOpts.NativeAuthority = &transport.NativeUploadAuthority{
		AllowAnySHA1InWant: true,
	}

	rpOpts := transport.DefaultReceivePackOptions()
	rpOpts.Format = srv.format
	rpOpts.Objects = srv.objs
	rpOpts.Persister = srv.objs
	rpOpts.References = srv.refs
	rpOpts.Updater = srv.refs
	rpOpts.Shallow = srv.objs

	inMemOpts := transport.DefaultInMemoryDialerOptions()
	inMemOpts.OfferedVersion = ver
	inMemOpts.Format = srv.format
	inMemOpts.UploadPack = upOpts
	inMemOpts.ReceivePack = rpOpts
	carrier := transport.NewInMemoryCarrier(inMemOpts)

	dOpts := transport.DefaultDialOptions()
	dOpts.Format = srv.format
	dOpts.OfferedVersion = ver
	dOpts.Carriers = transport.NewCarrierSet(transport.CarrierEntry{
		Name:    "https",
		Carrier: carrier,
	})
	return "https://alice:s3cr3t@example.com/org/repo.git?token=topsecret", dOpts
}

type helperScriptedProcess struct {
	stdinClient  *pktline.MemoryPipe
	stdinServer  *pktline.MemoryPipe
	stdoutClient *pktline.MemoryPipe
	stdoutServer *pktline.MemoryPipe
	mu           sync.Mutex
	exitCode     int
	doneCh       chan struct{}
}

func startHelperScriptedProcess(t testing.TB, handler func(r *bufio.Reader, w io.Writer) int) *helperScriptedProcess {
	t.Helper()
	inC, inS := pktline.NewMemoryPipe()
	outC, outS := pktline.NewMemoryPipe()
	sp := &helperScriptedProcess{
		stdinClient:  inC,
		stdinServer:  inS,
		stdoutClient: outC,
		stdoutServer: outS,
		doneCh:       make(chan struct{}),
	}
	startedCh := make(chan struct{})
	go func() {
		close(startedCh)
		defer close(sp.doneCh)
		defer func() { _ = outS.Close() }()
		defer func() { _ = inS.Close() }()
		code := handler(bufio.NewReader(inS), outS)
		sp.mu.Lock()
		sp.exitCode = code
		sp.mu.Unlock()
	}()
	<-startedCh
	t.Cleanup(func() {
		_ = sp.Close()
	})
	return sp
}

func (p *helperScriptedProcess) Stdin() io.WriteCloser { return p.stdinClient }
func (p *helperScriptedProcess) Stdout() io.ReadCloser { return p.stdoutClient }
func (p *helperScriptedProcess) Stderr() []byte        { return nil }
func (p *helperScriptedProcess) Wait() (int, error) {
	<-p.doneCh
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.exitCode, nil
}
func (p *helperScriptedProcess) Close() error {
	_ = p.stdinClient.Close()
	_ = p.stdoutClient.Close()
	_ = p.stdinServer.Close()
	_ = p.stdoutServer.Close()
	<-p.doneCh
	return nil
}
