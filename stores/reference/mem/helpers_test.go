package refmem_test

import (
	"context"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

func oid(t *testing.T, format object.Format, hexChar byte) object.ID {
	t.Helper()
	id, err := object.ParseID(format, strings.Repeat(string(hexChar), format.HexSize()))
	if err != nil {
		t.Fatalf("ParseID: %v", err)
	}
	return id
}

func testIdent(sec int64) object.Identity {
	return object.Identity{
		Name:  "Ref Tester",
		Email: "tester@example.com",
		When:  object.RecordedTime{Seconds: sec, OffsetMinutes: 120},
	}
}

type mockPolicyValidator struct {
	allowOneLevel bool
}

func (m mockPolicyValidator) IncludeInScan(raw string) bool {
	return raw == "HEAD" || strings.HasPrefix(raw, "refs/")
}

func (m mockPolicyValidator) check(raw string) error {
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

func (m mockPolicyValidator) Validate(_ context.Context, req reference.ValidationRequest) error {
	switch req.Op {
	case reference.ValidateOpStoredTarget:
		return m.check(req.StoredTarget)
	case reference.ValidateOpUpdateOperand:
		if err := m.check(req.OriginalName.String()); err != nil {
			return err
		}
		if req.New.Kind() == reference.UpdateSet && req.New.Value().IsSymbolic() {
			if err := m.check(req.New.Value().Target().String()); err != nil {
				return &reference.InvalidNewValueError{
					Name:   req.OriginalName,
					Value:  req.New.Value(),
					Reason: err.Error(),
				}
			}
		}
		return nil
	default:
		return m.check(req.OriginalName.String())
	}
}

type noHistoryStore struct {
	reference.Store
}

func mapsEqual(a, b map[string]reference.Value) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		if vb, ok := b[k]; !ok || va != vb {
			return false
		}
	}
	return true
}

type customValidatorFunc func(context.Context, reference.ValidationRequest) error

func (f customValidatorFunc) Validate(ctx context.Context, req reference.ValidationRequest) error {
	return f(ctx, req)
}
