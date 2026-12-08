# Reachability bitmap files

Bitmaps accelerate [object walks](objects.md); they do not decide
[store membership](../object/store.md). The wire baseline is
native Git's reachability bitmap format, version 1, for both repository hash formats.
OS-free `BITM` wire codecs, window building, and reachability evaluation
live in Tier 1 (`revision/bitmap`, alongside `BTMP` chunk support in
`object/midx`), while `.bitmap` sidecar persistence and lockstep retirement
live on the Tier 2 pack and MIDX storage bricks (`stores/object/pack`,
`stores/object/midx`, wired by `gitdir`).
All integer fields below are unsigned and big-endian. H is the
store's digest width, N the covered object count and E the number
of ordinary commit entries.

## Terms and operation inputs

**reachability bitmap** (term): a checksummed file attached to a
pack or multi-pack index, mapping object positions to types and
selected commits to their full reachable object sets.

**invalid bitmap options** (term): the error kind caused by an
unknown bitmap selection mode, an unsupported writing option, or a
pseudo-merge group without a pattern or whose unstable cutoff is
earlier than its stable cutoff.

**pseudo-merge group** (term): a named writer input made of a
reference-name pattern, a decay rate, a sample rate, an unstable and a
stable age cutoff, a merge cap and a stable size, from which the
writer forms pseudo-merge commits.

**bitmap writing refused** (term): the error kind caused by a
target lacking object-link closure from a bitmapped commit, a
selected commit outside the target, an unavailable unambiguous
target bit order, or a count or offset exceeding its bitmap field's
range.

**REQ-bitmap-inputs** (structural, refines REQ-object-walk-accelerator): Bitmap
operations MUST accept the object source, pack or MIDX identity and
position mapping, file tree and cancellation signal explicitly,
with commit candidates, selection mode and optional sections as
writer inputs.

## Association and positions

**REQ-bitmap-name** (wire): A pack bitmap MUST share its pack index's
stem with suffix `.bitmap`; a nonincremental MIDX bitmap is
`pack/multi-pack-index-<checksum>.bitmap`, and an incremental layer's
bitmap is beside that layer in `pack/multi-pack-index.d/` with the
same `multi-pack-index-<checksum>` stem.

**REQ-bitmap-pack-order** (wire): Bit position i for a pack MUST name
the ith object in increasing pack-offset order, distinct from its
lexicographic pack-index position.

**REQ-bitmap-midx-order** (wire): Bit position i for a MIDX MUST name
the object at position i in its pseudo-pack order, as its embedded
`RIDX` or checksum-matched reverse index maps to MIDX id positions,
with preferred-pack objects first and objects within each selected
pack ordered by pack offset.

**REQ-bitmap-midx-layer-order** (wire): Incremental MIDX bitmap positions
MUST use the cumulative base-layer object counts as offsets for
local positions, with base bitmap data interpreted through the
same validated MIDX chain.

**REQ-bitmap-btmp** (wire): A MIDX `BTMP` chunk, when present, MUST
contain one eight-byte record per local pack in MIDX pack order:
four-byte starting bitmap position and four-byte count of selected
objects from that pack, consistent with the reverse mapping.

**REQ-bitmap-one** (behavior): Discovery MUST activate at most one bitmap
family for the supplied source union, searching the local source
then alternates in alternate order, preferring a usable MIDX bitmap
and its base layers over a pack bitmap within each source, and
stopping at the first source with a usable family rather than
combining independent position spaces.

**REQ-bitmap-alternates** (behavior): Discovery MUST look for each pack
or MIDX bitmap beside its associated pack or MIDX in whichever
source holds it, leaving alternate files read-only for writing and
retirement by the borrowing store.

**REQ-bitmap-authority** (invariant): Opening, using or writing a bitmap
MUST leave membership, duplicate forms, marks and ages determined
by the object store, without treating a bit as proof that an unlisted
object is held.

## Envelope and ordinary entries

**REQ-bitmap-correspondence** (invariant, refines REQ-object-walk-accelerator-correspondence):
Bitmap acceleration MUST enforce trailer and target-association checksum
validity before serving reachability sets, with store membership governed by
REQ-bitmap-authority and full authoritative-object correspondence verification
available when verified trust is selected.

**REQ-bitmap-native-records** (structural): Raw decoded bitmap sets and
position mappings MUST remain accessible with their validation status for
an explicitly selected native interpretation, independently of permission
to substitute them in a transparent object walk.

