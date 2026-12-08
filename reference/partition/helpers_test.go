package partition_test

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/partition"
	"github.com/greatliontech/git-go/reference/reflog"
)

func mustID(t testing.TB, format object.Format, hexByte byte) object.ID {
	t.Helper()
	id, err := object.ParseID(format, strings.Repeat(string(hexByte), format.HexSize()))
	if err != nil {
		t.Fatalf("ParseID: %v", err)
	}
	return id
}

type memLeafStore struct {
	mu     *sync.RWMutex
	format object.Format
	refs   map[string]reference.Value
	v      reference.Validator
}

func newMemLeaf(format object.Format) *memLeafStore {
	return &memLeafStore{
		mu:     &sync.RWMutex{},
		format: format,
		refs:   make(map[string]reference.Value),
	}
}

func (s *memLeafStore) Format() object.Format            { return s.format }
func (s *memLeafStore) Validator() reference.Validator   { return s.v }
func (s *memLeafStore) RawStore() reference.Store        { return s.WithValidator(nil) }
func (s *memLeafStore) StoreIdentity() reference.StoreID { return reference.StoreIDFrom(s.mu) }
func (s *memLeafStore) Properties() reference.StoreProperties {
	return reference.StoreProperties{
		AtomicScope:  reference.AtomicWholeStore,
		ScanSnapshot: true,
	}
}
func (s *memLeafStore) WithValidator(v reference.Validator) reference.Store {
	cp := *s
	cp.v = v
	return &cp
}

func (s *memLeafStore) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	if err := reference.ValidateName(ctx, reference.ValidateOpLookup, name, s.v); err != nil {
		return reference.Value{}, err
	}
	if err := ctx.Err(); err != nil {
		return reference.Value{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	val, ok := s.refs[name.String()]
	if !ok {
		return reference.Value{}, &reference.NotExistError{Name: name}
	}
	return val, nil
}

func (s *memLeafStore) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.RLock()
	keys := make([]string, 0, len(s.refs))
	snap := make(map[string]reference.Value, len(s.refs))
	for k, v := range s.refs {
		if strings.HasPrefix(k, prefix) && reference.IncludeInScan(s.v, k) {
			keys = append(keys, k)
			snap[k] = v
		}
	}
	s.mu.RUnlock()
	slices.Sort(keys)
	for _, k := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(reference.Ref{Name: k, ValidName: reference.RawName(k), Value: snap[k]}); err != nil {
			return err
		}
	}
	return nil
}

func (s *memLeafStore) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	existing := make(map[string]reference.SnapshotEntry, len(s.refs))
	for k, v := range s.refs {
		existing[k] = reference.SnapshotEntry{
			Value:            v,
			ExcludedFromEach: !reference.IncludeInScan(s.v, k),
		}
	}
	planned, err := reference.PlanBatch(ctx, s.format, s.Properties(), existing, batch, s.v)
	if err != nil {
		return reference.BatchResult{Profile: planned.Profile}, err
	}
	var txSess *reference.TransactionSession
	txSess, ctx = reference.EnsureTransactionSession(ctx, batch)
	if prepRes, prepErr := txSess.Preparing(ctx, planned.Profile); prepErr != nil {
		return prepRes, prepErr
	}
	if prepRes, prepErr := txSess.Prepared(ctx, planned.TxUpdates, []string{"mem"}, nil, planned.Profile, nil); prepErr != nil {
		return prepRes, prepErr
	}
	for _, eff := range planned.Effects {
		if eff.Unchanged {
			continue
		}
		if eff.Deleted {
			delete(s.refs, eff.Target.String())
		} else {
			s.refs[eff.Target.String()] = eff.Value
		}
	}
	noteErr := txSess.Commit(ctx, planned.TxUpdates)
	return reference.BatchResult{
		Profile:         planned.Profile,
		Outcomes:        planned.Outcomes,
		Effects:         planned.Effects,
		NotificationErr: noteErr,
	}, nil
}

