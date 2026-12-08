# Forge: Delta Islands, EWAH Bitmaps, CDN `bundle-uri`, and Partial Clones

Packs a shared fork-network object pool using Delta Islands (`CoreIsland`) and EWAH reachability bitmaps, serves a Protocol v2 Smart HTTP forge advertising a static CDN bootstrap bundle, and exercises clone-free `object-info`, CDN bundle bootstrap + incremental fetch, and `blob:none` partial clones.

## Packages Used

- `object/pack/island` & `regex/stdlib` — Delta Island rule compilation preventing cross-fork deltification
- `stores/object/pack` (`objpack`) — `WriteAndPublishPackWithOptions`, `WritePackBitmap`, `PlanPackChunks`
- `revision/bitmap` — `WrapReader`, `ComputeReachability` for full and `blob:none` object closures
- `transport/bundle` — `OpenWriteStream` generating v3 CDN bootstrap bundles
- `transport` & `object/promisor` — Protocol v2 `ObjectInfo`, `BundleURI` fetch, and `blob:none` partial clone into `promisor.WrapStore`

## Where to Look

- [`main.go`](main.go) — Top-to-bottom sequence from fork-pool packing through CDN bundle and partial-clone clients.
- [`islands_and_pack.go`](islands_and_pack.go) — Delta Island compilation, CoreIsland pack publishing, EWAH bitmap setup, and chunk contiguity checks.
- [`bundle_server.go`](bundle_server.go) — Bootstrap bundle writer, static CDN + Protocol v2 HTTP servers, `ObjectInfo`, CDN fetch, and `blob:none` fetch.
- [`setup.go`](setup.go) — Fork-network commit seeding and HTTP Protocol v2 dial options.

## Run

```sh
go run .
```

## Related Docs

- [Building a Git Forge](../../docs/building-a-git-forge.md)
- [Transport & Replication](../../docs/transport-and-replication.md)
