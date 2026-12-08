package refpolicy_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
)

type stubObjectReader map[object.ID]object.Object

func (s stubObjectReader) Object(_ context.Context, id object.ID) (object.Object, error) {
	obj, ok := s[id]
	if !ok {
		return nil, &object.MissingObjectError{ID: id}
	}
	return obj, nil
}

type errObjectReader struct {
	err error
}

func (e errObjectReader) Object(_ context.Context, _ object.ID) (object.Object, error) {
	return nil, e.err
}

type extraCap interface {
	ExtraTag() string
}

type minimalStore struct {
	format         object.Format
	refs           map[string]reference.Ref
	extra          string
	eachErr        error
	internalVal    reference.Validator
	onBeforeUpdate func(m *minimalStore)
}

func (m *minimalStore) ExtraTag() string      { return m.extra }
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

func (m *minimalStore) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	if m.onBeforeUpdate != nil {
		m.onBeforeUpdate(m)
	}
	var prep []reference.TransactionUpdate
	if batch.Callback != nil {
		prep = make([]reference.TransactionUpdate, len(batch.Updates))
		for i, u := range batch.Updates {
			prep[i] = reference.TransactionUpdate{Original: reference.CloneUpdate(u)}
		}
		if err := batch.Callback.OnTransaction(ctx, reference.TransactionEvent{
			Phase:   reference.PhasePreparing,
			Updates: prep,
		}); err != nil {
			noteErr := batch.Callback.OnTransaction(ctx, reference.TransactionEvent{
				Phase:   reference.PhaseAborted,
				Updates: reference.CloneTransactionUpdates(prep),
			})
			return reference.BatchResult{NotificationErr: noteErr}, &reference.HookRefusedError{
				Phase:           reference.PhasePreparing,
				Cause:           err,
				NotificationErr: noteErr,
			}
		}
	}
	snap := make(map[string]reference.SnapshotEntry, len(m.refs))
	for k, r := range m.refs {
		snap[k] = reference.SnapshotEntry{Value: r.Value, Broken: r.Broken, BrokenDetail: r.BrokenDetail}
	}
	planned, err := reference.PlanBatch(ctx, m.format, reference.StoreProperties{AtomicScope: reference.AtomicWholeStore}, snap, batch, m.internalVal)
	if err != nil {
		var noteErr error
		if batch.Callback != nil {
			noteErr = batch.Callback.OnTransaction(ctx, reference.TransactionEvent{
				Phase:   reference.PhaseAborted,
				Updates: reference.CloneTransactionUpdates(prep),
			})
		}
		return reference.BatchResult{NotificationErr: noteErr}, err
	}
	if batch.Callback != nil {
		if err := batch.Callback.OnTransaction(ctx, reference.TransactionEvent{
			Phase:   reference.PhasePrepared,
			Updates: reference.CloneTransactionUpdates(planned.TxUpdates),
		}); err != nil {
			noteErr := batch.Callback.OnTransaction(ctx, reference.TransactionEvent{
				Phase:   reference.PhaseAborted,
				Updates: reference.CloneTransactionUpdates(planned.TxUpdates),
			})
			return reference.BatchResult{NotificationErr: noteErr}, &reference.HookRefusedError{
				Phase:           reference.PhasePrepared,
				Cause:           err,
				NotificationErr: noteErr,
			}
		}
	}
	if m.refs == nil {
		m.refs = make(map[string]reference.Ref, len(planned.FinalState))
	} else {
		clear(m.refs)
	}
	for k, e := range planned.FinalState {
		validName, _ := reference.NewName(k)
		m.refs[k] = reference.Ref{Name: k, ValidName: validName, Value: e.Value, Broken: e.Broken, BrokenDetail: e.BrokenDetail}
	}
	var noteErr error
	if batch.Callback != nil && !batch.SuppressCommitNote {
		noteErr = batch.Callback.OnTransaction(ctx, reference.TransactionEvent{
			Phase:   reference.PhaseCommitted,
			Updates: reference.CloneTransactionUpdates(planned.TxUpdates),
		})
	}
	return reference.BatchResult{Outcomes: planned.Outcomes, Effects: planned.Effects, NotificationErr: noteErr}, nil
}