type stubReflogBackend struct {
	mu      sync.RWMutex
	props   reflog.Properties
	logs    map[string][]reflog.Entry
	failSet func(reference.Name) error
}

func newStubReflogBackend(props reflog.Properties) *stubReflogBackend {
	return &stubReflogBackend{
		props: props,
		logs:  make(map[string][]reflog.Entry),
	}
}

func (b *stubReflogBackend) ReflogProperties() reflog.Properties {
	return b.props
}

func (b *stubReflogBackend) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	entries, ok := b.logs[name.String()]
	if !ok {
		return nil, nil
	}
	return slices.Clone(entries), nil
}

func (b *stubReflogBackend) HasHistory(ctx context.Context, name reference.Name) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	_, ok := b.logs[name.String()]
	return ok, nil
}

func (b *stubReflogBackend) HistoryNames(ctx context.Context) ([]reference.Name, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.mu.RLock()
	keys := make([]string, 0, len(b.logs))
	for k := range b.logs {
		keys = append(keys, k)
	}
	b.mu.RUnlock()
	slices.Sort(keys)
	out := make([]reference.Name, 0, len(keys))
	for _, k := range keys {
		if n, err := reference.NewName(k); err == nil {
			out = append(out, n)
		}
	}
	return out, nil
}

func (b *stubReflogBackend) SetHistory(ctx context.Context, name reference.Name, newestFirst []reflog.Entry, exists bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.failSet != nil {
		if err := b.failSet(name); err != nil {
			return err
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !exists {
		delete(b.logs, name.String())
		return nil
	}
	b.logs[name.String()] = slices.Clone(newestFirst)
	return nil
}

// minimalNoPropsLeaf implements ONLY reference.Store (no PropertyReporter, no PeeledScanner, no ValidatorBindable).
type minimalNoPropsLeaf struct {
	leaf *memLeafStore
}

func newMinimalNoPropsLeaf(format object.Format) *minimalNoPropsLeaf {
	return &minimalNoPropsLeaf{leaf: newMemLeaf(format)}
}

func (s *minimalNoPropsLeaf) Format() object.Format { return s.leaf.Format() }
func (s *minimalNoPropsLeaf) Lookup(ctx context.Context, n reference.Name) (reference.Value, error) {
	return s.leaf.Lookup(ctx, n)
}
func (s *minimalNoPropsLeaf) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return s.leaf.Each(ctx, prefix, fn)
}
func (s *minimalNoPropsLeaf) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	return s.leaf.Update(ctx, batch)
}

// peeledNonBindableLeaf implements reference.Store and reference.PeeledScanner without ValidatorBindable.
type peeledNonBindableLeaf struct {
	format object.Format
	unpeel map[string]reference.Value
	peeled map[string]reference.Value
}

