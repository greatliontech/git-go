# Blobless Remote Inspector

Fetches a remote repository into pure memory with `FilterSpec: "blob:none"` and quarantine isolation, resolves an abbreviated commit OID locally, runs a path-pruned commit log and unified diff, and lazily hydrates only the inspected file's blobs on demand.

## Packages Used

- `transport` — `OpenFetchQuarantine`, `Fetch` (`FilterSpec: "blob:none"`), `PromoteFetchQuarantine`, and `NewHTTPCarrierFromSettings`
- `object/promisor` & `porcelain/remote` — `WrapStore`, `IsPromised`, `WithoutFetch`, `NewReader`, and `remote.NewPromisorFetcher` for lazy blob backfill
- `porcelain/log` — `ForStores` and `Log` with pathspecs (`pattern/wildmatch`), tree diffs, and unified patches
- `diff` — `GitDetectionPolicy` for diff detection during patch rendering
- `stores/object/mem` & `stores/reference/mem` — pure in-memory local stores with zero disk I/O

## Where to Look

- [`main.go`](main.go) — Top-to-bottom walkthrough: quarantined blobless fetch, short-OID resolution, path-pruned log/diff, and hydration verification.
- [`inspector.go`](inspector.go) — `bloblessInspector` wiring `FetchQuarantine`, `promisor.WrapStore`, lazy `NewPromisorFetcher` backfill, and `porcelain/log`.
- [`setup.go`](setup.go) — Local `httptest.Server` Smart HTTP remote and seeded in-memory repository fixture.

## Run

```sh
go run .
```

## Related Docs

- [Transport & Replication](../../docs/transport-and-replication.md)
