# Choosing Packages

Many Git concepts in `git-go` appear in **two places**: a high-level `porcelain/*` package (for CLI-like repository tasks) and a lower-level core package (for bare stores, streaming pipelines, or custom assembly). This page explains how the layers relate from a **caller's** perspective so you know which package to import immediately.

---

## The Caller's Mental Model

Think of `git-go` as five practical layers—you only drop to a lower layer when you need finer control:

1. **Acquire & replicate (`git`):** Six root functions (`Init`, `Open`, `Discover`, `Clone`, `CloneInto`, `Copy`) to get a `*repository.Repository` or mirror between endpoints.
2. **Everyday repo & worktree workflows (`porcelain/*` + `worktree`):**
   - `worktree.Worktree` owns the core working-tree mutations: `Status`, `Add`, `Commit`, `Checkout`, `Merge`, `SquashMerge`, `Rebase`, `CherryPick`, `Revert`.
   - `porcelain/*` wraps `repository` / `worktree` with high-level command semantics: `log`, `diff`, `refs`, `worktree` (`Switch`, `Restore`, `MovePaths`, `Clean`, patch hunks), `stash`, `grep`, `blame`, `bisect`, `describe`, `notes`, `replace`, `rerere`, `patchmail`, `archive`, `maintenance`, `submodule`, `remotesync`, `clone`, `remote`, `lfs`.
3. **Bare engines & wire codecs (`object/*`, `reference/*`, `index/*`, `revision/*`, `diff/*`, `merge/*`, `transport/*`, `lfs/*`):**
   Pure, filesystem-free building blocks operating directly on narrow interfaces (`object.Reader`, `reference.Store`, `object.Tree`, `io.Reader`). Use these when building a Git forge, bare PR merge service, streaming pack/bundle pipeline, or custom storage layer.
4. **Storage bricks & `.git` layout (`stores/*`, `gitdir`, `repository`):**
   Pick `stores/*/mem` for zero-disk execution, `stores/*/{loose,pack,files,reftable,file,fs}` for individual disk bricks, `gitdir` for low-level `.git` layout/worktree inspection, and `repository.New` to bind any custom `object.Store` + `reference.Store`.
5. **Opt-in native Git compatibility (`config/*`, `policy/*`, `rules/*`, `syntax/*`, `host`):**
   Wire `.gitconfig` loading, `check-ref-format`/`fsck` admission checks, `.gitignore`/`.gitattributes`/filters, `rev-parse`/pathspec/refspec parsers, or ambient OS `host.Environment` explicitly when your app wants native CLI rules.

---

## Which Package Do I Import?

Use this table whenever two packages sound similar:

