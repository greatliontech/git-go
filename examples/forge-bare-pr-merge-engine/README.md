# Forge: Zero-Worktree Pull-Request Diff, Merge, Squash, and Rebase Engine

Evaluates pull-request diffstats, rename-aware unified patches, and three-way merge conflict previews directly against bare stores, then lands the PR via signed merge commit, in-memory squash merge, and in-memory rebase using compare-and-swap reference updates with zero on-disk worktrees.

## Packages Used

- `diff`, `diff/content`, `diff/patch` — `diff.Trees`, `DetectRenames`, `ComputeStat`, `patch.Build`, `patch.Format`
- `merge` — `merge.Trees` for zero-worktree rename-aware 3-way merges and conflict previews
- `worktree` — `OpenTreeSession`, `SquashMerge`, `Commit`, `Rebase` over ephemeral in-memory state
- `object/signature` & `object/signature/sshsig` — server-side SSH commit signing and verification
- `stores/object/mem`, `stores/reference/mem`, `stores/index/mem` — pure in-memory store bricks

## Where to Look

- [`main.go`](main.go) — Top-to-bottom PR review and landing walkthrough (diff, conflict check, merge/squash/rebase, CAS race check).
- [`merge_engine.go`](merge_engine.go) — Rename-aware diff pipeline, signed merge commit landing, isolated squash/rebase sessions, and signature checks.
- [`setup.go`](setup.go) — In-memory repository seeding (base, `main`, 2-commit rename PR #42, and conflicting tree) and SSHSIG keys.

## Run

```sh
go run .
```

## Related Docs

- [Building a Git Forge](../../docs/building-a-git-forge.md)
- [In-Memory & Custom Stores](../../docs/in-memory-and-custom-stores.md)
