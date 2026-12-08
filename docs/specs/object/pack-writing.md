# Pack Writing, Deltification, and Islands

This specification defines the `.pack` generation pipeline, stored-entry reuse
and pack-pinning lifecycle, commit-history path discovery, path name-hashing,
delta-island isolation, sliding-window binary deltification, and
size-bounded multi-pack splitting. See [packs.md](packs.md) and
[store.md](store.md) for the surrounding contracts.

## Writer Options and Input Admission

| Option | Default | Meaning |
| :--- | :--- | :--- |
| Pack version | `2` | `.pack` header version (`2` or `3`). |
| Compression level | Default zlib compression (`-1`) | RFC 1950 zlib level (`-1` default, `0` uncompressed blocks, `1..9` fastest to best). |
| Window size | `10` | Sliding-window candidate count (`0` disables new delta search). |
| Max chain depth | `50` | Maximum delta chain depth (`0` forbids delta entries). |
| Window memory limit | `0` (unbounded) | Byte ceiling per sliding-window candidate set (`0` unbounded). |
| Max delta search size | `512 MiB` | Maximum uncompressed object size eligible for delta search (`0` disables search). |
| Worker threads | `1` | Worker count for parallel sliding-window delta search (`<= 1` executes deterministically on a single worker). |
| Max pack size | `0` (unbounded) | Per-pack byte ceiling for split pack writing (`0` emits a single pack). |
| Offset deltas | Enabled | Emit offset-delta (`6`) instead of reference-delta (`7`) frames for in-pack bases. |
| Reuse stored deltas | Enabled | Reuse valid stored delta frames from a stored-entry source. |
| Reuse stored objects | Enabled | Reuse valid stored whole-object zlib frames from a stored-entry source. |
| Path walk | Disabled | Walk commit and tree history to assign paths and name-hash buckets. |
| Name hasher | Version 1 hash | Pluggable path name-hash strategy (defaults to version 1 trailing-space hash; component-aware path hashing provided as an opt-in strategy). |

**REQ-pack-write-options** (behavior): The default writer configuration MUST populate
the defaults in the table above (pack version `2`, default zlib compression
`-1`, window `10`, depth `50`, search size `512 MiB`, worker threads `1`,
offset deltas enabled, stored delta and object reuse enabled, and default
version 1 path name-hashing), whereas an unpopulated zero configuration leaves
window `0`, depth `0`, compression level `0` (uncompressed RFC 1950 blocks),
and stored delta and object reuse disabled.

**REQ-pack-write-invalid-options** (behavior): Pack writing and streaming writer
opening MUST fail with invalid pack options before reading objects when the
pack version is not in `{0, 2, 3}`, compression level is outside `[-1, 9]`, any
of window size, max chain depth, window memory limit, max search size, worker
threads, or max pack size is negative, or a single-stream pack writer is opened
with a positive max pack size.

**REQ-pack-write-input-dedup** (behavior): Pack writing MUST deduplicate requested
object IDs in first-seen order (so each unique requested object is written at
most once) and, when thin pack generation is enabled, admit receiver-held
object IDs absent from the requested list as external delta-base candidates
without emitting them to the output pack.

**REQ-pack-write-missing-input** (behavior): If the requested object ID list is empty,
contains an unset, null, or format-mismatched object ID, or fails lookup in the
object source, the pack writer MUST fail immediately and propagate the lookup
error with the offending object ID attached, while silently skipping any
receiver-held object ID that is not found in the source.

## Stored-Entry Reuse and Pack-Pinning Lifecycle

**REQ-pack-write-entry-check** (behavior): When the object source provides raw stored
entries and stored-object or stored-delta reuse is enabled, the writer MUST
reuse a stored entry only when its object kind is valid, its stream yields a
valid RFC 1950 zlib header and satisfies either recorded entry CRC-32 and
declared compressed byte length verification (with valid inflated delta header
sizes against the base size for delta entries) or full RFC 1950 inflation
matching its declared uncompressed size, and (for delta entries) delta reuse is
enabled, max chain depth is positive, the base object is either written in the
same output pack or held by the receiver when thin packs are enabled, and the
resulting delta chain depth does not exceed the configured maximum depth.

**REQ-pack-write-pin-skip** (behavior): When a stored entry carries a pack pin that is
already invalid, the writer MUST close the stored entry and fall back to
reading and re-encoding the logical object from the object source.

**REQ-pack-write-pin-later-copy** (behavior): Every stored entry opened during pack
planning MUST be closed (releasing its pack pin) before pack writing or
streaming writer closure returns on all exit paths, falling back to reading and
re-encoding the logical object from the source if reading a pinned stored
stream fails due to a stale pin before the entry is emitted.

**REQ-pack-write-stale-partial** (behavior): If a reused stored entry's pin becomes
invalid or its stream reports a stale pin while reading its pre-emission frame,
the writer MUST fall back to reading the logical object from the source when
the object remains readable and propagate the lookup error otherwise.

**REQ-pack-write-reuse-delta** (behavior): When reusing a stored delta entry, the
writer MUST copy the stored compressed delta frame verbatim and emit an
offset-delta header when offset deltas are enabled and the base has already
been emitted at an earlier byte offset in the same pack, or a reference-delta
header otherwise.

