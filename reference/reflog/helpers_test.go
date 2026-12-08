package reflog_test

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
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

type simplePureStore struct {
	mu        *sync.RWMutex
	format    object.Format
	refs      map[string]reference.Value
	v         reference.Validator
	updateErr error
}

func newSimplePureStore(format object.Format) *simplePureStore {
	return &simplePureStore{
		mu:     &sync.RWMutex{},
		format: format,
		refs:   make(map[string]reference.Value),
	}
}

func (s *simplePureStore) Format() object.Format            { return s.format }
func (s *simplePureStore) Validator() reference.Validator   { return s.v }
func (s *simplePureStore) RawStore() reference.Store        { return s.WithValidator(nil) }
func (s *simplePureStore) StoreIdentity() reference.StoreID { return reference.StoreIDFrom(s.mu) }
func (s *simplePureStore) Properties() reference.StoreProperties {
	return reference.StoreProperties{
		AtomicScope:  reference.AtomicWholeStore,
		ScanSnapshot: true,
	}
}
func (s *simplePureStore) WithValidator(v reference.Validator) reference.Store {
	cp := *s
	cp.v = v
	return &cp
}

func (s *simplePureStore) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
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

func (s *simplePureStore) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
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

func (s *simplePureStore) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.updateErr != nil {
		return reference.BatchResult{}, s.updateErr
	}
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

type scanMetaValidator struct {
	fn        func(context.Context, reference.ValidationRequest) error
	scan      func(string) bool
	meta      func(string) bool
	nonMember bool
}

func (v scanMetaValidator) Validate(ctx context.Context, req reference.ValidationRequest) error {
	if v.fn != nil {
		return v.fn(ctx, req)
	}
	return nil
}
func (v scanMetaValidator) IncludeInScan(raw string) bool {
	if v.scan != nil {
		return v.scan(raw)
	}
	return true
}
func (v scanMetaValidator) IsNonReferenceMetadata(raw string) bool {
	if v.meta != nil {
		return v.meta(raw)
	}
	return false
}
func (v scanMetaValidator) AdmitsNonMemberOperands() bool { return v.nonMember }

type staticLogPropsStore struct {
	props reflog.Properties
}

func (s *staticLogPropsStore) ReflogProperties() reflog.Properties { return s.props }

type stubBackend struct {
	mu            sync.RWMutex
	props         reflog.Properties
	logs          map[string][]reflog.Entry
	setHistoryErr func(name reference.Name, exists bool) error
}

func newStubBackend(props reflog.Properties) *stubBackend {
	return &stubBackend{
		props: props,
		logs:  make(map[string][]reflog.Entry),
	}
}

func (b *stubBackend) ReflogProperties() reflog.Properties {
	return b.props
}

func (b *stubBackend) History(ctx context.Context, name reference.Name) ([]reflog.Entry, error) {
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

func (b *stubBackend) HasHistory(ctx context.Context, name reference.Name) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	_, ok := b.logs[name.String()]
	return ok, nil
}

func (b *stubBackend) HistoryNames(ctx context.Context) ([]reference.Name, error) {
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

func (b *stubBackend) SetHistory(ctx context.Context, name reference.Name, newestFirst []reflog.Entry, exists bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.setHistoryErr != nil {
		if err := b.setHistoryErr(name, exists); err != nil {
			return err
		}
	}
	if !exists {
		delete(b.logs, name.String())
		return nil
	}
	b.logs[name.String()] = slices.Clone(newestFirst)
	return nil
}

// nonBindableStore implements reference.Store and reference.ObjectIndexReader
// without implementing reference.ValidatorBindable or reference.RawViewProvider.
type nonBindableStore struct {
	base          *simplePureStore
	onAfterUpdate func()
}

func (s *nonBindableStore) Format() object.Format { return s.base.Format() }
func (s *nonBindableStore) Lookup(ctx context.Context, n reference.Name) (reference.Value, error) {
	return s.base.Lookup(ctx, n)
}
func (s *nonBindableStore) Each(ctx context.Context, prefix string, fn func(reference.Ref) error) error {
	return s.base.Each(ctx, prefix, fn)
}
func (s *nonBindableStore) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	res, err := s.base.Update(ctx, batch)
	if err == nil && s.onAfterUpdate != nil {
		s.onAfterUpdate()
	}
	return res, err
}
func (s *nonBindableStore) RefsForObject(ctx context.Context, id object.ID) ([]reference.Name, error) {
	var out []reference.Name
	err := s.base.Each(ctx, "", func(r reference.Ref) error {
		if !r.Broken && r.Value.IsDirect() && r.Value.TargetID() == id {
			out = append(out, reference.RawName(r.Name))
		}
		return nil
	})
	return out, err
}
