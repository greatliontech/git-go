# Commit-graph files

This is the directory accelerator for [commit walks](walk.md) and
[ancestry](ancestry.md). Object bytes remain authoritative. The file
format is native Git's commit-graph version 1, under both
[hash formats](../object/identity.md). OS-free wire/in-memory codecs,
Murmur3 changed-path Bloom filters, split-layer merge planning, and
graph-backed query engines live in Tier 1 (`revision/commitgraph`), while
directory lockfile publication, alternates chain lookup, and expiry live in
Tier 2 (`stores/object/commitgraph`, wired by `gitdir`). Reading, explicit
writing, expiry and verification have separate endings, under
[operations](../contracts/operations.md). Paths below are relative to
the object directory.

## Terms and inputs

**commit-graph file** (term): a checksummed table of commit ids,
parents, tree ids, committer times and optional generation and
changed-path data, possibly one layer of a chain.

**invalid graph options** (term): the error kind caused by an
unknown reader trust or damage policy, an unknown selection, split or
changed-path mode, a negative size multiple or maximum commit count, a
requested Bloom hash version other than 1 or 2, or a supplied pack index name
that no readable pack index of the object directory answers.

**graph replaced** (term): the error kind whose cause is that a graph
file a maintenance operation selected under its lock was replaced by
something that did not take the lock before the operation acted on it.

**unrepresentable graph data** (term): the error kind caused by graph
data that cannot be encoded: a committer time outside unsigned 34
bits, a position or count exceeding its format limit, a cycle, or
corrected-date arithmetic exceeding unsigned 64 bits.

**REQ-commit-graph-inputs** (structural): The file operations MUST accept the
object source including ordered alternates, hash format, file tree,
shallow boundary and
cancellation signal explicitly, with commit selection, an append
choice, split and Bloom settings including a new-filter cap supplied
to writing, and a shallow choice supplied to verification, rather
than read from ambient configuration; changed paths accepts enabled,
disabled or inherit, and the Bloom hash version accepts 1, 2 or
inherit.

**REQ-commit-graph-config** (behavior, refines REQ-config-core): Core commit-graph
operations MUST accept pure typed options without `git config` key
names, with compatibility translation resolving `core.commitGraph`
(default true) to whether commit-graph acceleration is enabled;
`gc.writeCommitGraph` and `fetch.writeCommitGraph` to whether
maintenance/fetch writes a commit-graph; `commitGraph.changedPaths` true
to changed paths enabled and false or absent to inherit; the key
`commitGraph.changedPathsVersion` -1 or absent to the inherited hash
version, 0 to reading no filters while writing version 1, and 1 or 2
to that version for reading and writing; `commitGraph.readChangedPaths`
true to -1 and false to 0 where the former key is absent;
`commitGraph.maxNewFilters` to the new-filter cap; and
`commitGraph.generationVersion`, default 2, to whether generation
data is written and read, with each explicit option overriding its
key.

## File envelope

Here H is 20 for sha1 and 32 for sha256, N the layer's commit count,
C its chunk count and B its number of base layers. All integer fields
described below are unsigned and big-endian, except bit numbering
within a Bloom byte. Chunk lengths exclude the trailer.

**REQ-commit-graph-header** (wire): A file MUST begin with `CGPH`, one-byte
version 1, one-byte hash identifier 1 for sha1 or 2 for sha256,
one-byte C and one-byte B, in that order.

**REQ-commit-graph-table** (wire): The header MUST be followed by C twelve-byte
entries, each a four-byte distinct nonzero chunk id and eight-byte
absolute file offset, and one terminating entry with id zero and
offset at the beginning of the trailer.

**REQ-commit-graph-bounds** (wire): The chunk table MUST describe contiguous
nonoverlapping chunks in increasing file-offset order, starting
immediately after the table and ending before the H-byte trailer,
with every referenced span inside its containing chunk.

**REQ-commit-graph-required** (wire): A file MUST contain `OIDF`, `OIDL` and
`CDAT`, with `BASE` also present when B is nonzero.

**REQ-commit-graph-unknown** (behavior): Reading MUST pass over unknown chunk
ids whose spans decode, including reserved `BFXL` and obsolete `GDAT`
and `GDOV`, without treating their contents as generation or Bloom
data.

**REQ-commit-graph-trailer** (wire): The trailer MUST equal the file hash
format's digest of all preceding file bytes.

