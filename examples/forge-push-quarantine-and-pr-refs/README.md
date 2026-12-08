# Forge: Push Quarantine, Policy Verdicts, Push Certificates, and Virtual PR Refs

Stages incoming pushes in an isolated pack quarantine before any object enters the backing repository, runs composed pre-visibility checks (`fsck`, blob size limit, SSH commit signatures, signed push certificates), and intercepts virtual `refs/for/*` pushes to create `refs/pulls/<N>/head` references.

## Packages Used

- `transport` — `ServeReceivePack`, `QuarantineSession`, `ComposePushVerdicts`, `VerifyPushCertificate`, `PushTakeover`
- `object/pack` — `NewFileBackingStorage` for quarantined pack staging
- `policy/fsck` — `CheckObjects` inspecting only newly pushed objects (`PushObjectSets.RepositoryNew`)
- `object/signature` & `object/signature/sshsig` — SSH commit and push-certificate signing/verification
- `reference` — `Apply`, `ExpectNoRef`, and `Lookup` for pull-request refs

## Where to Look

- [`main.go`](main.go) — Orchestration wiring receive-pack, rejected push leak proofs, certified push audit, and PR push.
- [`quarantine.go`](quarantine.go) — Streaming file-backed `QuarantineOpener` with cleanup on rejected pushes.
- [`verdicts.go`](verdicts.go) — Composed pre-visibility verdicts: branch protection, `fsck`, max blob size, and SSH signature/cert checks.
- [`takeover.go`](takeover.go) — Virtual `refs/for/*` takeover handler creating `refs/pulls/<N>/head` with sideband-2 progress.
- [`setup.go`](setup.go) — Bare repo initialization, deterministic SSHSIG keys, in-memory push runner, and leak assertions.

## Run

```sh
go run .
```

## Related Docs

- [Building a Git Forge](../../docs/building-a-git-forge.md)
- [Transport & Replication](../../docs/transport-and-replication.md)
