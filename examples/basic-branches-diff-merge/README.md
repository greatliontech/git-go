# Basic: Branches, Unified Diff, Merge, and Tags

Shows the everyday branching cycle: create and switch to a branch, commit changes, compute a unified diff between two branches, merge back into `main`, create an annotated tag, and list branches.

## Packages Used

- `git` — `git.Init`
- `porcelain/worktree` — `gitwt.Switch` (create & switch branches)
- `porcelain/diff` — `gitdiff.Diff` (diffstat + unified patch)
- `worktree` — `wt.Add`, `wt.Commit`, `wt.Merge`
- `porcelain/refs` — `gitrefs.CreateTag`, `gitrefs.ListReferences`

## Where to Look

- [`main.go`](main.go) — Complete branching, diff, merge, and tagging walkthrough.

## Run

```sh
go run .
```

## Related Docs

- [Cookbook](../../docs/cookbook.md)
- [Choosing Packages](../../docs/choosing-packages.md)