**REQ-commit-graph-check** (behavior): Opening
a file or chain MUST verify every used layer's trailer before
serving accelerator data from that layer.

**REQ-commit-graph-format** (behavior): A
directory graph reader finding a file with a different hash format
MUST treat it as damage, falling back to the object source or
reporting corrupt with the file's path, never failing a graph request
with format mismatch because of that file.

**REQ-commit-graph-open-format** (behavior): An explicit file opening whose
recognized hash identifier differs from the supplied store format
MUST fail with format mismatch, identifying both formats, before
interpreting its object ids under the store's format.

> An unknown identifier is an undecodable header, not a third hash
> format. Native git warns and ignores a different recognized format;
> the explicit file opener here reports the mismatch.
> Native ordinary graph reads do not verify the trailer; this opener
> does, as the commit-graph integrity contract requires.

## Commit records and generations

**REQ-commit-graph-fanout** (wire): `OIDF` MUST hold 256 four-byte counts, entry
i counting local ids whose first digest byte is at most i, with the
last count equal to N.

**REQ-commit-graph-ids** (wire): `OIDL` MUST hold exactly N distinct H-byte
commit ids in strictly increasing unsigned digest-byte order.

**REQ-commit-graph-data** (wire): `CDAT` MUST hold N records in `OIDL` order,
each H+16 bytes: tree digest, two four-byte parent words, then two
four-byte words containing generation and committer time.

**REQ-commit-graph-parents** (wire): The parent words MUST encode the ordered
parents as first and second graph positions, using `0x70000000` for
an absent parent slot, and for more than two parents using bit 31 of
the second word with its low 31 bits indexing `EDGE`.

**REQ-commit-graph-edges** (wire): `EDGE` MUST hold four-byte graph positions
for second through last parents of each extended parent list, with
bit 31 set only on that list's last word and low 31 bits giving its
last parent position.

**REQ-commit-graph-position-domain** (wire): Parent positions MUST name commits
in the current layer or its bases, in the inclusive range zero
through `0x6fffffff`, with no forward-layer reference.

**REQ-commit-graph-count-limit** (behavior): Writing MUST refuse a graph of
`0x7fffffff` or more commits as unrepresentable graph data, as Git's
writer does, in addition to refusing unencodable parent positions.

> The count check is Git's writer limit, not the parent-position
> domain: the marker `0x70000000` is not a parent position. Counts
> and the referenced positions are checked separately.

**REQ-commit-graph-time-bits** (wire): For the final CDAT words A and T, the
decoded topological level MUST be `A >> 2` and the committer time
`((A & 3) << 32) | T`.

**REQ-commit-graph-level** (wire): A computed topological level MUST be 1 for
a root and one plus the greatest parent level otherwise, saturating
at `0x3fffffff`, with zero denoting unavailable legacy data.

**REQ-commit-graph-corrected-date** (wire): A computed corrected committer date
MUST be the maximum of the committer time, 1, and one plus every
parent's corrected committer date.

**REQ-commit-graph-generation-offsets** (wire): `GDA2` MUST contain N four-byte
offset words in `OIDL` order, each giving corrected committer date
minus stored committer time directly below 2^31, or bit 31 set with
its low 31 bits indexing `GDO2` for an offset of at least 2^31.

**REQ-commit-graph-generation-overflow** (wire): `GDO2`, when used, MUST hold
eight-byte corrected-date offsets at the positions `GDA2` names.

**REQ-commit-graph-generation-use** (invariant):
Generation-based pruning MUST preserve answers when levels are zero,
saturated or unavailable, without treating equal saturated levels as
proof that one commit cannot reach the other.

## Split chains

**REQ-commit-graph-paths** (wire): The single-file graph MUST reside at
`info/commit-graph`, and a split chain at
`info/commit-graphs/commit-graph-chain` with layers beside it named
`graph-<checksum>.graph`, using lowercase hexadecimal trailers.

**REQ-commit-graph-chain** (wire): A chain file MUST contain one full-format
hexadecimal checksum and LF per layer, in oldest-base-first order,
with each checksum identifying the matching layer's trailer.

**REQ-commit-graph-base** (wire): A layer at chain index B MUST contain in
`BASE` exactly the H-byte checksums of the preceding B layers in
chain order, with header base count B.

**REQ-commit-graph-duplicate-layers** (behavior): An id repeated across layers
MUST be accepted, with lookup by id selecting the newest layer's
entry and position references retaining their encoded layer entry.

