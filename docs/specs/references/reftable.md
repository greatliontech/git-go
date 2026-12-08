# References in reftable

This document realises [references](store.md) and [reflog](reflog.md) using native Git's
reftable layout. `reference/reftable` provides the pure `.ref`
table and `tables.list` codecs, N-way merged reader, compaction
selector, generic host-backed stack store, and physical-inspection
contracts without filesystem, lockfile, or `lib/check` dependencies, composed
with `policy/fsck` report and policy contracts; `stores/reference/reftable` is
a single-mechanism store brick over a `reftable/` table stack, while `gitdir`
reference-store assembly and `worktree` composition
(`1 Repository : 0..N Worktrees`) wire a linked worktree's private reftable
stack (`worktrees/<id>/reftable/`) together with the common repository
`reftable/` stack via `reference/partition`. Reference names, typed direct and
symbolic values, expectations and history retain the parent contract.
Maintenance coordination retains the contract of
[object removal](../object/removal.md).

The binary format interoperates with the pinned Git oracle's reftable
reader and writer. A table's version is not the
repository format version. Opening, publication, compaction and expiry
make every published update durable before returning.

## Terminology and stated properties

**reftable reference store** (term): a reference store whose reference
values and history are records in immutable reftable files selected by
one or more table lists.

**reftable stack** (term): the ordered sequence of immutable tables
listed in one `reftable/tables.list`, interpreted together as one set
of current reference and history records.

**table compaction** (term): an explicit operation replacing a
contiguous range of a reftable stack with a merged table, without
changing the stack's visible references or retained history.

**invalid compaction factor** (term): the error kind caused by an
auto-compaction inquiry being supplied a factor outside integer 0
through 255, carrying the rejected value.

**invalid reftable options** (term): the error kind caused by a reftable
table writer or reftable store constructor or operation being
supplied a block size below 0 or above 16777215, a restart interval
below 0 or above 65535, a geometric compaction factor outside integer 0
through 255, or a negative lock wait bound, carrying the rejected option
and value, distinguishable from every other library error kind.

> The payload names the parent of `reftable`, not the stack itself.
> Each stack retains its native `tables.list.lock` lock and publication
> unit. Recognition stubs at either administrative or routed directories
> are not values.

**REQ-reftable-main-path** (wire): In `gitdir`,
the repository's shared references and its own private names MUST occupy
the stack under `reftable/` in the common reference storage root.

**REQ-reftable-linked-path** (wire, refines REQ-reference-view-private): In
`gitdir` and `worktree` composition
(`1 Repository : 0..N Worktrees`), a linked worktree's private names
MUST occupy the stack under `worktrees/<id>/reftable/` in the reference
storage root, using their original names such as `HEAD` and
`refs/bisect/bad` as keys.

**REQ-reftable-groups** (structural, refines REQ-reference-states): A single-stack
`stores/reference/reftable` store brick MUST declare one atomic group, and a `gitdir`
linked worktree view combining two stacks two atomic groups: its private
names and the shared names, with membership determined by their stacks.

