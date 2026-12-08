package refreftable_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/partition"
	"github.com/greatliontech/git-go/reference/reflog"
)

func mustLogStore(t testing.TB, s reference.Store) reflog.Store {
	t.Helper()
	ls, ok := reference.UnwrapAs[reflog.Store](s)
	if !ok {
		t.Fatalf("expected reflog.Store capability on %T", s)
	}
	return ls
}

func mustLogProps(t testing.TB, s reference.Store) reflog.PropertyReporter {
	t.Helper()
	pr, ok := reference.UnwrapAs[reflog.PropertyReporter](s)
	if !ok {
		t.Fatalf("expected reflog.PropertyReporter capability on %T", s)
	}
	return pr
}

func mustObjectIndex(t testing.TB, s reference.Store) reference.ObjectIndexReader {
	t.Helper()
	oi, ok := reference.UnwrapAs[reference.ObjectIndexReader](s)
	if !ok {
		t.Fatalf("expected reference.ObjectIndexReader capability on %T", s)
	}
	return oi
}

func mustPhysicalViewProvider(t testing.TB, s reference.Store) partition.PhysicalViewProvider {
	t.Helper()
	pvp, ok := reference.UnwrapAs[partition.PhysicalViewProvider](s)
	if !ok {
		t.Fatalf("expected partition.PhysicalViewProvider capability on %T", s)
	}
	return pvp
}

func testID(f object.Format, seed byte) object.ID {
	raw := make([]byte, f.RawSize())
	for i := range raw {
		raw[i] = seed + byte(i*7+1)
	}
	id, err := object.IDFromRawBytes(f, raw)
	if err != nil {
		panic(err)
	}
	return id
}

func testIdent(sec int64) object.Identity {
	return object.Identity{
		Name:  "Ada Lovelace",
		Email: "ada@example.com",
		When:  object.RecordedTime{Seconds: sec, OffsetMinutes: 120},
	}
}

func mustDirectPeeled(id, peeled object.ID) reference.Value {
	v, err := reference.NewDirectPeeled(id, peeled)
	if err != nil {
		panic(err)
	}
	return v
}

type fakeCoordHold struct {
	active atomic.Bool
	owner  reference.StoreID
}

func (h *fakeCoordHold) Active() bool { return h.active.Load() }

func (h *fakeCoordHold) ValidateForStore(owner reference.StoreID) error {
	if h.owner != owner {
		return &reference.LockHeldError{Resource: "wrong-owner"}
	}
	if !h.active.Load() {
		return &reference.LockHeldError{Resource: "expired-hold"}
	}
	return nil
}

type countdownCoordHold struct {
	owner     reference.StoreID
	allowLeft atomic.Int32
	calls     atomic.Int32
}

func (h *countdownCoordHold) Active() bool {
	h.calls.Add(1)
	return h.allowLeft.Add(-1) >= 0
}

func (h *countdownCoordHold) ValidateForStore(owner reference.StoreID) error {
	if h.owner != owner {
		return &reference.LockHeldError{Resource: "wrong-owner"}
	}
	return nil
}

func isTestPrivateName(n reference.Name) bool {
	raw := n.String()
	return raw == "HEAD" || strings.HasPrefix(raw, "refs/worktree/")
}

func isWorktreePrivateName(n reference.Name) bool {
	raw := n.String()
	switch raw {
	case "HEAD", "AUTO_MERGE", "ORIG_HEAD", "BISECT_EXPECTED_REV", "NOTES_MERGE_PARTIAL", "NOTES_MERGE_REF", "MERGE_AUTOSTASH":
		return true
	}
	return strings.HasSuffix(raw, "_HEAD") && !strings.Contains(raw, "/") && raw != "FETCH_HEAD" && raw != "MERGE_HEAD" ||
		strings.HasPrefix(raw, "refs/worktree/") ||
		strings.HasPrefix(raw, "refs/bisect/") ||
		strings.HasPrefix(raw, "refs/rewritten/")
}

func isTestRefNameValid(raw string, allowOneLevel bool) bool {
	if raw == "" || strings.HasPrefix(raw, "/") || strings.HasSuffix(raw, "/") || strings.Contains(raw, "..") || strings.Contains(raw, "//") || strings.Contains(raw, "@{") || strings.HasSuffix(raw, ".lock") {
		return false
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c <= 0x20 || c == 0x7f || c == '~' || c == '^' || c == ':' || c == '?' || c == '*' || c == '[' || c == '\\' {
			return false
		}
	}
	if !allowOneLevel && raw != "HEAD" && !strings.Contains(raw, "/") {
		return false
	}
	return true
}

type testPolicyValidator struct {
	allowOneLevel          bool
	allowMetadata          bool
	compareResolvedNoDeref bool
}

func (v testPolicyValidator) IncludeInScan(raw string) bool {
	return raw == "HEAD" || strings.HasPrefix(raw, "refs/")
}

func (v testPolicyValidator) CompareResolvedOnNoDeref() bool {
	return v.compareResolvedNoDeref
}

func (v testPolicyValidator) AdmitsNonMemberOperands() bool {
	return v.allowOneLevel
}

func (v testPolicyValidator) Validate(_ context.Context, req reference.ValidationRequest) error {
	switch req.Op {
	case reference.ValidateOpStoredTarget:
		if !v.IncludeInScan(req.StoredTarget) || !isTestRefNameValid(req.StoredTarget, false) {
			return &reference.InvalidNameError{Name: req.StoredTarget, Reason: "invalid stored symbolic target"}
		}
		return nil
	default:
		raw := req.OriginalName.String()
		if req.Op == reference.ValidateOpUpdateTarget && !req.TargetName.IsZero() {
			raw = req.TargetName.String()
		}
		if raw == "config" && !v.allowMetadata {
			return &reference.InvalidNameError{Name: raw, Reason: "metadata path denied"}
		}
		if !v.IncludeInScan(raw) && !v.allowOneLevel {
			return &reference.InvalidNameError{Name: raw, Reason: "outside reference domain"}
		}
		if !isTestRefNameValid(raw, v.allowOneLevel) {
			return &reference.InvalidNameError{Name: raw, Reason: "invalid ref name"}
		}
		if req.Op == reference.ValidateOpUpdateTarget && req.New.Kind() == reference.UpdateSet && req.New.Value().IsSymbolic() {
			sym := req.New.Value().Target().String()
			if !v.IncludeInScan(sym) || !isTestRefNameValid(sym, false) {
				return &reference.InvalidNameError{Name: sym, Reason: "invalid symbolic target"}
			}
		}
		return nil
	}
}
