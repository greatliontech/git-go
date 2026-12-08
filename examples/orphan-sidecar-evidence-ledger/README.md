# Orphan Sidecar Evidence Ledger

Maintains sharded CI verification evidence in headless orphan commits under `refs/evidence/ci-runs` without touching `HEAD`, the index, or the working tree, converges 12 concurrent shard writers lock-free via 3-way `merge.Trees` and CAS ref updates, and replicates only the evidence ref to an isolated audit store.

## Packages Used

- `object` — `NewSubtreeEdit`, `ModifyTree`, `NewCommit` (`Parents: nil`), `CollectPersistBatch`, `BindReader`
- `merge` — `merge.Trees` for lock-free 3-way convergence across disjoint shard paths
- `reference` — `reference.Apply` with `ExpectNoRef` / `ExpectID` CAS and `NoDeref`
- `git`, `porcelain/remote`, and `syntax/refspec` — selective `git.Copy` with `refs/evidence/*:refs/evidence/*` and `CopyHEAD = opt.ToggleUnset`
- `stores/*/mem` and `worktree` — in-memory application checkout verifying zero worktree pollution

## Where to Look

- [`main.go`](main.go) — End-to-end walkthrough: seed the app repo, initialize the orphan ledger, splice one shard, fan out 12 concurrent writers, verify isolation, and selectively replicate.
- [`ledger.go`](ledger.go) — Headless orphan commits, `CollectPersistBatch` pruning check, optimistic `merge.Trees` + CAS loop (`appendShardEvidence`), and selective `git.Copy`.
- [`setup.go`](setup.go) — In-memory application repo fixture, parallel worker fan-out harness, and worktree/index isolation check.

## Run

```sh
go run .
```

## Related Docs

- [In-Memory & Custom Stores](../../docs/in-memory-and-custom-stores.md)
