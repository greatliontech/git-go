# Specifications

The requirements corpus is authored and compiled with Stipulator.

Start with [architecture](contracts/architecture.md) for the five-tier
toolbox architecture (Tier 0 `lib/*`: standalone non-Git building blocks;
Tier 1: pure core domains, engines, symmetric wire protocols, helper IPC,
and `repository`; Tier 2: single-mechanism `stores/*` bricks and top-level
`gitdir` on-disk `.git` layout; Tier 3: opt-in `config/*`, `policy/*`,
`syntax/*`, `rules/*`, `host`, and `porcelain/*`; Tier 4: module-root
`package git` facade) and plain-value option
contracts, then [operations](contracts/operations.md) for effects,
persistence lifetimes, ownership and failure guarantees.

## Core domains and storage realizations (Tiers 0–2)

- [Object identity](object/identity.md) and [sources](object/source.md)
  (hash-format reporting, existence checks, object reading, prefix resolution,
  enumeration, persistence, and deletion).
- Complete [in-memory object models](object/views.md) (objects, blobs, trees,
  commits, and tags) and canonical
  [builders](object/builders.md) (with composable admission validation).
- [Object stores](object/store.md), [pack interchange](object/packs.md),
  [pack writing](object/pack-writing.md),
  [directory storage](object/directory.md)
  and [collection](object/removal.md).
- [References](references/store.md) (typed reference names, direct and symbolic
  targets, hash-format reporting, lookups, scans, and transactional updates,
  with composable reference-format validation and view partitioning), optional
  [reflog history](references/reflog.md), and [files](references/files.md) and
  [reftable](references/reftable.md) realizations.
- [Repository assembly](repository/assembly.md) (`repository`),
  [directory layout, opening, and initialization](repository/directory.md)
  (`gitdir`), [configuration](repository/configuration.md) (`config/*`) and
  [host environment, trust, and external program execution](repository/host.md)
  (`host`).

## Engines, protocols, rules, and porcelain (Tiers 1–3)

- [Commit walks](revisions/walk.md) (peeling, commit traversal, ancestry checks,
  merge bases, and parent-override overlays),
  [ancestry](revisions/ancestry.md) and
  [revision expressions](revisions/expressions.md) (parsing, evaluation, and
  typed revision resolution).
- [Tree and content comparison](trees/compare.md) (`diff`, `diff/content`),
  [rename detection](trees/detection.md) (`diff`),
  [path selection](trees/pathspec.md) (`syntax/pathspec`),
  [line differences](trees/lines.md) (`diff/lines`) and
  [patch representations](trees/patches.md) (`diff/patch`).
- [Worktrees](worktree/worktree.md) (`1 Repository : 0..N Worktrees`,
  filesystem and in-memory tree workspaces),
  [file trees](worktree/filesystem.md), [indexes](worktree/index.md),
  [status](worktree/status.md) and [checkout](worktree/checkout.md).
- [Content merging](merge/content.md), [tree merging](merge/trees.md)
  (three-way tree merges, commit merges, cherry-pick, and revert),
  [commit creation](merge/commit.md) and
  [sequence operations](merge/sequence.md).
- [Transport clients](transport/clients.md) (remote peer sessions),
  [remotes and refspecs](transport/remotes.md),
  [upload serving](transport/upload.md) and
  [receive serving](transport/receive.md).
- [Porcelain compositions](porcelain/compositions.md),
  [stash](porcelain/stash.md) and [LFS](lfs/pointers.md).
- [Conformance](contracts/conformance.md).

## Providers and supporting operations

| Capability | Contracts and supplied realizations |
|---|---|
| Reference values, transactions and history | [Storage](references/store.md), [reflog](references/reflog.md), files, reftable and memory; [repository admission](repository/assembly.md#changing-references) across mutation entrances |
| Object interpretation and integrity | [Views and links](object/views.md), [signatures](object/signatures.md), [hash translation](object/translation.md), [integrity](porcelain/integrity.md) |
| Physical acceleration and retention | [Commit graphs](revisions/commit-graph.md), [bitmaps](revisions/bitmaps.md), [object walks](revisions/objects.md), [pack writing](object/pack-writing.md), [directory indexes](object/directory.md), [maintenance](porcelain/maintenance.md) |
| Working state and native persistence | [Index file](worktree/index-file.md), [index changes](worktree/index-changes.md), [directory worktrees](worktree/directory.md), [operation state](merge/worktree.md), [state files](merge/state-files.md) |
| Rules, conversions and matching | [Ignore/attributes](worktree/rules.md), [pipelines](worktree/filters.md), [matching providers](contracts/regex.md), [mailmap](porcelain/mailmap.md) |
| Communication and authentication | [Protocol](transport/protocol.md), [carriers](transport/carriers.md), [credentials](transport/credentials.md), [helpers](transport/helpers.md), [fast import/export](transport/fast-import.md), [static transports](transport/static.md) |
| Nested and large content | [Submodules](worktree/submodules.md), [LFS payloads/locks](lfs/pointers.md), [LFS transfer](lfs/transfer.md) |
| Editing and recorded resolutions | [Patch/mail workflows](porcelain/patches.md), [rerere](porcelain/rerere.md), [notes](porcelain/notes.md), [replacements](porcelain/replace.md) |
| Queries and archives | [Blame/describe](porcelain/blame.md), [bisection](porcelain/bisect.md), [grep](porcelain/grep.md), [archive](porcelain/archive.md), [remote archive](transport/archive.md) |

## Conformance and evidence

[Conformance](contracts/conformance.md) governs oracle/build selection
and evidence. Optional matching, codec and cryptographic providers
remain independent of the core dependency set, with capability checks
and external-substitution evidence.

[Performance evidence](contracts/conformance.md#performance-evidence) uses
standard Go benchmarks, `benchstat` statistical comparisons, and
`go tool pprof` CPU/allocation diagnostics, with explicit workload, provenance,
comparison and resource-accounting boundaries.
