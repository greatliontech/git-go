package reflog_test

import (
	"context"
	"errors"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/reference/reflog"
	"strings"
	"testing"
)

func TestReflogErrorsNormalizationAndIncludeInHistoryNames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	main := reference.MustNewName("refs/heads/main")
	id1 := mustID(t, object.SHA1, '1')

	logKinds := []error{
		reflog.ErrInvalidHistoryEntry,
		reflog.ErrHistorySelectionChanged,
		reflog.ErrInvalidHistoryOp,
	}
	for i, a := range logKinds {
		for j, b := range logKinds {
			if i != j && errors.Is(a, b) {
				t.Fatalf("reflog kind %v unexpectedly matches %v", a, b)
			}
		}
	}

	origUp := reference.Update{Name: reference.MustNewName("refs/heads/sub"), New: reference.SetDirect(id1)}
	wantUp := reference.Update{Name: reference.MustNewName("refs/heads/mapped"), New: reference.SetDirect(id1)}
	inErr := &reflog.InvalidHistoryEntryError{Name: main, Reason: "newline", Update: &origUp, Index: 2}
	if !errors.Is(inErr, reflog.ErrInvalidHistoryEntry) || inErr.Error() == "" {
		t.Fatalf("InvalidHistoryEntryError = %v", inErr)
	}
	remapped := reference.RemapBatchError(inErr, func(i int) int { return i + 10 }, func(mapped int, cur *reference.Update) *reference.Update {
		if mapped == 12 {
			return reference.CloneUpdatePtr(wantUp)
		}
		return cur
	})
	gotHE := remapped.(*reflog.InvalidHistoryEntryError)
	if inErr.Index != 2 || gotHE.Index != 12 || gotHE.Update.Name != wantUp.Name {
		t.Fatalf("RemapBatchError(InvalidHistoryEntryError) = %+v", gotHE)
	}

	selErr := &reflog.HistorySelectionChangedError{Name: main}
	if !errors.Is(selErr, reflog.ErrHistorySelectionChanged) || selErr.Error() == "" {
		t.Fatalf("HistorySelectionChangedError = %v", selErr)
	}
	opErr := &reflog.InvalidHistoryOpError{Name: main, Reason: "bad op"}
	if !errors.Is(opErr, reflog.ErrInvalidHistoryOp) || opErr.Error() == "" {
		t.Fatalf("InvalidHistoryOpError = %v", opErr)
	}

	msg, err := reflog.NormalizeAppendMessage(reference.MustNewName("HEAD"), "  line one\n\tline   two \r\n ")
	if err != nil || msg != "line one line two" {
		t.Fatalf("NormalizeAppendMessage = (%q, %v), want \"line one line two\"", msg, err)
	}

	smv := scanMetaValidator{
		scan:      func(raw string) bool { return strings.HasPrefix(raw, "channels/") },
		meta:      func(raw string) bool { return raw == "config" },
		nonMember: true,
		fn: func(_ context.Context, req reference.ValidationRequest) error {
			if req.Op == reference.ValidateOpHistory && req.OriginalName.String() == "channels/denied" {
				return &reference.InvalidNameError{Name: req.OriginalName.String(), Reason: "denied"}
			}
			if req.Op == reference.ValidateOpHistory && req.OriginalName.String() == "channels/boom" {
				return context.Canceled
			}
			return nil
		},
	}
	evWrapped := reference.NewExcludeValidator(smv, func(n reference.Name) bool { return n.String() == "channels/excluded" })
	if ok, err := reflog.IncludeInHistoryNames(ctx, reference.MustNewName("channels/stable"), evWrapped); err != nil || !ok {
		t.Fatalf("IncludeInHistoryNames(channels/stable) = (%v, %v), want (true, nil)", ok, err)
	}
	for _, omitted := range []reference.Name{
		reference.RawName(""),
		reference.MustNewName("FOO"),
		reference.MustNewName("channels/denied"),
		reference.MustNewName("channels/excluded"),
	} {
		if ok, err := reflog.IncludeInHistoryNames(ctx, omitted, evWrapped); err != nil || ok {
			t.Fatalf("IncludeInHistoryNames(%q) = (%v, %v), want (false, nil)", omitted, ok, err)
		}
	}
	if _, err := reflog.IncludeInHistoryNames(ctx, reference.MustNewName("channels/boom"), evWrapped); !errors.Is(err, context.Canceled) {
		t.Fatalf("IncludeInHistoryNames(channels/boom) = %v, want context.Canceled", err)
	}

	baseFn := func() (*reflog.Result, error) {
		return &reflog.Result{Source: main}, nil
	}
	for _, bad := range []reflog.DeleteRequest{
		{Name: main, RemoveAll: true, Rewrite: true},
		{Name: main, DeleteRef: true},
		{Name: main, Predicate: func(int, reflog.Entry) bool { return true }, Ordinals: []int{0}},
		{Name: main, Ordinals: []int{0}},
		{Name: main, Ordinals: []int{1}, ExpectedHistory: reflog.ExpectEntries(make([]reflog.Entry, 1))},
	} {
		if err := reflog.ValidateDeleteRequest(bad, baseFn); !errors.Is(err, reflog.ErrInvalidHistoryOp) {
			t.Fatalf("ValidateDeleteRequest(%+v) = %v, want ErrInvalidHistoryOp", bad, err)
		}
	}
	opBoom := errors.New("history checker failed")
	if err := reflog.ValidateDeleteRequest(
		reflog.DeleteRequest{Name: main, DeleteRef: true},
		func() (*reflog.Result, error) { return nil, opBoom },
	); !errors.Is(err, opBoom) {
		t.Fatalf("ValidateDeleteRequest operational error = %v, want %v", err, opBoom)
	}
	if err := reflog.ValidateDeleteRequest(reflog.DeleteRequest{Name: main, RemoveAll: true}, nil); err != nil {
		t.Fatalf("valid RemoveAll rejected: %v", err)
	}
}