**REQ-bitmap-record-inspection** (structural): Diagnostic bitmap inspection
MUST accept supplied bytes and explicit position mappings independently
of opening an admitted bitmap, enforcing safe decoding bounds and
retaining structural, checksum and unvalidated-closure status as data
without certifying the decoded sets as actual reachability.

**REQ-bitmap-header** (wire): A bitmap MUST start with `BITM`, two-byte
version 1, two-byte flags, four-byte E, then the H-byte trailer
checksum of its associated pack or MIDX.

**REQ-bitmap-flags** (wire): Version-1 flags MUST include `FULL_DAG`
`0x0001`, with supported optional bits `HASH_CACHE` `0x0004`,
`LOOKUP_TABLE` `0x0010` and `PSEUDO_MERGES` `0x0020`.

**REQ-bitmap-full-dag** (invariant): A bitmap marked FULL_DAG MUST cover
a target containing every object reachable through object links
from each bitmapped commit, including pseudo-merge member commits,
excluding gitlinks into other repositories; unrelated covered
objects need not have their entire closures in that target.

**REQ-bitmap-sections** (wire): The header MUST be followed by four
type EWAHs, E ordinary entries, the pseudo-merge section if flagged,
the lookup table if flagged, the name-hash cache if flagged, then
the H-byte file checksum, in that order.

**REQ-bitmap-type-order** (wire): The four type bitmaps MUST identify
commits, trees, blobs and tags in that order, with each of the N
objects appearing in exactly one bitmap and no bit outside the
target object space set.

**REQ-bitmap-entry** (wire): Each ordinary entry MUST contain a
four-byte commit position in lexicographic pack-index or MIDX id
order, a one-byte backward XOR offset, one-byte flags and one
EWAH payload, with no repeated commit position.

**REQ-bitmap-xor** (wire): Entry i with XOR offset d MUST decode as its
payload alone when d=0 and otherwise as its payload XOR the fully
decoded entry i-d, with 1 <= d <= min(i,160).

**REQ-bitmap-entry-flags** (wire): Entry flag `0x01` MUST denote that
the entry is reusable during rewriting, without changing the
decoded reachable set.

**REQ-bitmap-entry-unknown-flags** (behavior): Reading an entry MUST
ignore flag bits other than `0x01`, as Git does, without treating
them as reuse permission or changing the decoded reachable set.

**REQ-bitmap-entry-set** (invariant): An ordinary entry admitted for
transparent substitution MUST
contain exactly its named commit and every object reachable from
it, including its ancestor commits and their tree closures.

**REQ-bitmap-trailer** (wire): A bitmap's final H bytes MUST be the
store hash format's digest of all preceding bitmap bytes.

**REQ-bitmap-checks** (behavior): Opening MUST validate both the bitmap
trailer and the header's association checksum against the actual
pack or MIDX before using bitmap data.

## EWAH encoding

**REQ-bitmap-ewah-envelope** (wire): An EWAH MUST consist of a four-byte
uncompressed bit length, a four-byte compressed-word count W,
W eight-byte words, then a four-byte zero-based index of the final
run-length word within that compressed array.

**REQ-bitmap-ewah-rlw** (wire): Each run-length word MUST encode the
repeated bit in bit 0, an unsigned count K of repeated 64-bit words
in bits 1 through 32, and a literal-word count L in bits 33 through
63, followed by exactly those L literal words before the next
run-length word.

**REQ-bitmap-ewah-bits** (wire): Decoding MUST expand each run to K
all-zero or all-one 64-bit words followed by its literals, taking
bits low-to-high within each word and treating positions beyond
the declared bit length as padding rather than objects.

**REQ-bitmap-ewah-bounds** (behavior): Decoding MUST reject truncated
words, a literal count outside its array, an RLW index not naming
the final RLW, arithmetic overflow, insufficient decoded words for
the declared length, or set bits outside the covered object space
as corrupt data, without unbounded expansion from an unvalidated
run count.

> K counts words, not individual repeated bits. A short bitmap has
> implicit zero bits through the remainder of the target's space.
> Native reachability payloads round their length to whole words:
> 142 objects can have a 192-bit EWAH with trailing zero bits.

## Optional tables

**REQ-bitmap-hash-cache** (wire): HASH_CACHE MUST append exactly N
four-byte name hashes in lexicographic index order, independent
of bit order.