**REQ-reftable-list-property** (structural, refines REQ-reference-states): A
reftable reference store MUST declare a prefix scan to be
from one moment for a single stack (including the repository's view),
and each value from some moment for a `gitdir` linked worktree view
combining two stacks.

**REQ-reftable-case-property** (structural, refines REQ-reference-states): A
reftable reference store MUST declare that reference-name case
conflicts cannot arise, independently of filesystem case sensitivity.

**REQ-reftable-history-property** (structural, refines REQ-reference-states): A
reftable reference store MUST declare that history survives deletion
of a symbolic reference itself, but not deletion of a direct reference.

**REQ-reftable-transition-refused** (structural, refines REQ-reference-states): A
reftable reference store MUST state that its only refused kind of
conflict-free final-state name transition is a batch update
in a `gitdir` linked worktree view that replaces names across the
shared and private stacks in both directions, such that publishing
either stack's reference updates before the other's introduces a name
conflict in a view.

**REQ-reftable-history-size** (structural, refines REQ-reference-states): A reftable
reference store MUST state that its largest recordable history entry
is one whose complete uncompressed log record fits in a single block
of at most 16,770,000 bytes, counting the uncompressed key and its
encoding, all value fields, the block header, one restart offset and
its count, and the table header for the repository's hash format.

> This bound reserves 7,215 bytes below the 24-bit block limit for
> zlib framing and stored-block overhead. For `n` input bytes, the
> default-zlib bound is `n + (n >> 12) + (n >> 14) + (n >> 25) + 13`;
> at 16,770,000 bytes it is 16,775,130, below 16,777,215. Counting
> the uncompressed headers in `n` makes that bound conservative.

> In the main worktree `HEAD` and shared branch names share one stack;
> in a linked worktree they do not. A linked prefix scan
> combines two individually consistent stack snapshots without promising
> that they coexisted.

## The table list

**REQ-reftable-list-format** (wire): A written `tables.list` MUST contain
one table basename and newline per active table, in oldest-to-newest
stack order.

**REQ-reftable-list-read-lines** (wire): Reading `tables.list` MUST accept
empty lines between its newline-terminated names, ignoring those empty
lines as git does.

**REQ-reftable-list-membership** (invariant): Stack membership MUST be
determined only by `tables.list`, never by enumerating `.ref` files.

**REQ-reftable-list-empty** (wire): An absent or empty `tables.list` MUST
represent an empty stack.

**REQ-reftable-list-names** (wire): Table basenames written by the store
MUST have the form `0x%012x-0x%012x-%08x.ref`, using lowercase
hexadecimal for the minimum and maximum update indexes with at least
twelve digits each and a fresh eight-digit random component, including
log-only tables and never writing the `.log` suffix.

**REQ-reftable-list-read-names** (behavior): Reading a listed table MUST
use its header and records rather than infer its contents, indexes or
version from its basename or suffix.

**REQ-reftable-table-immutable** (invariant): A table whose name has appeared
in a table list MUST never be changed or replaced with different bytes
under that name.

**REQ-reftable-stack-order** (wire): Successive nonempty tables in a stack
MUST have increasing, nonoverlapping header update-index ranges.

**REQ-reftable-stack-overlay** (behavior): Lookup MUST select the newest
table's record for the requested reference key, interpreting a deletion
record as absence rather than continuing to an older table.

**REQ-reftable-stack-log-overlay** (behavior): History lookup MUST select
the newest table's record for each exact log key, suppressing keys
whose selected record is a log deletion.

**REQ-reftable-stack-read** (behavior): Reading a stack MUST open the table
list and its listed tables as one coherent selection, reloading the
list if a listed table disappears during acquisition.

**REQ-reftable-stack-missing** (behavior): A listed table that remains
missing from an unchanged table list MUST cause storage failure rather
than an empty-table answer.

**REQ-reftable-view-snapshot** (invariant): A prefix scan MUST
yield a single stack (including the repository's view) as of one moment
during the scan, or a `gitdir` linked worktree view with each value
from some moment between the scan's start and that callback invocation.

**REQ-reftable-view-filter** (behavior): A `gitdir` linked worktree view's
merged prefix scan MUST exclude the main stack's private names
and include only that linked view's own private names alongside shared
names.

> Capturing open immutable files keeps a prefix scan usable
> after their names are retired. A read takes no writer or maintenance
> locks. A table not listed is not a source of values, whether it is a
> newly prepared file or a leftover from compaction.

## Header, blocks and footer

**REQ-reftable-versions-read** (wire): Reading MUST accept version 1 with
implicit sha1, and version 2 with hash id `sha1` or `s256`, when the
table's hash format agrees with the repository.

**REQ-reftable-versions-write** (wire): Writing MUST use version 1 for sha1
and version 2 with hash id `s256` for sha256, as native Git does.

**REQ-reftable-header** (wire): A table header MUST consist of `REFT`,
one version byte, a three-byte block size, an eight-byte minimum update
index and an eight-byte maximum update index, followed in version 2 by
the four ASCII hash-id bytes.

**REQ-reftable-integer-order** (wire): Fixed-width multi-byte integers in
a table MUST use big-endian byte order.

**REQ-reftable-varint** (wire): A table varint MUST use pack offset-delta
encoding: start with the first byte's low seven bits, then for each
continuation byte replace the value with `(value + 1) * 128` plus that
byte's low seven bits, ending at a byte with its high bit clear.

**REQ-reftable-section-order** (wire): A table MUST contain its header,
reference blocks, reference indexes, object blocks, object indexes,
log blocks, log indexes and footer in that order, omitting absent
sections and allowing a table with only header and footer.

**REQ-reftable-block-header** (wire): A block MUST begin with one type byte
`r`, `o`, `g` or `i` and a three-byte length including its block header
but excluding padding, with the file header also counted when it
shares the first block.

**REQ-reftable-block-alignment** (wire): A nonzero header block size MUST
specify the padded size of reference, object and index blocks, with
intervening padding zero-filled and the final block of a section
allowed to omit padding when the following section has an explicit
position, without aligning the log index's start to a file-wide block
boundary.

**REQ-reftable-block-unaligned** (wire): A zero header block size MUST denote
unaligned blocks without alignment padding.

**REQ-reftable-block-limit** (wire): An encoded block length MUST be at most
16,777,215 bytes, with each complete record contained within one block.

**REQ-reftable-block-restarts** (wire): An uncompressed block's record area
MUST end with an ascending nonempty array of three-byte restart
offsets followed by their two-byte count, each offset pointing to a
record with no prefix compression.

**REQ-reftable-restart-origin** (wire): Restart offsets MUST be relative
to the block's start, including the table header in the first block,
so its first reference restart is 28 for version 1 or 32 for version 2.

**REQ-reftable-key-prefix** (wire): A record key MUST encode a varint prefix
length and a varint `(suffix length * 8) + type`, followed by suffix
bytes, reconstructing the key from that many leading bytes of the
previous key and the suffix, with zero prefix length for the first
record of a block.

**REQ-reftable-key-order** (wire): Each reference, object or log section MUST
have unique keys in strictly increasing unsigned-byte order across
all its blocks.

**REQ-reftable-footer** (wire): A footer MUST repeat the header, followed
by five eight-byte fields for reference-index position,
`(object-block position * 32) + object abbreviation length`,
object-index position, log-block position and log-index position,
then a four-byte CRC-32 of all preceding footer bytes.

**REQ-reftable-footer-offsets** (wire): Footer section positions MUST be
absolute byte offsets from the table's start, using zero for an absent
section, except that a first log block sharing the file header has
position zero and is identified by its `g` byte after that header.

**REQ-reftable-footer-check** (behavior): Reading a table MUST check its
footer's exact repeated header and CRC-32 before using its section
positions.

**REQ-reftable-format-damage** (behavior): Reading malformed table metadata
or a needed malformed record MUST fail as corrupt, including reserved
record types, invalid offsets, out-of-range prefix lengths, overflowing
integers and truncated blocks.

> Header sizes are 24 and 28 bytes; footer sizes are 68 and 72 bytes.
> CRC-32 is the zlib/IEEE checksum and covers the footer, not the
> entire table. Table ids are raw 20-byte or 32-byte digests; the hash
> id is ASCII, not the pack-index numeric algorithm identifier.

**REQ-reftable-writer-options** (behavior): Reftable table writers and
`stores/reference/reftable` constructors and operations
MUST accept pure typed options without `git config` key names,
defaulting a zero block size to 4096 bytes and refusing a block size
below 0 or above 16777215, defaulting a zero restart interval to 16 and
refusing a restart interval below 0 or above 65535, writing object-index
blocks when object-index writing is enabled (the default writer preset) and
omitting them when disabled (including uninitialized writer options), defaulting a zero
geometric compaction factor to 2 and refusing a factor outside 0 through
255, and accepting a nonnegative finite lock wait duration
(`0` meaning one non-waiting attempt, default options setting
100 milliseconds) while refusing a negative wait bound as invalid reftable
options ahead of cancellation and storage access (with auto-compaction
inquiry continuing to report invalid compaction factor for its factor
argument).

> Configuration-key translation of `reftable.*` into these typed options
> is specified in [configuration](../repository/configuration.md). The
> block size, restart interval and object-block choice are writer inputs;
> reading accepts every supported table form regardless, as
> REQ-reftable-reference-live says.

## Reference records and indexes

**REQ-reftable-ref-index-value** (wire): A reference record's key MUST be
its reference name, followed by a varint delta from the table header's
minimum update index and then the value selected by its type.

**REQ-reftable-ref-values** (wire): Reference value types MUST encode 0 as
deletion with no payload, 1 as one raw object id, 2 as the reference's
raw object id followed by its final peeled id, and 3 as a varint target
byte length followed by that symbolic target's bytes.

**REQ-reftable-ref-range** (wire): The sum of a reference record's index
delta and the header's minimum MUST lie within the header's inclusive
update-index range.

**REQ-reftable-ref-peeled** (behavior, refines REQ-reference-list-peeled): A
prefix scan of a type-2 reference MUST supply its second
id as the recorded peeled value of its first direct target object id.

**REQ-reftable-index-record** (wire): An index record MUST use the indexed
block's last key, type zero, and a varint absolute block position as
its value, with an index of index blocks using the same representation.

**REQ-reftable-index-required** (wire): An unaligned reference section with
more than one block MUST have a reference index.

**REQ-reftable-index-root** (wire): Multi-level indexes MUST reduce to a single
root index block at the footer's index position when written and, when
read, also accept multi-block top index levels starting at that position
as written by native Git below its four-block parent threshold.

**REQ-reftable-index-key-order** (wire): Index keys MUST be strictly
increasing within each level, allowing a child's final key to reappear
in its parent's index record.

**REQ-reftable-obj-key** (wire): An object record's key MUST be a unique
raw object-id abbreviation of the footer's declared length, between
2 and 31 bytes and no longer than the repository's digest length.

**REQ-reftable-obj-value** (wire): An object record MUST store a position
count in its key encoding's low three bits when from 1 through 7, or
zero there followed by a varint count otherwise, followed by varint
reference-block positions encoded as an absolute first position and
positive deltas thereafter.

**REQ-reftable-obj-zero** (wire): An object record with count zero MUST
mean that matching references exist but all reference blocks need to
be searched to locate them.

**REQ-reftable-obj-match** (invariant): An object index lookup MUST verify
full object-id equality against the reference records' direct or
peeled values before returning a match.

**REQ-reftable-obj-optional** (behavior): A table without object blocks or
object indexes MUST remain fully readable by searching its reference
records.

> Reference names remain subject to the parent's name rules even
> though the binary format can hold arbitrary keys. A decodable
> record with an invalid reference name or value is reported by name
> as a broken reference; an undecodable block cannot be treated as
> though it contained no references.

## Reference verification

**REQ-reftable-verify** (behavior, refines REQ-reference-verify): Reftable
verification MUST examine each selected stack's listed table names
and merged nondeleted reference records, applying
REQ-reference-verify-common to direct and symbolic values and reporting
badReftableTableName with default warning for a listed basename that
fails the table-name recognition rule below.

A recognized table basename consists of three `-`-separated non-empty unsigned
64-bit hexadecimal fields (each accepting an optional `0x` or `0X` prefix
followed by one or more case-insensitive hexadecimal digits without whitespace,
signs or 64-bit unsigned overflow) followed by `.ref` or `.log`, with no
comparison against header update indexes required.

**REQ-reftable-verify-damage** (behavior): Verification MUST retain corrupt
table metadata, missing listed tables or unreadable records as
dependency errors with
unexamined coverage under REQ-reference-verify-ending, without inventing a
native fsck id for those errors or treating recognition dummy files
or unlisted tables as reference records.

> REQ-reftable-list-names specifies canonical written names; verification
> accepts any three-field unsigned hexadecimal `.ref` or `.log` basename such
> as `1-2-3.log` while rejecting empty fields, whitespace, signs and non-hex
> basenames such as `odd.ref` or `--.ref`. Ordinary reading uses headers, not
> filenames.
> The backend adds only table-name checking and the common
> badRefOid, badHeadTarget, badReferentName and symrefTargetIsNotARef
> checks; it has no separate badRefName check on record keys. Broken
> keys still retain the ordinary reader's broken-reference semantics.
> Divergence: native refs verify crashes when tables.list
> names an absent table; REQ-reftable-verify-damage retains storage failure
> under REQ-reftable-stack-missing with the affected coverage unexamined.

## Log records

**REQ-reftable-log-compression** (wire): A log block MUST contain a `g`
block header followed by one zlib stream of records and the restart
array and count, with its length describing the inflated block and
restart offsets including the uncompressed block header.

**REQ-reftable-log-read-window** (wire): A written table's header block size
MUST be large enough that each log block's on-disk bytes, including the
table header when shared, fit within the greater of that size and the
log block's encoded inflated length.

**REQ-reftable-log-packing** (wire): Log blocks MUST be contiguous without
alignment padding, with the next block located using the number of
compressed bytes consumed by the preceding zlib stream.

**REQ-reftable-log-key** (wire): A log record's key MUST be the reference
name, one zero byte and the eight-byte big-endian value
`2^64 - 1 - update index`.

**REQ-reftable-log-types** (wire): Log type 0 MUST mean deletion of that
exact log key without value bytes, and type 1 a history entry or the
history-existence marker whose old and new ids are both zero.

**REQ-reftable-log-value** (wire): A type-1 log value MUST contain old and
new raw object ids, varint-length name bytes, varint-length email
bytes without angle brackets, varint epoch seconds, signed two-byte
decimal `±HHMM` zone offset (`sign * (hours * 100 + minutes)`, with
`hours` in 0..99 and `minutes` in 0..59 for history entries) and
varint-length message bytes, in that order.

**REQ-reftable-log-message-write** (wire): A written log message MUST encode
the supplied message followed by one newline, with that newline counted
in its byte length, as in native git's ordinary table writes, except
the empty message of a history-existence marker.

**REQ-reftable-log-message-read** (wire): Reading a log message MUST remove
one final newline when present, accepting zero-length messages and
messages without that newline without dropping their final byte.

**REQ-reftable-log-absent** (wire): A history id representing no resolved
object MUST be encoded as the all-zero digest of the repository's
hash format.

**REQ-reftable-log-index** (wire): Multi-block log sections MUST emit a log
index using complete log keys and absolute log-block positions starting
immediately after the final compressed log block when written with two or
more log blocks and, when read, also accept unindexed multi-block log
sections as written by native Git below its four-block index threshold.

**REQ-reftable-log-key-identity** (invariant): Two distinct history entries
for the same reference MUST have distinct update indexes even when
their timestamps are equal.

**REQ-reftable-log-order** (behavior, refines REQ-reference-history-read): History
reading MUST return surviving history entries in descending
update-index order, omitting existence markers rather than sorting by
author timestamps.

**REQ-reftable-log-message** (invariant): A written history entry MUST
preserve its supplied message without truncating it to a chosen block
size.

> Log tombstones retain the index of the older log entry they delete;
> unlike new reference updates, those keys need not fall in the new
> table's header index range. Native reference deletion writes just
> such tombstones. A log-only table starts immediately after its file
> header, with that header included in the first block's offsets.
> Git truncates messages to half its configured block size, 2,048
> bytes at the default. Preserving them here is deliberate. The
> native record reader accepts messages without a final newline, but
> `reflog show --format=%gs` drops their final byte. The store returns
> their complete message instead. The history entry term and invalid
> history entry error in [reflog](reflog.md) define input
> admission, with the block-size limit stated here. Block-size
> selection does not authorize truncation. Two updates writing entries
> for the same reference (including a configured tracked symbolic reference
> such as `HEAD`) in one batch are a duplicate update under
> REQ-reference-batch-once.

### History lifecycle

**REQ-reftable-history-transfer** (wire): A transfer MUST copy surviving
source log records under the destination name with their original
update indexes and value fields, tombstoning old source keys on rename
and retaining destination keys not supplied by the copied history,
with a copied source record replacing the destination at an equal key.

**REQ-reftable-history-transfer-entries** (wire): Native-compatible rename
MUST append source-tip-to-absent and absent-to-source-tip entries under
the destination at two successive fresh update indexes; copy appends
only absent-to-source-tip at one fresh index, using the caller's
verbatim transfer message and identity without truncation.

**REQ-reftable-history-transfer-head** (wire): When a rename configures a
retargeted symbolic reference (such as `HEAD`) and that symbolic reference
targets the source reference, the rename MUST retarget it to the destination
and, when its history exists or symbolic-reference log recording is selected,
include its tip-to-absent log entry at the deletion index in the transfer table
when routed to that stack (or a preceding linked-stack publication
otherwise) followed by absent-to-tip with the same rename identity,
time and verbatim message at retargeting, touching no symbolic
reference when retargeting is unset.

**REQ-reftable-history-transfer-range** (wire): A transfer table MUST use
its fresh index or two-index range as header bounds, with the new
reference at the creation index and the removed source at the deletion
index, refusing index exhaustion before publication.

**REQ-reftable-history-append-layout** (wire): A reftable history append
MUST publish, in the stack the name is routed to, one table whose
only record is the entry's type-1 log record at the publication's
fresh update index, with no reference record.

**REQ-reftable-history-list-layout** (behavior): A reftable history listing
MUST yield each name in the stack (or composed worktree stacks) belonging
to the store's enumerable reference domain (under configured excluded-names
and validator enumeration-filter predicates) and passing active
validator admission that has at least one nondeleted log record,
existence markers included.

**REQ-reftable-history-delete-records** (wire): Entry deletion or whole-log
removal MUST publish type-0 records at the exact removed log keys,
with rewrite publishing replacement type-1 records at retained keys
and any selected tip change as a reference record in that same table.

**REQ-reftable-history-delete-set** (behavior): Selected-set deletion MUST
apply REQ-reference-history-empty-selection when empty, otherwise publish
one table containing all selected log-key tombstones, any
rewritten retained entries, any required existence marker and the
selected reference update or deletion, under
REQ-reftable-history-delete-records and REQ-reftable-history-guarantee, rather
than publishing a table per ordinal.

**REQ-reftable-history-rewrite** (wire): Rewrite MUST retain the oldest
surviving entry's original old id and set every later old id to the
preceding retained new id, preserving every other field and key.

**REQ-reftable-history-empty-marker** (wire): An emptied but retained log
MUST have a type-1 existence marker at the publication's fresh index,
with zero old and new ids, empty identity and message, zero timestamp
and zone, distinct from a history entry and yielding no object roots.

**REQ-reftable-history-marker-read** (wire): Reading a type-1 log record MUST
classify it as an existence marker exactly when both object ids are
zero, regardless of its identity, timestamp, zone or message fields.

**REQ-reftable-history-exists** (behavior): History existence MUST report
whether any nondeleted log record for the name exists, including an
existence marker, while history enumeration omits that marker.

**REQ-reftable-history-remove-marker** (wire): Whole-log removal or direct
reference deletion MUST tombstone existence markers and history entries,
without adding a new marker or retaining `refs/stash` specially,
independently of `core.logAllRefUpdates`, with symbolic-reference
deletion retaining its log under REQ-reftable-delete-history.

**REQ-reftable-history-guarantee** (invariant): History operations MUST give
atomic over each transfer or history-edit table's reference and log
effects in one stack, and execute in ordered phases over any configured
retargeted-symref retargeting and across stacks under the existing
ordering, exclusion and durability rules, including separately routed
linked symref history.

> Native reftable rename encodes deletion and creation separately;
> `reflog show` hides the zero-new-id entry. Files rename instead has
> one tip-to-tip branch entry; when symref retargeting opts into `HEAD`,
> both layouts add tip-to-zero and zero-to-tip to `HEAD` for an own
> rename. Native reftable transfer keeps
> noncolliding destination log keys, merging histories on replacement;
> files replaces the destination log. Native rewrite differs at the
> oldest survivor: reftable retains its old id, files writes zero.
> These are layout-specific native bytes, not an instruction to make
> additional stash entries. Log replacements keep historical keys
> outside the new table's fresh header range, as tombstones do.
> The existence marker is native: native Git's reflog-expiry and
> reflog-creation table writers emit it, and native readers classify by
> the two zero ids alone, not by the other value fields.

## Locking and publication

**REQ-reftable-native-lock** (structural, refines REQ-reference-interop-locks): A
writer replacing a stack's list MUST exclusively create
`reftable/tables.list.lock` in that stack before reading the list and
checking the state it will replace.

**REQ-reftable-lock-bound** (behavior): A writer MUST use a caller-supplied
finite nonnegative lock wait bound, with zero meaning one non-waiting
exclusive-create attempt.

**REQ-reftable-lock-timeout** (behavior, refines REQ-filesystem-lock-wait): A writer
unable to acquire a lock within that bound MUST fail with lock held
carrying its path.

**REQ-reftable-library-serial** (invariant, refines REQ-reference-serial): Batches
on a reftable store MUST serialize in-process and acquire the stack's
native `tables.list.lock` (in deterministic stack order when a linked
worktree view updates both the worktree stack and the common stack)
until the batch ends, without writing proprietary lockfiles.

**REQ-reftable-coordination-death** (invariant): Holder death MUST release
that holder's whole-batch exclusion.

> Whole-batch exclusion orders library batches; taking stack locks in
> routed-path order is an option rather than another exclusion rule.
> A crash can leave a native lock file. The caller removes it after
> judging that no holder is alive; opening never removes it.

**REQ-reftable-check-all** (invariant, refines REQ-reference-batch-checked): A
batch MUST check every update using freshly reloaded locked stacks
before replacing any table list.

**REQ-reftable-update-index** (wire): A publication appending a table MUST use
an update index greater than the maximum index of its current stack,
starting at 1 for an empty stack, failing with storage failure before
publication when that maximum is already `2^64 - 1`, without wrapping.

**REQ-reftable-batch-table** (wire): The newly appended table for a batch's
step MUST use that step's index as both header bounds and as the index
of its new reference values and new history entries.

**REQ-reftable-batch-switch** (behavior, refines REQ-reference-batch-unit): A
step within one stack MUST become visible at the atomic replacement
of `tables.list` that appends its new table.

**REQ-reftable-batch-history-unit** (invariant): Reference records and
history effects in the same stack for a step MUST be selected by the
same table-list replacement.

**REQ-reftable-cross-stack** (behavior, refines REQ-reference-stepwise): In a
worktree-composed reference store (`gitdir`) spanning a
linked worktree's private stack and the common shared stack, a batch
MUST publish one step per affected stack in an order whose intermediate
views have no new name conflict, a stack step being history-only when
that stack carries only tracked-symref history, with at most one
trailing history-only publication when that stack's reference step
preceded the other stack's reference step whose history also belongs to
the first stack.

**REQ-reftable-other-log-step** (invariant, refines REQ-reference-batch-entries):
In a worktree-composed reference store, a history-only effect in another
stack MUST be published no earlier than the step applying the reference
update it records, using a trailing history-only publication when the
destination stack's reference step has already been published.

**REQ-reftable-lock-scope** (invariant): A batch MUST keep the supplied coordination
lock hold across all of its stack publications and their durability work,
without asking for a nested hold.

**REQ-reftable-prepare-table** (behavior): Publication MUST write and sync
the complete new table before installing its final unique filename.

**REQ-reftable-table-name-durable** (invariant): The final table name MUST
be durable, by syncing its containing directory, before the new table
list can become durable.

**REQ-reftable-publish-list** (behavior, refines REQ-filesystem-publish-bytes):
Publication MUST write and sync the complete replacement list in
`tables.list.lock`, atomically rename it to `tables.list`, and sync the
stack directory before success.

**REQ-reftable-step-durable** (invariant): A multi-stack batch MUST make a
completed stack step durable before publishing a later step that
relies on it.

**REQ-reftable-release** (invariant): An ended operation MUST leave none of
its own table-list or compaction lock files held.

> A batch deleting `foo` and creating `foo/bar` within one stack has
> no intermediate view: the new table contains a deletion and a new
> value. Accepting it follows the final-state rule; native git rejects
> the batch despite the format being able to encode it.
> Cross-stack steps do not give a cross-stack transaction.
> REQ-reference-stepwise and REQ-reference-batch-conflict-only permit name conflict
> when neither stack order is legal. For example, replace shared
> `refs/bisect` with shared `refs/worktree`, and private
> `refs/worktree/x` with private
> `refs/bisect/x`, in one linked view. Both the initial and final
> views are conflict-free; either stack published first introduces a
> conflict. Splitting a declared atomic group would not realise the
> parent's group contract; this is the refused transition stated above.
> A second ordering constraint comes from shared branch history in
> the linked stack's `HEAD`; the history effect follows the branch
> step. When the linked reference step goes first, its `HEAD` history
> follows in a trailing publication after the shared step.

## Deletion, expiry and compaction

**REQ-reftable-delete-reference** (wire): Deleting a reference MUST publish
a type-0 reference record overriding every older value of its name.

**REQ-reftable-delete-history** (wire): Deleting a direct reference MUST
publish log deletion records for all its surviving log keys in the
same stack publication as its reference deletion, while deleting a
symbolic reference itself leaves its surviving log records unchanged.

**REQ-reftable-expire-success** (behavior): Reftable expiry MUST implement
REQ-reference-history-expire.

**REQ-reftable-expire-hold** (invariant): History expiry MUST keep its
supplied coordination lock hold from before reading the locked history through
durable completion of its withdrawal of history roots.

**REQ-reftable-expire-records** (wire): Expiry publication MUST follow
REQ-reftable-history-delete-set.

**REQ-reftable-compact-success** (behavior): Successful table compaction
MUST preserve the entire stack's visible reference values, peeled
values and retained history entries.

**REQ-reftable-compact-guarantee** (invariant, refines
REQ-operations-guarantee-named): Compaction MUST give atomic over its selected
stack replacement at tables.list publication, durable on success,
followed by per-file atomic retirement of superseded files under
REQ-reftable-compact-durable, reporting the published replacement and every
removed, retained, failed or unattempted retirement separately.

**REQ-reftable-auto-select** (behavior): A read-only auto-compaction inquiry
MUST select none or a valid contiguous compaction range `[start, end)` of at
least two tables through the configured compaction policy (defaulting to a
geometric byte-size policy parameterized by the resolved integer factor in
1 through 255, with omitted or zero factor selecting default 2), rejecting any
custom policy that returns an out-of-bounds or fewer-than-two-table selection
as invalid options and returning the observed table names, byte sizes and
factor for one coherent stack under REQ-reftable-stack-read without acquiring
writer locks, publishing tables or cleaning unlisted files.

Under the default geometric policy, stacks with fewer than two tables or whose
observed oldest-to-newest byte sizes already satisfy `size[i-1] >= factor * size[i]`
for every adjacent pair select none; otherwise the policy selects a contiguous
range covering the newest violating pair and extending left across older tables
whose size falls below `factor` times the cumulative byte size of the selected
range.

**REQ-reftable-auto-ending** (behavior): Inquiry MUST finish with its
selection for finite readable stacks and valid factor, or with
invalid compaction factor before cancellation for an invalid factor,
or invalid reftable options with observed tables for an invalid custom
policy selection, or corrupt, storage failure or cancelled with partial
observations when those causes prevent completion, checking initial
cancellation before reads, with later compaction retaining
REQ-reftable-compact-recheck rather than treating this observation as a
reservation.

> Any contiguous compacted range preserves on-disk reftable compatibility with
> native Git readers and writers (REQ-conformance-nonwire-heuristics). Auto
> `pack-refs` on a reftable stack delegates to this selector rather than the
> files-backend loose-reference threshold policy.

**REQ-reftable-compact-locks** (structural): A compaction MUST acquire each
input table's `<basename>.lock` by exclusive creation while holding
`tables.list.lock`, retaining the input locks through replacement.

**REQ-reftable-compact-recheck** (invariant): A compaction that releases
the list lock while writing its replacement MUST reacquire it and
verify the same contiguous inputs are still selected before publishing
their replacement in the current list.

**REQ-reftable-compact-install** (invariant): A compacted table's final name
MUST be installed only while holding `tables.list.lock`, retained
through the replacement list's publication.

**REQ-reftable-compact-range** (wire): A compacted table MUST carry the
minimum and maximum header indexes of its input range as its own
header bounds, retaining surviving records' original update indexes.

**REQ-reftable-compact-tombstone** (invariant): Compaction MUST retain a
reference or log deletion record whenever removing it would expose an
older value in a table outside the compacted range.

**REQ-reftable-compact-empty** (behavior): Compaction with no surviving
records MUST publish a list with its input range removed, without
requiring an empty replacement table.

**REQ-reftable-compact-durable** (invariant): Input tables MUST be unlinked
only after their replacement list and any replacement table are
durable.

**REQ-reftable-compact-open-readers** (behavior): Inability to unlink a
retired table because a reader still has it open MUST leave that
unlisted file for later explicit cleanup without undoing the compacted
stack.

**REQ-reftable-cleanup** (invariant): Explicit cleanup of an unlisted table
MUST occur under the list lock only when its maximum update index is
no greater than the current stack's maximum and it is not protected
by a compaction lock.

**REQ-reftable-cleanup-success** (behavior): Successful cleanup MUST remove
the eligible unlisted tables it observed, except those whose unlink
is prevented by a reader still holding them open.

**REQ-reftable-cleanup-guarantee** (invariant, refines
REQ-operations-guarantee-named): Cleanup MUST execute per-file over individual
atomic unlisted-file removals under REQ-reftable-cleanup, syncing each
removal before the next step and retaining completed, retained, failed
and unattempted paths in its result or error, with uncertain
post-removal durability reported as outcome unknown.

**REQ-reftable-maintenance-explicit** (invariant): Opening, reads and batches
MUST NOT compact tables or expire history as automatic maintenance.

> Physical bytes of deleted log entries can remain in older tables;
> only the merged, nondeleted entries are history and object roots.
> Expiry changes that set explicitly. Compaction does not expire it
> as a side effect. Native git automatically compacts during writes;
> separating it here makes the maintenance boundary explicit.
> Native git drops direct-reference history on deletion, but retains
> a symbolic reference's log after `update-ref --no-deref -d`.
> The retained symbolic log remains readable after deletion. Requested
> dangling-symbolic history is encoded with absent ids and therefore
> reads as an existence marker; native git skips that write.
> REQ-reference-batch-entries supplies the deletion exception to
> presence of a requested entry at batch success. Index exhaustion is
> storage failure: the store cannot take another update in its format.
> Native cleanup unlinks unlisted tables without consulting compaction
> locks; the list lock protects installation of the replacement's final
> name until that name is listed.

## Durability and opening

**REQ-reftable-barrier-files** (behavior, refines REQ-reference-barrier): Every
batch update, history, and compaction publication in
`stores/reference/reftable` MUST make its new `.ref` table, `tables.list`,
and stack directory crash-durable via lockfiles (`fsync` + atomic rename +
directory sync) before returning, without requiring a separate post-hoc
barrier call.

**REQ-reftable-open-success** (behavior): A successful open MUST yield a
reftable reference store over the supplied stacks and hash format
without writing, compacting, removing leftovers or completing an
interrupted operation.

**REQ-reftable-open-outcomes** (behavior): Opening that ends MUST end in
success, invalid name, invalid reftable options, corrupt, storage
failure or cancelled, with the corresponding cause present in the
supplied options or stack metadata.

**REQ-reftable-open-live** (behavior): Opening with valid options MUST succeed
when the supplied directories are readable, the table metadata it needs
decodes with the repository's hash format, storage answers without
failure and cancellation remains unraised, including empty stacks.

**REQ-reftable-open-cancel** (behavior): Opening with valid options begun with
its cancellation signal already raised MUST fail with cancelled before
reading storage.

> Table data and names precede list durability. Directory sync after
> list replacement also makes tombstones durable before collection
> relies on their root withdrawals. Opening does not adopt an orphan
> table or infer a pending transaction from its name.

## Operation endings and interoperation

**REQ-reftable-reference-outcomes** (behavior, refines REQ-reference-outcomes):
Reference operations MUST use the parent's permitted endings (plus
invalid reftable options when per-operation reftable options violate
REQ-reftable-writer-options), treating lock wait expiry as lock held carrying
the lock path, failed storage demands before publication as storage
failure, and unestablished durability after publication as outcome
unknown.

