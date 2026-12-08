package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode"

	"github.com/greatliontech/git-go/lib/lockfile"
)

func TestPIDLockIdentityAndOptions(t *testing.T) {
	t.Parallel()

	pid, host := PIDLockIdentity()
	if pid <= 0 || pid != os.Getpid() {
		t.Fatalf("PIDLockIdentity pid = %d, want %d", pid, os.Getpid())
	}
	if host == "" || strings.IndexFunc(host, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		t.Fatalf("PIDLockIdentity host = %q, want non-empty single token", host)
	}
	if got := normalizeHostnameToken(func() (string, error) { return "", errors.New("lookup failed") }); got != "localhost" {
		t.Fatalf("normalizeHostnameToken(err) = %q, want localhost", got)
	}
	if got := normalizeHostnameToken(func() (string, error) { return "   \t\n ", nil }); got != "localhost" {
		t.Fatalf("normalizeHostnameToken(blank) = %q, want localhost", got)
	}
	if got := normalizeHostnameToken(func() (string, error) { return " node-01.local ignored ", nil }); got != "node-01.local" {
		t.Fatalf("normalizeHostnameToken(multi-token) = %q, want node-01.local", got)
	}

	opts := PIDLockOptions()
	if opts.PID != pid || opts.Hostname != host || !opts.BreakStaleLocalPID || opts.IsProcessAlive == nil || opts.Now == nil {
		t.Fatalf("PIDLockOptions() = %+v", opts)
	}
	pidPath := filepath.Join(t.TempDir(), "gc.pid")
	pl, err := lockfile.AcquirePIDLock(context.Background(), pidPath, opts)
	if err != nil {
		t.Fatalf("AcquirePIDLock(PIDLockOptions()): %v", err)
	}
	if err := pl.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
}
