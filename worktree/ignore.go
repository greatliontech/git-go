package worktree

import "context"

// Ignore evaluates whether a workspace-relative path is ignored by the
// worktree's active ignore rules.
type Ignore interface {
	IsIgnored(ctx context.Context, path string, isDir bool) (bool, error)
}

// IgnoreFunc adapts an ordinary function to [Ignore]. A nil IgnoreFunc reports
// no paths as ignored.
type IgnoreFunc func(ctx context.Context, path string, isDir bool) (bool, error)

// IsIgnored invokes f(ctx, path, isDir), returning (false, nil) when f is nil
// and ctx is not cancelled.
func (f IgnoreFunc) IsIgnored(ctx context.Context, path string, isDir bool) (bool, error) {
	if ctx == nil {
		panic("worktree: nil context.Context in IgnoreFunc.IsIgnored is misuse")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if f == nil {
		return false, nil
	}
	return f(ctx, path, isDir)
}
