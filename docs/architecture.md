# Architecture

This page is the single reference for `git-go`'s internal layering, decorator/capability model, consumer-owned extension seams, and wire-compatibility boundaries. For practical package selection from a caller's perspective, see [Choosing Packages](choosing-packages.md).

---

## 1. The Five-Tier Dependency DAG

Every package in `git-go` sits in one of five architectural tiers. Dependencies point strictly downward across production code, unit tests, and benchmarks—enforced mechanically by `internal/arch`:

```mermaid
flowchart TD
    T4["Tier 4: package git (Open, Discover, Init, Clone, CloneInto, Copy)"]

    subgraph Tier3["Tier 3: Opt-In Policy, Syntax, Rules, Config, Host, and Porcelain"]
        P["porcelain/*"]
        CT["config/* (translators & file)"]
        H["host"]
        CFG["config (pure INI)"]
        POL["policy/* (refpolicy, objpolicy, fsck)"]
        SYN["syntax/* (revparse, pathspec, refspec, gitdate)"]
        RUL["rules/* (attr, gitignore, filter, driver, mailmap, submodule)"]
    end

    subgraph Tier2["Tier 2: Storage Bricks and On-Disk Layout"]
        GD["gitdir"]
        ST["stores/* (object, reference, index, worktree, lfs, credential)"]
    end

    subgraph Tier1["Tier 1: Pure Core Domains, Codecs, Engines, and Protocols"]
        REPO["repository, worktree"]
        ENG["revision/*, diff/*, merge/*"]
        DOM["object/*, reference/*, index/*, lfs/*"]
        NET["transport/*, credential, pktline"]
        SPI["pattern/*, regex/*"]
    end

    T0["Tier 0: Standalone Primitives (lib/opt, lib/varint, lib/zlibstream, lib/ewah, lib/iobound, lib/fsio, lib/lockfile, lib/filetree, ...)"]

    T4 --> Tier3
    T4 --> Tier2
    T4 --> Tier1
    T4 --> T0

    P --> CT
    P --> POL
    P --> SYN
    P --> RUL
    CT --> H
    CT --> CFG
    H --> CFG
    Tier3 --> Tier2
    Tier3 --> Tier1
    Tier3 --> T0

    GD --> ST
    GD -. "format header only" .-> CFG
    Tier2 --> Tier1
    Tier2 --> T0

    REPO --> ENG
    ENG --> DOM
    DOM --> SPI
    NET --> DOM
    Tier1 --> T0
```

| Tier | Packages | Responsibility & Boundary |
| :--- | :--- | :--- |
| **Tier 4** | Root `package git` | Closed six-verb acquisition and replication facade (`Open`, `Discover`, `Init`, `Clone`, `CloneInto`, `Copy`) with zero incoming intra-module imports. |
| **Tier 3** | `config/*`, `policy/*`, `syntax/*`, `rules/*`, `host`, `porcelain/*` | Opt-in native Git behaviors (`.gitconfig`, `fsck`/naming policies, CLI grammars, `.gitignore`/`.gitattributes`/filters, ambient OS `host`) and high-level `porcelain/*` workflows. |
| **Tier 2** | `stores/*`, `gitdir` | Single-mechanism storage bricks (`stores/<domain>/<backend>`) and physical `.git` layout wiring (`gitdir`). Sibling bricks never import each other or `gitdir`. |
| **Tier 1** | `pattern/*`, `regex/*`, `object/*`, `reference/*`, `lfs/*`, `index/*`, `revision/*`, `diff/*`, `merge/*`, `worktree/*`, `repository`, `pktline`, `credential`, `transport/*` | Pure domain types, wire codecs, graph/diff/merge/worktree engines, repository coordination, and network protocols. **Zero** `"os"`, `"os/exec"`, `"path/filepath"`, `"syscall"`, `lib/{fsio,lockfile,filetree}`, or `.gitconfig` imports in production. |
| **Tier 0** | `lib/*` | Standalone Git-agnostic primitives depending only on the Go standard library (plus `golang.org/x/sys` in OS filesystem primitives). |

