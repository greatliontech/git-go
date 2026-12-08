# Forge: Zero-Downtime Online Repack, Cruft Packs, and Deferred Pack Retirement

Runs online garbage collection and pack compaction (`repack.GC`) with `.mtimes` cruft-pack separation and multi-pack-index + reachability bitmap refresh while a concurrent reader streams objects safely through `PackPinRegistry`, then retires the deferred pack once the reader closes its stream.

## Packages Used

- `object/repack` — `ComposeHost`, `GC`, `AllIntoOneSelector`, `RunRemovalRound`
- `object/gc` — `RootSourceFunc`, `RetentionRetainAll`
- `stores/object/pack` (`objpack`) — `NewPackPinRegistry` for active-stream pinning and deferred pack unlinking
- `stores/object/midx` (`objmidx`) — `Open`, `WriteActiveBitmap`, `OpenActiveBitmap`
- `stores/object/loose` (`objloose`) — loose object store folded into packs during GC
- `revision/bitmap` — `ReferenceTip` for multi-pack-index reachability bitmaps

## Where to Look

- [`main.go`](main.go) — Full online repack workflow: seeding fragmented packs and loose cruft, mid-flight concurrent streaming pin verification, `repack.GC`, MIDX bitmap refresh, and post-unpin retirement sweep.

## Run

```sh
go run .
```

## Related Docs

- [Building a Git Forge](../../docs/building-a-git-forge.md)
- [On-Disk Repositories](../../docs/on-disk-repositories.md)
