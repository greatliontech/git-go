# `git-go` Examples

Every subdirectory under `examples/` is a standalone, tested Go module (`go.mod` with zero local `replace` directives) with its own `README.md` pointing to the key files inside it.

Run any example from its directory:

```sh
cd examples/basic-init-commit-log
go run .
```

---

## 0. Start Here: Basics & Everyday Workflows

Short starter modules covering common repository tasks. Start here if you are new to `git-go` (see [Getting Started](../docs/getting-started.md), [Choosing Packages](../docs/choosing-packages.md), and [Cookbook](../docs/cookbook.md)):

- **[`basic-init-commit-log`](basic-init-commit-log/)** — Initialize and reopen an on-disk repository (`git.Init`, `git.Open`), stage and commit files (`worktree`), walk commits (`porcelain/log.Log`), and read a file at `HEAD:README.md` (`porcelain/log.Show`).
- **[`basic-branches-diff-merge`](basic-branches-diff-merge/)** — Create and switch branches (`porcelain/worktree.Switch`), compute a unified diff (`porcelain/diff.Diff`), merge back into `main` (`worktree.Merge`), and create an annotated tag (`porcelain/refs`).
- **[`basic-clone-fetch-push`](basic-clone-fetch-push/)** — Clone a bare origin into two working copies (`git.Clone`), push a branch back (`git.Copy`), and fetch remote-tracking refs (`porcelain/remotesync.Fetch`).
- **[`basic-in-memory-repo`](basic-in-memory-repo/)** — Run commits, history logs, and unified diffs with zero filesystem touch using `stores/*/mem` and `worktree.OpenTreeSession`.

---

## 1. Git Forge & Code-Hosting Backend

Server-side hosting, push quarantine, fork-network packing, bare PR merges, Git LFS servers, and online GC (guide: [Building a Git Forge](../docs/building-a-git-forge.md)):

- **[`forge-http-ssh-and-git-daemon`](forge-http-ssh-and-git-daemon/)** — Serves one bare repository over dynamic Smart HTTP (`http.go`), single-port `:22` SSH multiplexing Git, LFS, and `ssh -T` banners (`ssh.go`), and read-only `git://` TCP (`daemon.go`).
- **[`forge-push-quarantine-and-pr-refs`](forge-push-quarantine-and-pr-refs/)** — Streaming disk push quarantine (`quarantine.go`), composed `fsck`/size/SSHSIG/push-cert verdicts (`verdicts.go`), and virtual `refs/for/*` PR ref creation (`takeover.go`).
- **[`forge-cdn-bundles-and-delta-islands`](forge-cdn-bundles-and-delta-islands/)** — Fork-network Delta Islands and EWAH reachability bitmaps (`islands_and_pack.go`) paired with Protocol v2 `bundle-uri` CDN offload and `blob:none` partial clones (`bundle_server.go`).
- **[`forge-bare-pr-merge-engine`](forge-bare-pr-merge-engine/)** — Zero-worktree PR diffstats, conflict previews, ORT 3-way merges, in-memory squash/rebase, SSHSIG signing, and CAS branch landing (`merge_engine.go`).
- **[`forge-lfs-batch-tus-locks-and-ssh`](forge-lfs-batch-tus-locks-and-ssh/)** — Full Git LFS server: HTTP Batch, `Range`, `32 KiB` holdback `GET` (`http.ErrAbortHandler`-safe middleware), `tus.io`, File Locking (`http_server.go`), HMAC action minting (`auth.go`), and SSH v3 (`ssh_server.go`).
- **[`forge-online-repack-and-gc`](forge-online-repack-and-gc/)** — Zero-downtime online `object/repack` compaction, cruft packs, MIDX + bitmap refresh, and `PackPinRegistry` deferred retirement while readers stream concurrently.

---

## 2. Custom Clients, Stacked-Diff VCS, & Native Compatibility

Full `.gitconfig`/rules/policy stacks, pluggable PCRE2 and glob engines, dirty-worktree-safe in-memory rebasing, `reftable` + linked worktrees, and patch mail (guides: [Compatibility & Policy](../docs/compatibility-and-policy.md), [On-Disk Repositories](../docs/on-disk-repositories.md)):