func (s *peeledNonBindableLeaf) Format() object.Format { return s.format }
func (s *peeledNonBindableLeaf) Lookup(_ context.Context, n reference.Name) (reference.Value, error) {
	v, ok := s.unpeel[n.String()]
	if !ok {
		return reference.Value{}, &reference.NotExistError{Name: n}
	}
	return v, nil
}
func (s *peeledNonBindableLeaf) Each(_ context.Context, prefix string, fn func(reference.Ref) error) error {
	keys := make([]string, 0, len(s.unpeel))
	for k := range s.unpeel {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	for _, k := range keys {
		if err := fn(reference.Ref{Name: k, ValidName: reference.RawName(k), Value: s.unpeel[k]}); err != nil {
			return err
		}
	}
	return nil
}
func (s *peeledNonBindableLeaf) EachPeeled(_ context.Context, prefix string, fn func(reference.Ref) error) error {
	keys := make([]string, 0, len(s.peeled))
	for k := range s.peeled {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	for _, k := range keys {
		if err := fn(reference.Ref{Name: k, ValidName: reference.RawName(k), Value: s.peeled[k]}); err != nil {
			return err
		}
	}
	return nil
}
func (s *peeledNonBindableLeaf) Update(context.Context, reference.Batch) (reference.BatchResult, error) {
	return reference.BatchResult{}, nil
}

type stubPhysicalViewStore struct {
	*minimalNoPropsLeaf
	spec partition.PhysicalViewSpec
}

func (s *stubPhysicalViewStore) PhysicalViewSpec() partition.PhysicalViewSpec {
	return s.spec
}

// nonBindablePartitionLeaf implements reference.Store, reference.ObjectIndexReader,
// reflog.PropertyReporter, and reflog.Store WITHOUT reference.ValidatorBindable or RawViewProvider.
type nonBindablePartitionLeaf struct {
	leaf     *memLeafStore
	store    reference.Store
	attached reflog.Store
	props    reflog.PropertyReporter
}

func newNonBindablePartitionLeaf(format object.Format, props reflog.Properties) *nonBindablePartitionLeaf {
	leaf := newMemLeaf(format)
	backend := newStubReflogBackend(props)
	att := reflog.Attach(leaf, backend)
	logStore, _ := reference.UnwrapAs[reflog.Store](att)
	propRep, _ := reference.UnwrapAs[reflog.PropertyReporter](att)
	return &nonBindablePartitionLeaf{
		leaf:     leaf,
		store:    att,
		attached: logStore,
		props:    propRep,
	}
}

func (s *nonBindablePartitionLeaf) Format() object.Format { return s.leaf.Format() }
func (s *nonBindablePartitionLeaf) Lookup(ctx context.Context, n reference.Name) (reference.Value, error) {
	return s.leaf.Lookup(ctx, n)
}
func (s *nonBindablePartitionLeaf) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return s.leaf.Each(ctx, prefix, fn)
}
func (s *nonBindablePartitionLeaf) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	return s.store.Update(ctx, batch)
}
func (s *nonBindablePartitionLeaf) RefsForObject(ctx context.Context, id object.ID) ([]reference.Name, error) {
	var out []reference.Name
	err := s.leaf.Each(ctx, "", func(r reference.Ref) error {
		if !r.Broken && r.Value.IsDirect() && r.Value.TargetID() == id {
			out = append(out, reference.RawName(r.Name))
		}
		return nil
	})
	return out, err
}
func (s *nonBindablePartitionLeaf) ReflogProperties() reflog.Properties {
	return s.props.ReflogProperties()
}
func (s *nonBindablePartitionLeaf) UpdateWithLog(ctx context.Context, batch reflog.Batch) (reflog.BatchResult, error) {
	return s.attached.UpdateWithLog(ctx, batch)
}
func (s *nonBindablePartitionLeaf) History(ctx context.Context, n reference.Name) ([]reflog.Entry, error) {
	return s.attached.History(ctx, n)
}
func (s *nonBindablePartitionLeaf) HasHistory(ctx context.Context, n reference.Name) (bool, error) {
	return s.attached.HasHistory(ctx, n)
}
func (s *nonBindablePartitionLeaf) HistoryNames(ctx context.Context) ([]reference.Name, error) {
	return s.attached.HistoryNames(ctx)
}
func (s *nonBindablePartitionLeaf) AppendHistory(ctx context.Context, req reflog.AppendRequest) error {
	return s.attached.AppendHistory(ctx, req)
}
func (s *nonBindablePartitionLeaf) ImportHistory(ctx context.Context, n reference.Name, oldest []reflog.Entry) error {
	return s.attached.ImportHistory(ctx, n, oldest)
}
func (s *nonBindablePartitionLeaf) DeleteHistory(ctx context.Context, req reflog.DeleteRequest) (reflog.Result, error) {
	return s.attached.DeleteHistory(ctx, req)
}
func (s *nonBindablePartitionLeaf) TransferHistory(ctx context.Context, req reflog.TransferRequest) (reflog.Result, error) {
	return s.attached.TransferHistory(ctx, req)
}

// partialReflogLeaf implements BatchUpdater and Transferrer WITHOUT Appender/Reader/Checker/Importer/Deleter.
type partialReflogLeaf struct {
	*memLeafStore
}

