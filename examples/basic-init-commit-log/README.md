# Basic: Init, Commit, Log, and Read File

A minimal end-to-end walkthrough of everyday on-disk Git operations: initialize a repository, write and commit files, reopen it from disk, walk commits, and read a file directly from a revision.

## Packages Used

- `git` — `git.Init` and `git.Open`
- `worktree` — `Workspace().WriteFile`, `wt.Add`, `wt.Commit`
- `porcelain/log` — `gitlog.Log` (commit history) and `gitlog.Show` (read a file at `HEAD:README.md`)

## Where to Look

- [`main.go`](main.go) — Full walkthrough (`run` and the `commitFile` helper).

## Run

```sh
go run .
```

## Related Docs

- [Getting Started](../../docs/getting-started.md)
- [Cookbook](../../docs/cookbook.md)
