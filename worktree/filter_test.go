package worktree_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/worktree"
)

func TestFilterDirectionAndFuncAdapter(t *testing.T) {
	t.Parallel()

	if got := worktree.FilterDirection(0).String(); got != "unknown" {
		t.Fatalf("FilterDirection(0) = %q, want unknown", got)
	}
	if got := worktree.FilterClean.String(); got != "clean" {
		t.Fatalf("FilterClean = %q, want clean", got)
	}
	if got := worktree.FilterSmudge.String(); got != "smudge" {
		t.Fatalf("FilterSmudge = %q, want smudge", got)
	}

	ctx := context.Background()
	var nilFilter worktree.FilterFunc
	req := worktree.FilterRequest{
		Path:       "readme.txt",
		Direction:  worktree.FilterClean,
		TreeBlobID: makeTestID(object.SHA1, 0x11),
	}
	rc, err := nilFilter.Convert(ctx, req, strings.NewReader("hello\r\n"))
	if err != nil {
		t.Fatalf("nil FilterFunc.Convert: %v", err)
	}
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if err := rc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if string(got) != "hello\r\n" {
		t.Fatalf("passthrough got %q, want %q", got, "hello\r\n")
	}

	if _, err := nilFilter.Convert(ctx, req, nil); !errors.Is(err, worktree.ErrStorageFailure) {
		t.Fatalf("nil src error = %v, want ErrStorageFailure", err)
	}

	upperFilter := worktree.FilterFunc(func(_ context.Context, r worktree.FilterRequest, src io.Reader) (io.ReadCloser, error) {
		raw, rErr := io.ReadAll(src)
		if rErr != nil {
			return nil, rErr
		}
		if r.Direction == worktree.FilterClean {
			raw = bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
		}
		return io.NopCloser(bytes.NewReader(raw)), nil
	})
	rc, err = upperFilter.Convert(ctx, req, strings.NewReader("a\r\nb\r\n"))
	if err != nil {
		t.Fatalf("upperFilter.Convert: %v", err)
	}
	cleaned, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(cleaned) != "a\nb\n" {
		t.Fatalf("cleaned = %q, want %q", cleaned, "a\nb\n")
	}

	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := upperFilter.Convert(cancelledCtx, req, strings.NewReader("x")); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled FilterFunc = %v, want context.Canceled", err)
	}

	defer func() {
		if recover() == nil {
			t.Fatal("expected panic on nil context")
		}
	}()
	_, _ = upperFilter.Convert(nil, req, strings.NewReader("x")) //nolint:staticcheck // testing nil context guard
}
