# The index in a file (`.git/index`)

This realises [the index](index.md) in native Git's
`.git/index` file using atomic lockfile persistence (`.git/index.lock`),
with `DIRC` and `sharedindex.<hex>` split-index persistence in
`stores/index/file` composed by `gitdir` (adding sparse-directory expansion
and optional worktree registration checks).
The repository supplies its hash format and the worktree's repository
directory. [File trees](filesystem.md) and lockfiles govern access and
atomic publication; the [directory layout](directory.md) supplies the
private paths. The binary format is native Git's `DIRC` index versions 2,
3 and 4 together with its cached stat-fingerprint comparison rules.

## Terminology and inputs

**unknown index extension** (term): the error kind caused by an index
extension whose first signature byte is outside ASCII `A` through `Z`
and whose meaning this store does not implement.

**invalid index option** (term): the error kind caused by a requested
index version outside 2 through 4, a negative wait bound, or an
unrecognised fingerprint comparison option.

**REQ-index-file-location** (wire): The index file MUST be `index` in the
worktree's repository directory, including a linked view's own
`worktrees/<id>/`, rather than the common directory's index.

**REQ-index-file-inputs** (structural): The `.git/index` persistence layer MUST
accept pure typed options (file tree, target index version,
split-index, fingerprint comparison, and lock wait-bound options) with
zero `git config` key parsing or environment reads; compatibility translation maps
`GIT_INDEX_VERSION`, `index.version`, `index.skipHash`,
`feature.manyFiles`, `core.checkStat`, and `core.trustctime` into those
typed options.

**REQ-index-file-config-version** (behavior): When compatibility translation maps
native Git configuration into typed index options, it MUST use an
explicit version ahead of supplied `GIT_INDEX_VERSION`, then
`index.version`, then 4 when `feature.manyFiles` selects it, otherwise
the lowest version able to represent the entries.

**REQ-index-file-version-write** (wire): A write MUST use version 4 when
requested, otherwise version 3 if any entry has extended flags and
version 2 if none does, treating requested 2 or 3 as git does.

> Git's internal default is 3, demoted to 2 without extended flags.
> Its `index.version` initializes new indexes; it normally preserves
> an existing version 4. This writer chooses the lowest sufficient
> version unless the resolved input requests 4. Invalid direct options
> are refused rather than replaced by git's warning-and-default policy.

## Header and entries

**REQ-index-file-header** (wire): An index MUST begin with `DIRC`, a four-byte
version and a four-byte entry count, followed by that many entries,
extension records and the hash-format-sized trailer.

**REQ-index-file-byte-order** (wire): Every fixed-width multibyte integer in
the index MUST be unsigned big-endian.

**REQ-index-file-versions-read** (wire): Reading MUST accept versions 2, 3 and
4 with the repository's hash format, independent of the write option.

**REQ-index-file-entry-fields** (wire): An entry MUST encode, in order,
four-byte ctime seconds, ctime nanoseconds, mtime seconds, mtime
nanoseconds, device, inode, mode, uid, gid and size, the raw object id,
two-byte flags, conditional two-byte extended flags and its path.

**REQ-index-file-mode** (wire, refines REQ-index-mode): Written ordinary entry
modes MUST be octal `100644`, `100755`, `120000` or `160000`, with
unused mode bits zero.

**REQ-index-file-flags** (wire): The flags word MUST encode assume unchanged
at `0x8000`, presence of extended flags at `0x4000`, stage number in
bits 12 and 13, and the smaller of the full path's byte length and
`0xFFF` in its low twelve bits, using zero length for a nameless
physical replacement entry in a split index.

**REQ-index-file-extended-flags** (wire): Extended flags MUST encode skip at
`0x4000` and intent to add at `0x2000`, with other bits zero and the
word absent when neither mark is set on a written entry.

**REQ-index-file-extended-version** (wire): An entry with extended flags MUST
use version 3 or 4, never version 2.

