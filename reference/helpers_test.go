package reference_test

import (
	"context"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"strings"
	"testing"
)

func mustID(t testing.TB, format object.Format, hexByte byte) object.ID {
	t.Helper()
	id, err := object.ParseID(format, strings.Repeat(string(hexByte), format.HexSize()))
	if err != nil {
		t.Fatalf("ParseID: %v", err)
	}
	return id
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

func (v scanMetaValidator) AdmitsNonMemberOperands() bool {
	return v.nonMember
}

type mapReader map[string]reference.Value

func (m mapReader) Lookup(_ context.Context, name reference.Name) (reference.Value, error) {
	v, ok := m[name.String()]
	if !ok {
		return reference.Value{}, &reference.NotExistError{Name: name}
	}
	return v, nil
}

type fakeDecStore struct {
	format object.Format
	refs   map[string]reference.Value
	v      reference.Validator
	tag    string
}

type fakeTagCap interface{ Tag() string }

func (f *fakeDecStore) Tag() string           { return f.tag }
func (f *fakeDecStore) Format() object.Format { return f.format }
func (f *fakeDecStore) Validator() reference.Validator {
	return f.v
}
func (f *fakeDecStore) Lookup(_ context.Context, n reference.Name) (reference.Value, error) {
	v, ok := f.refs[n.String()]
	if !ok {
		return reference.Value{}, &reference.NotExistError{Name: n}
	}
	return v, nil
}
func (f *fakeDecStore) Each(_ context.Context, prefix string, fn func(reference.Ref) error) error {
	for k, v := range f.refs {
		if strings.HasPrefix(k, prefix) {
			if err := fn(reference.Ref{Name: k, ValidName: reference.RawName(k), Value: v}); err != nil {
				return err
			}
		}
	}
	return nil
}
func (f *fakeDecStore) Update(_ context.Context, _ reference.Batch) (reference.BatchResult, error) {
	return reference.BatchResult{Profile: "fake"}, nil
}

type fakeMultiStore struct {
	children []reference.Store
}

func (m fakeMultiStore) UnwrapStores() []reference.Store { return m.children }

type fakeCoordHold struct {
	active bool
	owner  reference.StoreID
	err    error
}

func (f *fakeCoordHold) Active() bool { return f.active }
func (f *fakeCoordHold) ValidateForStore(owner reference.StoreID) error {
	if f.err != nil {
		return f.err
	}
	if f.owner.IsSet() && f.owner != owner {
		return &object.CapabilityUnavailableError{Capability: "store-match", Subject: "coord"}
	}
	return nil
}

type extraRootsStubStore struct {
	extra []object.ID
}

func (s *extraRootsStubStore) Format() object.Format { return object.SHA1 }
func (s *extraRootsStubStore) Lookup(_ context.Context, n reference.Name) (reference.Value, error) {
	return reference.Value{}, &reference.NotExistError{Name: n}
}
func (s *extraRootsStubStore) Each(_ context.Context, _ string, _ func(reference.Ref) error) error {
	return nil
}
func (s *extraRootsStubStore) Update(_ context.Context, _ reference.Batch) (reference.BatchResult, error) {
	return reference.BatchResult{}, nil
}
func (s *extraRootsStubStore) ExtraRoots(_ context.Context) ([]object.ID, error) {
	return s.extra, nil
}

type multiFullStore struct {
	format   object.Format
	children []reference.Store
	idTok    reference.StoreID
}

func (m *multiFullStore) Format() object.Format            { return m.format }
func (m *multiFullStore) StoreIdentity() reference.StoreID { return m.idTok }
func (m *multiFullStore) StoreRegions() []reference.StoreRegion {
	var out []reference.StoreRegion
	if m.idTok.IsSet() {
		out = append(out, reference.StoreRegion{Store: m.idTok})
	}
	for _, c := range m.children {
		out = append(out, reference.CollectStoreRegions(c)...)
	}
	return out
}
func (m *multiFullStore) Lookup(_ context.Context, n reference.Name) (reference.Value, error) {
	return reference.Value{}, &reference.NotExistError{Name: n}
}
func (m *multiFullStore) Each(_ context.Context, _ string, _ func(reference.Ref) error) error {
	return nil
}
func (m *multiFullStore) Update(_ context.Context, _ reference.Batch) (reference.BatchResult, error) {
	return reference.BatchResult{}, nil
}

type nonComparableValueStore struct {
	format object.Format
	refs   map[string]reference.Value
	notes  []string
	extra  any
	idTok  reference.StoreID
}

func (s nonComparableValueStore) Format() object.Format            { return s.format }
func (s nonComparableValueStore) StoreIdentity() reference.StoreID { return s.idTok }
func (s nonComparableValueStore) Lookup(_ context.Context, n reference.Name) (reference.Value, error) {
	v, ok := s.refs[n.String()]
	if !ok {
		return reference.Value{}, &reference.NotExistError{Name: n}
	}
	return v, nil
}
func (s nonComparableValueStore) Each(_ context.Context, prefix string, fn func(reference.Ref) error) error {
	for k, v := range s.refs {
		if strings.HasPrefix(k, prefix) {
			if err := fn(reference.Ref{Name: k, ValidName: reference.RawName(k), Value: v}); err != nil {
				return err
			}
		}
	}
	return nil
}
func (s nonComparableValueStore) Update(_ context.Context, b reference.Batch) (reference.BatchResult, error) {
	if s.refs != nil {
		for _, u := range b.Updates {
			if u.New.Kind() == reference.UpdateSet {
				s.refs[u.Name.String()] = u.New.Value()
			}
		}
	}
	return reference.BatchResult{}, nil
}

type customInterceptCap interface {
	InterceptLabel() string
}

type customInterceptAdapter struct {
	label string
}

func (a customInterceptAdapter) InterceptLabel() string { return a.label }

type baseWithBothCaps struct {
	fakeDecStore
}

func (b *baseWithBothCaps) InterceptLabel() string { return "unvalidated-base" }

type interceptingDecorator struct {
	reference.StoreDecorator
	caps []any
}

func (d *interceptingDecorator) InterceptedCapabilities() []any { return d.caps }

type countingCoordHold struct {
	active        bool
	validateCalls []reference.StoreID
	activeCalls   int
	err           error
}

func (h *countingCoordHold) Active() bool {
	h.activeCalls++
	return h.active
}

func (h *countingCoordHold) ValidateForStore(owner reference.StoreID) error {
	h.validateCalls = append(h.validateCalls, owner)
	return h.err
}

type profileNoDerefValidator struct {
	fn   func(context.Context, reference.ValidationRequest) error
	scan func(string) bool
	meta func(string) bool
}

func (p profileNoDerefValidator) ProfileName() string            { return "custom-profile" }
func (p profileNoDerefValidator) CompareResolvedOnNoDeref() bool { return true }
func (p profileNoDerefValidator) IncludeInScan(raw string) bool {
	if p.scan != nil {
		return p.scan(raw)
	}
	return true
}
func (p profileNoDerefValidator) IsNonReferenceMetadata(raw string) bool {
	if p.meta != nil {
		return p.meta(raw)
	}
	return false
}
func (p profileNoDerefValidator) Validate(ctx context.Context, req reference.ValidationRequest) error {
	if p.fn != nil {
		return p.fn(ctx, req)
	}
	return nil
}

type staticPropsStore struct {
	props reference.StoreProperties
}

func (s *staticPropsStore) Format() object.Format { return object.SHA1 }
func (s *staticPropsStore) Lookup(context.Context, reference.Name) (reference.Value, error) {
	return reference.Value{}, reference.ErrNotExist
}
func (s *staticPropsStore) Each(context.Context, string, func(reference.Ref) error) error { return nil }
func (s *staticPropsStore) Update(context.Context, reference.Batch) (reference.BatchResult, error) {
	return reference.BatchResult{}, nil
}
func (s *staticPropsStore) Properties() reference.StoreProperties { return s.props }

type sliceRefScanner []reference.Ref

func (s sliceRefScanner) Each(_ context.Context, prefix string, fn func(reference.Ref) error) error {
	for _, r := range s {
		if strings.HasPrefix(r.Name, prefix) {
			if err := fn(r); err != nil {
				return err
			}
		}
	}
	return nil
}

type fakeObjIndexReader struct {
	names []reference.Name
	err   error
}

func (f fakeObjIndexReader) RefsForObject(context.Context, object.ID) ([]reference.Name, error) {
	return f.names, f.err
}
