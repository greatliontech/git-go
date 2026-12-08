# On-Disk Worktrees and Reftable

Initializes an on-disk SHA-256 repository using the reftable reference backend, discovers it upward from a nested directory, enforces cross-worktree checked-out branch protection, manages linked worktrees and orphan branches, and runs repository maintenance tasks.

## Packages Used

- `git` — `git.Init` (`gitdir.RefBackendReftable`), `git.Discover` (with `CeilingDirs`)
- `gitdir` and `repository` — `Layout.Open`, `AddWorktree`, `RemoveWorktree`, `RequireWorktreeManager`, `ErrCheckedOutBranch`
- `worktree` — `Checkout`, `Switch` (`Orphan: true`), `Add`, and `Commit`
- `porcelain/maintenance` — `maintenance.Run` (`repack`, `midx`, `write-bitmaps`, `commit-graph`, `pack-refs`)

## Where to Look

- [`main.go`](main.go) — Full walkthrough (`runOnDiskWorktreeShowcase`) covering reftable init, upward discovery, branch checkout protection, linked worktree lifecycle, orphan commits, and maintenance.

## Run

```sh
go run .
```

## Related Docs

- [On-Disk Repositories](../../docs/on-disk-repositories.md)