**REQ-index-file-path-padding** (wire): Versions 2 and 3 MUST encode the full
path followed by one through eight zero bytes, including its
terminator, making the entire entry length a multiple of eight.

**REQ-index-file-path-v4** (wire): Version 4 MUST encode a path as a varint
giving bytes removed from the preceding path's end, then a
zero-terminated suffix, without alignment padding, using the empty
preceding path for the first entry.

**REQ-index-file-varint** (wire): The path varint MUST start with a byte's
low seven bits and, while its high bit is set, consume another byte
and replace the value by `(value + 1) * 128` plus its low seven bits.

**REQ-index-file-saturated-name** (wire): A name length of `0xFFF` MUST mean
that the complete name extends to its zero terminator, not that the
name is exactly 4095 bytes long.

**REQ-index-file-checksum-write** (wire): The trailer MUST be the repository
hash format's digest over every preceding byte, without an object
header.

**REQ-index-file-checksum-read** (behavior): Reading MUST verify a nonzero
trailer against the preceding bytes, treating an all-zero trailer as
git's `index.skipHash` form with no recorded checksum.

**REQ-index-file-damage** (behavior): A bad nonzero checksum, truncated field,
entry or extension, unsupported version, invalid flags, invalid path,
invalid mode, duplicate stage, invalid ordering or prefix, or a path
at both stage 0 and a higher stage MUST fail reading with corrupt,
carrying the file and the offending offset or path.

> Native `ls-files` accepts a damaged checksum that `fsck --cache`
> rejects. This reader checks every nonzero checksum. Native plumbing
> can write one path at stage 0 and stage 2 together; this store
> refuses that form under REQ-index-one-or-stages.

## Extensions

**REQ-index-file-extension-envelope** (wire): Each extension MUST consist of
a four-byte signature, a four-byte payload length and that many bytes
of payload, wholly before the trailer.

**REQ-index-file-optional** (behavior): Reading MUST ignore an unknown
extension whose first signature byte is ASCII `A` through `Z`.

**REQ-index-file-required** (behavior): Reading an unknown required extension
MUST fail with unknown index extension carrying its four signature
bytes.

**REQ-index-file-unknown-write** (wire): Rewriting MUST omit unknown optional
extensions rather than copy payloads whose validity is unknown.

**REQ-index-file-derived** (wire): Rewriting MUST omit `UNTR`, `FSMN`, `EOIE`,
`IEOT` and any invalidated `TREE` records rather than preserve stale
cached data, emitting `TREE` only when valid cache-tree records are
retained or updated by tree building and cache-tree emission is enabled.

**REQ-index-file-derived-read** (behavior): Reading MUST accept those five
derived extensions without relying on them to determine entries,
fingerprint matches or the index tree.

> `TREE` is the cache tree; `UNTR` caches untracked files; `FSMN`
> contains a monitor token and validity bitmap. Dropping stale cached
> extensions costs acceleration, not entries. A stale `TREE` can give
> native git a wrong commit tree, so entry mutations invalidate affected
> `TREE` subtrees and tree building refreshes them. There is no monitor
> pairing in this writer.
>
> Git's offset extensions are independent of version 4. `EOIE` records
> the entry-end offset and a digest of preceding extension headers,
> and is last. `IEOT` records version 1 and offset/count pairs; version
> 4 paths restart compression at its block boundaries. Git defaults
> their recording on when `index.threads` is explicitly other than 1,
> subject to the respective `index.recordEndOfIndexEntries` and
> `index.recordOffsetTable` settings. `IEOT` additionally needs more
> than one block and thread support. This writer omits both.

**REQ-index-file-reuc-format** (wire): `REUC` MUST encode each saved path as
zero-terminated bytes, followed by three zero-terminated ASCII octal
modes for stages 1, 2 and 3 and, for each nonzero mode in that order,
the raw same-format object id, with zero mode denoting a missing side.