**REQ-bitmap-name-hash** (wire): Each known path's cached hash MUST be
the unsigned 32-bit result starting at zero and, for each byte c
before NUL except `0x09`, `0x0a`, `0x0d` and `0x20`, setting
`hash = (hash >> 2) + (c << 24)` modulo 2^32, with zero permitted
where no path was recorded.

**REQ-bitmap-lookup** (wire): LOOKUP_TABLE MUST contain E sixteen-byte
rows sorted by commit id-index position, each holding a four-byte
commit position, an eight-byte absolute offset to that entry's
start, and a four-byte absolute lookup-row index of its XOR base,
or `0xffffffff` when there is no base.

**REQ-bitmap-lookup-consistency** (invariant): Lookup rows MUST identify
exactly the ordinary entries and their XOR dependencies, even when
the lookup-row order differs from serialized entry order, with no
cycle in those dependencies.

**REQ-bitmap-pseudo-pairs** (wire): PSEUDO_MERGES MUST begin with pairs
of EWAHs, each pair holding a commit-set bitmap and the union of
the full reachable sets of those commits in target bit order.

**REQ-bitmap-pseudo-lookup** (wire): The pairs MUST be followed by
twelve-byte lookup rows sorted by commit bit position, each a
four-byte position and eight-byte offset, a clear high bit giving
an absolute offset to its sole pair and a set high bit giving in
the low 63 bits an absolute offset into the extended table.

**REQ-bitmap-pseudo-extended** (wire): An extended pseudo-merge row MUST
contain a four-byte pair count followed by that many eight-byte
absolute offsets to pairs containing the commit.

**REQ-bitmap-pseudo-footer** (wire): The pseudo-merge section MUST end
with one eight-byte absolute offset per pair, then a four-byte
pair count, four-byte distinct member-commit count, eight-byte
offset from the section's start to its lookup table, and eight-byte
total section length including that length field.

**REQ-bitmap-pseudo-use** (invariant): A pseudo-merge reachability set
MUST contribute to a side only after every commit in its commit
set belongs to that side's accumulated reachable commits.

**REQ-bitmap-pseudo-read** (behavior): Reading MUST accept and validate
the pseudo-merge extension, including all offsets and member
associations, without requiring pseudo-merges to answer a walk.

## Accelerated walks

**REQ-bitmap-difference** (behavior, refines REQ-object-walk-lower-bound): With
every positive and negative tip covered by usable ordinary bitmaps
and unrestricted ancestry, bitmap traversal MUST compute the union
of positive sets minus the union of negative sets for the covered
target, before the requested filters.

**REQ-bitmap-fallback** (behavior): A tip without an ordinary bitmap
MUST be traversed through the object source until covered ancestry
can be substituted, including objects outside the target, with
ordinary mode obeying the lower bound and exact mode subtracting
the entire visible excluded closure.

**REQ-bitmap-walk-eligibility** (invariant): Bitmap substitution MUST
respect shallow and promised cuts, first-parent traversal,
commit limits and history selection, falling back whenever a full
stored closure cannot represent the requested traversal.

**REQ-bitmap-commit-order** (invariant, refines REQ-object-walk-accelerator-graph):
Accelerated output MUST preserve the commit walk's exact commit membership,
preserving the commit walk's sequence when an explicit commit ordering or
reversal is requested and otherwise emitting bitmapped commits in bitmap target
position order.

**REQ-bitmap-paths** (behavior, refines REQ-object-walk-accelerator-paths): Bitmap
output MUST mark its paths unavailable, using ordinary path-bearing
traversal when the request requires first accepted paths.

**REQ-bitmap-filter** (behavior): Bitmap filtering MUST apply
`blob:none`, `blob:limit=n`, `tree:0` and `object:type=` with the
acceptance and provided-root exceptions of objects.md, using type
bitmaps and actual blob sizes rather than name-hash values.

**REQ-bitmap-filter-combine** (behavior): A `combine:` filter whose
every subfilter is bitmap-applicable MUST apply all its subfilters
to bitmap results with the same acceptance and provided-root
exceptions, including nested combinations meeting that condition.

**REQ-bitmap-filter-fallback** (behavior): Filters or requested omission
reports not reproducible from bitmap data MUST use ordinary
traversal with that filter and report, including positive tree
depths, sparse filters and combinations containing such filters.

**REQ-bitmap-damage** (behavior, refines REQ-object-walk-accelerator-damage):
Missing bitmap data MUST cause ordinary traversal, and undecodable
data, unknown header flags, missing FULL_DAG, association mismatch or
checksum failure causes fallback or truthful corrupt or storage
failure, never unchecked omission.