func (s *partialReflogLeaf) UpdateWithLog(ctx context.Context, batch reflog.Batch) (reflog.BatchResult, error) {
	res, err := s.Update(ctx, reflog.ToRefBatch(batch))
	return reflog.FromRefBatchResult(res), err
}
func (s *partialReflogLeaf) TransferHistory(_ context.Context, req reflog.TransferRequest) (reflog.Result, error) {
	return reflog.Result{Source: req.Source, Destination: req.Destination}, nil
}

// peerCoordLeaf is a test reference.Store implementing partition.PeerCoordinator
// with symmetric peer pointers to verify PeerCoordinator discovery, re-binding
// across BindValidator and RawStore, and overlay dispatch.
type peerCoordLeaf struct {
	*memLeafStore
	peer        *peerCoordLeaf
	coordCalls  *peerCoordCallCounts
	reflogProps reflog.Properties
}

type peerCoordCallCounts struct {
	bindCalls       int
	batchCalls      int
	batchLogCalls   int
	transferCalls   int
	lastPropsMaxLen int
}

func newPeerCoordLeaf(format object.Format, calls *peerCoordCallCounts, props reflog.Properties) *peerCoordLeaf {
	return &peerCoordLeaf{
		memLeafStore: newMemLeaf(format),
		coordCalls:   calls,
		reflogProps:  props,
	}
}

func (s *peerCoordLeaf) WithValidator(v reference.Validator) reference.Store {
	cp := *s
	cp.memLeafStore = s.memLeafStore.WithValidator(v).(*memLeafStore)
	cp.peer = nil // Intentionally clear peer so BindPeers must re-link!
	return &cp
}

func (s *peerCoordLeaf) RawStore() reference.Store {
	cp := *s
	cp.memLeafStore = s.memLeafStore.RawStore().(*memLeafStore)
	cp.peer = nil // Intentionally clear peer so BindPeers must re-link!
	return &cp
}

func (s *peerCoordLeaf) ReflogProperties() reflog.Properties {
	return s.reflogProps
}

func (s *peerCoordLeaf) BindPeers(private, shared reference.Store, _ func(string) bool) (reference.Store, reference.Store, bool) {
	privLeaf, okP := reference.UnwrapAs[*peerCoordLeaf](private)
	shrdLeaf, okS := reference.UnwrapAs[*peerCoordLeaf](shared)
	if !okP || !okS || privLeaf.StoreIdentity() == shrdLeaf.StoreIdentity() {
		return nil, nil, false
	}
	if s.coordCalls != nil {
		s.coordCalls.bindCalls++
	}
	pCopy := *privLeaf
	sCopy := *shrdLeaf
	pCopy.peer = &sCopy
	sCopy.peer = &pCopy
	return &pCopy, &sCopy, true
}

func (s *peerCoordLeaf) OverlayBatch(
	ctx context.Context,
	private, shared reference.Store,
	isPrivateRaw func(string) bool,
	validator reference.Validator,
	batch reference.Batch,
) (reference.BatchResult, error) {
	if s.coordCalls != nil {
		s.coordCalls.batchCalls++
	}
	var pUpd, sUpd []reference.Update
	for _, u := range batch.Updates {
		if err := reference.ValidateName(ctx, reference.ValidateOpUpdateOperand, u.Name, validator); err != nil {
			return reference.BatchResult{}, err
		}
		if isPrivateRaw(u.Name.String()) {
			pUpd = append(pUpd, u)
		} else {
			sUpd = append(sUpd, u)
		}
	}
	if len(pUpd) > 0 {
		if _, err := reference.RawView(private).Update(ctx, reference.Batch{Updates: pUpd}); err != nil {
			return reference.BatchResult{}, err
		}
	}
	if len(sUpd) > 0 {
		if _, err := reference.RawView(shared).Update(ctx, reference.Batch{Updates: sUpd}); err != nil {
			return reference.BatchResult{}, err
		}
	}
	return reference.BatchResult{}, nil
}

