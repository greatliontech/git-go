# Package Directory

`git-go` comprises **129 public Go packages** organized by domain below. For how to pick between overlapping high-level and low-level packages, start with [Choosing Packages](choosing-packages.md); for the architectural dependency rules behind the `Tier` column, see [Architecture](architecture.md).

> [!TIP]
> Most packages use the last segment of their import path as their Go `package` clause. The two exceptions are the **module root `github.com/greatliontech/git-go`** (`package git`) and **storage bricks under `stores/<domain>/<backend>`**, which use collision-free names (`objmem`, `objpack`, `reffiles`, `refreftable`, `idxfile`, `idxmem`, `lfsfs`, `lfsmem`, `credfile`, `wtfs`) so you can compose multiple domains in one file without manual import aliases.

---

## 1. Entry Points, Repositories, & Worktrees (`4` packages)

| Import Path | Clause | Tier | Purpose & Key Entry Points |
| :--- | :--- | :---: | :--- |
| `.` (`github.com/greatliontech/git-go`) | `git` | 4 | Six-verb acquisition & replication facade: `Init`, `Discover`, `Open`, `Clone`, `CloneInto`, `Copy`. |
| `repository` | `repository` | 1 | Store-agnostic `Repository` coordinator (`New`, `NewContext`, `Close`), checked-out branch protection, `ProviderRegistry`, and GC roots. |
| `worktree` | `worktree` | 1 | Core working-tree session (`Status`, `Add`, `Commit`, `Checkout`, `Merge`, `SquashMerge`, `Rebase`, `CherryPick`, `Revert`, `CaptureStash`), `Workspace`, `TreeWorkspace`, `OpenTreeSession`. |
| `gitdir` | `gitdir` | 2 | Physical `.git` discovery (`Discover`), `Layout`, `Init`, `Open`, `OpenObjects`, `OpenReferences`, `OpenIndex`, linked worktrees, and `MigrateRefFormat`. |

---

## 2. Everyday Porcelain Workflows (`20` packages)

High-level command compositions accepting explicit `*repository.Repository`, `*worktree.Worktree`, or store targets without ambient `.gitconfig` or OS globals.

| Import Path | Clause | Tier | Purpose & Key Entry Points |
| :--- | :--- | :---: | :--- |
| `porcelain/log` | `log` | 3 | Commit history (`Log`, `OpenStream`), object/blob inspection (`Show`), `-L` line ranges, `RevListCount`, `DiskUsage`, `LastModified`. |
| `porcelain/diff` | `diff` | 3 | Commit/tree/index/worktree `Diff` (stat + unified patch), `--no-index` (`NoIndex`), and `--check` (`CheckWhitespace`). |
| `porcelain/refs` | `refs` | 3 | Branch (`CreateBranch`, `DeleteBranch`, `RenameBranch`, `CopyBranch`, `SetBranchUpstream`), tag (`CreateTag`, `DeleteTag`), and sorted `ListReferences`. |
| `porcelain/worktree` | `worktree` | 3 | `Switch`, `Restore`, `Reset`, `MovePaths`, `RemovePaths`, `Clean`, and interactive hunk `AddPatch`/`ResetPatch`/`CommitPatch`. |
| `porcelain/stash` | `stash` | 3 | Stash stack `Push`, `List`, `Apply`, `Pop`, `Drop`, `Clear`, and `Branch`. |
| `porcelain/grep` | `grep` | 3 | Concurrent `Search` and `OpenStream` across trees, index snapshots, and workspaces with boolean `And`/`Or`/`Not` expressions. |
| `porcelain/blame` | `blame` | 3 | Worktree-aware and bare-repository line attribution (`Worktree`, `OpenWorktree`) with uncommitted-edits and clean-filter support. |
| `porcelain/clone` | `clone` | 3 | Store-agnostic `Populate` (`ForRepository`, `ForWorktree`, `FromStores`) and directory `Clone` with alternates, `bundle-uri`, sparse-checkout, and submodules. |
| `porcelain/remotesync` | `remotesync` | 3 | Multi-remote `Fetch`, `Pull`, and `Push` with tracking metadata and pre-push hooks. |
| `porcelain/remote` | `remote` | 3 | Store/peer `ExecuteFetch`, `ExecutePush`, symmetric cross-hash `Copy` (`FromStores`/`ToStores`/`FromDir`/`ToDir`), and promisor `Backfill`. |
| `porcelain/maintenance` | `maintenance` | 3 | Coordinated `repack`, `gc`, `commit-graph`, `midx`, `bitmap`, `prefetch`, `pack-refs`, `WriteLostFound`, and `Repair`. |
| `porcelain/archive` | `archive` | 3 | `.gitattributes`-aware (`export-ignore`, `export-subst`) `.tar` and `.zip` archive generation. |
| `porcelain/bisect` | `bisect` | 3 | Stateful worktree bisection (`Start`, `Good`, `Bad`, `Skip`, `Log`, `Replay`, `Run`, `Reset`). |
| `porcelain/describe` | `describe` | 3 | Nearest-tag description (`Status`, `Worktree` with `--dirty` / `--broken`). |
| `porcelain/lfs` | `lfs` | 3 | Git-integrated LFS clean/smudge filter-process handlers (`NewFilterProcessHandler`), `FetchPayloads`, `UploadBeforePush`, `CopyPayloads`, push verdicts, and `ScanReachablePointers`/`Prune`. |
| `porcelain/notes` | `notes` | 3 | `refs/notes/*` `List`, `Show`, `Add`, `Append`, `Copy`, `Remove`, `Prune`, and 5-strategy `Merge`. |
| `porcelain/patchmail` | `patchmail` | 3 | RFC 2822 `FormatPatch`, `ParseMailInfo` header decoding, `SplitMbox`/`SplitMaildir`, and 3-way `Run`/`Continue`/`Abort`. |
| `porcelain/replace` | `replace` | 3 | `refs/replace/*` `Create`, `Delete`, `List`, `--graft`, and graft-file conversion. |
| `porcelain/rerere` | `rerere` | 3 | Conflict normalization, preimage/postimage recording (`NewRecorder`, `RecordWorktree`), `Status`, `Remaining`, `Diff`, `Clear`, `Forget`, and `Store.Expire`. |
| `porcelain/submodule` | `submodule` | 3 | Submodule `Status`, `Summary`, `Add`, `Init`, `Sync`, `Update`, `Absorb`, `Deinit`, `Move`, and `Remove`. |

