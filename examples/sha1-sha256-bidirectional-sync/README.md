# SHA-1 ↔ SHA-256 Bidirectional Sync

Mirrors commits, trees, blobs, and annotated tags losslessly between a SHA-1 repository and a SHA-256 repository using a persistent `loose-object-idx` mapping table, preserving exact original parent, subtree, and blob IDs across round-trips.

## Packages Used

- `git` — `git.Copy` (`DefaultCopyOptions` with `MappingTable`) to replicate history across hash formats
- `porcelain/remote` — `FromStores` and `ToStores` store-backed copy endpoints
- `stores/object/looseidx` (`objlooseidx`) — `Open` and `Read` for durable on-disk SHA-256 ↔ SHA-1 object ID mapping tables
- `object/translate` — `OpenTranslatingStore` to read a SHA-256 store through its SHA-1 compatibility view
- `object`, `reference`, `stores/*/mem` — in-memory SHA-1 and SHA-256 source and destination stores

## Where to Look

- [`main.go`](main.go) — Full bidirectional sync (`executeBidirectionalSync`): SHA-1 seed, SHA-1 → SHA-256 copy, SHA-256 commit, reopened table sync back to SHA-1, and dual-ID verification.

## Run

```sh
go run .
```

## Related Docs

- [Transport & Replication](../../docs/transport-and-replication.md)
