package iobound_test

import (
	"errors"
	"os"
	"testing"
	"time"

	"github.com/greatliontech/git-go/lib/iobound"
)

func TestIdleTimeoutError(t *testing.T) {
	t.Parallel()

	var nilErr *iobound.IdleTimeoutError
	if nilErr.Error() != "<nil>" || nilErr.Kind() != "" || nilErr.Is(iobound.ErrIdleTimeout) || nilErr.Timeout() || nilErr.Temporary() {
		t.Fatalf("typed-nil IdleTimeoutError misbehaved: msg=%q kind=%q", nilErr.Error(), nilErr.Kind())
	}

	e1 := &iobound.IdleTimeoutError{Op: "read", Idle: 25 * time.Millisecond}
	if !errors.Is(e1, iobound.ErrIdleTimeout) || e1.Kind() != iobound.ErrIdleTimeout || !os.IsTimeout(e1) || !e1.Temporary() {
		t.Fatalf("IdleTimeoutError predicates failed: %v", e1)
	}
	if e1.Error() != "iobound: read exceeded idle timeout (25ms)" {
		t.Fatalf("e1.Error() = %q", e1.Error())
	}

	e2 := &iobound.IdleTimeoutError{Op: "write"}
	if e2.Error() != "iobound: write exceeded idle deadline" {
		t.Fatalf("e2.Error() = %q", e2.Error())
	}

	e3 := &iobound.IdleTimeoutError{}
	if e3.Error() != iobound.ErrIdleTimeout.Error() {
		t.Fatalf("e3.Error() = %q", e3.Error())
	}
}
