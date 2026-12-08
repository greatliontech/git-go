# The index

A Git worktree's index is a projection of proposed content: for each path, a
mode and an object id, or the three sides of an unresolved conflict, with entry
flags, stat fingerprints, and optional extensions (`REUC`, `TREE`, `sdir`;
split-index `link` records belong to the wire representation in
[index-file.md](index-file.md)). It is concrete local state supporting format
versioning, ordered entry listing, path lookup, setting and removing entries,
loading a tree, and building and persisting an index tree, persisted on disk
via `.git/index` and `.git/index.lock` ([index-file.md](index-file.md)) or
held directly in memory: this document defines the index, its entries and their
order, how `.git/index` persistence reads and atomically replaces it, the
fingerprints that let status skip unchanged files, and building a tree from it.

The contract has the four parts of the store specifications: what
success means; the errors an operation can end in, each allowed only
when its cause is present; when success is owed; and the errors owed
ahead of the others.

## Terminology

**index** (term): a concrete index value holding a sorted set
of index entries together with the resolution record (`REUC`),
optional cache-tree (`TREE`), and sparse-directory state (`sdir`).

**resolution record** (term): the part of an index (`REUC`) that keeps, for
each path whose conflict was resolved since the record was last
cleared, the modes and ids of the stages the resolution replaced, so
that the resolution can be undone.

**invalid entry** (term): the error kind whose cause is that an
operation on the index (direct set, loading a tree, or index mutation) was
given a path that violates mandatory structural tree-path framing (empty,
leading or trailing `/`, `//`, `.` or `..` segments, or NUL bytes) or, when an
entry policy validator is bound, is not an admitted tree path as the object
builders specification defines one, a mode value the index does not admit, a
stage number outside 0 to 3, an object id that is the absent id or of another
hash format, a path that is a file and a directory at once against an existing
entry without leave to replace it, a path within a recorded submodule's path,
or a nested repository with no commit to record.

**index entry** (term): one entry item of an index: a tree path, a stage
number, a mode value, an object id and entry flags; optionally a stat
fingerprint of the file last known to match it.

**stage number** (term): one of four numbers an index entry carries: 0
for the one entry of a path that is not in conflict, and 1, 2 and 3 for
the common ancestor's, this side's and the other side's entry of a path
in conflict.

**entry flags** (term): three marks an index entry may carry: intent to
add, meaning the path is to be tracked but its content is not yet
proposed; skip, meaning the file tree need not hold the path; assume
unchanged, meaning status takes the file as matching its entry without
looking.

**conflicted path** (term): a tree path whose index entries have stage
numbers 1 to 3 and none has 0.

**index store** (term): the persistence backing of a worktree's index
(either atomic `.git/index` lockfile persistence in
[index-file.md](index-file.md) or an in-memory index holder): it reads a
snapshot of the index and replaces the persisted index all or nothing.

**index snapshot** (term): an index value as read at one moment,
taken either while holding `.git/index.lock` writer exclusion for a
replacement or without it, retaining observed file absence separately
from a present empty index.

**index value agreement** (term): equality of observed index presence,
the complete ordered expanded entries (paths, stages, modes, ids, all
entry flags, fingerprint presence and all retained fingerprint fields),
and complete resolution records (`REUC`). Encoding version, padding,
derived or ignored optional extensions and file identity/checksum
alone are not logical-value differences. Agreement
does not establish an authoritative revision or satisfy independently
required reference, recovery or working-content evidence.

**index tree** (term): the tree, with its subtrees, built and persisted
(via path tree building) from an index's entries with stage number 0
that do not carry intent to add; an index with a conflicted path has
none.

**unmerged** (term): the error kind whose cause is that a tree was to be
derived as settled from an index holding a conflicted path.

**index replaced** (term): the error kind whose cause is that a
replacement of a persisted index was asked on the strength of a
snapshot taken without writer exclusion (`.git/index.lock`) and the
current persisted index does not have index value agreement with that
snapshot when checked under writer exclusion.

## The value

**REQ-index-order** (invariant): The entries of an index MUST be ordered by
tree path, compared byte by byte, and within a path by stage number (with
path lookup, setting entries, removing entries, and loading a tree maintaining
this order).

**REQ-index-one-or-stages** (invariant): A tree path MUST have in an index
either exactly one entry, with stage number 0, or one entry for each of
some of the stage numbers 1, 2 and 3, and no other.

**REQ-index-paths** (invariant): Every entry's path MUST be a non-empty,
slash-separated relative tree path without leading or trailing `/`, empty
segments, `.` or `..` segments, or NUL bytes (and when an entry policy
validator is bound, satisfy that validator's admitted tree path and metadata
symlink rules), with no entry's path being a leading prefix, followed by `/`,
of the path of another entry with the same stage number.

**REQ-index-mode** (invariant): An entry's mode value MUST be one the
object builders specification admits for a regular file, an executable
file, a symbolic link or a submodule, never a directory.

> A path that is a file on one side of a merge and a directory on the
> other sits in the index as entries of different stage numbers, as
> git's three-way read leaves it; among entries of one stage number no
> such pair exists. Decoding a `.git/index` file holding two entries of
> one path at stage number 0 and at another, which git's plumbing can
> write, ends as [index-file.md](index-file.md) says.