Enforcing zero `"os"`/`"os/exec"` imports in Tier 1 guarantees storage-backend neutrality (every engine runs identically over memory, SQL, cloud storage, or `.git` directories), confinement by construction, and pure typed Go `Options` everywhere.

> [!NOTE]
> Pure INI `package config` (zero `"os"` imports) is intentionally shared by `gitdir` (strictly for reading/editing `[core]`/`[extensions]` repository format headers), `host` (`config.Origin`), and `rules/submodule` (`.gitmodules`) without pulling in any `config/*` loaders or translators.

---

## 2. Single-Mechanism Store Bricks vs. Orthogonal Decorators

Storage mechanisms live in Tier 2 bricks (`stores/object/{mem,loose,pack,midx,commitgraph,looseidx,shallow}`, `stores/reference/{mem,files,reftable}`, `stores/index/{mem,file}`, `stores/worktree/fs`, `stores/lfs/{mem,fs}`, `stores/credential/file`).

Cross-cutting behaviors live in Tier 1 decorators that wrap narrow interfaces so they work over *any* brick:
- **Admission validation:** `object.WrapValidator`, `reference.WrapValidator`, `index.WrapValidator`.
- **Multi-tenant & worktree routing:** `reference/namespace.Wrap` (prefix isolation) and `reference/partition.New` (shared vs. per-worktree private refs).
- **Object tiers & quarantine:** `object/multi` (`NewUnion`, `NewStore`, `NewCompositeStore`, `NewStagingOverlay`).
- **Graph overlays:** `object/replace.NewReader`, `object/promisor.WrapStore`, `object/shallow.WrapReader`.
- **Sparse expansion:** `index.WrapSparse`.

### Capability Preservation via Generic `UnwrapAs[T]`

Wrapping an interface in Go hides optional capabilities (`object.Deleter`, `object.StoredSizeReader`, `reference.PeeledScanner`, `reference.ObjectIndexReader`, `reflog.Store`, `worktree.WorkspaceRenamer`, `io.Closer`) from direct `x.(T)` assertions. Each domain exposes a bounded generic helper—`object.UnwrapAs[T]`, `reference.UnwrapAs[T]`, `index.UnwrapAs[T]`, `worktree.UnwrapWorkspaceAs[T]`, `diff.UnwrapContentSourceAs[T]`, `repack.UnwrapAs[T]`, `lfs.UnwrapPayloadAs[T]`, `filetree.UnwrapAs[T]`.

Unwrapping is **policy- and confinement-aware**, not a blind cast:

1. **Capability interception:** Validators and composite stores intercept `UnwrapAs` via `CapabilityInterceptor` or `object.GuardedCapabilityInterceptor` and return validated or restriction-guarded adapters for optional capabilities (promisor writes, shallow updates, reflog batches).
2. **Typed bypass refusal:** Decorators declare withheld capability classes via plain-value `CapabilityRestriction` bitmasks (`CapabilityRestrictor`, zero `reflect.Type` in public APIs); `object.WrapValidator`, `reference.WrapValidator`, `index.WrapValidator`, and read-only decorators refuse unwrapping to concrete struct types or withheld mutating/accelerator interfaces beneath the boundary.
3. **Tenant confinement:** `reference/namespace.Wrap` deliberately omits `reference.StoreUnwrapper`, so multi-tenant code holding a namespaced store can never unwrap past its prefix to reach sibling tenants.

```go
guardedObjs := objpolicy.WrapStore(promisor.WrapStore(baseObjs), objpolicy.GitDefaultOptions())
_, hasDeleter := object.UnwrapAs[object.Deleter](guardedObjs)  // true: safe capability preserved
_, hasBypass := object.UnwrapAs[*objmem.Store](guardedObjs)    // false: concrete write handle withheld

tenantRefs := namespace.Wrap(baseRefs, namespace.MustNewPrefix("refs/namespaces/acme"))
_, escaped := reference.UnwrapAs[*refmem.Store](tenantRefs)    // false: confinement boundary
```

---

## 3. Consumer-Owned Extension Seams

Core capability packages never import concrete engines or upper-tier rule evaluators just to bundle convenience factories. Instead, they define narrow interfaces paired with `*Func` adapters, and callers supply implementations at the boundary:

