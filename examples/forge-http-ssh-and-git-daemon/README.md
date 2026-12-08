# Forge: Multi-Protocol Smart HTTP, SSH, and `git://` Daemon

Serves a single bare repository simultaneously over dynamic `/{owner}/{repo}.git` Smart HTTP, single-port multiplexed SSH (shell banners, Git upload/receive-pack, and Git LFS), and a connection-limited read-only `git://` TCP daemon.

## Packages Used

- `transport` — `NewDynamicHTTPHandler`, `ResolveHTTPServiceEnablement`, `ServeSSH`, `ServeGitTCP`, `NewDaemonConnectionLimiter`, `Push`
- `transport/ssh` — `ServeConn`, `NewCarrier`, `NewCommandOpener`, `PinnedHostKeysVerifier`
- `lfs/ssh` — `ServeAuthenticate`, `ServeTransfer`, `Authenticate`, `NewClient`
- `credential` — `NewFixedTokenSource` for authenticated Smart HTTP pushes
- `git` & `gitdir` — `git.Init`, `git.Clone`, and per-request bare `gitdir.Open` / `gitdir.Close`

## Where to Look

- [`main.go`](main.go) — Top-to-bottom orchestration starting all three listeners and exercising each protocol.
- [`http.go`](http.go) — Dynamic Smart HTTP routing, Basic Auth challenges, and HTTP clone/push client flow.
- [`ssh.go`](ssh.go) — Single-port SSH server multiplexing `ssh -T` banners, Git services, `git-lfs-authenticate`, and `git-lfs-transfer`.
- [`daemon.go`](daemon.go) — Read-only `git://` TCP daemon with `DaemonConnectionLimiter` and clone verification.
- [`setup.go`](setup.go) — Shared bare repository backend, LFS store setup, deterministic SSH keys, and direct commit seeding.

## Run

```sh
go run .
```

## Related Docs

- [Building a Git Forge](../../docs/building-a-git-forge.md)
- [Transport & Replication](../../docs/transport-and-replication.md)