> Git keeps four things in one `.git/index` file: the staged content,
> the conflict state, the flags, and the file times and sizes it last
> saw. All four are carried on the index and its entry records; stat
> fingerprints are used when paired with a confined file tree (`lib/filetree`,
> `stores/worktree/fs`).

## Reading and replacing

**REQ-index-snapshot** (behavior): Reading a persisted index MUST yield an
index snapshot: the entries and resolution records as held at one moment.

**REQ-index-replace** (behavior): Persisting a replacement index
in an index store MUST make the new index visible to every later read at
one moment (via atomic lockfile rename on `.git/index` for file-backed
stores), so that no read yields some entries of the old index and some of
the new.

**REQ-index-replace-exclusive** (invariant): A replacement made from a
snapshot taken under writer exclusion (holding `.git/index.lock` on a
file-backed store) MUST acquire that exclusion within the wait bound the
caller gave and hold it from the snapshot until the replacement is visible.

**REQ-index-replace-optimistic** (behavior): A replacement made from a
snapshot taken without writer exclusion MUST fail with the index
replaced error, changing nothing, when the persisted index checked under
writer exclusion does not have index value agreement with the snapshot;
an index put back to that complete value and presence, or absent at both
moments with the same projected value, counts as not replaced, without
waiving the operation's independent reference or recovery requirements.

**REQ-index-replace-evidence** (behavior): Conformance MUST exercise complete
value comparison with independent changes to flags, retained fingerprints
and resolution data despite equal tree content, stable
away-and-back values, absence versus present-empty state, and independently
invalidated recovery evidence, distinguishing value agreement
from an authoritative non-reused revision expectation.

**REQ-index-replace-durable** (behavior): A replacement that reports
success MUST have made the new index durable (`fsync` on `.git/index.lock`,
atomic rename to `.git/index`, and directory `fsync`), where the
storage outlives a crash.

**REQ-index-replace-crash** (invariant): After a crash, persisted index
storage MUST hold the index before a replacement or the index after it,
never a mixture.

**REQ-index-read-no-write** (invariant): Reading an index MUST change
nothing in persisted index storage.

## Fingerprints

**REQ-index-fingerprint-kept** (behavior): An operation that leaves a
file matching its entry, such as a checkout, an add or a reset that
writes the file, MUST record the file tree's fingerprint on the entry
when the pairing keeps one.

**REQ-index-fingerprint-none** (behavior): Setting an entry directly by
mode and id (direct set or tree load) without a file-tree
observation MUST record no fingerprint on it.

**REQ-index-fingerprint-use** (behavior): A comparison MUST use a
fingerprint only under its selected observation policy, with verified
comparison requiring evidence for the complete conversion context as
well as raw file state, and otherwise comparing content or reporting
unknown rather than silently treating an assumption as verification.

**REQ-index-refresh** (behavior): Refreshing an index MUST be an
operation the caller asks for, which records fresh fingerprints on
entries whose files match them and changes nothing else of any entry.

**REQ-index-fingerprint-weaken** (invariant): Persisting or updating an
index MUST NOT replace an entry's fingerprint, other than by a
refresh or an operation that leaves the file matching, except by one
that answers cannot tell.

> Refreshing is an optimisation; skipping it costs time, never
> correctness. Native git's low-level commands report a file without a
> fingerprint as changed until the index is refreshed.

## Writing and loading trees

**REQ-index-tree** (behavior): Building a tree from the index that succeeds
MUST persist and return the index tree, as path tree building in the object
builders specification builds it from stage-0 entries without intent-to-add,
updating the `TREE` cache-tree extension accordingly, while loading a tree into
the index populates stage-0 entries from that tree.

> When the default Git entry policy validator is bound, every entry of an
> index is already an admitted tree path with an admitted mode
> and a present id of the index's hash format, and no stage holds a path
> twice or as both file and directory; when no entry policy validator was
> bound on the index, path tree building enforces its own structural path
> rules when building the tree.

**REQ-index-tree-unmerged** (behavior): Building a tree from an
index with a conflicted path MUST fail with the unmerged error,
carrying the conflicted paths.

## How an operation ends

**REQ-index-outcomes** (behavior): An index operation that ends MUST end
in success or in failure with an error of one of these kinds: unmerged,
index replaced, invalid entry, lock held, corrupt,
storage failure, outcome unknown, cancelled, or a kind the store's
layout names.

**REQ-index-truthful** (invariant): An index operation MUST NOT fail with
an error of any of those kinds unless the cause, or the condition for
reporting it, that the term defining the kind states was present.

**REQ-index-kinds** (behavior): The unmerged, index
replaced and invalid entry errors MUST each be distinguishable by a
caller from every other and from every error kind the other
specifications define.

**REQ-index-cancel** (behavior): An index operation asked while its
cancellation signal is raised MUST fail with the cancelled error before
reading or changing the store.

**REQ-index-live** (behavior): An index operation asked while its
cancellation signal is not raised MUST succeed when the causes of
unmerged and index replaced are absent, the store's
records decode, the storage beneath it does not fail, the exclusion it
takes becomes available within the wait bound the caller gave, and the
signal is not raised before it ends.

## Concurrency

**REQ-index-concurrent** (invariant): An index store MUST meet every
requirement of this document for any number of reads and replacements
at the same time, from any number of processes sharing its storage.
