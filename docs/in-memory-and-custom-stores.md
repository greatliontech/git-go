# In-Memory & Custom Stores

Because core engines (`object`, `reference`, `index`, `revision`, `diff`, `merge`, `worktree`, `repository`, `lfs`) never import `"os"` or assume a `.git` directory, you can run full Git workflows in memory, pair disk packfiles with a SQL reference table, build headless Merkle databases, or isolate hundreds of multi-tenant sandboxes over one shared object pool.

---

## 1. Pure Zero-Filesystem Sessions

Pair the in-memory store bricks (`stores/object/mem`, `stores/reference/mem`, `stores/index/mem`, `stores/lfs/mem`) with `worktree.OpenTreeSession`:

- **`worktree.TreeWorkspace`** is a concurrency-safe, lazy copy-on-write overlay over an `object.Tree`: unmodified subtrees stay unmaterialized until edited, `Clone()` snapshots in O(materialized dirs), and `Tree(ctx, persister)` hashes only dirty chains.
- **`worktree.OpenTreeSession`** partitions `sharedRefs` (branches, tags) from `privateRefs` (`HEAD` and operation state) so concurrent sessions never collide on `HEAD`.

```go
// Error checks omitted for brevity; see examples/basic-in-memory-repo for full handling.
objs, _ := objmem.New(object.SHA256, objmem.DefaultOptions())
sharedRefs, _ := refmem.New(object.SHA256, refmem.DefaultOptions())
privateRefs, _ := refmem.New(object.SHA256, refmem.DefaultOptions())
idx, _ := idxmem.New(object.SHA256, idxmem.DefaultOptions())

sessOpts := worktree.DefaultTreeSessionOptions()
sessOpts.Branch = reference.MustNewName("refs/heads/main")
wt, ws, err := worktree.OpenTreeSession(ctx, objs, sharedRefs, privateRefs, idx, sessOpts)
if err != nil {
	return err
}
```

Runnable examples:
- [`examples/basic-in-memory-repo`](../examples/basic-in-memory-repo/) — Clean ~120-line in-memory commit, `porcelain/log`, and `porcelain/diff`.
- [`examples/stacked-branches-and-in-memory-rebase`](../examples/stacked-branches-and-in-memory-rebase/) — Interactive stacked rebases, cherry-picks, and `porcelain/rerere` in memory without disturbing a dirty working tree.

---

## 2. Hybrid Repository Assembly (e.g., Disk Packs + SQLite Refs)

`repository.New` / `repository.NewContext` binds *any* `object.Store` and `reference.Store` under one hash format—enforcing referential integrity (`ErrUnheldTarget`), cross-worktree checked-out branch protection (`ErrCheckedOutBranch`), and GC reachability-root aggregation with zero `.git` directory required.

A common cloud pattern: route single-object writes to `objloose` and multi-object packs to `objpack` via `object/multi.NewCompositeStore`, store references in a transactional SQL database, and keep staging indexes in `idxmem`:

```go
objs, err := multi.NewCompositeStore(
	object.SHA256,
	multi.StaticTiers(multi.LocalTier(packStore), multi.LocalTier(looseStore)),
	multi.StoreOptions{
		WriteRouter:         multi.RouteByBatchSize(looseStore, packStore, 1),
		Deleter:             looseStore,
		PrimaryCapabilities: packStore,
	},
)
if err != nil {
	return err
}
repo, err := repository.NewContext(ctx, objs, sqlRefs, repository.DefaultOptions())
if err != nil {
	return err
}
```

> [!TIP]
> Custom `reference.Store` backends do **not** have to re-implement symbolic dereferencing, `refs/a` vs. `refs/a/b` prefix-conflict checks, or partial-batch accounting. Load the current ref snapshot inside your DB transaction and call **`reference.PlanBatch`** to compute the validated mutation effects.

Full runnable implementation: [`examples/hybrid-repo-assembly`](../examples/hybrid-repo-assembly/) — see [`sqlite_refs.go`](../examples/hybrid-repo-assembly/sqlite_refs.go) (complete `SQLRefStore` using `COLLATE BINARY` + `reference.PlanBatch`) and [`assembly.go`](../examples/hybrid-repo-assembly/assembly.go).

---

## 3. Headless Sidecar Merkle Trees & Git-as-a-Database

You can store structured application state (verification ledgers, config databases, GitOps state) in **headless orphan commit graphs** under custom namespaces (`refs/evidence/*`, `refs/environments/*`) without touching `HEAD`, `refs/heads/*`, or any worktree. Three primitives keep concurrent updates fast and lock-free:

1. **Single-pass subtree splicing (`object.ModifyTree` + `object.NewSubtreeEdit`):** Splices a pre-built subtree at `"packages/"+shard` without reading or rebuilding untouched sibling shards.
2. **Bottom-up persistence pruning (`object.CollectPersistBatch`):** Prunes already-held subtrees during `objs.Persist(ctx, commit)`.
3. **Lock-free parallel convergence (`merge.Trees` + `reference.ExpectID` CAS):** If a concurrent writer advances the ledger ref (`reference.ErrWrongOldValue`), 3-way merge `ourTree` and `theirTree` over `baseTree` in memory with `merge.Trees` and retry the CAS update.

