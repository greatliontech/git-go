# Stream Pipeline: Fast-Import, Pack, Bundle, and Archive

Runs a repository-free four-stage streaming pipeline directly over bare in-memory stores: ingests a `fast-import` stream, writes a delta-compressed packfile, round-trips a SHA-256 bundle v3, and generates deterministic `.tar` and `.zip` release archives.

## Packages Used

- `transport/fastimport` — `fastimport.Import` to parse commits, blobs, and tags directly into bare stores
- `object/pack` — `pack.WriteTo` with `PathWalk` and `AllowOFSDelta` for delta-compressed pack streaming
- `transport/bundle` — `WriteBundle` (version 3, SHA-256) and `Unbundle` into a fresh object store
- `transport/archive` — `archive.Generate` for deterministic `.tar` and `.zip` snapshots with custom `AddedEntries`
- `stores/object/mem` & `stores/reference/mem` — bare in-memory stores with no `.git` directory or `Repository`

## Where to Look

- [`main.go`](main.go) — All four streaming stages (`runPipeline`), synthetic `fast-import` stream builder (`buildFastImportStream`), and archive reader helpers.

## Run

```sh
go run .
```

## Related Docs

- [Transport & Replication](../../docs/transport-and-replication.md)