| Task | Use the high-level package when... | Drop to the lower-level package when... |
| :--- | :--- | :--- |
| **Open / init a repo** | **`git`** (`Init`, `Open`, `Discover`, `Clone`) — standard on-disk repo with hermetic defaults. | **`gitdir`** — you need individual store bricks (`OpenObjects`, `OpenReferences`), `MigrateRefFormat`, or custom layout inspection. **`repository.New`** — you are assembling in-memory or custom SQL/KV stores. |
| **Commit history & inspect objects** | **`porcelain/log`** (`Log`, `OpenStream`, `Show`, `RevListCount`) — want commit metadata, `"HEAD:path"` blob reads, `-L` line ranges, decorations, or diffs per commit. | **`revision`** (`Walk`, `MergeBasesMany`, `AheadBehind`, `IsAncestor`, `LookupTreePath`, `WalkObjects`) — want raw graph walks, merge-base queries, or filtered object walks directly on an `object.Reader`. |
| **Diff trees, commits, or worktree** | **`porcelain/diff`** (`Diff`, `NoIndex`, `CheckWhitespace`) — want unified patches (`IncludePatch`), diffstats (`IncludeStat`), revision operands (`"main"`, `"feature"`), or index/worktree diffs. | **`diff`** + **`diff/content`** + **`diff/patch`** — want streaming tree diffs (`diff.WalkTrees`), custom rename detection (`content.RunPipeline`), or raw patch parsing/3-way apply over bare trees. |
| **Branches & tags** | **`porcelain/refs`** (`CreateBranch`, `DeleteBranch`, `RenameBranch`, `CreateTag`, `ListReferences`) — want standard branch/tag workflows, tracking metadata, or sorted listings. | **`reference`** (`Resolve`, `Apply`, `Batch`) — want atomic compare-and-swap (`ExpectID`, `ExpectNoRef`) over arbitrary ref namespaces (`refs/pulls/*`, `refs/evidence/*`). |
| **Stage, commit, status, merge, rebase, cherry-pick, revert** | **`worktree`** (`Status`, `Add`, `Commit`, `Checkout`, `Merge`, `SquashMerge`, `Rebase`, `CherryPick`, `Revert`) — core working-tree operations on a `*worktree.Worktree` or in-memory `OpenTreeSession`. | **`index`**, **`merge`**, **`object`**, **`reference`** — bare, index-free, or custom-workspace assembly. |
| **Switch branches, restore/reset files, clean, patch hunks** | **`porcelain/worktree`** (`Switch`, `Restore`, `Reset`, `MovePaths`, `RemovePaths`, `Clean`, `AddPatch`) — branch-creating `Switch`, path move/remove, interactive hunk staging, and untracked cleanup layered over `worktree`. | **`worktree`** (`Checkout`, `PartialStage`) + **`diff/patch`** — direct low-level checkout or patch application. |
| **3-way merge** | **`worktree`** (`wt.Merge`, `wt.SquashMerge`, `wt.Rebase`) — merging inside an active working tree or in-memory `OpenTreeSession`. | **`merge`** (`merge.Trees`, `merge.Commits`, `merge.RunStrategies`) + **`merge/text`** — zero-worktree bare PR mergeability checks, custom 3-way file merge drivers, or index-free server merges. |
| **Clone, fetch, push, mirror** | **`git.Clone`** / **`git.CloneInto`** / **`git.Copy`** — one-call clone or symmetric mirror (including `SHA-1 <-> SHA-256`). **`porcelain/remotesync`** — multi-remote `Fetch`, `Pull`, `Push` with tracking/hooks. | **`porcelain/remote`** — explicit `ExecuteFetch` / `ExecutePush` / `Backfill` over custom stores. **`transport`** (+ `transport/ssh`) — repository-free `Dial`/`Peer`, custom `Carrier`, or server handlers (`ServeUploadPack`, `ServeReceivePack`, `NewDynamicHTTPHandler`). |
| **Blame, bisect, describe** | **`porcelain/blame`**, **`porcelain/bisect`**, **`porcelain/describe`** — worktree-aware blame (including uncommitted edits and clean filters), stateful bisect sessions, or `--dirty` describe. | **`revision/blame`**, **`revision/bisect`**, **`revision/describe`** — pure graph/commit-only execution with zero worktree or state-file dependencies. |
| **Notes & replace refs** | **`porcelain/notes`**, **`porcelain/replace`** — CLI-like `Add`/`Append`/`Show`/`Merge` notes or `--graft` replace creation. | **`object/notes`**, **`object/replace`** — low-level policy-driven fanout notes tree codec or read-side `replace.NewReader` decorator. |
| **Archives (`.tar` / `.zip`)** | **`porcelain/archive`** — honors `.gitattributes` (`export-ignore`, `export-subst`). | **`transport/archive`** — pure streaming tar/zip tree encoder or `upload-archive` wire protocol. |
| **Git LFS** | **`porcelain/lfs`** — Git-integrated pointer scanning (`ScanReachablePointers`), `FetchPayloads`, `UploadBeforePush`, `CopyPayloads`, clean/smudge filter-process handlers, push verdicts, and `Prune`. | **`lfs`** + **`lfs/http`** + **`lfs/ssh`** + **`stores/lfs/*`** — standalone LFS pointer codec or building an HTTP/SSH Git LFS server. |
| **Repack & GC** | **`porcelain/maintenance`** — coordinated multi-task maintenance (`repack`, `gc`, `commit-graph`, `midx`, `bitmap`, `pack-refs`). | **`object/repack`** + **`object/gc`** + **`stores/object/pack`** — custom online forge compaction with `PackPinRegistry` deferred pack retirement and delta islands. |
| **Submodules** | **`porcelain/submodule`** — `Add`, `Init`, `Sync`, `Update`, `Absorb`, `Deinit`, `Move`, `Remove`. | **`rules/submodule`** — lossless `.gitmodules` parser/editor and URL/path safety checks. |

---

## Three Quick Rules of Thumb

1. **Building an app that manipulates repos like a user?** Start with `git` + `worktree` + `porcelain/*`. You rarely need to touch codecs or `stores/*` directly.
2. **Building a forge, bare server, CI engine, or custom database?** Start with `object`, `reference`, `merge`, `diff`, `revision`, `transport`, and `stores/*`—they operate directly on bare stores with zero working trees.
3. **Need native Git CLI fidelity (`.gitconfig`, `.gitignore`, `.gitattributes`, `fsck`, `rev-parse`)?** Layer `config/*`, `policy/*`, `rules/*`, `syntax/*`, and `host` explicitly at the edge of your program.

For short copy-pasteable recipes across all everyday tasks, continue to the **[Cookbook](cookbook.md)**. For the full 129-package map, see the **[Package Directory](packages.md)**.
