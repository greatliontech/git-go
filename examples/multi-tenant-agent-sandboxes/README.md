# Multi-Tenant Agent Sandboxes

Runs 26 concurrent, isolated agent sandboxes over a single read-only shared packfile by layering per-tenant in-memory object deltas, hidden reftable reference namespaces that block capability unwrapping, and copy-on-write tree workspaces with O(1) speculative clones.

## Packages Used

- `object/multi` + `stores/object/pack` + `stores/object/mem` — read-only shared base packfile under per-tenant in-memory write layers (`multi.NewStore`)
- `reference/namespace` — `namespace.NewPrefix`, `namespace.Wrap` isolating tenant refs while blocking `reference.UnwrapAs` escape
- `stores/reference/reftable` + `lib/filetree` — shared in-memory reftable stack (`refreftable.OpenTree`) updated atomically across tenants
- `worktree` + `stores/index/mem` — `OpenTreeSession`, `TreeWorkspace.Clone` for speculative drafts, `Add`, and `Commit`

## Where to Look

- [`main.go`](main.go) — Full sandbox flow: `seedBasePack`, `provisionSandbox`, concurrent speculative clones + commits, and isolation checks.

## Run

```sh
go run .
```

## Related Docs

- [In-Memory & Custom Stores](../../docs/in-memory-and-custom-stores.md)