- **`pattern`:** `Matcher`, optional directory-pruning `SubtreeMatcher`, and `GlobCompiler` (`GlobCompilerFunc`), implemented by `pattern/wildmatch` or custom globs ([`examples/custom-glob-pathspec`](../examples/custom-glob-pathspec/)).
- **`regex`:** `Matcher`, `Compiler` (`CompilerFunc`), and `NewRouter`, implemented by `regex/stdlib` plus optional external PCRE2 adapters ([`examples/pcre-grep-and-pickaxe`](../examples/pcre-grep-and-pickaxe/)).
- **`worktree`:** `Ignore` (`IgnoreFunc`) and streaming `Filter` (`FilterFunc`), implemented by `rules/gitignore`, `rules/filter`, or custom hooks.
- **`transport`:** `Carrier` (`CarrierFunc`) and value-passed `CarrierSet` with zero global scheme registry ([`examples/custom-transport-carrier`](../examples/custom-transport-carrier/)).
- **`lfs`:** `StandaloneFactory` (`StandaloneFactoryFunc`) decoupling LFS transfer logic from filesystem stores.

---

## 4. Open Wire Envelopes vs. Closed `object.ID`

### Intentionally Open & Wire-Compatible Extension Points

1. **Custom Signature Envelopes (`object/signature`):** Register custom ASCII-armored formats via `signature.NewArmorFormat` (e.g., post-quantum or HSM envelopes) alongside built-in OpenPGP, X.509, and SSHSIG.
2. **Structured Commit & Tag Headers (`object`):** `CommitSpec.ExtraHeaders` and `TagSpec.ExtraHeaders` round-trip arbitrary structured headers (change-IDs, attestations) in canonical wire order.
3. **Orphan Sidecar Trees & Fanout Notes (`object`, `object/notes`):** Store application datasets or attestations in headless Merkle DAGs or sharded `notes.Tree` hierarchies anchored outside `refs/heads/*`.
4. **Custom 4-Byte `DIRC` Index Extensions (`index`, `index/dirc`):** `SetExtension` / `Extension` round-trip custom 4-byte records (uppercase first byte `'A'..'Z'` marks optional extensions that standard Git clients safely ignore).
5. **Arbitrary Reference Namespaces (`reference`), Custom 3-Way Merge Drivers (`merge/text`), Custom Transports (`transport`), & Custom Stores (`stores/*`, `repository`).**

Runnable examples:
- [`examples/custom-signature-and-attestations`](../examples/custom-signature-and-attestations/) — Custom armored signature envelope + `ExtraHeaders` + `object/notes`.
- [`examples/custom-index-and-ref-topologies`](../examples/custom-index-and-ref-topologies/) — Custom `'DPLY'` `DIRC` extension + non-branch `reference.Validator`.

### Why `object.ID` Is Intentionally Closed

`object.ID` is a closed, immutable **33-byte value struct** (`1`-byte `object.Format` + `[32]byte` inline digest) covering `object.SHA1` (with SHA-1DC) and `object.SHA256`:

1. **Zero-allocation `comparable` graph keys:** Revision walks, merge-base searches, blame, bitmaps, and pack delta selection probe millions of IDs in hot loops. A pointer-free value type gives direct `==` equality, inline `map[object.ID]T` keys, zero heap allocations, and zero GC pointer scanning.
2. **Fixed-width Git binary framing:** Raw trees, `.pack` `OBJ_REF_DELTA` headers, `.idx`/`.midx`/`.bitmap` tables, `DIRC` index entries, `.commit-graph`, and `reftable` blocks all serialize raw fixed-width digests (`20` or `32` bytes) without per-ID length prefixes. Pairing native `SHA-1` and `SHA-256` with lossless `object/translate` covers the full Git hash domain without forking wire formats.

---

## See Also

- **[Choosing Packages](choosing-packages.md)** — Caller-oriented guide to picking between overlapping packages.
- **[Package Directory](packages.md)** — Complete task-grouped directory of all 129 public packages.
- **[In-Memory & Custom Stores](in-memory-and-custom-stores.md)** — Implementing custom store bricks and `StoreID` contracts.
