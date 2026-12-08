# Custom Transport Carrier (`mempipe://`)

Registers a custom `mempipe://` full-duplex stream `transport.Carrier` so unmodified `git.Clone`, `transport.Push`, and `transport.Fetch` calls run over an in-memory pipe fabric backed by `ServeUploadPack` and `ServeReceivePack`.

## Packages Used

- `transport` — `CarrierFunc`, `NewCarrierSet`, `AllowRegisteredCarriers`, `NewStreamConversationWithHalfClose`, `ServeUploadPack`, `ServeReceivePack`, `Push`, and `Fetch`
- `git` — `git.Clone` running unchanged over a custom `mempipe://` URL via `DialOptions`
- `object` & `reference` — `ModifyTree`, `CollectPersistBatch`, and `reference.Apply`
- `stores/object/mem` & `stores/reference/mem` — hosted in-memory server and client stores

## Where to Look

- [`main.go`](main.go) — End-to-end walkthrough of `git.Clone`, atomic `transport.Push`, and incremental `transport.Fetch` over `mempipe://repo`.
- [`mempipe_carrier.go`](mempipe_carrier.go) — `MempipeFabric`, full-duplex `io.Pipe` carrier with half-close and Protocol v2 session handling, plus `DialOptions` scheme policy wiring.
- [`setup.go`](setup.go) — Demo repository and commit seeding helpers (`seedHostedRepo`, `publishServerRelease`, `writeSingleFileCommit`).

## Run

```sh
go run .
```

## Related Docs

- [Transport & Replication](../../docs/transport-and-replication.md)
