# Semantic JSON Merge Database

Builds an in-memory MVCC JSON configuration database backed by Git Merkle trees, compare-and-swap reference transactions, and a custom structured 3-way JSON merge driver that reconciles concurrent disjoint edits on compact single-line JSON files while rejecting conflicting scalar updates.

## Packages Used

- `merge` and `merge/text` — `merge.Trees`, `mergetext.WithDefaultDriver`, `mergetext.DriverFunc`
- `object` — `NewBlob`, `ModifyTree`, `NewCommit`, `CollectPersistBatch`, `BindReader`, `LookupPath`
- `reference` — `Batch` compare-and-swap (`ExpectID` / `ExpectNoRef`), `TransactionHookFunc`, `FormatHookLines`
- `stores/object/mem` (`objmem`) and `stores/reference/mem` (`refmem`) — pure in-memory SHA-256 stores

## Where to Look

- [`main.go`](main.go) — Top-to-bottom walkthrough: seed config, reconcile concurrent disjoint edits, reject a same-key conflict, and print the transaction audit trail.
- [`database.go`](database.go) — `ConfigDB` MVCC snapshot reader, optimistic CAS + 3-way merge retry loop, and `AuditLog` transaction hook.
- [`json_driver.go`](json_driver.go) — Recursive 3-way structured JSON merge driver (`mergeJSON3Way`) and strict JSON map codec.
- [`setup.go`](setup.go) — Initial gateway configuration fixture, map cloning, and audit phase tallying.

## Run

```sh
go run .
```

## Related Docs

- [In-Memory & Custom Stores](../../docs/in-memory-and-custom-stores.md)