**REQ-commit-graph-global-position** (wire): Local position i in a layer MUST
denote graph position i plus the sum of its bases' commit counts.

**REQ-commit-graph-precedence** (behavior): Discovery MUST search the local
store then alternates in their supplied order, preferring a usable
`info/commit-graph` to the split chain within each source and taking
the first usable graph, subject to the damage rule.

**REQ-commit-graph-alternate-layers** (behavior): Each layer named by a chain
MUST be sought at `info/commit-graphs/graph-<checksum>.graph` in the
local store first and then in each alternate in alternate order,
without treating a layer found only in an alternate as damage.

**REQ-commit-graph-alternate-readonly** (invariant, refines
REQ-object-directory-alternates-readonly): Writing and expiry MUST leave alternate
files untouched, neither merging a foreign layer into a pending
local layer nor expiring it.

**REQ-commit-graph-mixed-generation** (behavior): Reading a chain with any layer
lacking usable `GDA2` MUST use CDAT topological levels throughout
the chain rather than mix corrected dates and topological levels.

> When any layer in a split chain lacks usable generation-data chunks,
> native Git disables generation-data offsets across every layer of the
> chain while keeping CDAT topological levels active. A v2 base with a
> v1 tip verifies successfully.

## Changed-path Bloom data

**REQ-commit-graph-bloom-index** (wire): `BIDX` MUST contain N four-byte
cumulative byte lengths in `OIDL` order, with a commit's filter
between the previous length, zero for the first, and its own length
in the payload following BDAT's twelve-byte header.

**REQ-commit-graph-bloom-header** (wire): `BDAT` MUST start with three four-byte
integers: hash version, number of hashes and bits per entry, followed
by the concatenated filter bytes.

**REQ-commit-graph-bloom-written-parameters** (wire): Written Bloom data MUST
use the resolved hash version, seven hashes and ten bits per entry
for a fresh graph, inheriting the existing graph's hash count and
bits per entry when it carries supported Bloom settings.

**REQ-commit-graph-bloom-defaults** (behavior): Writing with inherited Bloom
options MUST enable changed paths when the existing graph carries
supported Bloom data and inherit its hash version, otherwise using
disabled changed paths and hash version 1, with each explicitly
supplied option overriding only its inherited counterpart.

**REQ-commit-graph-bloom-keys** (wire): A computed filter MUST contain the
distinct recursive changed paths against the first parent's tree,
or the empty tree for a root, with rename detection off, including
each leading directory without a trailing slash.

**REQ-commit-graph-bloom-size** (wire): A written filter for n distinct keys
with 1 <= n <= 512 MUST occupy `ceil(bits_per_entry*n/8)` bytes,
using the resolved bits-per-entry setting, ten for a fresh graph.

**REQ-commit-graph-bloom-sentinels** (wire): A computed filter MUST be one zero
byte for no changed paths and one `ff` byte when either the changed
file count or the distinct-key count including directories exceeds
512, the latter denoting possible change for every query.

**REQ-commit-graph-bloom-hash** (wire): Bloom bit positions MUST be
`((h0 + i*h1) mod 2^32) mod (8*byte_length)` for i from zero through
hash-count minus one, using MurmurHash3 x86 32-bit with seeds
`0x293ae76f` and `0x7e646e2c`, and bit p stored as `1 << (p mod 8)`
in byte `floor(p/8)`.

**REQ-commit-graph-bloom-versions** (wire): Hash version 2 MUST interpret each
path byte as unsigned before assembling Murmur3's little-endian
blocks and tail, whereas version 1 sign-extends each byte as an
eight-bit signed value before the shifts and ORs of full blocks and
the shifts and XORs of the tail.

**REQ-commit-graph-bloom-unusable** (behavior): A missing filter, equal adjacent
BIDX lengths, an unpaired BIDX or BDAT, a hash version outside 1 and
2, a zero hash count or bits-per-entry value, or a version-1 query
containing bytes at least `0x80` MUST give no negative changed-path
conclusion.

> Supported settings have version 1 or 2 and positive hash count and
> bits per entry. Inheritance reads supplied existing graph data, not
> ambient configuration. Fresh graphs use seven hashes and ten bits.

**REQ-commit-graph-bloom-chain** (behavior): A chain reader MUST disregard Bloom
data in a layer whose three header settings differ from those of
the newest layer carrying usable Bloom data.

