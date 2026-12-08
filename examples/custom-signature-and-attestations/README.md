# Custom Signature and Attestations

Signs and verifies commits with a custom ASCII-armored Ed25519 signature envelope, attaches structured provenance metadata in `CommitSpec.ExtraHeaders`, indexes per-commit JSON attestations in fanout-sharded `object/notes` trees, and round-trips all objects through an on-disk packfile.

## Packages Used

- `object/signature` — `NewArmorFormat`, `DefaultFormats`, `SignerFunc`, `VerifierFunc`, `MuxVerifier`, `SignCommit`, `Verify`
- `object` — `CommitSpec.ExtraHeaders`, `NewCommit`, `BindReader`
- `object/notes` — `notes.New`, `SetBytes`, `Build`, `notes.Open`, `GetBytes` (automatic 2-hex-digit fanout sharding)
- `stores/object/pack` (`objpack`) — persisting and reopening signed commits and notes trees in standard packfiles

## Where to Look

- [`main.go`](main.go) — Custom Ed25519 armor signer/verifier (`newEd25519ArmorSigner`, `newEd25519ArmorVerifier`) and full packfile round-trip verification (`run`).

## Run

```sh
go run .
```

## Related Docs

- [Architecture](../../docs/architecture.md)
