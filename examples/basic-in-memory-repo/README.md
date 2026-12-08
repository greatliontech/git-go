# Basic: Zero-Filesystem In-Memory Repository

Runs the same commit, log, and unified-diff workflow completely in memory with zero disk I/O by swapping on-disk `.git` stores for `stores/*/mem` and `worktree.OpenTreeSession`.

## Packages Used

- `stores/object/mem` (`objmem`), `stores/reference/mem` (`refmem`), `stores/index/mem` (`idxmem`) — pure in-memory store bricks
- `worktree` — `OpenTreeSession`, `TreeWorkspace`, `wt.Add`, `wt.Commit`
- `porcelain/log` and `porcelain/diff` — run unchanged over the in-memory worktree

## Where to Look

- [`main.go`](main.go) — Full zero-filesystem workflow (`run` and `commitAll`).

## Run

```sh
go run .
```

## Related Docs

- [In-Memory & Custom Stores](../../docs/in-memory-and-custom-stores.md)
- [Getting Started](../../docs/getting-started.md)
