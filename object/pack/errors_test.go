package pack_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/pack"
)

func TestPackErrorsSentinelsAndIDAttachment(t *testing.T) {
	t.Parallel()

	id1, _ := object.IDFromRawBytes(object.SHA1, bytes.Repeat([]byte{0x11}, 20))
	id2, _ := object.IDFromRawBytes(object.SHA1, bytes.Repeat([]byte{0x22}, 20))

	inv := &pack.InvalidError{Location: "p.pack", Offset: 16, Reason: "bad header"}
	if !errors.Is(inv, pack.ErrInvalid) || !errors.Is(inv, object.ErrCorrupt) || !strings.Contains(inv.Error(), "16") {
		t.Fatalf("InvalidError mismatch: %v", inv)
	}
	if att, ok := inv.WithSourceID(id1); !ok || att.(*pack.InvalidError).ID != id1 {
		t.Fatalf("InvalidError.WithSourceID failed: %+v, %v", att, ok)
	} else if _, ok2 := att.(*pack.InvalidError).WithSourceID(id2); ok2 {
		t.Fatal("InvalidError.WithSourceID overwrote existing ID")
	}

	lim := &pack.LimitExceededError{Kind: pack.LimitInputBytes, Limit: 10, Observed: 11}
	if !errors.Is(lim, pack.ErrLimitExceeded) || !strings.Contains(lim.Error(), "11") {
		t.Fatalf("LimitExceededError mismatch: %v", lim)
	}
	if att, ok := lim.WithSourceID(id1); !ok || att.(*pack.LimitExceededError).ID != id1 {
		t.Fatalf("LimitExceededError.WithSourceID failed: %+v, %v", att, ok)
	}

	unres := &pack.UnresolvedBaseError{BaseID: id1, Offset: 32, Reason: "missing"}
	if !errors.Is(unres, pack.ErrUnresolvedBase) || !errors.Is(unres, object.ErrNotFound) || !strings.Contains(unres.Error(), "32") {
		t.Fatalf("UnresolvedBaseError mismatch: %v", unres)
	}

	refused := &pack.BaseRefusedError{BaseID: id1, Offset: 48, Reason: "denied"}
	if !errors.Is(refused, pack.ErrBaseRefused) || !strings.Contains(refused.Error(), "denied") {
		t.Fatalf("BaseRefusedError mismatch: %v", refused)
	}

	cause := errors.New("inner")
	optErr := &pack.InvalidOptionsError{Field: "Window", Value: "-1", Reason: "negative", Cause: cause}
	if !errors.Is(optErr, pack.ErrInvalidOptions) || !errors.Is(optErr, cause) || !strings.Contains(optErr.Error(), "Window=-1") {
		t.Fatalf("InvalidOptionsError mismatch: %v", optErr)
	}
	emptyValOpt := &pack.InvalidOptionsError{Field: "DestPrefix", Reason: "empty"}
	if !strings.Contains(emptyValOpt.Error(), "DestPrefix: empty") {
		t.Fatalf("empty-Value InvalidOptionsError mismatch: %v", emptyValOpt)
	}
	for _, tc := range []struct {
		err  *pack.InvalidOptionsError
		want string
	}{
		{&pack.InvalidOptionsError{Field: "Window", Cause: cause}, "pack: invalid option Window: inner"},
		{&pack.InvalidOptionsError{Field: "Window", Value: "-1"}, "pack: invalid option Window=-1"},
		{&pack.InvalidOptionsError{Field: "Window"}, "pack: invalid option Window"},
		{&pack.InvalidOptionsError{Reason: "bad combination"}, "pack: invalid options: bad combination"},
		{&pack.InvalidOptionsError{Cause: cause}, "pack: invalid options: inner"},
		{&pack.InvalidOptionsError{}, pack.ErrInvalidOptions.Error()},
	} {
		if got := tc.err.Error(); got != tc.want {
			t.Fatalf("InvalidOptionsError(%+v).Error() = %q, want %q", tc.err, got, tc.want)
		}
	}

	ovf := &pack.WritingOverflowError{Count: 5, Limit: 4, Reason: "overflow"}
	if !errors.Is(ovf, pack.ErrWritingOverflow) || !strings.Contains(ovf.Error(), "overflow") {
		t.Fatalf("WritingOverflowError mismatch: %v", ovf)
	}
	if att, ok := ovf.WithBaseID(id1, id2); !ok || att.(*pack.WritingOverflowError).ID != id1 || att.(*pack.WritingOverflowError).BaseID != id2 {
		t.Fatalf("WritingOverflowError.WithBaseID failed: %+v, %v", att, ok)
	}

	stale := &pack.StalePinError{Reason: "retired"}
	if !errors.Is(stale, pack.ErrStalePin) || !strings.Contains(stale.Error(), "retired") {
		t.Fatalf("StalePinError mismatch: %v", stale)
	}
	if att, ok := stale.WithSourceID(id1); !ok || att.(*pack.StalePinError).ID != id1 {
		t.Fatalf("StalePinError.WithSourceID failed: %+v, %v", att, ok)
	}
	if att, ok := stale.WithBaseID(id1, id2); !ok || att.(*pack.StalePinError).BaseID != id2 {
		t.Fatalf("StalePinError.WithBaseID failed: %+v, %v", att, ok)
	}

	var (
		nilInv     *pack.InvalidError
		nilLim     *pack.LimitExceededError
		nilUnres   *pack.UnresolvedBaseError
		nilRefused *pack.BaseRefusedError
		nilOpt     *pack.InvalidOptionsError
		nilOvf     *pack.WritingOverflowError
		nilStale   *pack.StalePinError
	)
	if nilInv.Error() != "<nil>" || nilInv.Is(pack.ErrInvalid) {
		t.Fatalf("typed-nil InvalidError misbehaved")
	}
	if _, ok := nilInv.WithSourceID(id1); ok {
		t.Fatalf("typed-nil InvalidError.WithSourceID reported changed")
	}
	if nilLim.Error() != "<nil>" || nilLim.Is(pack.ErrLimitExceeded) {
		t.Fatalf("typed-nil LimitExceededError misbehaved")
	}
	if _, ok := nilLim.WithSourceID(id1); ok {
		t.Fatalf("typed-nil LimitExceededError.WithSourceID reported changed")
	}
	if nilUnres.Error() != "<nil>" || nilUnres.Is(pack.ErrUnresolvedBase) {
		t.Fatalf("typed-nil UnresolvedBaseError misbehaved")
	}
	if nilRefused.Error() != "<nil>" || nilRefused.Is(pack.ErrBaseRefused) {
		t.Fatalf("typed-nil BaseRefusedError misbehaved")
	}
	if nilOpt.Error() != "<nil>" || nilOpt.Is(pack.ErrInvalidOptions) || nilOpt.Unwrap() != nil {
		t.Fatalf("typed-nil InvalidOptionsError misbehaved")
	}
	if nilOvf.Error() != "<nil>" || nilOvf.Is(pack.ErrWritingOverflow) {
		t.Fatalf("typed-nil WritingOverflowError misbehaved")
	}
	if _, ok := nilOvf.WithSourceID(id1); ok {
		t.Fatalf("typed-nil PackWritingOverflowError.WithSourceID reported changed")
	}
	if _, ok := nilOvf.WithBaseID(id1, id2); ok {
		t.Fatalf("typed-nil PackWritingOverflowError.WithBaseID reported changed")
	}
	if nilStale.Error() != "<nil>" || nilStale.Is(pack.ErrStalePin) {
		t.Fatalf("typed-nil StalePinError misbehaved")
	}
	if _, ok := nilStale.WithSourceID(id1); ok {
		t.Fatalf("typed-nil StalePinError.WithSourceID reported changed")
	}
	if _, ok := nilStale.WithBaseID(id1, id2); ok {
		t.Fatalf("typed-nil StalePinError.WithBaseID reported changed")
	}
}
