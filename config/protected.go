package config

import (
	"context"
)

// FilterProtectedSources returns a slice containing only sources in
// [ScopeSystem] and [ScopeGlobal].
func FilterProtectedSources(sources []Source) []Source {
	var out []Source
	for _, src := range sources {
		if src.Origin.Scope.IsProtectedScope() {
			out = append(out, src)
		}
	}
	return out
}

// ProtectedConditionContext returns a copy of stdCtx with all repository-local
// context (GitDir, CanonicalGitDir, WorktreeDir, CanonicalWorktreeDir,
// HeadBranch) removed so that gitdir:, gitdir/i:, worktree:, worktree/i:, and
// onbranch: conditions evaluate to false during protected configuration
// evaluation.
func ProtectedConditionContext(stdCtx StandardConditionContext) StandardConditionContext {
	stdCtx.GitDir = ""
	stdCtx.CanonicalGitDir = ""
	stdCtx.WorktreeDir = ""
	stdCtx.CanonicalWorktreeDir = ""
	stdCtx.HeadBranch = nil
	return stdCtx
}

// ExpandProtectedView constructs a [View] for evaluating protected settings. It
// filters out local and worktree sources before include expansion (so
// repository-local files and references are never read, even for hasconfig URL
// lookahead) and clears repository context from stdCtx so gitdir:, gitdir/i:,
// worktree:, worktree/i:, and onbranch: evaluate to false.
func ExpandProtectedView(
	ctx context.Context,
	sources []Source,
	loader IncludeLoader,
	stdCtx StandardConditionContext,
) (View, error) {
	if ctx == nil {
		panic("config: nil context.Context in ExpandProtectedView is misuse")
	}
	protSources := FilterProtectedSources(sources)
	protCtx := ProtectedConditionContext(stdCtx)
	return ExpandView(ctx, protSources, loader, StandardConditions(protCtx), protCtx.PathContext)
}
