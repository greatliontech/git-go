package multi_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/git-go/object/gc"
	"github.com/greatliontech/git-go/object/multi"
	"pgregory.net/rapid"
)

type memAlternatesBackend struct {
	mu       sync.Mutex
	location string
	data     []byte
}

type memAlternatesLock struct {
	b      *memAlternatesBackend
	closed bool
}

func (b *memAlternatesBackend) ReadAlternates(ctx context.Context) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return bytes.Clone(b.data), nil
}

func (b *memAlternatesBackend) LockAlternates(ctx context.Context, _ time.Duration) (multi.LockedAlternates, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.mu.Lock()
	return &memAlternatesLock{b: b}, nil
}

func (l *memAlternatesLock) Location() string { return l.b.location }
func (l *memAlternatesLock) Read() ([]byte, error) {
	return bytes.Clone(l.b.data), nil
}
func (l *memAlternatesLock) Commit(ctx context.Context, encoded []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	l.b.data = bytes.Clone(encoded)
	return nil
}
func (l *memAlternatesLock) Close() error {
	if !l.closed {
		l.closed = true
		l.b.mu.Unlock()
	}
	return nil
}

func TestApplyEditsCASDedupeAndCanonicalize(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	canon := func(s string) string { return strings.TrimRight(strings.ToLower(s), "/") }
	backend := &memAlternatesBackend{location: "mem://info/alternates"}

	// Initial add deduplicates canonical equivalents while preserving first raw spelling.
	res1, err := multi.ApplyAlternateEdits(ctx, backend, nil, []multi.AlternateEdit{
		{Op: multi.AlternateEditAdd, Entry: "/Repo/AltA/"},
		{Op: multi.AlternateEditAdd, Entry: "/repo/alta"},
		{Op: multi.AlternateEditAdd, Entry: "/Repo/AltB"},
	}, multi.AlternateEditOptions{Canonicalize: canon, LockWaitBound: time.Second})
	if err != nil {
		t.Fatalf("ApplyEdits(1): %v", err)
	}
	if !slices.Equal(res1.NewEntries, []string{"/Repo/AltA/", "/Repo/AltB"}) {
		t.Fatalf("res1.NewEntries = %v", res1.NewEntries)
	}

	// Stale expected list fails with ErrAlternateConflict without mutating backend.
	_, conflictErr := multi.ApplyAlternateEdits(ctx, backend, []string{"/wrong"}, []multi.AlternateEdit{
		{Op: multi.AlternateEditAdd, Entry: "/Repo/AltC"},
	}, multi.AlternateEditOptions{Canonicalize: canon})
	var acErr *multi.AlternateConflictError
	if !errors.Is(conflictErr, multi.ErrAlternateConflict) || !errors.As(conflictErr, &acErr) || acErr.Offending != "/Repo/AltA/" {
		t.Fatalf("conflict error = %+v", conflictErr)
	}

	// Negative wait bound fails with gc.ErrInvalidOptions.
	if _, err := multi.ApplyAlternateEdits(ctx, backend, res1.NewEntries, nil, multi.AlternateEditOptions{LockWaitBound: -1}); !errors.Is(err, gc.ErrInvalidOptions) {
		t.Fatalf("negative LockWaitBound = %v, want gc.ErrInvalidOptions", err)
	}

	// Remove by canonical equivalent removes "/Repo/AltA/".
	res2, err := multi.ApplyAlternateEdits(ctx, backend, res1.NewEntries, []multi.AlternateEdit{
		{Op: multi.AlternateEditRemove, Entry: "/repo/alta"},
	}, multi.AlternateEditOptions{Canonicalize: canon})
	if err != nil || !slices.Equal(res2.NewEntries, []string{"/Repo/AltB"}) {
		t.Fatalf("ApplyEdits(remove) = (%+v, %v)", res2, err)
	}

	rapid.Check(t, func(rt *rapid.T) {
		raw := rapid.SliceOfN(rapid.SampledFrom([]string{"", "a", "A", "b", "c/", "C"}), 0, 10).Draw(rt, "raw")
		deduped := multi.DedupeAlternates(raw, canon)
		seen := make(map[string]bool)
		for _, d := range deduped {
			if d == "" || seen[canon(d)] {
				rt.Fatalf("DedupeEntries(%v) left empty or duplicate canonical entry: %v", raw, deduped)
			}
			seen[canon(d)] = true
		}
	})
}
