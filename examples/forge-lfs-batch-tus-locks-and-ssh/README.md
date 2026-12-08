# Forge: Git LFS Batch, Resumable `tus.io`, File Locks, and Pure-SSH Transfer

Runs a full Git LFS server supporting presigned HMAC HTTP Batch actions, single-pass 32 KiB holdback streaming downloads with HTTP `Range`, mid-stream corruption aborts, resumable `tus.io` uploads, HTTP file locking, and SSH `git-lfs-authenticate` plus pure-SSH pkt-line v3 transfers.

## Packages Used

- `lfs/http` — `NewServer`, `NewLockServer`, `NewClient`, `NewLockClient`, `ActionMinter`, `ActionValidator`
- `lfs/ssh` — `ServeAuthenticate`, `ServeTransfer`, `Authenticate`, `NewClient`, `OpenSession`
- `stores/lfs/fs` — `Open`, `OpenTusStore`, `OpenLockStore`
- `lfs` — `HashBytes`, `PayloadPair`, `ServerAuthorizer`, `LockAuthorizer`, `HybridTokenAcquireFunc`
- `transport/ssh` — `ServeConn`, `NewCommandOpener`, `PinnedHostKeysVerifier`

## Where to Look

- [`main.go`](main.go) — End-to-end orchestration of the HTTP and SSH LFS servers and all six transfer/locking scenarios.
- [`http_server.go`](http_server.go) — Combined HTTP Batch/tus/Lock handler, `http.ErrAbortHandler`-safe middleware, and HTTP client exercises.
- [`ssh_server.go`](ssh_server.go) — SSH listener multiplexing `git-lfs-authenticate` and `git-lfs-transfer`, plus pure-SSH v3 transfer and locking.
- [`auth.go`](auth.go) — HMAC presigned action token minting/validation, HTTP request authenticator, and repository/lock authorizers.
- [`setup.go`](setup.go) — Filesystem LFS store setup, deterministic SSH keys, payload seeding, and disk corruption helper.

## Run

```sh
go run .
```

## Related Docs

- [Building a Git Forge](../../docs/building-a-git-forge.md)
- [Transport & Replication](../../docs/transport-and-replication.md)