---

## 3. Core Objects, References, & Index (`24` packages)

| Import Path | Clause | Tier | Purpose & Key Entry Points |
| :--- | :--- | :---: | :--- |
| `object` | `object` | 1 | `ID`, `Format` (`SHA1`, `SHA256`), `Blob`, `Tree`, `Commit`, `Tag`, `Store` capabilities, `ModifyTree` (`NewSubtreeEdit`), `PutPaths`, `CollectPersistBatch`, `WrapValidator`, `UnwrapAs`. |
| `object/loose` | `loose` | 1 | Loose-object `<kind> <size>\x00` + zlib header/payload streaming codec. |
| `object/delta` | `delta` | 1 | Binary delta instruction codec, hash-indexed binary delta encoding, and windowed `Search` compression. |
| `object/pack` | `pack` | 1 | Pack v2/v3 streaming reader/writer (`OpenWriter`, `Ingest`, `Recover`), `.idx`/`.rev`/`.mtimes` codecs, `PackStreamPublisher`, `ChunkSource`. |
| `object/pack/island` | `island` | 1 | Fork-network delta-island rule compilation (`Compile`), `IslandMarks`, and `Classifier`. |
| `object/midx` | `midx` | 1 | Multi-pack-index (`.midx` v1/v2) and reverse-index (`.rev`) views, chain composition, and writers. |
| `object/multi` | `multi` | 1 | Ordered read-only `Union`, writable composite `Store` (pack + loose + alternates), and `StagingOverlay`. |
| `object/gc` | `gc` | 1 | Store-agnostic reachability closure, mark-and-sweep pruning, cruft-pack expiration, and `RootSource` composition. |
| `object/repack` | `repack` | 1 | Store-agnostic pack/loose/MIDX compaction, geometric/all-into-one selection, cruft generation, and `UnwrapAs`. |
| `object/notes` | `notes` | 1 | Policy-driven 2-hex-digit fanout `refs/notes/*` tree codec with untouched subtree reuse. |
| `object/promisor` | `promisor` | 1 | Partial-clone `.promisor` sidecars, promised-object seams, and lazy backfill `WrapStore`/`NewReader`. |
| `object/shallow` | `shallow` | 1 | Shallow-boundary and graft codecs, `Store` seam, and parent-override `WrapReader`. |
| `object/replace` | `replace` | 1 | Immutable `refs/replace/*` replacement `Map` and capability-safe `NewReader`. |
| `object/signature` | `signature` | 1 | OpenPGP, X.509/CMS, SSHSIG, and custom (`NewArmorFormat`) signature splitting, `Signer`, `Verifier`, `MuxVerifier`. |
| `object/signature/sshsig` | `sshsig` | 1 | Pure-Go OpenSSH `SSHSIG` v1 codec, `allowed_signers` matcher, and in-process `NewSigner` / `NewVerifier`. |
| `object/translate` | `translate` | 1 | Streaming `SHA-1 <-> SHA-256` conversion, `loose-object-idx` codec, bidirectional `MappingTable`/`MemoryTable`, and `OpenTranslatingStore`. |
| `reference` | `reference` | 1 | `Name`, `Value`, CAS `Update`/`Batch`, `Store` capabilities, `Resolve`, `Apply`, `PlanBatch`, `WrapValidator`, `TransactionHook`, `UnwrapAs`. |
| `reference/files` | `files` | 1 | Loose-ref and `packed-refs` codecs, sorted snapshot lookup/merge engine, and layout predicates. |
| `reference/reftable` | `reftable` | 1 | Binary `reftable` (`.ref` v1/v2) codecs, `tables.list` stack merging, `StackStore`, and geometric compaction. |
| `reference/reflog` | `reflog` | 1 | Reflog wire codec, optional `Reader`/`BatchUpdater`/`Deleter` capabilities, and `HistoryPolicy`. |
| `reference/namespace` | `namespace` | 1 | Multi-tenant `refs/namespaces/<ns>/` confinement decorator (`Wrap`) omitting `StoreUnwrapper`. |
| `reference/partition` | `partition` | 1 | Store-agnostic router (`New`) splitting per-worktree private refs from shared repository refs. |
| `index` | `index` | 1 | Pure staging & conflict model (`Index`, `Entry`, `Stage`, `CacheTree`), `BuildTree`, `SetBatch`, `WrapSparse`, `WrapValidator`, `UnwrapAs`. |
| `index/dirc` | `dirc` | 1 | Binary `DIRC` v2/v3/v4 + `sharedindex` split-index codecs, standard extensions (`TREE`, `REUC`, `sdir`, `UNTR`, `FSMN`, `EOIE`, `IEOT`), and custom 4-byte extensions. |