**REQ-index-file-reuc-retain** (invariant): A rewrite MUST retain resolve-undo
records except records explicitly cleared, consumed by unresolving a
path, or replaced by a newly saved resolution of that same path.

**REQ-index-file-reuc-save** (behavior): Resolving a conflicted path MUST save
its former higher-stage modes and ids in `REUC` before discarding
those stages from the replacement file.

**REQ-index-file-reuc-damage** (behavior): Undecodable resolve-undo payload
MUST fail reading with corrupt rather than be silently dropped.

**REQ-index-file-split-read** (behavior): Reading `link` MUST reconstruct the
full entries from `sharedindex.<hex-digest>` beside the index, apply
its EWAH delete and replace bitmaps against original shared positions,
inherit names for nameless replacement entries and merge the remaining
new entries by path and stage.

**REQ-index-file-split-zero** (wire): A zero shared digest in `link` MUST mean
there is no shared-index dependency.

**REQ-index-file-split-check** (behavior): Reading a nonzero shared digest
MUST verify the shared file's digest and bounds of both bitmaps before
yielding entries, reporting corrupt for disagreement and storage
failure for a missing required shared file.

**REQ-index-file-split-bitmaps** (behavior): A `link` payload containing only
the shared digest, without its two bitmaps, MUST fail reading with
corrupt, carrying the index path and extension offset.

> Git's parser accepts the digest-only payload, but `ls-files` can
> crash while reconstructing its entries. This reader refuses it.

**REQ-index-file-split-write** (wire): A write requested in split form MUST
either encode an incremental `link` delta of EWAH delete and replace
bitmaps plus local replacement and added entries against an existing
valid shared index within the configured change-percent threshold or
publish a complete immutable shared index with an empty-delta `link`
worktree index, retaining `REUC` in the worktree index.

**REQ-index-file-shared-publication** (invariant, refines
REQ-filesystem-publish-durable): A shared index MUST be durably published by
rename before the index naming it can become visible.

**REQ-index-file-split-default** (wire): A write without a split request MUST
write the reconstructed full entries without `link`, leaving existing
shared files alone.

**REQ-index-file-sparse-read** (behavior): Reading `sdir` MUST expand each
stage-0, skip-marked, mode-`040000` entry with a slash-terminated path
through its tree object into ordinary entries carrying skip, without
writing that expansion back during the read.

**REQ-index-file-sparse-errors** (behavior): Failure to obtain or decode a
tree needed for sparse expansion MUST propagate its object-source
error rather than omit that directory's entries.

**REQ-index-file-sparse-write** (wire): This store MUST write expanded
entries, without sparse directory entries or `sdir`.

## Directory fingerprints

**REQ-index-file-stat-form** (wire): The
directory pairing MUST record git's cached ctime, mtime, device,
inode, uid, gid and size beside the entry's mode, retaining available
nanoseconds and reducing integer stat fields to their low 32 bits.

**REQ-index-file-stat-size** (wire): A positive file size whose low 32 bits
are zero MUST be recorded as `0x80000000`, as in git's size mapping.

**REQ-index-file-stat-options** (structural): The pairing MUST take
stat-check mode (default or minimal), whether ctime is trusted, executable-bit and
symlink capabilities, nanosecond and device comparison choices, and
whether fingerprints are trusted at all, as explicit inputs
corresponding to the native platform and settings.

**REQ-index-file-stat-distrust** (behavior): With fingerprints not trusted, the
pairing MUST answer cannot tell for every entry, recording stat fields
on writes as it otherwise would.

> No git setting selects distrust. The like-git assembly's translation
> of git's settings leaves fingerprints trusted; distrust is a caller
> input available under any host profile.

**REQ-index-file-stat-default** (behavior): Default stat comparison MUST
compare mapped size, mtime seconds, uid, gid and inode, plus ctime
when trusted, nanoseconds when enabled and device when enabled.

