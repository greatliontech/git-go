# On-Disk Repositories

When working with `.git` directories on disk, use root `package git` (`Init`, `Discover`, `Open`) for standard acquisition, or drop to `gitdir` (`Init`, `Discover`, `Resolve`, `Open`, `OpenObjects`, `OpenReferences`, `OpenIndex`, `MigrateRefFormat`) for direct control over layouts, linked worktrees, reference backends, and read accelerators.

---

## 1. `Init`, `Discover`, and `Open`

- **`git.Init` / `gitdir.Init`** — Stages a new `.git` layout in a temporary sibling directory, writes `[core]`/`[extensions]` format headers (`object.SHA1` or `object.SHA256`, `gitdir.RefBackendFiles` or `gitdir.RefBackendReftable`), runs an optional `Populate` hook, atomically renames into place, and returns `*repository.Repository`. Set `Bare: true` for a bare repo or `SeparateGitDir` to write a `.git` location file (`gitdir: <path>`).
- **`git.Discover` / `gitdir.Discover` → `layout.Open`** — Walks upward from any working directory or subdirectory, respecting `CeilingDirs` and staying on one filesystem (`AcrossFilesystem: false` by default). Invokes `Trust` (`gitdir.TrustFunc`) *before* reading `<CommonDir>/config`.
- **`git.Open` / `gitdir.Open`** — Opens an **exact** `.git` directory, `.git` pointer file, or bare repository without parent walking or discovery trust checks.

```go
// Initialize with reftable + SHA-256:
initOpts := git.DefaultInitOptions()
initOpts.Format = object.SHA256
initOpts.RefBackend = gitdir.RefBackendReftable
initOpts.InitialBranch = reference.MustNewName("refs/heads/main")
repo, err := git.Init(ctx, repoDir, initOpts)
if err != nil {
	return err
}
defer repo.Close()
```

### Lifecycle: `Close()` and `InvalidateCache()`

- **Always `defer repo.Close()`** (or `gitdir.Close(repo)`). `Close` is idempotent and releases open `.pack`, `reftable`, index, and worktree handles so the directory can be removed immediately.
- **Evicting cached handles without closing:** `*gitdir.ObjectStore` and `*gitdir.ReferenceStore` cache immutable snapshots and open descriptors for wait-free reads. If external tools modify `.git` out-of-band, unwrap a narrow cache-invalidation interface (which works even when an `object.Validator` is attached, whereas concrete struct unwraps are withheld under active validators):
  ```go
  type cacheInvalidator interface{ InvalidateCache() }

  if s, ok := object.UnwrapAs[cacheInvalidator](repo.RawObjects()); ok {
  	s.InvalidateCache()
  }
  if r, ok := reference.UnwrapAs[cacheInvalidator](repo.RawReferences()); ok {
  	r.InvalidateCache()
  }
  ```

---

## 2. Linked Worktrees

A single repository can attach multiple concurrent working trees sharing `<CommonDir>/objects` and shared branches/tags while isolating each worktree's index, operation state, and private refs under `<CommonDir>/worktrees/<id>/`:

- **Private per-worktree refs:** Root uppercase references (`HEAD`, `ORIG_HEAD`, `CHERRY_PICK_HEAD`, `REBASE_HEAD`, `AUTO_MERGE`) plus `refs/worktree/*`, `refs/bisect/*`, and `refs/rewritten/*` stay local to that worktree. *(Multi-entry operation-state files like `FETCH_HEAD` and `MERGE_HEAD` are also per-worktree, stored as metadata files outside `reference.Store`.)*
- **Shared refs:** `refs/heads/*`, `refs/tags/*`, `refs/remotes/*`, `refs/notes/*`, and custom `refs/*` hierarchies are shared across all linked worktrees.
- **Checked-out branch protection:** Checking out a branch already active in another worktree—or deleting/force-updating it through `repo.References()`—fails with `repository.ErrCheckedOutBranch` (`*repository.CheckedOutBranchError`) unless explicitly overridden (`AddWorktreeOptions.AllowCheckedOut: true` or `worktree.WithOwnUpdate`).

`*repository.Repository` exposes portable administration (`AddWorktree`, `ListWorktrees`, `LockWorktree`, `UnlockWorktree`, `MoveWorktree`, `RemoveWorktree`, `PruneWorktrees`). Note that `AddWorktree` registers the linked worktree with an empty index and writes no working files so callers can run `linkedWT.Checkout` with custom sparse/filter options.

```go
linkedWT, info, err := repo.AddWorktree(ctx, worktree.AddWorktreeOptions{
	Path:   filepath.Join(baseDir, "feature-wt"),
	ID:     "feature-wt",
	Branch: reference.MustNewName("refs/heads/feature"),
})
if err != nil {
	return err
}
_ = repo.LockWorktree(ctx, worktree.TargetID(info.ID), "pinned")
```

See the full runnable walkthrough (SHA-256 `reftable`, upward discovery, duplicate-checkout refusal, linked worktree checkout/removal, orphan branch, and maintenance) in [`examples/on-disk-worktrees-and-reftable`](../examples/on-disk-worktrees-and-reftable/).

---

## 3. Reference Backends & Live Migration (`files` vs. `reftable`)