**REQ-commit-graph-bloom-safe** (invariant, refines REQ-revision-walk-path-acceleration):
Bloom acceleration MUST replace a tree comparison only when a
negative answer proves the requested first-parent changed-path
comparison empty, falling back for other comparisons or pathspec
semantics that the filter cannot prove.

> The second Murmur3 seed is `0x7e646e2c` (some external format
> summaries omit its final hex digit). Filters are byte-sized, not rounded to
> 64-bit words. Version 1 depends on signed eight-bit byte widening; declining
> its non-ASCII negatives keeps files written on signed-char platforms safe to read.
> Reserved chunk `BFXL` has no defined interpretation in native Git and is not written here.

## Serving graph data

**REQ-commit-graph-record-access** (structural): Decoded graph-file records MUST
be publicly inspectable as stored parents, tree ids, truncated timestamps
and generation metadata with format/checksum diagnostics, independently
of admitting them as a transparent accelerator or native interpretation.

**REQ-commit-graph-record-input** (structural): Diagnostic record inspection MUST
accept supplied file bytes independently of opening an admitted graph
source, retaining structural and checksum failures in its inspection
report rather than making successful inspection imply a valid graph.

**REQ-commit-graph-record-safety** (invariant): Record inspection MUST validate
byte bounds and referenced positions before exposing a decoded record,
retaining undecodable regions as diagnostic data rather than executing
unsafe native reads or treating checksum validity as correspondence.

**REQ-commit-graph-fields** (behavior): A
covered commit's requested projections and generation metadata MUST come from
checksum-validated file records under checksum-trusted reading once store
membership holds, or only after authoritative-object correspondence is
established when verified trust is selected, with requested author time and
uncached fields read from the authoritative source.

**REQ-commit-graph-truncated-time** (behavior): When verified trust is selected,
a record timestamp that disagrees with its authoritative committer time MUST
cause authoritative fallback for that field, or corrupt when the selected
damage policy refuses fallback.

**REQ-commit-graph-membership** (behavior): Before
answering a covered commit's graph data, the reader MUST establish
that the supplied object source still holds its id, including its
alternates, through store membership rather than decoding the
commit, failing as missing or promised when absent.

> Native git can answer a pruned commit from a stale graph: with the
> graph enabled `rev-list X` prints X, while the graph-disabled oracle
> fails with "bad object". Membership checking deliberately differs.

**REQ-commit-graph-absent** (behavior): A
graph request for an id absent from the loaded graph MUST be answered
by the object source.

**REQ-commit-graph-damage** (behavior):
Undecodable files, checksum failures, invalid chunk spans, invalid
positions, missing layers after searching all sources, and
inconsistent chain bases MUST cause fallback to the
object source or corrupt naming the affected file, never use of
the damaged data.

**REQ-commit-graph-readonly** (invariant):
Discovery, opening, graph requests and verification MUST change no
file, including a damaged file or a stale lock.

**REQ-commit-graph-shallow-read** (behavior): The directory graph reader MUST
remain usable with a nonempty supplied shallow boundary, serving
stored graph data with the walk applying REQ-revision-walk-shallow above it.

> Git ignores commit-graphs in shallow repositories because its graph
> parsing bypasses grafts. Here the boundary applies above the source;
> reading the graph under that boundary deliberately differs. Writing
> remains a no-op: boundary parents need not be held.

## Explicit writing

**REQ-commit-graph-selection** (behavior): Writing with an empty shallow
boundary MUST select the full parent closure of supplied commits,
commits reachable from supplied
reference tips, or all held commits, according to the requested
mode, retaining every ordered parent occurrence.

**REQ-commit-graph-selection-packs** (behavior): Writing given pack index names
MUST select every commit held in the named packs of the object
directory, in pack order, failing as invalid graph options
before publication when a name has no readable pack index, and close
that selection under REQ-commit-graph-selection's parent closure.

**REQ-commit-graph-selection-append** (behavior): Writing with append selected
MUST add every commit recorded in the existing graph's newest layer to
the selection before closing it.

**REQ-commit-graph-bloom-limit** (behavior): Writing with changed paths enabled
and a new-filter cap MUST compute at most that many filters that the
existing graph does not already hold, taking commits in ascending
generation order, or in pack order when selected by packs or by all
held commits, and record each later commit without a computed or
reused filter as filterless by equal adjacent BIDX lengths, a cap
below zero meaning unlimited.