---

## 4. Revision Graph, Diff, & Merge Engines (`14` packages)

| Import Path | Clause | Tier | Purpose & Key Entry Points |
| :--- | :--- | :---: | :--- |
| `revision` | `revision` | 1 | Commit `Walk`/`WalkSeq`, `WalkObjects`/`WalkObjectsSeq`, `MergeBasesMany`, `AheadBehind`, `IsAncestor`, `LookupTreePath`, `ParseFilterSpec`. |
| `revision/commitgraph` | `commitgraph` | 1 | Commit-graph v1 single-file & split-chain codecs, MurmurHash3 changed-path Bloom filters, and `GraphAccelerator`. |
| `revision/bitmap` | `bitmap` | 1 | Reachability `.bitmap` v1 codec, EWAH bitmaps, `ComputeReachability`, inventory-bound `Family`, and `ObjectReachabilityAccelerator`. |
| `revision/describe` | `describe` | 1 | Pure nearest-tag commit and blob naming (`Describe`, `DescribeBlob`). |
| `revision/bisect` | `bisect` | 1 | Pure graph bisection weighting, halfway selection, and skip-away rotation. |
| `revision/blame` | `blame` | 1 | Pure line-level attribution (`Blame`) with split/move/copy detection and Bloom-filter skipping. |
| `diff` | `diff` | 1 | Tree comparison (`Trees`, `WalkTrees`), `ContentSource`, break/rename/copy `Detect`, and `MatcherSelector` subtree pruning. |
| `diff/lines` | `lines` | 1 | Line tokenization, Myers, Minimal, Patience, and Histogram algorithms, plus compaction/indent heuristics. |
| `diff/content` | `content` | 1 | Blob/byte comparison, binary detection, diffstat/numstat/shortstat/dirstat, `RunPipeline`, and `-S`/`-G` pickaxe. |
| `diff/patch` | `patch` | 1 | Unified, Git extended, and base85/delta binary patch formatting, parsing, and 1-way / 3-way `Apply`. |
| `merge` | `merge` | 1 | ORT 3-way `Trees` & `Commits` (recursive virtual bases + rename matching), `RunStrategies`, and `Sequencer`. |
| `merge/text` | `text` | 1 | Pure 3-way text merge (`Merge`), `diff3`/`zdiff3` conflict markers, `LineDriver`, and custom `Driver` selectors. |
| `merge/statefiles` | `statefiles` | 1 | Codecs and `StateTree` I/O for merge, rebase, cherry-pick, revert, `am`, bisect, and notes-merge state files. |
| `worktree/filterproto` | `filterproto` | 1 | Version 2 pkt-line long-running clean/smudge content-filter client and server protocol. |