**REQ-bitmap-readonly** (invariant): Reading or verifying bitmap data
MUST change no stored file and perform no implicit maintenance.

> Native ordinary bitmap reads accept an invalid trailing checksum
> and ignore unknown option bits. This reader checks the checksum
> and declines unknown header flags before trusting reachability.
> Unknown per-entry bits are ignored by both readers. Native
> `fsck` diagnoses the invalid checksum separately.
>
> Default unordered bitmap walks emit bitmapped commits in target position
> order while explicit commit orderings retain the commit walk's sequence. For set comparisons
> use `git rev-list --use-bitmap-index --objects A ^B` and compare
> decoded ids, not row order or path text. The ordinary walk can
> over-include trees and blobs; on a three-commit restore history
> the plain walk returns three objects and the bitmap walk one.

## Explicit writing and selection

**REQ-bitmap-write-explicit** (behavior): Writing MUST be an explicit
maintenance operation over a supplied target and supplied commit
candidates, either recording exactly the supplied selected commits
or selecting from the candidates through an optional commit selector
defaulting to the built-in logarithmic window policy below.

**REQ-bitmap-write-closure** (behavior): Writing for a target without
full closure from every selected commit or without a usable target
position mapping MUST fail as bitmap writing refused before
publishing a bitmap.

**REQ-bitmap-selection-order** (behavior): Default selection MUST order
candidates by descending full unsigned 64-bit committer time,
retaining supplied order among equal times, with supplied preferred
candidates receiving window-selection priority.

**REQ-bitmap-selection-small** (behavior): Default selection with at most
64 candidates MUST select every candidate.

**REQ-bitmap-selection-windows** (behavior): For more than 64 candidates,
default selection MUST select the newest 64 candidates densely and
partition remaining candidates from index i onward into windows of width
`min(2^(floor(log2(i / 64)) + 1), 4096)` (choosing one commit from each
window, including any partial final window).

**REQ-bitmap-selection-choice** (behavior): Within a multi-commit window,
default selection MUST choose its first preferred candidate if one exists,
otherwise its first merge commit if one exists, otherwise its first
(newest) candidate.

**REQ-bitmap-write-entry-order** (wire): Written ordinary entries MUST
be in ascending committer-time order, retaining selection order for
ties.

**REQ-bitmap-write-xor** (behavior): The writer MUST compare each entry's
full EWAH with XOR against up to the configured lookback window (in
`0..160`, defaulting to `16`) of preceding entries, using the canonical
encoding below for each, nearest first, choosing a base only for a
strictly smaller compressed-word count and leaving the entry un-XORed
when the window is `0` or no base improves it.

**REQ-bitmap-write-ewah** (wire): Canonical reachability EWAH encoding
MUST begin with one zero RLW and consume 64-bit words in bit order,
using for a full entry the words through its last nonzero word,
or one zero word for an empty set, with a whole-word bit length;
an XOR candidate retains the longer full entry's length, extending
the shorter with zeros, including any resulting trailing zero words.

**REQ-bitmap-write-ewah-runs** (wire): Each all-zero or all-one word
MUST extend the current RLW's run when it has no literals, its run
bit matches and its count is below `0xffffffff`, setting the bit
on an empty RLW, otherwise starting a new RLW with that bit and
run count one; longer runs split at that count limit.

**REQ-bitmap-write-ewah-literals** (wire): Each other word MUST append
as a literal to the current RLW until its literal count reaches
`0x7fffffff`, then start a zero-run RLW holding that literal,
with the serialized final-RLW index naming the last RLW created.

**REQ-bitmap-write-options** (wire): Writing MUST support optional
HASH_CACHE and LOOKUP_TABLE, write FULL_DAG, and set PSEUDO_MERGES
exactly as REQ-bitmap-pseudo-write says.

**REQ-bitmap-pseudo-inputs** (structural): The writer MUST take zero or
more pseudo-merge groups as values, each with a name, an extended
regular expression under the POSIX engine given a leading `^` when it
lacks one, a decay rate of at least zero defaulting to 1, a sample
rate above zero and at most 1 defaulting to 1, an unstable cutoff
defaulting to one week before the evaluation instant, a stable cutoff
defaulting to one month before it, a merge cap of at least zero
defaulting to 64 and a stable size above zero defaulting to 512.