`gitdir` supports both standard on-disk reference backends:

| Characteristic | `RefBackendFiles` (`stores/reference/files`) | `RefBackendReftable` (`stores/reference/reftable`) |
| :--- | :--- | :--- |
| **Layout** | Loose files under `refs/`, sorted `packed-refs`, `logs/` | Binary prefix-compressed `.ref` tables (`reftable/tables.list`) |
| **Multi-ref atomicity** | `AtomicWholeStore` for `packed-refs`-only batches; per-ref lockfiles when loose refs mix | True `AtomicWholeStore` across arbitrary multi-ref + reflog batches |
| **Case-insensitive OS** | Subject to OS case-folding collisions | Fully case-preserving binary keys |
| **Compaction** | Periodic `pack-refs` | Automatic geometric compaction on write |
| **OID → ref reverse index** | Linear scan | Built-in `obj` index blocks (`reference.ObjectIndexReader`) |

### Live Migration (`gitdir.MigrateRefFormat`)

Convert an existing repository without linked worktrees between `RefBackendFiles` and `RefBackendReftable` in either direction—preserving reflogs by default and atomically swapping live handles on `repo`:

```go
res, err := gitdir.MigrateRefFormat(ctx, repo, gitdir.RefBackendReftable, gitdir.DefaultMigrateRefFormatOptions())
```

> [!NOTE]
> Repositories with active linked worktrees return `reference.ErrMigrationRefused`. Remove linked worktrees first, or set `DryRun: true` on `MigrateRefFormatOptions` to stage and inspect `<gitDir>/ref_migration.XXXXXX` without switching live storage.

---

## 4. Object Storage, Accelerators, & Maintenance

`gitdir.OpenObjects` composes `.git/objects` from five single-mechanism bricks:

- **`stores/object/loose` (`objloose`)** — `00/`..`ff/` fanout loose objects.
- **`stores/object/pack` (`objpack`)** — `.pack`/`.idx`/`.rev`/`.mtimes` packs with delta caching and `PackPinRegistry` stream pinning.
- **`stores/object/midx` (`objmidx`)** — Lock-free cached multi-pack-index (`MIDX` v1/v2 and chains) for O(log N) lookups across many packs.
- **`stores/object/commitgraph` (`objcommitgraph`)** — Standalone and split commit-graphs with generation numbers v2 and changed-path Bloom filters.
- **`stores/object/shallow` (`objshallow`)** — Locked `.git/shallow` boundary management.

**Safe accelerator fallback:** `commit-graph` and `.bitmap` readers default to `TrustNativeChecksum = 0` paired with `DamageFallback`—verifying trailing checksums on load and transparently falling back to authoritative pack/loose objects if a sidecar file is corrupt. Audit untrusted sidecars explicitly with `policy/fsck`.

Run coordinated repack, MIDX, reachability bitmaps, commit-graph updates, and `pack-refs` through `porcelain/maintenance`:

```go
target, err := maintenance.ForRepository(repo)
if err != nil {
	return err
}
opts := maintenance.DefaultRunOptions(time.Now().UTC())
opts.Selection.Tasks = []maintenance.TaskName{
	maintenance.TaskRepack,
	maintenance.TaskMIDX,
	maintenance.TaskWriteBitmaps,
	maintenance.TaskCommitGraph,
	maintenance.TaskPackRefs,
}
_, err = maintenance.Run(ctx, target, opts)
```

---

## 5. Confined Filesystem Safety (`lib/filetree` & `lib/lockfile`)

Every on-disk brick accepts either a directory path (`Open`) or a confined `filetree.Tree` (`OpenTree`) built on two standalone primitives:

- **`lib/filetree.OpenOS`:** Uses kernel-confined relative handle traversal (`*os.Root`, `O_NOFOLLOW`, Windows reparse-point checks) on Unix and Windows; any `..` or symlink escape fails with `filetree.ErrOutsideRoot`. `PublishFile` writes temp → `fsync` → atomic rename → parent-dir sync. (`filetree.NewMem` mirrors the exact contract in memory for fault-injection tests.)
- **`lib/lockfile.Acquire`:** Implements Git's `<target>.lock` protocol (`O_CREAT|O_EXCL|O_NOFOLLOW`, bounded backoff, inode-identity verification before rename/unlink) plus stale-PID fencing (`AcquirePIDLock` for `gc.pid`). Multi-step error joins classify deterministically via `lockfile.Classify` (`OutcomeUnknown > LockHeld > StorageFailure > Canceled`).

---

## Runnable Examples & Next Steps

- [`examples/basic-init-commit-log`](../examples/basic-init-commit-log/) — Simple `git.Init`, `git.Open`, commit, and `porcelain/log`.
- [`examples/on-disk-worktrees-and-reftable`](../examples/on-disk-worktrees-and-reftable/) — `SHA-256` `reftable`, linked worktrees, branch protection, and maintenance.
- **[Compatibility & Policy](compatibility-and-policy.md)** — Layering `.gitconfig`, `safe.directory` trust, `.gitignore`/`.gitattributes`, and `fsck`.
- **[In-Memory & Custom Stores](in-memory-and-custom-stores.md)** — Swapping disk bricks for memory or custom SQL/KV storage.
