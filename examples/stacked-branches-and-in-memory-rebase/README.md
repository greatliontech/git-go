# Stacked Branches & In-Memory Rebase

Restacks a multi-branch feature series (`stack/auth` → `stack/ui`) onto a diverged `main` and cherry-picks a hotfix purely in memory via `worktree.OpenTreeSession` with `porcelain/rerere` conflict replay, leaving a dirty on-disk working tree completely untouched.

## Packages Used

- `worktree` — `OpenTreeSession`, `TreeWorkspace`, `Rebase`, `Continue`, and `CherryPick`
- `merge` — interactive rebase instructions (`InstPick`, `InstFixup`, `InstUpdateRef`) and `ActorFromIdentity`
- `porcelain/rerere` — `NewTreeStore` (over `lib/filetree.NewMem`) and `NewRecorder` for automatic conflict replay and staging
- `git` — `git.Init` and `RequireWorktree` for the primary on-disk repository
- `stores/reference/mem` & `stores/index/mem` — private in-memory session stores isolating rebase state from disk

## Where to Look

- [`main.go`](main.go) — Top-to-bottom orchestration (`runStackedShowcase`) from repository seeding through rerere training, restacking, and dirty-worktree verification.
- [`stack_rebase.go`](stack_rebase.go) — In-memory `OpenTreeSession` helper, `rerere` setup and training, interactive stacked rebase (`InstUpdateRef`), and cherry-pick.
- [`setup.go`](setup.go) — Demo on-disk repository seeding, dirty-worktree fixture setup, and outcome inspection.

## Run

```sh
go run .
```

## Related Docs

- [In-Memory & Custom Stores](../../docs/in-memory-and-custom-stores.md)
- [Cookbook](../../docs/cookbook.md)