---

## 5. Transport, Wire Framing, Credentials, & Git LFS (`14` packages)

| Import Path | Clause | Tier | Purpose & Key Entry Points |
| :--- | :--- | :---: | :--- |
| `transport` | `transport` | 1 | Protocol v0/v1/v2 client (`Dial`, `Fetch`, `Push`) and server (`ServeUploadPack`, `ServeReceivePack`, `NewDynamicHTTPHandler`, `ServeGitTCP`, `ServeSSH`), `QuarantineSession`, `ComposePushVerdicts`, `PushTakeover`, custom `Carrier`. |
| `transport/ssh` | `ssh` | 1 | In-process `x/crypto/ssh` client carrier, `AgentSigners`, host-key/CA verifiers, and `:22` Forge `ServeConn`. |
| `transport/bundle` | `bundle` | 1 | Bundle v2/v3 codecs, streaming `WriteBundle`/`OpenWriteStream`/`Unbundle`, and Protocol v2 `bundle-uri`. |
| `transport/archive` | `archive` | 1 | Streaming `ustar`/PAX `.tar` and `.zip`/Zip64 tree encoders (`Generate`) and `upload-archive` protocol. |
| `transport/fastimport` | `fastimport` | 1 | Streaming `fast-import` consumer (`Import`) and `fast-export` producer (`Export`). |
| `transport/remotehelper` | `remotehelper` | 1 | Line-oriented `git-remote-<helper>` codecs, `import`/`export` bridge, and client carrier adapter. |
| `transport/static` | `static` | 1 | Dumb HTTP `info/refs` and `objects/info/packs` codecs, pack-walk fetcher, and WebDAV push client. |
| `transport/urlpolicy` | `urlpolicy` | 1 | Scheme/redirect URL admission (`Policy`, `PolicyFunc`), provenance tracking, and secret-redacting errors. |
| `pktline` | `pktline` | 1 | 4-hex pkt-line reader/writer, sideband-64k mux/demux, wire `Limits`, and idle deadlines. |
| `credential` | `credential` | 1 | Secret-redacting `Credential`, exact `(scheme, host, port)` `Destination`, `.netrc` & helper codecs, `SSHAlgorithmSigner`. |
| `lfs` | `lfs` | 1 | LFS pointer codec, `PayloadStore` / `RangePayloadReader` / `TusUploadStore` / `LockStore` contracts, clean/smudge filters. |
| `lfs/http` | `http` | 1 | LFS Batch API, single-pass `32 KiB` holdback `GET` + `Range`, `tus.io` 1.0.0 resumable uploads, and File Locking client/server (`NewServer`, `NewLockServer`). |
| `lfs/ssh` | `ssh` | 1 | `git-lfs-authenticate` JSON and pkt-line v3 pure-SSH transfer & lock client/server (`ServeTransfer`). |
| `lfs/agent` | `agent` | 1 | Line-delimited JSON standalone & custom transfer agent protocol (`RunBatch`, `Serve`). |

---

## 6. Storage Bricks (`16` packages)

