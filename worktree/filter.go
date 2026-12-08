package worktree

import (
	"context"
	"errors"
	"io"

	"github.com/greatliontech/git-go/object"
)

// FilterDirection selects the conversion direction of a [Filter] invocation.
type FilterDirection uint8

const (
	// FilterClean converts workspace content into canonical repository blob content.
	FilterClean FilterDirection = iota + 1
	// FilterSmudge converts canonical repository blob content into workspace content.
	FilterSmudge
)

// String returns the canonical name of d.
func (d FilterDirection) String() string {
	switch d {
	case FilterClean:
		return "clean"
	case FilterSmudge:
		return "smudge"
	default:
		return "unknown"
	}
}

// FilterRequest describes a clean or smudge content conversion for Path.
type FilterRequest struct {
	Path       string
	Direction  FilterDirection
	TreeBlobID object.ID
}

// Filter converts file streams between workspace representation and canonical
// repository blob representation.
type Filter interface {
	Convert(ctx context.Context, req FilterRequest, src io.Reader) (io.ReadCloser, error)
}

// FilterFunc adapts an ordinary function to [Filter]. A nil FilterFunc acts as
// a no-op passthrough wrapping src in [io.NopCloser].
type FilterFunc func(ctx context.Context, req FilterRequest, src io.Reader) (io.ReadCloser, error)

// Convert invokes f(ctx, req, src), or returns io.NopCloser(src) when f is nil.
func (f FilterFunc) Convert(ctx context.Context, req FilterRequest, src io.Reader) (io.ReadCloser, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in FilterFunc.Convert is misuse")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f == nil {
		if src == nil {
			return nil, &WorkspaceError{Kind: ErrStorageFailure, Op: "filter", Path: req.Path, Cause: errors.New("nil source reader")}
		}
		return io.NopCloser(src), nil
	}
	return f(ctx, req, src)
}