**REQ-bitmap-pseudo-candidates** (behavior): For each supplied reference
whose peeled target is a commit of the target, and each group whose
pattern matches the reference name, the writer MUST file the commit
under the sub-group named by the matched text when the pattern has no
capture group, or by all participating captures joined with `-`,
as stable when its committer time is at or before the stable cutoff,
and otherwise as unstable when its time is at or before the unstable
cutoff and the commit has no ordinary bitmap.

**REQ-bitmap-pseudo-stable** (behavior): Each sub-group's stable commits,
in ascending committer time, MUST form consecutive pseudo-merges of
the stable size, the last holding the remainder.

**REQ-bitmap-pseudo-unstable** (behavior): Each sub-group's unstable
commits, in ascending committer time, MUST partition into at most the
merge cap of consecutive power-law spans weighted proportionally to
`(i + 1)^(-decay)` across all unstable commits (with each non-empty
span covering at least one commit and taking commits whose sub-group
index is a multiple of `max(1, floor(1 / sample rate))`), omitting any
empty merge.

**REQ-bitmap-pseudo-write** (wire): Each pseudo-merge MUST be written as a
pair of its member-commit set and the union of the members' full
reachable sets under REQ-bitmap-pseudo-pairs, with PSEUDO_MERGES set
exactly when at least one pseudo-merge was formed.

**REQ-bitmap-pseudo-config** (behavior, refines REQ-config-core): Core bitmap
operations MUST accept pure typed options and pseudo-merge group
values without `git config` key names, with compatibility translation
forming one group per `bitmapPseudoMerge.<name>`
section from its `pattern`, `decay`, `sampleRate`, `threshold`,
`maxMerges`, `stableThreshold` and `stableSize` keys, the two cutoffs
through REQ-config-expiry, replacing an out-of-range decay, sample rate,
merge cap or stable size by its default with a notice, and refusing a
group without a pattern or with an unstable cutoff earlier than its
stable one as invalid bitmap options.

**REQ-bitmap-preferred-tips** (behavior, refines REQ-config-core): Compatibility translation of `pack.preferBitmapTips` into typed candidate options MUST
mark preferred, for REQ-bitmap-selection-choice, the peeled commit of every
reference whose name begins with one of the configured values.

**REQ-bitmap-boundary-traversal** (behavior): Compatibility translation of
`pack.useBitmapBoundaryTraversal` into typed bitmap-walk options MAY
select a traversal that takes each excluded tip's existing bitmap as the
excluded set and walks the rest only to the boundary, within
REQ-object-walk-lower-bound.

**REQ-bitmap-sections-config** (behavior, refines REQ-config-core): Compatibility translation into typed bitmap-writer options MUST resolve
`pack.writeBitmapHashCache`, default true, and
`pack.writeBitmapLookupTable`, default false, to the HASH_CACHE and
LOOKUP_TABLE choices of REQ-bitmap-write-options, and `pack.writeBitmaps` as
a synonym of `repack.writeBitmaps`.

> In pseudo-merge group evaluation, `pattern` is compiled as an ERE
> with `^` prepended when absent, all participating captures join with
> `-`, and a pattern without captures names its sub-group by the whole
> match. Configuration translation warns and takes the default for an
> out-of-range `decay`, `sampleRate`, `maxMerges` or `stableSize`, and
> refuses a missing pattern or `threshold` earlier than
> `stableThreshold`. Unstable spans partition all remaining unstable
> commits proportionally to `(i + 1)^(-decay)` across at most
> `maxMerges` buckets. The boundary traversal is an inexact bitmap
> algorithm, whose extra objects the lower bound already permits.

**REQ-bitmap-write-native** (behavior): Written pack, single-MIDX, and
incremental-MIDX `.bitmap` files MUST interoperate cleanly with the
pinned Git oracle (`git fsck`, `git rev-list --test-bitmap`, and
`git rev-list --use-bitmap-index --objects`), with every decoded
ordinary entry and pseudo-merge equal to the exact full reachable
object set under that target mapping.

> Default commit selection, XOR lookback width, and unstable
> pseudo-merge partitioning are non-wire heuristics governed by
> REQ-conformance-nonwire-heuristics: callers may supply a custom commit
> selector or XOR lookback window in `0..160`, and serialized bitmap byte
> identity or identical selected commit subsets with native Git are not
> promised. Bidirectional interop is verified against `git repack -adb`,
> `git multi-pack-index write --bitmap`, `git fsck`,
> `git rev-list --test-bitmap`, and `git rev-list --use-bitmap-index --objects`.

## Publication and verification

