# Basic: Clone, Push, and Fetch

Demonstrates cloning a repository into two working copies (`git.Clone`), committing and pushing a branch back (`git.Copy`), and fetching the updated remote-tracking branch (`porcelain/remotesync.Fetch`).

## Packages Used

- `git` — `git.Init`, `git.Clone`, `git.Copy`
- `worktree` — `wt.Add`, `wt.Commit`
- `porcelain/remotesync` — `remotesync.Fetch`
- `porcelain/remote` + `syntax/refspec` — remote endpoint descriptors and refspecs
- `transport` + `gitdir` — `Dial.UserInitiated`, `NewCarrierSet`, and `gitdir.NewLocalCarrier` for local repository dialing

## Where to Look

- [`main.go`](main.go) — Full clone, push, and fetch sequence (`run` and `seedBareOrigin`).

## Run

```sh
go run .
```

## Related Docs

- [Transport & Replication](../../docs/transport-and-replication.md)
- [Cookbook](../../docs/cookbook.md)
