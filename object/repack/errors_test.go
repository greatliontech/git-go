package repack_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object/repack"
)

func TestRepackErrors(t *testing.T) {
	t.Parallel()

	abandoned := &repack.RoundAbandonedError{Reason: "concurrent switch"}
	if !errors.Is(abandoned, repack.ErrRoundAbandoned) || !strings.Contains(abandoned.Error(), "concurrent switch") {
		t.Fatalf("RoundAbandonedError = %q", abandoned.Error())
	}
	cause := errors.New("timeout")
	abandonedWithCause := &repack.RoundAbandonedError{Reason: "wait bound", Cause: cause}
	if !errors.Is(abandonedWithCause, repack.ErrRoundAbandoned) || !errors.Is(abandonedWithCause, cause) {
		t.Fatalf("RoundAbandonedError(with cause) = %q", abandonedWithCause.Error())
	}

	invRewrite := &repack.InvalidRewriteSelectionError{Choice: "geometric", Factor: 1, Reason: "factor <= 1"}
	if !errors.Is(invRewrite, repack.ErrInvalidRewriteSelection) || !strings.Contains(invRewrite.Error(), "geometric") {
		t.Fatalf("InvalidRewriteSelectionError = %q", invRewrite.Error())
	}

	invEvict := &repack.InvalidEvictPromisorOptionsError{Field: "Filter", Reason: "missing filter"}
	if !errors.Is(invEvict, repack.ErrInvalidEvictPromisorOptions) || !errors.Is(invEvict, repack.ErrInvalidRewriteSelection) {
		t.Fatalf("InvalidEvictPromisorOptionsError Is mismatch: %q", invEvict.Error())
	}

	pinned := &repack.PackPinnedError{Pack: "pack-abc"}
	if !errors.Is(pinned, repack.ErrPackPinned) || !strings.Contains(pinned.Error(), "pack-abc") {
		t.Fatalf("PackPinnedError = %q", pinned.Error())
	}
	pinnedEmpty := &repack.PackPinnedError{}
	if !errors.Is(pinnedEmpty, repack.ErrPackPinned) || pinnedEmpty.Error() != repack.ErrPackPinned.Error() {
		t.Fatalf("PackPinnedError(empty) = %q", pinnedEmpty.Error())
	}

	var nilAbandoned *repack.RoundAbandonedError
	if nilAbandoned.Error() != "<nil>" || nilAbandoned.Unwrap() != nil || nilAbandoned.Is(repack.ErrRoundAbandoned) {
		t.Fatalf("nil RoundAbandonedError methods violated nil-receiver guard")
	}
	var nilRewrite *repack.InvalidRewriteSelectionError
	if nilRewrite.Error() != "<nil>" || nilRewrite.Is(repack.ErrInvalidRewriteSelection) {
		t.Fatalf("nil InvalidRewriteSelectionError methods violated nil-receiver guard")
	}
	var nilEvict *repack.InvalidEvictPromisorOptionsError
	if nilEvict.Error() != "<nil>" || nilEvict.Is(repack.ErrInvalidEvictPromisorOptions) {
		t.Fatalf("nil InvalidEvictPromisorOptionsError methods violated nil-receiver guard")
	}
	var nilPinned *repack.PackPinnedError
	if nilPinned.Error() != "<nil>" || nilPinned.Is(repack.ErrPackPinned) {
		t.Fatalf("nil PackPinnedError methods violated nil-receiver guard")
	}

	sentinels := []error{
		repack.ErrNotPromisorStore,
		repack.ErrInvalidRewriteSelection,
		repack.ErrInvalidEvictPromisorOptions,
		repack.ErrRoundAbandoned,
		repack.ErrPackPinned,
	}
	for i, a := range sentinels {
		for j, b := range sentinels {
			if i != j && errors.Is(a, b) {
				t.Fatalf("sentinel %v falsely matched %v", a, b)
			}
		}
	}
}
