# Hybrid Repository Assembly

Assembles a working Git repository without any `.git` directory by combining a custom SQLite `reference.Store`, a tiered loose + pack `object/multi.CompositeStore`, an in-memory index, and a confined filesystem checkout directory, then runs clone, branch switch, commit, and log over the hybrid stores.

## Packages Used

- `reference` — `reference.Store`, `reference.PlanBatch`, `reference.StoreIDFrom`, `reference.Apply`
- `object/multi` — `multi.NewCompositeStore`, `multi.StaticTiers`, `multi.RouteByBatchSize`
- `stores/object/pack`, `stores/object/loose`, `stores/index/mem`, `stores/worktree/fs` — mix-and-match storage bricks
- `repository` and `worktree` — `repository.NewContext`, `worktree.Open`, `wt.Add`, `wt.Commit`, `wt.Switch`
- `git`, `porcelain/clone`, and `porcelain/log` — `git.CloneInto`, `porclog.Log`

## Where to Look

- [`main.go`](main.go) — End-to-end flow: seed upstream, open the hybrid workspace, clone, commit across branches, verify zero `.git` files, and run `porcelain/log`.
- [`sqlite_refs.go`](sqlite_refs.go) — Custom `SQLRefStore` backed by SQLite with `COLLATE BINARY` scans and `reference.PlanBatch` CAS/prefix-conflict safety.
- [`assembly.go`](assembly.go) — `openHybridWorkspace` wiring SQLite refs, size-routed pack + loose object tiers, in-memory index, and confined filesystem checkout.
- [`setup.go`](setup.go) — In-memory upstream seeder, commit helper, directory inspection, and output formatting.

## Run

```sh
go run .
```

## Related Docs

- [In-Memory & Custom Stores](../../docs/in-memory-and-custom-stores.md)