| Import Path | Clause | Tier | Purpose & Key Entry Points |
| :--- | :--- | :---: | :--- |
| `stores/object/mem` | `objmem` | 2 | Concurrency-safe in-memory `object.Store` and `object.Deleter` (`New`). |
| `stores/object/loose` | `objloose` | 2 | Fanout `objects/00..ff/` loose-object brick (`Open`, `OpenTree`). |
| `stores/object/pack` | `objpack` | 2 | Packfile directory brick (`Open`, `OpenTree`, `NewPackPinRegistry`, `StoredEntrySource`, `ChunkSource`). |
| `stores/object/midx` | `objmidx` | 2 | Lock-free cached `.midx` + bitmap accelerator brick (`Open`, `OpenTree`, `WriteActiveBitmap`). |
| `stores/object/commitgraph` | `objcommitgraph` | 2 | Lock-free cached `commit-graph` v1 read/write brick (`Open`, `OpenTree`). |
| `stores/object/looseidx` | `objlooseidx` | 2 | File-backed `loose-object-idx` cross-hash mapping `Table` brick (`Open`, `OpenTree`). |
| `stores/object/shallow` | `objshallow` | 2 | Lockfile-coordinated `.git/shallow` boundary brick (`Open`, `OpenTree`). |
| `stores/reference/mem` | `refmem` | 2 | Wait-free snapshot in-memory `reference.Store` & reflog brick (`New`). |
| `stores/reference/files` | `reffiles` | 2 | Loose refs + `packed-refs` + `logs/` brick (`Open`, `OpenTree`). |
| `stores/reference/reftable` | `refreftable` | 2 | `reftable/` table-stack `reference.Store` & reflog brick (`Open`, `OpenTree`). |
| `stores/index/mem` | `idxmem` | 2 | Concurrency-safe in-memory `index.Store` brick (`New`). |
| `stores/index/file` | `idxfile` | 2 | Lockfile-coordinated `DIRC` + `sharedindex.<hex>` split-index brick (`Open`, `OpenTree`). |
| `stores/worktree/fs` | `wtfs` | 2 | Confined OS directory `worktree.Workspace` brick (`Open`, `OpenTree`). |
| `stores/lfs/mem` | `lfsmem` | 2 | In-memory LFS `PayloadStore`, `RangePayloadReader`, `TusUploadStore`, and `LockStore`. |
| `stores/lfs/fs` | `lfsfs` | 2 | Confined `lfs/objects` payload store, disk `TusStore`, sharded lock store, and `NewStandaloneFactory`. |
| `stores/credential/file` | `credfile` | 2 | Lockfile-backed `.git-credentials` store brick (`Open`, `OpenTree`). |

---

## 7. Opt-In Config, Policies, Rules, Syntax, & Host (`21` packages)

| Import Path | Clause | Tier | Purpose & Key Entry Points |
| :--- | :--- | :---: | :--- |
| `config` | `config` | 3 | Pure INI parser, layout-preserving editor, `include`/`includeIf` expander, `url.*.insteadOf` matcher, and ordered `View`. |
| `config/file` | `file` | 3 | File/blob loaders, `LikeGitProfile` / `IsolatedProfile`, `LoadProtectedView`, `LoadRepositoryView`, and atomic file `Editor`. |
| `config/settings` | `settings` | 3 | Pure typed configuration value models and enum parsers (`BranchSettings`, `RemoteSummary`, `AutoRebasePolicy`, `ParsePushDefaultMode`). |
| `config/stores` | `stores` | 3 | Translates `*config.View` + `host.Environment` into `gitdir`, store brick, hook, and maintenance options. |
| `config/repo` | `repo` | 3 | Translates identity (`LikeGitIdentityResolver`), EOL, diff/grep/patch, object/pack/gc, reference, merge, and submodule keys. |
| `config/remote` | `remote` | 3 | Translates `remote.*`, `http.*`, `credential.*`, `protocol.*`, SSH agent/key providers, and server hooks. |
| `config/lfs` | `lfs` | 3 | Translates `.gitconfig` + `.lfsconfig` settings into `lfs`, `lfs/http`, `lfs/ssh`, and agent options. |
| `host` | `host` | 3 | Explicit `Environment` snapshots, `LikeGitOwnershipTrust`, SSH/editor shell splitting, Windows named pipes, and `ProgramAuthorizer`/`ProgramRunner`. |
| `policy/refpolicy` | `refpolicy` | 3 | `check-ref-format` lexical rules (`ParseName`, `IsValidRefName`, `IsRootName`) and `reference.Validator` profiles. |
| `policy/objpolicy` | `objpolicy` | 3 | Raw object structural/tree-path checks (`GitDefaultOptions`, `StrictFsckOptions`) and `WrapStore` decorator. |
| `policy/fsck` | `fsck` | 3 | Full `Check` / `CheckRepository`, scoped quarantine `CheckObjects`, `VerifyRefs`, and `IndexEntryValidator`. |
| `rules/gitignore` | `gitignore` | 3 | Multi-source `.gitignore` `Matcher` implementing `worktree.Ignore` with optional frame caching. |
| `rules/attr` | `attr` | 3 | Four-state `.gitattributes` & `[attr]` macro `RuleSet` (`CheckAttrs`, `Query`). |
| `rules/filter` | `filter` | 3 | Streaming clean/smudge `Converter` (`worktree.Filter`), CRLF/EOL, `working-tree-encoding`, and `$Id$`. |
| `rules/driver` | `driver` | 3 | 17 built-in language diff drivers (plus `"default"`), `textconv`, and attribute-driven `diff/content.ProfileResolver`. |
| `rules/mailmap` | `mailmap` | 3 | `.mailmap` parser and ordered author/committer identity canonicalizer. |
| `rules/submodule` | `submodule` | 3 | Lossless `.gitmodules` parser/editor, URL/path safety checks, and `.git/modules/<name>` layout rules. |
| `syntax/revparse` | `revparse` | 3 | `HEAD~2^{tree}`, `@{u}`, `:/text`, `A..B`, `A...B` parser (`ParseWithOptions`) and evaluator (`ResolveObject`, `ResolveRange`). |
| `syntax/gitdate` | `gitdate` | 3 | ISO-8601, RFC-2822, raw `<sec> <tz>`, approximate date (`ParseDate`, `ParseApproxidate`), and expiry-cutoff parsers. |
| `syntax/refspec` | `refspec` | 3 | Fetch/push `Spec` parser, negative `^` refspecs, and remote destination mapping. |
| `syntax/pathspec` | `pathspec` | 3 | Programmatic and CLI `:(glob,icase,attr:...,exclude)` pathspec parser compiling into `diff.Selector`. |