**REQ-index-file-stat-minimal** (behavior): Minimal stat comparison MUST
compare mapped size and whole-second mtime, omitting ctime, ownership,
inode, device and subsecond timestamp comparisons.

**REQ-index-file-stat-kind** (behavior): The stat comparison MUST check kind
and the regular file's owner executable bit when supported, accepting
a regular file for a symbolic link only when symlinks are unsupported,
and comparing a gitlink's resolved commit rather than its stat fields.

**REQ-index-file-stat-marks** (behavior): Entry comparison MUST apply git's
skip, assume-unchanged and intent-to-add rules in that order before
stat comparison, with the first two being caller-visible promises
rather than proof that a fingerprint matches.

**REQ-index-file-racy** (behavior): A non-gitlink whose cached mtime is not
older than the index file's nonzero mtime at the selected timestamp
precision MUST yield cannot tell from stat comparison when its other
stat fields match, requiring comparison of content as stored.

**REQ-index-file-stat-zero** (behavior): A zero cached size with a nonempty
blob id MUST yield cannot tell even when the observed file is empty.

**REQ-index-file-smudge** (behavior): Rewriting a racy entry whose stat fields
match but whose stored-content comparison differs MUST weaken its
cached fingerprint by writing size zero, without changing its id.

**REQ-index-file-stat-matching-refresh** (behavior): An explicit refresh that
finds matching content MUST retain its actual mapped size, rather than
smudge the entry solely because its timestamp is racy.

**REQ-index-file-stat-absent** (wire): An entry with no fingerprint MUST write
zero stat fields, interpreted by this pairing as cannot tell.

**REQ-index-file-stat-blind** (structural): The
pairing MUST state that stat comparison cannot see a content edit
keeping size, kind and compared executable bit unchanged and restoring
every stat field the selected comparison reads: mtime, and under
default comparison ctime when trusted, inode, uid, gid and device when
enabled, at the selected timestamp precision and field truncation.

> The native stat test is a heuristic. With `core.checkStat=minimal`,
> a same-size content edit followed by restoring an older mtime passes
> it, even though the content differs. Within the blind set declared
> by REQ-index-file-stat-blind, an unchanged answer is permitted. The racy rule
> closes the same-tick case, not this older-timestamp alias. The caller
> can select REQ-index-file-stat-distrust to require content comparison.

## Index replacement and locking

The directory index store writes only standard native Git `index`,
`index.lock` and `sharedindex.<hex-digest>` files—never a proprietary
sidecar file.

**REQ-index-file-no-private-sidecars** (wire): The directory index store MUST
NOT create proprietary sidecar files in the
worktree's repository directory.

**REQ-index-file-entry-digest** (wire): Logical entry comparison across index
snapshots MUST compare the entry count and, in index order, each path,
stage byte, mode, raw object id and entry flags (`intent-to-add`,
`skip-worktree`, `assume-unchanged`), excluding cached stat
fingerprints, file version, extensions, padding and the file checksum,
using expanded entries for split and sparse files.

**REQ-index-file-registration-check** (behavior): A linked worktree's index
replacement MUST verify under in-process registry coordination that its
registration still exists before creating `index.lock`, ending with not
registered and carrying the named worktree if it does not.

**REQ-index-file-index-exclusion** (structural, refines
REQ-index-replace-exclusive): A replacement MUST acquire `index.lock` by
exclusive file creation (`O_CREAT|O_EXCL`) before loading the update
snapshot, using `index.lock` as the index's temporary file through its
rename or abandonment.

**REQ-index-file-wait** (behavior, refines REQ-filesystem-lock-wait): Acquiring
`index.lock` MUST consume the caller-supplied finite wait bound,
reporting lock held with `index.lock` as the obstructing path if the
bound expires.

**REQ-index-file-snapshot-token** (behavior): A snapshot taken without
exclusion MUST retain its immutable decoded, expanded index value and
observed presence, with the context required by selected
recovery and fingerprint checks, without reconstructing the
old value later from changed shared-index or sparse-tree dependencies.

