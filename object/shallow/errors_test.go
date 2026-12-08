package shallow_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/shallow"
)

func TestPromisedAndShallowErrorTypesAndAdmission(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c1 := mustCommit(t, ctx, object.SHA1, "c1")
	c2 := mustCommit(t, ctx, object.SHA1, "c2", c1)
	c256 := mustCommit(t, ctx, object.SHA256, "c256")

	confErr := &shallow.ConflictError{Expected: []object.ID{c1.ID()}, Actual: []object.ID{c2.ID()}}
	if !errors.Is(confErr, shallow.ErrConflict) || !strings.Contains(confErr.Error(), "expected 1") {
		t.Fatalf("unexpected ShallowConflictError: %v", confErr)
	}
	confReason := &shallow.ConflictError{Reason: "concurrent update"}
	if !errors.Is(confReason, shallow.ErrConflict) || !strings.Contains(confReason.Error(), "concurrent update") {
		t.Fatalf("unexpected ShallowConflictError(Reason): %v", confReason)
	}

	invErr := &shallow.InvalidChangeError{ID: c1.ID(), CommitID: c2.ID(), Reason: "missing parent"}
	if !errors.Is(invErr, shallow.ErrInvalidChange) || !strings.Contains(invErr.Error(), c2.ID().String()) {
		t.Fatalf("unexpected InvalidShallowChangeError: %v", invErr)
	}

	lockErr := &shallow.LockedError{Lock: "shallow.lock"}
	if !errors.Is(lockErr, shallow.ErrLocked) || !strings.Contains(lockErr.Error(), "shallow.lock") {
		t.Fatalf("unexpected ShallowLockedError: %v", lockErr)
	}

	var nilConf *shallow.ConflictError
	var nilInv *shallow.InvalidChangeError
	var nilLock *shallow.LockedError
	if nilConf.Error() == "" || nilConf.Is(shallow.ErrConflict) {
		t.Fatalf("typed-nil ShallowConflictError misbehaved")
	}
	if nilInv.Error() == "" || nilInv.Is(shallow.ErrInvalidChange) {
		t.Fatalf("typed-nil InvalidShallowChangeError misbehaved")
	}
	if nilLock.Error() == "" || nilLock.Is(shallow.ErrLocked) {
		t.Fatalf("typed-nil ShallowLockedError misbehaved")
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := shallow.AdmitBoundaryInputs(canceledCtx, object.SHA1, []object.ID{c256.ID()}, []object.ID{{}}); !errors.Is(err, object.ErrFormatMismatch) {
		t.Fatalf("AdmitShallowBoundaryInputs format mismatch = %v, want ErrFormatMismatch", err)
	}
	if err := shallow.AdmitBoundaryInputs(canceledCtx, object.SHA1, []object.ID{{}}, nil); !errors.Is(err, shallow.ErrInvalidChange) {
		t.Fatalf("AdmitShallowBoundaryInputs absent ID = %v, want ErrInvalidShallowChange", err)
	}
	if err := shallow.AdmitBoundaryInputs(canceledCtx, object.SHA1, []object.ID{c1.ID()}, []object.ID{c2.ID()}); !errors.Is(err, context.Canceled) {
		t.Fatalf("AdmitShallowBoundaryInputs cancel = %v, want context.Canceled", err)
	}
}