**REQ-bitmap-write-guarantee** (behavior, refines
REQ-operations-guarantee-named): Bitmap writing MUST give atomic over its
subject, the target `.bitmap` file, with the rename as its atomic
visibility boundary, leaving superseded MIDX bitmap files for retirement with
their associated MIDX files.

**REQ-bitmap-publish** (behavior, refines REQ-filesystem-publish-bytes): Writing
MUST publish the complete bitmap by rename from a temporary sibling,
with durable bytes before rename and durable directory entries
before success, without a bitmap lock file.

**REQ-bitmap-publish-cancel** (behavior, refines REQ-operations-cancel-after):
Cancellation after the bitmap rename MUST complete durability and
bookkeeping, ending in success when established and outcome unknown
otherwise, carrying the path and whether the rename completed.

**REQ-bitmap-write-record** (behavior, refines REQ-operations-record): Successful
writing MUST return an update summary naming the bitmap written or
rewritten, files superseded and files removed, with an empty removed
set because retirement is a separate operation.

**REQ-bitmap-retire-midx** (behavior, refines REQ-object-directory-midx-cleanup): A
superseded MIDX bitmap MUST follow the directory's single MIDX and
sidecar retirement rule, with that operation's guarantee and update
summary.

**REQ-bitmap-publish-association** (invariant): Bitmap publication MUST
follow durable installation of its target pack or MIDX and its
position mapping, with a reader rejecting a concurrently replaced
target whose checksum no longer matches.

**REQ-bitmap-publish-midx** (invariant): Writing a bitmap beside an
existing MIDX MUST preserve the MIDX's bytes and use its validated
position mapping, failing as bitmap writing refused when that
mapping is unavailable rather than inventing an order.

**REQ-bitmap-verify** (behavior): Explicit verification MUST return as
data all detectable envelope, association, EWAH, type-partition,
lookup and pseudo-merge inconsistencies in the requested file,
with file and entry positions where known.

**REQ-bitmap-verify-sets** (behavior): Verification against objects MUST
report each checked entry whose decoded set differs from full
object reachability, including missing reachable objects and
spurious bits, with the named commit and differing ids.

> Directory-store MIDX writing has its own fixed chunk set. A bitmap
> writer takes a bitmap-capable MIDX as input; it does not add RIDX
> or BTMP to the directory writer's output. Pack bitmap writing
> needs only the pack index and derivable pack-offset order.
> `git rev-list --test-bitmap <commit>` checks native stored entries;
> `git fsck` checks file checksums. Verification here additionally
> exposes those findings as data rather than printed diagnostics.

## Endings

**REQ-bitmap-open-success** (behavior): Successful opening MUST provide
a checksum-validated accelerator tied to one target position space,
or an explicit absent/ignored result selecting ordinary traversal.

**REQ-bitmap-write-success** (behavior): Successful writing MUST report
the durable file, target checksum, selected commit ids and update
summary including removed files, without changing store membership
or the target's bytes.

**REQ-bitmap-verify-success** (behavior): Successful verification MUST
return its complete findings or an explicit absent result, with
an empty finding set only for checks completed without disagreement.

**REQ-bitmap-outcomes** (behavior): Opening, writing or verification MUST
end only in the specified success, invalid bitmap options, bitmap
writing refused, format mismatch, invalid lookup argument, corrupt, a
required object-source or graph-data error, or an error allowed by file
trees.

**REQ-bitmap-truthful** (invariant): A bitmap operation MUST NOT report
an error without its defined cause, nor present incomplete
verification as a clean result.

**REQ-bitmap-error-data** (behavior): The new bitmap error kinds MUST
be distinguishable from every existing kind, carrying the offending
option, target, commit or unrepresentable value as applicable.

**REQ-bitmap-preflight** (behavior): File operations MUST apply input
errors in this order before reads: invalid tree path, missing
required capability, invalid bitmap options, supplied wrong-format
id, supplied absent id as invalid lookup argument, then already-raised
cancellation.

**REQ-bitmap-live** (behavior): An operation with valid inputs MUST
succeed when required finite data decode, target closure and
positions meet the writing rules where writing is requested,
dependencies succeed, storage does not fail and cancellation remains
unraised, with verification findings and absent fallback counting
as their specified successes.

**REQ-bitmap-finite** (behavior): Each operation MUST finish for finite
inputs when dependencies finish and required files stop changing.

**REQ-bitmap-walk-endings** (behavior): An accelerated walk MUST retain
objects.md's result, terminal-state, read-failure and cancellation
contract, including its promised-leaf and omission reports.