- **[`git-cli-compatibility-stack`](git-cli-compatibility-stack/)** — Wires `.gitconfig` + conditional `includeIf` and `host.Environment` (`config_host.go`) alongside `.gitignore`, `.gitattributes`, clean/smudge filters, `policy/fsck`, `rev-parse`, and `.mailmap` (`rules_policy.go`).
- **[`pcre-grep-and-pickaxe`](pcre-grep-and-pickaxe/)** — Adapts `github.com/greatliontech/pcre-go` into `regex.NewRouter` (`pcre_adapter.go`) for PCRE2 `porcelain/grep`, commit-message search, and pickaxe diffs.
- **[`custom-glob-pathspec`](custom-glob-pathspec/)** — Adapts `github.com/greatliontech/glob` to `pattern.Matcher` / `SubtreeMatcher` / `GlobCompiler` for subtree-pruned `diff.Trees`, `syntax/pathspec`, and `syntax/refspec`.
- **[`stacked-branches-and-in-memory-rebase`](stacked-branches-and-in-memory-rebase/)** — Interactive stacked-branch rebasing, cherry-picking, and `porcelain/rerere` conflict replay inside an in-memory `OpenTreeSession` (`stack_rebase.go`).
- **[`on-disk-worktrees-and-reftable`](on-disk-worktrees-and-reftable/)** — Initializes a `SHA-256` `reftable` repository, adds/removes linked worktrees, verifies cross-worktree checked-out branch protection, and runs `porcelain/maintenance`.
- **[`patch-and-mail-workflow`](patch-and-mail-workflow/)** — Formats an RFC 2822 patch series (`porcelain/patchmail.FormatPatch`), parses headers (`ParseMailInfo`), checks whitespace (`porcelain/diff`), and applies patches via 3-way `Run`.

---

## 3. Cloud CI, Hybrid Storage, & Multi-Tenant Sandboxes

SQLite-backed hybrid repositories, O(1) tenant sandboxes over shared object pools, and clone-free blobless inspection (guides: [In-Memory & Custom Stores](../docs/in-memory-and-custom-stores.md), [Transport & Replication](../docs/transport-and-replication.md)):

- **[`hybrid-repo-assembly`](hybrid-repo-assembly/)** — Pairs disk pack/loose object stores with a transactional SQLite `reference.Store` (`sqlite_refs.go`), in-memory index, and confined checkout directory (`assembly.go`) with zero `.git` directory.
- **[`multi-tenant-agent-sandboxes`](multi-tenant-agent-sandboxes/)** — Provisions isolated concurrent sandboxes over a shared base object store (`object/multi`), `reference/namespace.Wrap` views on one `reftable` stack, and copy-on-write `TreeWorkspace` overlays.
- **[`blobless-remote-inspector`](blobless-remote-inspector/)** — Inspects a remote repository without a full clone via `blob:none` quarantined fetch, short-OID lookup, path-pruned log/diff, and on-demand `object/promisor` blob hydration (`inspector.go`).

---

## 4. Git-as-a-Database & Wire-Compatible Extensions

Orphan sidecar Merkle ledgers, custom signature envelopes, semantic 3-way JSON merging, and custom `DIRC` extensions (guides: [In-Memory & Custom Stores](../docs/in-memory-and-custom-stores.md), [Architecture](../docs/architecture.md)):

- **[`orphan-sidecar-evidence-ledger`](orphan-sidecar-evidence-ledger/)** — Stores sharded verification data under `refs/evidence/*` with `object.ModifyTree` subtree splicing and lock-free `merge.Trees` + CAS convergence (`ledger.go`).
- **[`custom-signature-and-attestations`](custom-signature-and-attestations/)** — Registers a custom armored signature envelope (`signature.NewArmorFormat`), writes `CommitSpec.ExtraHeaders`, and indexes attestations in `object/notes`.
- **[`semantic-json-merge-database`](semantic-json-merge-database/)** — Versioned MVCC JSON config store combining a custom 3-way `merge/text.Driver` (`json_driver.go`) with CAS retry loops and `reference.TransactionHook` audit trails (`database.go`).
- **[`custom-index-and-ref-topologies`](custom-index-and-ref-topologies/)** — Round-trips custom 4-byte `DIRC` extensions (`index_ext.go`) and enforces domain-specific `reference.Validator` rules over `refs/environments/*` (`ref_validator.go`).

---

## 5. Streaming Pipelines, Custom Transports, & Hash Migration

Repository-free streaming conversions, custom `transport.Carrier` schemes, and live `SHA-1 <-> SHA-256` sync (guide: [Transport & Replication](../docs/transport-and-replication.md)):

- **[`stream-fastimport-pack-bundle-archive`](stream-fastimport-pack-bundle-archive/)** — Streams `transport/fastimport` into `object/pack`, packages a v3 `transport/bundle`, and exports `.tar`/`.zip` archives without opening a `Repository`.
- **[`custom-transport-carrier`](custom-transport-carrier/)** — Implements a custom `mempipe://` `transport.Carrier` (`mempipe_carrier.go`) so unmodified `git.Clone`, `Fetch`, and `Push` run over full-duplex in-memory pipes.
- **[`sha1-sha256-bidirectional-sync`](sha1-sha256-bidirectional-sync/)** — Runs live bidirectional `SHA-1 <-> SHA-256` mirroring using `git.Copy` and a persistent `stores/object/looseidx` mapping table.