func (m *minimalStore) UpdateWithLog(ctx context.Context, batch reflog.Batch) (reflog.BatchResult, error) {
	if m.onBeforeUpdate != nil {
		m.onBeforeUpdate(m)
	}
	var prep []reference.TransactionUpdate
	if batch.Callback != nil {
		prep = make([]reference.TransactionUpdate, len(batch.Updates))
		for i, u := range batch.Updates {
			prep[i] = reference.TransactionUpdate{Original: reflog.ToRefUpdate(u)}
		}
		if err := batch.Callback.OnTransaction(ctx, reference.TransactionEvent{
			Phase:   reference.PhasePreparing,
			Updates: prep,
		}); err != nil {
			noteErr := batch.Callback.OnTransaction(ctx, reference.TransactionEvent{
				Phase:   reference.PhaseAborted,
				Updates: reference.CloneTransactionUpdates(prep),
			})
			return reflog.BatchResult{NotificationErr: noteErr}, &reference.HookRefusedError{
				Phase:           reference.PhasePreparing,
				Cause:           err,
				NotificationErr: noteErr,
			}
		}
	}
	snap := make(map[string]reference.SnapshotEntry, len(m.refs))
	for k, r := range m.refs {
		snap[k] = reference.SnapshotEntry{Value: r.Value, Broken: r.Broken, BrokenDetail: r.BrokenDetail}
	}
	planned, err := reflog.PlanBatchLogs(ctx, m.format, reference.StoreProperties{AtomicScope: reference.AtomicWholeStore}, reflog.Properties{}, snap, batch, m.internalVal, nil)
	if err != nil {
		var noteErr error
		if batch.Callback != nil {
			noteErr = batch.Callback.OnTransaction(ctx, reference.TransactionEvent{
				Phase:   reference.PhaseAborted,
				Updates: reference.CloneTransactionUpdates(prep),
			})
		}
		return reflog.BatchResult{NotificationErr: noteErr}, err
	}
	if batch.Callback != nil {
		if err := batch.Callback.OnTransaction(ctx, reference.TransactionEvent{
			Phase:   reference.PhasePrepared,
			Updates: reference.CloneTransactionUpdates(planned.TxUpdates),
		}); err != nil {
			noteErr := batch.Callback.OnTransaction(ctx, reference.TransactionEvent{
				Phase:   reference.PhaseAborted,
				Updates: reference.CloneTransactionUpdates(planned.TxUpdates),
			})
			return reflog.BatchResult{NotificationErr: noteErr}, &reference.HookRefusedError{
				Phase:           reference.PhasePrepared,
				Cause:           err,
				NotificationErr: noteErr,
			}
		}
	}
	if m.refs == nil {
		m.refs = make(map[string]reference.Ref, len(planned.FinalState))
	} else {
		clear(m.refs)
	}
	for k, e := range planned.FinalState {
		validName, _ := reference.NewName(k)
		m.refs[k] = reference.Ref{Name: k, ValidName: validName, Value: e.Value, Broken: e.Broken, BrokenDetail: e.BrokenDetail}
	}
	var noteErr error
	if batch.Callback != nil && !batch.SuppressCommitNote {
		noteErr = batch.Callback.OnTransaction(ctx, reference.TransactionEvent{
			Phase:   reference.PhaseCommitted,
			Updates: reference.CloneTransactionUpdates(planned.TxUpdates),
		})
	}
	return reflog.BatchResult{Outcomes: planned.Outcomes, Effects: planned.Effects, NotificationErr: noteErr}, nil
}

type externalFullStore struct {
	*minimalStore
	logs map[string][]reflog.Entry
}

func (s *externalFullStore) History(_ context.Context, name reference.Name) ([]reflog.Entry, error) {
	return slices.Clone(s.logs[name.String()]), nil
}

func (s *externalFullStore) HasHistory(_ context.Context, name reference.Name) (bool, error) {
	_, ok := s.logs[name.String()]
	return ok, nil
}

func (s *externalFullStore) HistoryNames(_ context.Context) ([]reference.Name, error) {
	keys := make([]string, 0, len(s.logs))
	for k := range s.logs {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]reference.Name, len(keys))
	for i, k := range keys {
		out[i] = reference.RawName(k)
	}
	return out, nil
}

func (s *externalFullStore) AppendHistory(_ context.Context, req reflog.AppendRequest) error {
	if s.logs == nil {
		s.logs = make(map[string][]reflog.Entry)
	}
	entry := reflog.Entry{
		OldID:     req.OldID,
		NewID:     req.NewID,
		Committer: req.Committer,
		Message:   req.Message,
	}
	s.logs[req.Name.String()] = append([]reflog.Entry{entry}, s.logs[req.Name.String()]...)
	return nil
}

func (s *externalFullStore) ImportHistory(_ context.Context, name reference.Name, oldestFirst []reflog.Entry) error {
	if s.logs == nil {
		s.logs = make(map[string][]reflog.Entry)
	}
	cp := slices.Clone(oldestFirst)
	slices.Reverse(cp)
	s.logs[name.String()] = cp
	return nil
}

func (s *externalFullStore) DeleteHistory(_ context.Context, req reflog.DeleteRequest) (reflog.Result, error) {
	delete(s.logs, req.Name.String())
	return reflog.Result{Source: req.Name}, nil
}

func (s *externalFullStore) TransferHistory(_ context.Context, req reflog.TransferRequest) (reflog.Result, error) {
	if entries, ok := s.logs[req.Source.String()]; ok {
		s.logs[req.Destination.String()] = slices.Clone(entries)
		if !req.Copy {
			delete(s.logs, req.Source.String())
		}
	}
	return reflog.Result{Source: req.Source, Destination: req.Destination}, nil
}

type spySymrefHistoryStore struct {
	*minimalStore
	props        reference.StoreProperties
	logProps     reflog.Properties
	logs         map[string][]reflog.Entry
	lookups      []string
	lastBatch    reference.Batch
	lastLogBatch reflog.Batch
	lastTransfer reflog.TransferRequest
}

func (s *spySymrefHistoryStore) Properties() reference.StoreProperties { return s.props }
func (s *spySymrefHistoryStore) ReflogProperties() reflog.Properties   { return s.logProps }

func (s *spySymrefHistoryStore) Lookup(ctx context.Context, name reference.Name) (reference.Value, error) {
	s.lookups = append(s.lookups, name.String())
	return s.minimalStore.Lookup(ctx, name)
}

func (s *spySymrefHistoryStore) Update(ctx context.Context, batch reference.Batch) (reference.BatchResult, error) {
	s.lastBatch = batch
	return s.minimalStore.Update(ctx, batch)
}

func (s *spySymrefHistoryStore) UpdateWithLog(ctx context.Context, batch reflog.Batch) (reflog.BatchResult, error) {
	s.lastLogBatch = batch
	return s.minimalStore.UpdateWithLog(ctx, batch)
}

func (s *spySymrefHistoryStore) TransferHistory(_ context.Context, req reflog.TransferRequest) (reflog.Result, error) {
	s.lastTransfer = req
	return reflog.Result{Source: req.Source, Destination: req.Destination}, nil
}

func assertPanics(t *testing.T, label string, fn func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatalf("%s: expected panic, got normal return", label)
		}
	}()
	fn()
}