func (s *peerCoordLeaf) OverlayBatchWithLog(
	ctx context.Context,
	private, shared reference.Store,
	isPrivateRaw func(string) bool,
	validator reference.Validator,
	batch reflog.Batch,
) (reflog.BatchResult, error) {
	if s.coordCalls != nil {
		s.coordCalls.batchLogCalls++
	}
	res, err := s.OverlayBatch(ctx, private, shared, isPrivateRaw, validator, reflog.ToRefBatch(batch))
	return reflog.FromRefBatchResult(res), err
}

func (s *peerCoordLeaf) OverlayTransfer(
	ctx context.Context,
	private, shared reference.Store,
	isPrivateRaw func(string) bool,
	props reflog.Properties,
	req reflog.TransferRequest,
) (reflog.Result, error) {
	if s.coordCalls != nil {
		s.coordCalls.transferCalls++
		s.coordCalls.lastPropsMaxLen = props.MaxEntryBytes
	}
	srcOwner := shared
	if isPrivateRaw(req.Source.String()) {
		srcOwner = private
	}
	dstOwner := shared
	if isPrivateRaw(req.Destination.String()) {
		dstOwner = private
	}
	val, err := srcOwner.Lookup(ctx, req.Source)
	if err != nil {
		return reflog.Result{}, err
	}
	if _, err := dstOwner.Update(ctx, reference.Batch{
		Updates: []reference.Update{{Name: req.Destination, New: reference.SetValue(val), NoDeref: true}},
	}); err != nil {
		return reflog.Result{}, err
	}
	if !req.Copy {
		if _, err := srcOwner.Update(ctx, reference.Batch{
			Updates: []reference.Update{{Name: req.Source, New: reference.Delete(), NoDeref: true}},
		}); err != nil {
			return reflog.Result{}, err
		}
	}
	return reflog.Result{
		Source:       req.Source,
		Destination:  req.Destination,
		OldSourceRef: val,
		HadSourceRef: true,
		NewDestRef:   val,
		HasDestRef:   true,
	}, nil
}

type observedStepLeaf struct {
	*memLeafStore
	scope      reference.AtomicScope
	afterOp    func() error
	failUpdate func(ctx context.Context, leaf *memLeafStore, batch reference.Batch) (reference.BatchResult, bool, error)
}

func newObservedStepLeaf(format object.Format, scope reference.AtomicScope, afterOp func() error) reference.Store {
	obs, back := newObservedStepLeafParts(format, scope, reflog.Properties{Retention: reflog.RetentionDeletedOnRefDelete}, afterOp)
	return reflog.Attach(obs, back)
}

func newObservedStepLeafParts(format object.Format, scope reference.AtomicScope, logProps reflog.Properties, afterOp func() error) (*observedStepLeaf, *stubReflogBackend) {
	base := newMemLeaf(format)
	back := newStubReflogBackend(logProps)
	obs := &observedStepLeaf{memLeafStore: base, scope: scope, afterOp: afterOp}
	return obs, back
}

func (s *observedStepLeaf) Properties() reference.StoreProperties {
	return reference.StoreProperties{
		AtomicScope:  s.scope,
		ScanSnapshot: true,
	}
}

func (s *observedStepLeaf) RawStore() reference.Store {
	cp := *s
	cp.memLeafStore = s.memLeafStore.RawStore().(*memLeafStore)
	return &cp
}

func (s *observedStepLeaf) WithValidator(v reference.Validator) reference.Store {
	cp := *s
	cp.memLeafStore = s.memLeafStore.WithValidator(v).(*memLeafStore)
	return &cp
}

func (s *observedStepLeaf) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	if s.failUpdate != nil {
		if res, handled, err := s.failUpdate(ctx, s.memLeafStore, batch); handled {
			return res, err
		}
	}
	res, err := s.memLeafStore.Update(ctx, batch)
	if err == nil && s.afterOp != nil {
		if aErr := s.afterOp(); aErr != nil {
			return res, aErr
		}
	}
	return res, err
}