---

## 8. Pattern/Regex Seams & Standalone Primitives (`16` packages)

| Import Path | Clause | Tier | Purpose & Key Entry Points |
| :--- | :--- | :---: | :--- |
| `pattern` | `pattern` | 1 | Narrow `Matcher`, directory-pruning `SubtreeMatcher`, and `GlobCompiler` contracts. |
| `pattern/wildmatch` | `wildmatch` | 1 | Byte-level shell wildcard compiler (`Compile`, `Compiler`) implementing `pattern.Matcher` and `SubtreeMatcher`. |
| `regex` | `regex` | 1 | Pluggable regular-expression and fixed-byte `Compiler` / `Dialect` contract and multi-dialect `NewRouter`. |
| `regex/stdlib` | `stdlib` | 1 | Go standard-library `regexp` (RE2) provider for `regex.Compiler` (`NewCompiler`, POSIX/extended modes). |
| `lib/opt` | `opt` | 0 | Zero-allocation comparable optionals (`Val[T]`, `Of`, `Unset`) and tri-state overrides (`Toggle`, `ToggleOf`). |
| `lib/ewah` | `ewah` | 0 | 64-bit word-aligned Enhanced Word-Aligned Hybrid (EWAH) compressed bitmaps. |
| `lib/zlibstream` | `zlibstream` | 0 | Non-overreading single-stream RFC 1950 zlib `Reader` and pooled `Writer`. |
| `lib/varint` | `varint` | 0 | Bijective 7-bit continuation variable-width `uint64` offset/size encoding and base-128 varints. |
| `lib/base85` | `base85` | 0 | Git 85-character binary-patch payload encoding and length-prefixed line framing. |
| `lib/quote` | `quote` | 0 | C-style path quoting/unquoting, POSIX shell single-quote escaping, and BRE literal escaping. |
| `lib/whitespace` | `whitespace` | 0 | Whitespace rule specification parsing, per-line/EOF violation detection, and fixing. |
| `lib/check` | `check` | 0 | Domain-agnostic diagnostic `ID`, `Severity`, check catalogs, and severity override `Policy`. |
| `lib/iobound` | `iobound` | 0 | OS-free idle-deadline and context-cancellable `io.Reader` / `io.Writer` stream bounds (`ContextReader`, `DeadlineReader`). |
| `lib/fsio` | `fsio` | 0 | Low-level OS filesystem durability, atomic rename, shared-permission chmod, and symlink helpers. |
| `lib/lockfile` | `lockfile` | 0 | Atomic `.lock` staging files, `~<pid>.lock` files, and stale-PID fencing locks (`gc.pid`). |
| `lib/filetree` | `filetree` | 0 | Confined relative-path directory tree contract (`Tree`, `OSTree` on Unix & Windows, in-memory `MemTree`, `UnwrapAs`). |