**REQ-commit-graph-grafts** (behavior): A directory graph reader MUST stay
usable while a grafts file or replacement references exist, serving
each commit's recorded parents with the grafts and replacement
overlays applied above it under REQ-shallow-grafts-overlay, and writing
records the commits' own parents.

> `write --stdin-packs` names pack indexes by basename (an
> absent name fails with `error adding pack`); `--append` is the
> append choice, which git reads from the loaded graph's own table,
> not its bases; `--max-new-filters=<n>` and
> `commitGraph.maxNewFilters` are the cap, -1 unlimited, with a
> non-numeric value refused. Git neither reads nor writes a graph
> while grafts or replacements exist; applying the overlays above the
> accelerator deliberately differs, as REQ-commit-graph-shallow-read does for
> the shallow boundary.

**REQ-commit-graph-write-shallow** (behavior): After successful input checks,
writing with a nonempty shallow boundary and unraised cancellation
MUST succeed as a reported no-op, leaving existing graph and chain
files untouched.

**REQ-commit-graph-write-empty** (behavior): After successful input checks,
writing an empty selection with no existing selected layers and
unraised cancellation MUST succeed without creating a graph.

**REQ-commit-graph-write-time** (behavior): Non-no-op writing of a selected
commit whose graph committer time is at least 2^34 MUST fail as
unrepresentable graph data before publication, carrying its id and
full time.

**REQ-commit-graph-write-range** (behavior): Non-no-op writing of a selected
graph exceeding another encoding limit or containing a parent cycle
MUST fail as
unrepresentable graph data before publication, identifying the
offending count, value or cycle.

**REQ-commit-graph-write-generation** (wire): A newly written standalone graph
MUST contain computed topological levels and generation-v2 offsets,
with overflow entries in commit-id order only when needed.

**REQ-commit-graph-write-split-generation** (wire): A new split layer MUST carry
generation-v2 data when it has no retained base or its retained tip
base has generation-v2 data present, omitting it otherwise as
Git does when extending a v1 chain.

**REQ-commit-graph-write-split** (behavior): Split writing MUST omit commits
already in retained bases and repeatedly merge the immediately
preceding local layer while its size is at most X times the pending
layer size or the pending size exceeds a nonzero maximum M, with
defaults X=2 and M=0, zero X selecting the default, no-merge mode
retaining all bases and replace mode retaining none, with merging
stopping at the first layer from an alternate.

**REQ-commit-graph-write-chunks** (wire): A written layer MUST order its chunks
as `OIDF`, `OIDL`, `CDAT`, optional `GDA2`, optional `GDO2`, optional
`EDGE`, optional `BIDX` and `BDAT`, then optional `BASE`, with EDGE
lists in commit-id order and no padding between chunks.

**REQ-commit-graph-write-bloom** (wire): A newly written graph with changed
paths enabled MUST contain BIDX and BDAT covering every written
commit, each commit's filter computed, reused from the existing graph
or, beyond REQ-commit-graph-bloom-limit's cap, left filterless, using the
requested settings, and neither chunk with that option disabled.

**REQ-commit-graph-native-bytes** (wire): For the same selected closure,
retained bases and resolved Bloom settings, with no reused or
deliberately uncomputed filters and with native Git's generation version
set to 2, written bytes MUST equal those of the pinned Git oracle's
`commit-graph write`, including the trailer.

> The principal oracle is
> `git -c commitGraph.generationVersion=2 commit-graph write`
> with `--reachable`, with and without `--changed-paths`, and with
> `-c commitGraph.changedPathsVersion=1` or `2` before the subcommand.
> Split probes use `--split`, `--split=no-merge`, `--split=replace`,
> `--size-multiple` and `--max-commits`. Native Git uses `<=` for
> the size-multiple merge boundary rather than strict `<`.
> Refusing times outside 34 bits deliberately differs from native Git's
> truncation: a literal commit at 2^34 writes zero in native CDAT.

## Publication

**REQ-commit-graph-write-guarantee** (behavior, refines
REQ-operations-guarantee-named): Writing MUST give atomic over its subject,
the graph files directory discovery selects as a single file or
chain with layers, at the single-file or chain-file rename, except
that conversion from a present single file to a split chain executes in
the two ordered atomic steps specified below.

**REQ-commit-graph-publish** (behavior, refines REQ-filesystem-publish-bytes): A
standalone rewrite MUST publish a whole replacement by rename
through `info/commit-graph.lock`, with the file-tree durability,
abandonment and late-cancellation rules.