## Path Discovery, Name-Hash, and Delta Islands

**REQ-pack-write-path-walk** (behavior): When history path discovery is enabled or
caller-supplied path hints are provided, the writer MUST walk input commits and
trees to assign slash-separated paths (`"dir/file.go"`) to reachable tree and
blob inputs that lack caller-supplied path hints, preserve caller-supplied path
hints, and ignore missing referenced trees or blobs without failing.

**REQ-pack-write-name-hash-one** (behavior): Version 1 path name-hashing MUST collapse
trailing whitespace runs and fold each byte `c` of the pathname into a 32-bit
unsigned accumulator via `hash = (hash >> 2) + (c << 24)`.

**REQ-pack-write-name-hash-two** (behavior): Component-aware (version 2) path
name-hashing MUST compute a deterministic 32-bit hash that clusters paths
sharing identical basenames closely under ascending unsigned comparison while
distinguishing distinct parent directory paths, with pack writing delegating
path name-hashing to a caller-supplied name-hasher when configured.

**REQ-pack-write-island-marks** (behavior): When explicit root island marks and/or
reference entries paired with a reference island classifier are provided (both
opt-in), the writer MUST reject format-mismatched root or reference object IDs
and unset or null explicit island-mark object IDs and fail as capability
unavailable when reference entries lack a classifier before reading objects,
propagate classifier failures and cancellation, assign the specified and
classified island names to root object IDs (evaluating caller-supplied
regular-expression patterns as given over a supplied submatch provider in
last-match-wins order, joining all participating capture groups with `-` — or
up to an explicit positive capture-group cap when configured, reporting a notice
when a participating capture group exceeds that cap — to yield `""` when none
participate and prepending any configured rule prefix), peel annotated tags,
and propagate every island mark transitively from commits to root trees and
parent commits and from trees to non-gitlink child entries.

**REQ-pack-write-island-core** (behavior): Core-island selection is opt-in: when a core
island name is configured (including the empty island name `""`), objects
carrying that island mark MUST be ordered ahead of non-core objects in both
delta-search order and pack emission order, and a core-island object never
selects an in-pack non-core object as its delta base.

**REQ-pack-write-base-allowed** (invariant): When island marks are active, the pack
writer MUST order candidate bases with more island marks ahead of candidates
with fewer island marks within each delta-search bucket and allow a candidate
base object for a target object only if every island mark on the target object
is also present on the candidate base object (`marks(target) ⊆ marks(base)`).

## Ordering, Sliding-Window Deltification, and Output Framing

**REQ-pack-write-write-order** (behavior): Pack emission MUST preserve requested-ID
order by default (or order by core-island membership, `(commit, tag, blob,
tree)` kind rank, and path when path walking or a core island is active), while
topologically emitting any in-pack delta base before its dependent delta entry
when offset deltas are enabled.

**REQ-pack-write-window** (behavior): When window size, max chain depth, and max search
size are all positive, sliding-window delta search MUST compare each target
entry that does not reuse a stored delta within the search-size limit against
up to the window count of preceding candidate entries of the same object kind
that satisfy candidate filtering (skipping candidate pairs where both
whole-object reuse and delta reuse are enabled and the target reuses a stored
whole object from the same non-empty source pack as the candidate) and the
window memory ceiling, retaining the smallest delta satisfying
`delta_len + 4 < target_size`, falling back to streaming the stored
whole-object frame when no delta wins, and bounding resulting delta chains to
the configured maximum depth.

**REQ-pack-write-delta-encode** (behavior): Binary delta encoding MUST detect
shared byte spans between the base and target payloads and emit valid Git binary
delta variable-length size headers and copy/insert opcodes (at least 4 bytes)
that reconstruct the exact target payload when applied to the base while
respecting any configured maximum delta byte size.

**REQ-pack-write-compression** (behavior): Newly compressed pack entries MUST be
encoded as valid RFC 1950 zlib streams at the configured compression level
while producing deterministic delta-search output across multiple worker
threads identical to single-threaded execution.

**REQ-pack-write-header-trailer** (wire): Pack writing MUST emit a 12-byte `PACK`
header with entry count `N` equal to the deduplicated emitted object count,
followed by `N` entry frames and the `H`-byte trailer checksum over all
preceding bytes, producing a pack stream accepted by pack ingestion.

**REQ-pack-write-size-split** (behavior): When a positive maximum pack size is
configured, split pack writing MUST split the output before any entry whose
encoded frame (together with the 12-byte pack header and `H`-byte trailer)
would reach or exceed that ceiling in a non-empty pack, retrying that entry in
the next pack, allowing a single whole-object entry to exceed the ceiling in
its own 1-object pack, and ensuring every split pack is self-contained without
cross-pack delta bases.

**REQ-pack-write-outcomes** (behavior): Single-pack and split-pack writing MUST return
the written pack bytes, pack checksum, emitted object IDs, per-entry records
(object ID, pack byte offset, IEEE CRC-32 checksum, object kind, uncompressed
size, compressed size, delta indicator, base object ID, and base byte offset),
total byte count, and per-split pack results.

**REQ-pack-write-live** (behavior): Pack ingestion and pack writing MUST interoperate
directly with any live object store providing object reading, persistence, and
stored-entry access, preserving object identity across pack generation and
re-ingestion.
