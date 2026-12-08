# Custom Index Extensions & Non-Branch Reference Topologies

Round-trips a custom 4-byte optional DIRC v4 index extension (`DPLY`) and enforces a domain-specific non-branch reference state machine (`CURRENT_DEPLOYMENT`, `refs/environments/{staging,prod}`, and append-only `refs/operations/<id>`) using `reference.WrapValidator`.

## Packages Used

- `index` & `index/dirc` — `Index.SetExtension`, `dirc.Extension`, `dirc.Encode` (v4), `dirc.Decode`, and `dirc.DecodeDetailed`
- `reference` — `WrapValidator`, `ValidatorFunc`, `RawSource`, `Apply`, `Resolve`, and CAS preconditions (`ExpectNoRef`, `ExpectID`)
- `object` — SHA-256 blobs, trees, and commits (`NewBlob`, `NewTree`, `NewCommit`)
- `stores/object/mem` & `stores/reference/mem` — pure in-memory backing stores

## Where to Look

- [`main.go`](main.go) — High-level walkthrough of the DIRC extension round-trip and deployment reference transitions.
- [`index_ext.go`](index_ext.go) — Custom `'DPLY'` `dirc.Extension` codec plus plain vs. extension-aware DIRC v4 round-trip.
- [`ref_validator.go`](ref_validator.go) — Custom `reference.Validator` enforcing promotion preconditions, deletion protection, and append-only operation refs.
- [`setup.go`](setup.go) — Demo SHA-256 release commit builder (`buildReleaseCommit`).

## Run

```sh
go run .
```

## Related Docs

- [Architecture](../../docs/architecture.md)
- [In-Memory & Custom Stores](../../docs/in-memory-and-custom-stores.md)