**REQ-commit-graph-publish-chain** (behavior): A split rewrite MUST install and
make durable every new checksum-named layer before publishing the
whole replacement chain through `commit-graph-chain.lock` by rename,
holding that lock across the base selection and chain publication.

**REQ-commit-graph-publish-lock** (behavior, refines REQ-filesystem-lock-wait): Graph
publication MUST make one lock-file acquisition attempt, failing as
lock held with the obstructing path if it exists.

**REQ-commit-graph-publish-transition** (invariant): Changing between single
and split layouts MUST preserve discovery's precedence: single to
split first expires the old single file after all replacement bytes
are durable, then publishes the chain by rename; split to single
publishes the single file by rename and leaves the old chain for
separate expiry.

> The first conversion is two steps, not an atomic layout change.
> Between the unlink and chain rename, discovery can find an older
> complete chain or no local graph. Ordinary traversal remains valid.
> Git likewise removes or relocates its single file before publishing
> the chain. The required removal is an expiry step of conversion;
> other superseded files are left behind for a separate expiry call.

**REQ-commit-graph-publish-cancel** (behavior, refines REQ-operations-cancel-after):
Cancellation after a publication rename or conversion unlink MUST
complete that atomic step's durability and bookkeeping or end in
outcome unknown with the path and known visibility, stopping before
any further step and reporting cancellation and applied steps when
the requested conversion did not complete.

**REQ-commit-graph-publish-abandon** (behavior, refines REQ-operations-cancel-before):
Cancellation before the first subject change MUST remove the
operation's temporary files, locks and newly installed unreferenced
layers, leaving preexisting files untouched, or report the cleanup
failure instead of cancelled.

**REQ-commit-graph-write-record** (behavior, refines REQ-operations-record): Successful
writing MUST return an update summary naming files written or
rewritten, files superseded and touched, and files removed, including
the conversion's single-file removal, with empty sets for a no-op and
unremoved superseded files identified as left for expiry.

**REQ-commit-graph-publish-retain** (invariant): Publication MUST retain base
files needed by the published chain, leaving superseded local layers
and inactive layout files for explicit expiry under its mtime rule.

**REQ-commit-graph-maintenance-serial** (invariant, refines
REQ-operations-cross-process): Writing, conversion and expiry through this
library MUST each hold `info/commit-graph.lock` from before selecting
or inspecting the current layout until their last publication or
unlink, a split rewrite holding `commit-graph-chain.lock` as well, so
that their effects are those of serial selection, publication and
removal and no expiry deletes a layer a concurrent publication
selected.

**REQ-commit-graph-conversion-recheck** (behavior): A single-to-split conversion
MUST, under the lock, verify that `info/commit-graph` is still the file
it selected as its base before unlinking it, treating an absent file as
its first step already applied and failing with the graph replaced
error, naming the path, where another file stands there.

## Expiry

**REQ-commit-graph-expire-inputs** (structural): Explicit expiry MUST accept
the local file tree, current graph layout and chain layers, a
cancellation signal and an optional expire time, defaulting to the
wall-clock time when absent or zero as Git does.

**REQ-commit-graph-expire-layers** (behavior): Expiry MUST remove local
`info/commit-graphs/` files ending in `.graph` that are not current
chain layers and whose modification time is at most the expire
time, retaining newer files and every current layer.

**REQ-commit-graph-expire-layout** (behavior): Expiry MUST remove an inactive
`commit-graph-chain` after a single file is durably published, and
an old `info/commit-graph` when explicitly converting to a prepared
durable split chain, independently of the layer mtime cutoff.

**REQ-commit-graph-expire-order** (behavior): Expiry MUST unlink an inactive
chain file before any layer it names, so that no stop between steps
leaves a chain naming a missing layer.

**REQ-commit-graph-supersede-mtime** (behavior): A split rewrite that merges
layers MUST set the modification time of each superseded layer to the
wall-clock time, after publishing as Git does, so that an expire time
with a grace period protects readers of the previous chain, the
touched files named in the update summary.

**REQ-commit-graph-expire-guarantee** (behavior, refines
REQ-operations-guarantee-named): Expiry MUST execute per-file over the local
graph files eligible for removal, each unlink an atomic step made
durable before the next, with current-layout membership rechecked
within the serialized maintenance operation before deletion.