**REQ-reftable-reference-live** (behavior): Reference operations supplied valid
reftable options MUST meet the parent's success-owed conditions for every
supported native table form, without requiring compaction or a rewrite to
this writer's chosen block size or table version.

**REQ-reftable-reference-precedence** (behavior): Reference operations MUST
reject invalid reftable options and apply the parent's invalid-name,
cancellation and batch-error ordering before choosing among other
encountered errors.

**REQ-reftable-maintenance-outcomes** (behavior): Compaction, auto-compaction
inquiry, cleanup and expiry that end MUST end in success, invalid name,
invalid compaction factor, invalid reftable options, lock held, corrupt,
storage failure, cancelled or outcome unknown, each only with its defined
cause present, with expiry additionally admitting the parent's
history-operation input and reference-expectation errors, without a
history selection changed ending for its predicate selection.

**REQ-reftable-maintenance-live** (behavior): Compaction, cleanup and expiry
MUST succeed when their supplied names and reftable options are valid,
needed records decode, required locks become available within their
bounds, storage succeeds and cancellation remains unraised, with expiry
also meeting REQ-reference-history-live.

**REQ-reftable-maintenance-precedence** (behavior): Maintenance MUST reject an
invalid supplied name, invalid compaction factor or invalid reftable
options before cancellation already raised, and an already raised
cancellation before storage access.

**REQ-reftable-git-read** (wire): Every native-format table and list this
store writes MUST be readable by the pinned Git oracle in a repository of
the same hash format.

**REQ-reftable-git-write** (behavior): This store MUST read tables and lists
the pinned Git oracle reads in the versions specified here, including aligned and
unaligned tables, log-only and empty tables, peeled records, optional
object blocks and multilevel indexes.

**REQ-reftable-dummy-files** (invariant): Reftable reads MUST ignore the
repository-recognition dummy `HEAD` containing
`ref: refs/heads/.invalid` plus LF and dummy `refs/heads` file as
reference values, using the table records instead, including the routed
linked-view stubs written under REQ-repository-directory-ref-worktree-stubs.

> Repository creation supplies those dummy files, `refs/` and the
> `extensions.refStorage=reftable` declaration. Format migration is
> repository maintenance, not an implicit effect of opening a store.
> Native and library writers share list and compaction locks. Native
> git does not take in-process library batch locks;
> [object removal](../object/removal.md) guarantees beside it have
> git's grace-period limits. Mandatory file and directory durability is
> stronger than relying on native configuration to choose which
> reference metadata to sync.