**REQ-index-file-replaced-check** (behavior, refines
REQ-index-replace-optimistic): Replacement under `index.lock` MUST obtain
and decode the current state under REQ-index-file-record-read and compare it
with the retained snapshot by index value agreement, reporting index
replaced before publication for a differing value or presence, without
treating re-encoding as that cause or converting a required
decoding/source failure into an equality answer.

**REQ-index-file-value-agreement-scope** (invariant): Value agreement MUST NOT
replace required split/shared-index and sparse-tree validation,
captured reference or recovery expectations, or
fingerprint-context checks.

**REQ-index-file-replacement-evidence** (behavior): Conformance MUST exercise
equivalent v2/v3/v4 and expanded/split/sparse representations, changed
resolve-undo/stat fields, and missing or damaged representation
dependencies.

**REQ-index-file-index-publish** (behavior, refines REQ-filesystem-publish-bytes):
The complete replacement index MUST be synced in `index.lock` before
that file is renamed over `index`.

**REQ-index-file-index-name-durable** (invariant, refines
REQ-filesystem-publish-durable): The index's containing directory MUST be
synced after `index.lock` is renamed over `index`.

**REQ-index-file-record-read** (behavior, refines REQ-index-snapshot): A read
MUST obtain a consistent `index` snapshot, retrying within the caller's
wait bound when a concurrent rename replaces the file during reading and
ending with lock held carrying the index path on expiry.

**REQ-index-file-no-index** (behavior): An absent `index` file MUST represent
empty entries.

**REQ-index-file-abandon** (behavior, refines REQ-filesystem-publish-abandon): Failure
before replacement visibility MUST leave the old `index` file in place,
removing only the operation's temporary files and `index.lock` unless
cleanup itself fails.

**REQ-index-file-late-failure** (behavior, refines REQ-filesystem-publish-unknown):
Unestablished durability after `index.lock` rename MUST report outcome
unknown with the affected paths and known completed renames.

**REQ-index-file-late-cancel** (behavior, refines
REQ-filesystem-publish-late-cancel): Cancellation after replacement visibility
MUST finish the required index durability work, returning success if
established and outcome unknown otherwise.

## Endings and interoperation

**REQ-index-file-success** (behavior): A successful read MUST yield the
decoded full entries and extension data, and a successful write
the same entries and flags requested, with the durability specified
above and resolve-undo data preserved by its rules.

**REQ-index-file-outcomes** (behavior, refines REQ-index-outcomes): An operation
MUST end in success or a parent index error, unknown index extension,
invalid index option, not registered, a file-tree error or an
object-source error from sparse expansion, each only when its defined
cause is present.

**REQ-index-file-error-kinds** (behavior): Unknown index extension and invalid
index option MUST be distinguishable from each other and all other
error kinds, carrying the signature or rejected option respectively.

**REQ-index-file-precedence** (behavior): An operation MUST apply the parent
index's already-cancelled rule before storage access, then validate
its options before taking locks, and check optimistic replacement
before changing the stored value.

**REQ-index-file-live** (behavior): An operation MUST succeed when its input
value and options are valid, needed files and sparse trees decode,
registration and replacement checks pass, `index.lock` becomes
available within the bound, storage succeeds and cancellation remains
unraised.

**REQ-index-file-native-read** (wire): Every written native index or shared
index MUST be readable by the pinned Git oracle with the same expanded paths,
stages, modes, ids and entry flags, using `ls-files --stage --debug`
as the entry oracle.

**REQ-index-file-native-write** (behavior): Reading MUST accept native
version-2, version-3, version-4, split, sparse and skipped-checksum
indexes in the specified forms, including native optional extensions,
subject to the stated corruption and required-extension refusals.

> Native git shares `index.lock` for index replacement exclusion. The
> checksum's collision-detection policy is independent of object
> identity's collision-detecting hash contract.