**REQ-commit-graph-expire-cancel** (behavior, refines REQ-operations-cancel-after):
Expiry cancelled after an unlink MUST finish that step's durability
or end in outcome unknown, reporting the removed paths, the
uncertain path if any and the unapplied remainder before returning.

**REQ-commit-graph-expire-record** (behavior, refines REQ-operations-record): Successful
expiry MUST return an update summary of the paths it removed, with an
empty summary when no file qualifies.

**REQ-commit-graph-retired-read** (behavior): A reader whose previously found
chain is already loaded in memory holds a complete snapshot until refreshed or
reopened; any discovery or refresh encountering a chain missing a required
expired file MUST rediscover or use the object source rather than answer from
an incomplete chain.

> The cutoff protects unreferenced layers only while their mtime is
> newer than it. It is not an active-reader pin: a slow reader can
> outlive that interval. Git refreshes merged layers' mtimes before
> expiring them, but its default cutoff is now, not now minus a grace
> period; even a layer refreshed in the same second is eligible.
> Keeping current layers protects the published chain, not every old
> chain a reader may have observed. Interoperation with native writers
> retains native concurrency limits.
> Here expiry is explicit; native graph writing runs it as cleanup.

## Verification

**REQ-commit-graph-verify** (behavior): Verification MUST return findings as
data for invalid envelopes, checksums, id ordering, fanout counts,
parent positions and chain bases, carrying file and affected record
where known.

**REQ-commit-graph-verify-objects** (behavior): Verification against objects
MUST report missing or unreadable commits and disagreements in tree
id, parent ids including order and count, and committer time.

**REQ-commit-graph-verify-generations** (behavior): Verification MUST report
wrong computed levels or corrected dates and mixed zero/nonzero
legacy levels, accepting all-zero legacy levels as unavailable.

**REQ-commit-graph-verify-shallow** (behavior): Verification asked shallow MUST
examine only the newest layer of a chain, leaving its bases unexamined
and reported as such.

**REQ-commit-graph-verify-bloom** (behavior): Verification of changed-path data
MUST report any stored filter giving a negative answer for a path
its stated first-parent comparison changes.

> `git commit-graph verify` is the oracle for native findings; its
> generation check is a lower-bound check, not full recomputation,
> and it does not verify Bloom membership. Recomputing both here
> follows the accelerator verification contract.

## Endings

**REQ-commit-graph-open-success** (behavior): Successful opening MUST yield a
validated commit-graph accelerator (composable via parent-override wrapping
over the object source) or an explicit absent/ignored accelerator
result whose commit-walk requests use the object source directly.

**REQ-commit-graph-write-success** (behavior): Successful writing MUST report
the durable published graph or chain and its covered commits, or
the specified no-op, together with its update summary including
removed files, without changing object-store membership.

**REQ-commit-graph-verify-success** (behavior): Successful verification MUST
return its complete findings, including an empty set for a sound
graph or an explicit absent result when no accelerator exists.

**REQ-commit-graph-outcomes** (behavior): Opening, writing, expiry or
verification MUST end only in its specified success, format mismatch,
invalid lookup argument, invalid graph options, unrepresentable
graph data, graph replaced, corrupt, a required object-read or graph-data
error, or an error allowed by file trees.

**REQ-commit-graph-truthful** (invariant): A file operation MUST NOT report an
error without its defined cause, using findings rather than a false
clean verification when damage prevents further checking.

**REQ-commit-graph-error-data** (behavior): New graph error kinds MUST be
distinguishable from each other and existing error kinds, carrying
the offending option, id, encoding value or path as applicable.

**REQ-commit-graph-preflight** (behavior): File operations MUST apply errors
in this order before reads: invalid tree path, missing required
capability, invalid graph options, supplied wrong-format id,
supplied absent id as invalid lookup argument, then already-raised
cancellation; header format mismatch is decided only after reading the
header.

**REQ-commit-graph-live** (behavior): An operation with valid inputs MUST
succeed when finite required data decode and fit, dependencies
succeed, publication locks are available, storage does not fail and
cancellation remains unraised, with detected verification damage
returned as findings and the specified no-ops counting as success.

**REQ-commit-graph-finite** (behavior): Each operation MUST finish for finite
inputs when every dependency finishes and the files it needs stop
being replaced.

**REQ-commit-graph-endings** (behavior): Requests to the opened graph
source MUST retain the commit walk's success, failure and cancellation
contract, with file-opening errors resolved before that source is
used by a walk.