Runnable examples:
- [`examples/orphan-sidecar-evidence-ledger`](../examples/orphan-sidecar-evidence-ledger/) — 12 concurrent shard writers converging lock-free via `ModifyTree` + `merge.Trees` + CAS (see [`ledger.go`](../examples/orphan-sidecar-evidence-ledger/ledger.go)).
- [`examples/semantic-json-merge-database`](../examples/semantic-json-merge-database/) — Versioned MVCC JSON database with a custom 3-way `merge/text.Driver` ([`json_driver.go`](../examples/semantic-json-merge-database/json_driver.go)) and `reference.TransactionHook` audit trail ([`database.go`](../examples/semantic-json-merge-database/database.go)).

---

## 4. Multi-Tenant Sandboxes in O(1)

Provision dozens or hundreds of isolated workspaces over one large repository without cloning packfiles per sandbox:

1. **Shared read-only base + per-tenant delta overlay (`object/multi`):** `multi.NewStore(tenantDeltaObjs, sharedBaseObjs)` routes reads to the overlay then base, writes exclusively to the overlay, and refuses deleting shared objects.
2. **Prefix-confined reference views (`reference/namespace`):** `namespace.Wrap(sharedStack, prefix)` isolates each tenant inside a shared `refreftable.Store` and **deliberately omits `StoreUnwrapper`**, so tenant code cannot use `reference.UnwrapAs` to escape its prefix.
3. **Copy-on-write workspaces (`worktree.OpenTreeSession`):** Seeds each tenant's workspace lazily from a commit tree.

Full runnable implementation: [`examples/multi-tenant-agent-sandboxes`](../examples/multi-tenant-agent-sandboxes/).

---

## 5. Contracts for Implementing Custom Stores & Decorators

When writing a custom store brick or decorator (metrics, caching, quota, encryption), follow three rules so every `git-go` engine composes seamlessly:

### Required & Optional Capability Interfaces

| Domain | Core Contract | Key Optional Capabilities | Key `errors.Is` Sentinels |
| :--- | :--- | :--- | :--- |
| **`object`** | `Store` (`Formatter`, `Checker`, `Reader`, `PrefixResolver`, `Scanner`, `Persister`) | `Deleter`, `StoredSizeReader`, `ValidatorReporter` | `ErrNotFound`, `ErrAmbiguousPrefix`, `ErrInvalidPrefix`, `ErrFormatMismatch`, `ErrCorrupt`, `ErrStorageFailure` |
| **`reference`** | `Store` (`Formatter`, `Reader`, `Scanner`, `Updater`) | `PeeledScanner`, `ObjectIndexReader`, `PropertyReporter`, `StoreIdentityReporter`, `ValidatorBindable`, `RawViewProvider`, `reflog.Store` | `ErrNotExist`, `ErrAlreadyExists`, `ErrWrongOldValue`, `ErrInvalidName`, `ErrNameConflict`, `ErrLockHeld`, `ErrOutcomeUnknown` |
| **`index`** | `Store` (`Reader`, `Replacer`, `Locker`, `Close`) | `WaitBounder`, `PathProvider`, `ValidatorProvider` | `ErrReplaced`, `ErrLockHeld`, `ErrUnmerged`, `ErrInvalidEntry`, `ErrStorageFailure`, `ErrOutcomeUnknown` |
| **`worktree`** | `Workspace` (`Properties`, `Lstat`, `Open`, `ReadFile`, `Readlink`, `ReadDir`, `WriteFile`, `PutSymlink`, `MkdirAll`, `Remove`) | `WorkspaceRenamer`, `WorkspaceRenameChecker`, `object.Formatter` | `ErrNoEntry`, `ErrEntryExists`, `ErrOutsideRoot`, `ErrStorageFailure`, `ErrOutcomeUnknown` |

Use the domain admission helpers (`object.AdmitLookup`, `object.AdmitResolvePrefix`, `object.NewCheckedContentStream`, `object.CollectPersistBatch`, `reference.PlanBatch`, `worktree.ValidatePath`) to inherit exact argument validation and stream framing.

### Comparable Store Identity (`StoreID`)

Never compare arbitrary interface values with bare `==` to tell whether two views share storage. Implement `StoreIdentity() reference.StoreID` (alias of `object.StoreID`, backed by `unique.Handle`) using `reference.NewStoreID()` on shared state or `reference.StoreIDFrom(comparableKey)` (e.g., a `{db, repoID}` struct).

### Preserving Optional Capabilities in Decorators (`UnwrapAs[T]`)

Embed `object.ReaderDecorator` or `reference.StoreDecorator` in observability wrappers so optional capabilities (`object.Deleter`, `reference.ObjectIndexReader`, `reflog.Store`, `io.Closer`) stay discoverable via `UnwrapAs[T]`:

```go
type CountingRefStore struct {
	reference.StoreDecorator
	Updates atomic.Int64
}

func (c *CountingRefStore) Update(ctx context.Context, b reference.Batch) (reference.BatchResult, error) {
	c.Updates.Add(1)
	return c.Base.Update(ctx, b)
}
```

For policy-enforcing or tenant-isolating decorators (capability interception and confinement rules), see [Architecture: Capability Preservation via `UnwrapAs[T]`](architecture.md#capability-preservation-via-generic-unwrapast).

---

## Next Steps

- **[Architecture](architecture.md)** — Full decorator, seam, and wire-extension model.
- **[Building a Git Forge](building-a-git-forge.md)** — Serving bare/custom stores over HTTP, SSH, TCP, and Git LFS.
- **[Runnable Examples](../examples/README.md)** — All 26 standalone modules.
