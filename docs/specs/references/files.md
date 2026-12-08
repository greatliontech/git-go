# References in files

This document realises [references](store.md) and [reflog](reflog.md) over git's loose
reference files, `packed-refs` and reflogs. `reference/files`
provides the pure byte and stream codecs for loose reference payloads,
`packed-refs`, `packed-refs` trait merging, transfer-temporary recovery,
and physical-inspection contracts without filesystem, lockfile, or `lib/check`
dependencies, `reference/reflog` provides reflog line and file codecs, and
`policy/fsck` provides reference verification policy and report contracts;
`stores/reference/files` is a single-mechanism store brick
over a reference directory, while `gitdir` reference-store assembly
and `worktree` composition (`1 Repository : 0..N Worktrees`) wire a linked
worktree's private files reference store (`worktrees/<id>/`) together with the
common repository files reference store via `reference/partition`. Object checks
and maintenance coordination retain the contract of [object removal](../object/removal.md).

The native format and interoperation baseline is the pinned Git oracle. The file
changes below distinguish a reference becoming readable from its change
becoming durable. Opening, maintenance and the inherited reference
operations have success, permitted errors, success owed and error
precedence rules below.

## Terminology and stated properties

**files reference store** (term): a reference store whose values are
loose reference files and `packed-refs`, with history in `logs/`.

**reference packing** (term): an explicit operation moving eligible
direct references into `packed-refs` without changing their values or
history, optionally removing their redundant loose files.

**REQ-reference-files-groups** (structural, refines REQ-reference-states): A files
reference store MUST state that each update changes at one instant,
without a group of distinct references changing atomically.

**REQ-reference-files-list-property** (structural, refines REQ-reference-states): A files
reference store MUST state that each value yielded to a prefix-scan
callback is from some moment during the scan, without promising one
moment for the whole scan.

**REQ-reference-files-case-property** (structural, refines REQ-reference-states): A files
reference store MUST state whether its filesystem can distinguish the
case of every reference path component, reporting case conflicts as
possible when it cannot.

**REQ-reference-files-history-property** (structural, refines REQ-reference-states): A
files reference store MUST state that history does not survive deletion
of its reference.

**REQ-reference-files-transition-refused** (structural, refines REQ-reference-states): A
files reference store MUST state that it refuses no kind of name
transition whose final state has no name conflict.

**REQ-reference-files-history-size** (structural, refines REQ-reference-states): A files
reference store MUST state that it records history entries whose name,
address and message together occupy at most 65,536 bytes, excluding the
line's separators, ids, timestamp, zone and final newline.

## Paths and membership

> Thus `files://store` uses `<common>/store/refs/`, `packed-refs`,
> `logs/` and real `HEAD`, not a file named `store` or a root already
> ending in `refs`. `gitdir` views coordinate through standard Git
> `.lock` files (`<ref>.lock` and `packed-refs.lock`).

**REQ-reference-files-common-paths** (wire, refines REQ-reference-view-shared): In
`gitdir`, a shared reference's loose path
MUST be its name relative to the common reference storage root.

**REQ-reference-files-private-paths** (wire, refines REQ-reference-view-private): In
`gitdir` and `worktree` composition
(`1 Repository : 0..N Worktrees`), a private reference's loose path MUST
be its name relative to the reference storage root for the repository's
own store, or to that root's `worktrees/<id>/` for a linked worktree's
view.

**REQ-reference-files-history-paths** (wire): A reference's history path MUST be
`logs/` followed by its name relative to the same directory as its loose
path, including `logs/HEAD` for that store or worktree view's `HEAD`.

**REQ-reference-files-packed-path** (wire): Shared packed references MUST be read
from `packed-refs` in the common reference storage root.

**REQ-reference-files-private-loose** (wire): In `gitdir`,
writes of private references MUST use loose files in
their worktree view's directory, never the shared `packed-refs`.

**REQ-reference-files-membership** (structural, refines REQ-reference-name-broken): Loose
reference membership MUST exclude brick-own control paths (`packed-refs`,
`packed-refs.new`, `logs`, `logs/*`), every path component beginning with
`.` or ending with `.lock`, any path or directory subtree excluded by
configured path-exclusion filters (used in `gitdir` for non-reference `.git`
metadata neighbors), and the entire subtree of any directory rejected by a
configured member-filter predicate, comprising all remaining relative
regular/symlink paths (and, when opted into `.git`-directory membership
filtering via `config/stores`, root-name files plus entries recursively under
each view's routed `refs/` directory).

**REQ-reference-files-other-root-files** (invariant): Files outside loose reference
membership — including brick control files, lock files, non-regular root
entries, co-located `.git` metadata neighbors excluded by path-exclusion
filters (`config`, `index`, `FETCH_HEAD`, `objects/`, `hooks/`, `info/`,
`worktrees/`, `reftable/`), and entries excluded by a configured member-filter
predicate — MUST NOT be yielded as broken references by prefix scans.

**REQ-reference-files-packed-private-read** (behavior): A linked worktree's
`gitdir` lookup or prefix scan MUST exclude private names in
the common root's shared `packed-refs`.

> `refs/bisect/`, `refs/worktree/` and `refs/rewritten/` are routed
> privately by `gitdir`; `refs/bisect` without the trailing slash is
> shared. A directory is not itself a loose reference, even when its
> path is a valid reference name. A packed reference can occupy that
> name. Root files called `FOO` or `foo` are not references under this
> contract, although native `update-ref` can write them. Excluding
> dot-names and `.lock` names matches native directory enumeration.

## Loose bytes and fresh reads

**REQ-reference-files-direct-write** (wire): A written loose direct reference MUST
contain its full lowercase hexadecimal target object id of the repository's
hash format followed by one newline.

**REQ-reference-files-symbolic-write** (wire): A written loose symbolic reference
MUST contain `ref: `, its target reference name and one newline.

**REQ-reference-files-symlink-write** (behavior): The files store MUST write every
symbolic reference as such a `ref:` file, never creating a filesystem
symlink.

> Native Git writes a filesystem symlink for a symbolic reference when
> `core.preferSymlinkRefs` is true, a deprecated legacy setting; writing
> the textual form regardless is a listed divergence
> (configuration translation is specified in
> [configuration](../repository/configuration.md)).
> Reading symlinks follows REQ-reference-files-symbolic-symlink either way.

**REQ-reference-files-direct-read** (wire): Reading a loose direct reference MUST
accept a full same-format hexadecimal id in either letter case, with
no suffix or a suffix beginning with space, tab, LF or CR, ignoring
that suffix as git does.

**REQ-reference-files-symbolic-read** (wire): Reading a loose file beginning `ref:`
MUST obtain its symbolic target by removing space, tab, LF and CR
immediately after the colon and at the end of the file.

**REQ-reference-files-symbolic-symlink** (wire): When a symlink-target matching
predicate is configured (opted into via `config/stores` for valid reference
names beginning `refs/`), a filesystem symlink whose link text matches that
predicate MUST be read as a symbolic reference with that target.

**REQ-reference-files-other-symlink** (wire): When no symlink-target matching
predicate is configured (the default on `stores/reference/files`) or it does
not match the link text, a loose-path symlink MUST be read through its target
subject to the store's filesystem access boundary.

**REQ-reference-files-loose-first** (behavior, refines REQ-reference-read): Lookup MUST
select the loose value before any packed value of the same name,
consulting `packed-refs` only when the loose path is absent or is a
directory.

**REQ-reference-files-broken-shadow** (behavior): A broken loose value MUST shadow
a packed value of the same name rather than exposing the older value.

**REQ-reference-files-fresh** (invariant, refines REQ-reference-torn): Each lookup MUST
obtain its answer from files current during that lookup, including when
a different process replaced `packed-refs` since the preceding lookup.

**REQ-reference-files-read-race** (behavior): A lookup that encounters a concurrent
loose-path replacement or a loose-to-packed move MUST retry the affected
lookup rather than report the transient path change as corruption or
absence of a reference that remained present.

**REQ-reference-files-list-merge** (behavior, refines REQ-reference-list): A
prefix scan MUST merge current loose and packed names in unsigned-byte
order and invoke its callback for each matching entry, with a loose
entry shadowing the packed entry of the same name.

**REQ-reference-files-list-read-order** (invariant, refines REQ-reference-list): A
prefix scan MUST complete its enumeration of loose
references before reading the `packed-refs` version it merges with them.

**REQ-reference-files-list-maintenance** (invariant): Reference packing MUST NOT
cause a prefix scan to omit a reference present throughout that
scan.

> A malformed id, absent id or invalid symbolic target is a broken
> value, not permission to follow a packed fallback. The parent
> contract reports broken entries by name; native `for-each-ref`
> instead warns and skips them. Reads here do not infer reference
> absence from the absence of its target object.

## Packed bytes

**REQ-reference-files-packed-lines** (wire): Each packed reference record MUST be
a full same-format hexadecimal object id, one space, its reference
name and newline, optionally followed immediately by `^`, a full
same-format hexadecimal peeled id and newline.

**REQ-reference-files-packed-header-read** (wire): Reading `packed-refs` MUST accept
an absent header or a first line beginning `# pack-refs with: ` followed
by space-separated traits, including an empty trait list and unknown
traits.

**REQ-reference-files-packed-header-damage** (behavior): A `packed-refs` first line
beginning `#` but not `# pack-refs with: ` MUST fail reading as corrupt.

**REQ-reference-files-packed-peeled** (wire): The `peeled` trait MUST mean that
every peelable record matching the configured tag-peel namespace
(`refs/tags/` in Git, opted into via a pack peel-trait matcher option) has
its final peeled id recorded, without asserting that property when that
peel-trait matcher is unset or for non-matching names.

**REQ-reference-files-packed-fully-peeled** (wire): The `fully-peeled` trait MUST
mean that every peelable record has its final peeled id recorded.

**REQ-reference-files-packed-explicit-peel** (behavior): A following `^` line MUST
supply the record's peeled id regardless of the header's traits.

**REQ-reference-files-packed-unsorted** (behavior): A `packed-refs` file without
`sorted` MUST be accepted in any record order, with each peeled line
associated with the record immediately preceding it.

**REQ-reference-files-packed-sorted** (wire): A file carrying `sorted` MUST have
its reference records in strictly increasing unsigned-byte name order.

**REQ-reference-files-packed-write** (wire): A rewritten `packed-refs` MUST contain
one record per name in strictly increasing unsigned-byte name order,
using lowercase ids and a header `# pack-refs with: sorted ` followed
by newline, with `peeled` and `fully-peeled` added only when their
assertions hold for every record.

**REQ-reference-files-packed-symbolic** (invariant): Reference packing MUST NOT
replace a symbolic reference with the id it resolves to.

**REQ-reference-files-packed-damage** (behavior): A packed record stream that cannot
be separated into unambiguous named records MUST fail reading as
corrupt, rather than conceal the unreadable portion as an empty set.

> `peeled` does not mean that every reference points at a tag. Absence
> of `^` without a covering peeled trait means unknown, not known
> unpeelable. An id is 40 hexadecimal characters for sha1 and 64 for
> sha256. Git writes `peeled fully-peeled sorted ` when it has computed
> all peeled values; this store need not invent unavailable values.

## Reference verification

**REQ-reference-files-verify-scope** (behavior, refines REQ-reference-verify): Files
verification MUST examine admitted root entries (under configured
path-exclusion and member-filter predicates when set) whose followed filesystem
type is a regular file, skipping other root kinds and brick control files, and
every nondirectory entry recursively under each admitted subdirectory (pruning
subdirectories excluded by path-exclusion or rejected by member-filter
predicates), including dot names and dot directories omitted by ordinary
listing and skipping only basenames ending in `.lock` that do not start with
`.`, plus examining the root's `packed-refs` once even when a loose value
shadows it.

**REQ-reference-files-verify-loose** (behavior): Loose verification MUST produce
the findings below under the check severity policy, applying name (when a
reference-name verification predicate is configured, opted into via
`config/stores` for root names or native valid refname syntax) and content
checks independently to regular files and filesystem symlinks, and only the
file-type check to other nondirectory kinds below refs, using the followed
regular-file type for admitted root paths and nonfollowing type below refs,
within the filesystem access boundary.

| Native id | Default | Condition |
|---|---|---|
| badRefFiletype | error | Neither regular file nor symlink |
| badRefName | error | Fails configured reference-name verification policy when set |
| badRefContent | error | Loose value cannot be parsed |
| symlinkRef | info | Reference is a filesystem symlink |
| refMissingNewline | info | Missing final LF as specified below |
| trailingRefContent | info | Extra suffix as specified below |

Loose parsing uses REQ-reference-files-direct-read and REQ-reference-files-symbolic-read for
lexical extraction, without rejecting a null id or a malformed
symbolic target before their specific checks. A parsed direct id with
no suffix produces refMissingNewline; a suffix other than exactly LF
produces trailingRefContent. Either suffix finding ends its content
check; otherwise REQ-reference-verify-common checks the direct id.

For a symbolic file, remove space, tab, LF and CR after `ref:` and
trim those same bytes from the remaining target. Report
refMissingNewline if nothing was trimmed or the original last byte was
not LF; report trailingRefContent if more than one trailing byte was
trimmed. Then
apply REQ-reference-verify-common to the trimmed target. A filesystem symlink
uses its resolved filesystem path, relative to the repository directory
when beneath it and absolute otherwise, as that check's target, without
newline checks or reading target bytes as a direct reference.

**REQ-reference-files-verify-symlink-path** (behavior): A symlink below refs whose
target path cannot be resolved, a component missing or not a directory
or the chain of links looping, MUST yield the library finding
`unresolvableRefSymlink`, which has no native default, an effective
severity of error and no override, with the link text and the failing
component or loop as evidence, leaving its target checks unexamined and
continuing independent references rather than terminating the process;
operational failures retain REQ-reference-verify-ending.

> Git's `refs verify` dies on all three (exit 128: "Invalid path",
> "Not a directory", "More than 32 nested symlinks"); here each
> is a finding and the run continues, a listed divergence.

**REQ-reference-files-verify-packed** (behavior): Packed verification MUST report
the following native conditions under the check severity policy,
without sorting or normalizing the bytes before checking them.

| Native id | Default | Condition |
|---|---|---|
| badRefFiletype | error | Present packed-refs is not a regular file |
| emptyPackedRefsFile | info | Present packed-refs has zero bytes |
| badPackedRefHeader | error | Initial # line lacks required prefix |
| packedRefEntryNotTerminated | error | Any line lacks its final LF |
| badPackedRefEntry | error | Invalid entry syntax described below |
| badRefName | error | Packed name fails the active reference-name verification policy when name checking is enabled |
| packedRefUnsorted | error | Sorted file has non-increasing names |

The header prefix is `# pack-refs with: `; absence of a header is
accepted. Unknown traits are accepted. Main lines contain a full
same-format hexadecimal id, one space, tab, LF or CR separator, and a
reference name; invalid hex, absent separator, or NUL in the name
produces badPackedRefEntry. At most one immediately following peeled
line is accepted: `^` and exactly one full hexadecimal id, with no
trailing bytes before LF. Other lines are examined as main lines.
The sorted check applies when the header has the space-separated
`sorted` trait, comparing adjacent main names as unsigned bytes and
rejecting equality as well as descent. Earlier content findings
suppress it only when an earlier finding's effective severity is error;
in particular a demoted badRefName does not suppress packedRefUnsorted.
The sorted check is skipped, and reported unexamined, when any main
line fails its id or separator syntax, whatever that finding's
effective severity; git compares names at a fixed offset on such lines
when badPackedRefEntry is demoted, a listed divergence.
Unsorted files without that trait are accepted. This native packed
check does not verify target existence, null ids or peeled correctness.

> Verification deliberately inspects names excluded from ordinary loose
> membership. It reports suffixes and missing final newlines accepted
> by ordinary readers; it does not tighten their admission contract.
> Packed-refs symlinks are badRefFiletype, not symlinkRef. An absent
> packed-refs is normal. Finding locations retain file and line data.
> Root FIFOs and directories are skipped, as native enumeration does.
> An unresolvable symlink below refs is the library finding of
> REQ-reference-files-verify-symlink-path, whose blockquote lists git's deaths.

## History bytes

**REQ-reference-files-log-line** (wire): A written history entry MUST be one line
containing old id, space, new id, space, identity as `name <email>`,
space, decimal epoch seconds, space, signed four-digit `HHMM` zone,
tab, message and newline, with both ids in full lowercase hexadecimal
and the absent id representing no resolved object.

**REQ-reference-files-log-order** (wire): Successive entries in one reflog file
MUST occur in oldest-to-newest insertion order, independent of whether
their timestamps increase.

**REQ-reference-files-log-empty-message** (wire): History reading MUST accept native
lines whose zone is followed immediately by newline, representing an
empty message without the tab, as well as lines with a tab and message.

**REQ-reference-files-log-read-case** (wire): History reading MUST accept either
letter case in same-format hexadecimal ids.

**REQ-reference-files-log-damage** (behavior): A history line whose fields cannot
be decoded, or whose final newline is absent, MUST fail its reading as
corrupt rather than silently discard a possible object root.

**REQ-reference-files-log-delete** (behavior): A completed reference deletion MUST
remove its own `logs/<name>` file after its deletion instant and before
releasing its reference lock, including when deleting a symbolic
reference itself, independently of `core.logAllRefUpdates` being false,
true or always and without a special exception for `refs/stash`.

**REQ-reference-files-log-leftover** (invariant): A leftover `logs/<name>` file for
an absent reference MUST count as neither a reference nor readable
history of that absent reference.

**REQ-reference-files-log-create-clean** (behavior): Creation of a reference MUST
remove any leftover history for its name under its reference lock
before installing the new reference, performing this removal before
inherited-log installation for a transfer and preserving that installed
log at the subsequent value-publication step.

**REQ-reference-files-log-head-delete** (invariant): Deleting a reference MUST NOT
delete the separate history of any symbolic reference (such as `HEAD`
or a configured tracked symbolic reference) merely because it resolved
to that reference.

> Git writes the no-tab form for empty messages, and its reader skips
> malformed lines. Reporting corrupt instead is deliberate: history
> supplies roots to object removal. Recording a requested
> dangling-symbolic change with absent ids follows the parent contract;
> native git skips that entry even with `core.logAllRefUpdates=always`.
> The history entry term and invalid history entry error in
> [reflog](reflog.md) define input admission; the size bound here
> limits writes, not reading larger native lines. REQ-reference-batch-entries
> exempts a deleted reference's own history from presence at success
> when, as here, the store drops that history on deletion.

### History lifecycle

**REQ-reference-files-history-exists** (behavior): History existence MUST mean a
regular file at the routed log path, including a zero-length file,
independently of whether its reference exists, with read-only probing
and storage errors distinguished from absence; this existence answer
does not make leftover bytes readable history under REQ-reference-files-log-leftover.

**REQ-reference-files-history-append-layout** (behavior): A files history append
MUST append one line under REQ-reference-files-log-line to the routed log path,
creating that file and its directories when absent, under the
reference's native lock and REQ-reference-files-data-sync, without reading, creating
or changing the loose or packed value.

**REQ-reference-files-history-list-layout** (behavior): A files history listing
MUST yield, in reference name order, every regular file under `logs/`
whose relative name belongs to the store's reference membership
(under configured member-filter, excluded-names, and validator
enumeration-filter predicates) and passes active validator admission, omitting
dot-prefixed entries (including transfer temporaries) and names ending in
`.lock`.

**REQ-reference-files-history-transfer** (behavior): A transfer MUST capture the
checked source history before destination replacement, remove leftover
destination bytes under REQ-reference-files-log-create-clean, then install the
inherited destination log durably before the destination value in every
case, replacing rather than
merging destination history, before deleting the source on rename,
except a rename's directory/file conflict requiring source deletion
first, with a copy that would retain conflicting names refused before
any mutation under the reference-name conflict rules.

**REQ-reference-files-history-transfer-temporary** (wire): A prefix-conflicting rename
transfer MUST preserve its captured history in Git's standard temporary
path `logs/refs/.tmp-renamed-log` (or in memory while holding the source
and destination `.lock` files), making its bytes durable before removing
the conflicting source log path and renaming the temporary log into the
destination log path.

**REQ-reference-files-history-transfer-locks** (invariant): Reflog transfers MUST
remain protected by the transfer's source and destination reference
`.lock` files acquired in deterministic lexicographical path order from
checked capture through publication and cleanup.

**REQ-reference-files-history-transfer-roots** (invariant): Every non-absent id in
an active reflog transfer temporary (`logs/refs/.tmp-renamed-log`) MUST
remain exposed to repository root scans while that file exists, without
exposing the temporary as a named reference or its contents as ordinary
readable history.

**REQ-reference-files-history-transfer-cleanup** (behavior): The next files-layout
history transfer or expiry MUST examine retained transfer temporaries
under whole-operation exclusion, taking each temporary's recorded
reference locks under the same prefix-path ordering, and, only when
REQ-reference-files-history-transfer-remove-safe's condition fails because the
captured entries are readable at neither recorded name, restore the
missing captured entries from the temporary to the recorded destination
when it holds the protected tip, ahead of any later entries already
present and preserving captured order, multiplicity and fields, before
removing that temporary; a temporary whose condition holds is removed
without touching any history.

**REQ-reference-files-history-transfer-orphan-log** (behavior): Cleanup finding, at
an absent recorded destination, a log whose bytes are the transfer's
own installed copy of the captured history MUST remove that log with
the temporary only when the source still holds every captured entry as
readable history, so that a reference later created at that name does
not inherit the renamed branch's history; otherwise the temporary and
the installed copy are retained under
REQ-reference-files-history-transfer-remove-safe, and rolled forward, the copy
becoming the destination's log before its value, when
REQ-reference-files-history-transfer-roll-forward applies.

> The restore writes into a destination the user may have re-created
> at the same tip since the crash; it happens only in the prefix case,
> where the source and its log were deleted first and the temporary
> holds the only copy, and is a recovery of that history, reported as
> such in the cleanup's result. Where the source still holds every
> entry nothing is written anywhere: a re-created destination keeps the
> history its creator gave it.

**REQ-reference-files-history-transfer-roll-forward** (behavior): Cleanup finding
both recorded names absent after a prefix-conflicting rename MUST roll
forward to the recorded destination by durably installing its captured
history before its protected tip value, under ordinary name-conflict,
target and repository checks, retaining the temporary on any failure
rather than adopting and discarding that interrupted transfer.

**REQ-reference-files-history-transfer-remove-safe** (invariant): Temporary removal
MUST require that every captured entry is durably installed as readable
destination history or still present as readable source history, as
checked under the recorded locks, with a named tip alone insufficient
and missing history retained in the temporary regardless of elapsed
grace, including when intervening changes prevent roll-forward.

**REQ-reference-files-history-transfer-reclaim** (behavior): Cleanup MUST durably
remove a retained temporary once its captured-history removal condition
holds and either its tip is durably protected by a recorded reference
or readable history, or its recorded adoption grace has elapsed.

**REQ-reference-files-history-transfer-grace** (behavior): A history transfer or
expiry MUST take an explicit grace period and store-time input using
[object removal](../object/removal.md)'s clock and grace semantics,
recording the first adoption time durably by atomic replacement when
no recorded reference or history protects the stale tip and the prefix
roll-forward rule does not apply, never restarting that time on retries,
and unlinking while the tip remains unprotected only once that time is
no later than the current store time less the grace and the
captured-history removal condition holds, under the supplied maintenance
lock hold through directory sync without itself deleting any object.

**REQ-reference-files-history-transfer-entry** (wire): A files transfer MUST append
one entry whose old and new ids both equal the source tip, after its
inherited entries, when source history exists or recording is selected.

**REQ-reference-files-history-transfer-head** (wire): When a rename configures a
retargeted symbolic reference (such as `HEAD`) and
that symbolic reference targets the source reference, the rename MUST
retarget it to the destination and, when its history exists or
symbolic-reference log recording is selected, append tip-to-absent then
absent-to-tip to its log with the rename identity, time and verbatim message,
touching no symbolic reference when retargeting is unset.

**REQ-reference-files-history-transfer-guarantee** (invariant): Files rename and
copy MUST execute in ordered phases over stale-temporary history restoration,
roll-forward value publication, adoption or safe removal as applicable,
then new temporary publication, destination history, destination value,
source deletion on rename, transfer entries, any configured
retargeted-symref history and retargeting, and safe temporary removal,
each publication atomic and durable before the next dependent step,
with source deletion before destination history and value only when
their paths conflict, including `a` to `a/b` and its reverse, the
temporary supplying roots throughout that window and cleanup retaining
it until its history is safe.

**REQ-reference-files-history-rewrite** (wire): Selected-entry rewrite MUST write
retained lines in their existing order using the log-line encoding,
setting the oldest retained old id to the absent id and every later
old id to the preceding retained new id, preserving other fields.

**REQ-reference-files-history-delete-guarantee** (invariant): Entry deletion MUST
give atomic over its log by a synced replacement renamed under the
reference lock and `logs/<name>.lock`, then execute in ordered phases over a selected
tip update or, for delete-if-empty with no retained entries, reference
deletion and its log removal, publishing the log before that separate
reference step and syncing affected directories before completion.

**REQ-reference-files-history-delete-set** (behavior): Selected-set deletion MUST
apply REQ-reference-history-empty-selection when empty, otherwise write the
complete retained log once and publish it with one rename
under REQ-reference-files-history-delete-guarantee, applying any rewrite over all
retained entries rather than repeating single-ordinal deletion.

**REQ-reference-files-history-remove-guarantee** (invariant): Whole-log removal
MUST give atomic over the log by unlink under its reference lock and
parent-directory sync, with an explicitly selected reference deletion
preceding it as a separate step under reference deletion's guarantee.

**REQ-reference-files-history-empty** (wire): Removing the last entry without
delete-if-empty MUST retain a zero-length log file, whereas whole-log
removal leaves no log file, including for `refs/stash`.

> The files rewrite initializes its retained predecessor to zero;
> consequently deleting the oldest entry zeroes the new oldest old id.
> Transfer is not atomic across two names and their logs. A failure
> reports the completed prefix, including a removed source, rather
> than claiming that a log-file rename committed the whole operation.
> Native rename moves the log to `logs/refs/.tmp-renamed-log` and
> deletes the source, moves that temporary file into the destination
> log path, then writes the destination value. Its crash
> window can leave the tip named only by that temporary. This layout
> keeps the source until the destination is durable where paths allow,
> and counts its private temporary as roots after a crash releases
> locks. Both prefix directions require the temporary-backed window.
> Native garbage collection skips log basenames failing reference-name
> format validation (including dot-prefixed temporaries): it does not
> see these library-only roots in that window, the same exposure native
> Git has with its own temporary.
> Native rename uses its fixed temporary before taking its reference
> locks, but cannot touch the library's distinct per-transfer file.
> A later transfer or expiry restores missing captured history under
> the recorded locks before reclaiming stale files. A prefix-window
> crash rolls forward to the destination, log before value, rather than
> expiring the sole captured history. Grace protects otherwise orphaned
> tips but never authorizes discarding the only captured entries.
> Opening and root scans neither remove nor rewrite these files.
> Native stash drop rewrites its log and then deletes an empty stack's
> reference in a separate command; delete-if-empty retains those steps.

## Writer exclusion

**REQ-reference-files-native-lock** (structural, refines REQ-reference-interop-locks): A
writer changing any reference or its history, including a packed-only
reference, MUST exclusively create `<loose-path>.lock` before the
final check of that reference for its step.

**REQ-reference-files-packed-lock** (structural, refines REQ-reference-interop-locks): A
writer replacing `packed-refs` MUST exclusively create
`packed-refs.lock` before reading the version it will replace.

**REQ-reference-files-lock-wait** (behavior): Lock acquisition MUST use caller-given
nonnegative finite wait bounds separately for loose, packed and
coordination locks, with zero meaning one non-waiting attempt.

**REQ-reference-files-lock-timeout** (behavior, refines REQ-filesystem-lock-wait): Exhausting
a lock wait bound MUST fail with lock held carrying the obstructed lock
path, or the re-made directory path in
REQ-reference-files-transition-directory-timeout.

**REQ-reference-files-lock-release** (invariant): An operation that ends MUST
release only the lock files it acquired itself.

**REQ-reference-files-lock-retain** (invariant): A batch MUST retain each acquired
reference lock through the associated history change, durability work
and any restoration of that update.

**REQ-reference-files-library-serial** (invariant, refines REQ-reference-serial): Batches
on a files reference store MUST serialize in-process and acquire native
Git `.lock` files (`<ref>.lock` and `packed-refs.lock`) in deterministic
lexicographical reference-name order before `packed-refs.lock`, without
writing proprietary lockfiles into the repository.

> Like-git translates `core.filesRefLockTimeout` and
> `core.packedRefsTimeout` into options, passing git's defaults of
> 100 ms and 1 s. Core does not read configuration. Native lock waits
> may overshoot their nominal interval by one backoff sleep.
> The store uses native Git `.lock` files exclusively. A reference's data
> can be renamed from a separate temporary file while its native lock
> remains in place. Renaming the lock itself consumes ownership and cannot
> protect a later rollback. Acquiring reference locks in lexicographical
> path order before `packed-refs.lock` prevents deadlocks across concurrent
> writers. A transition can defer a lock until an earlier deletion makes
> its path accessible. A crash can leave a native lock file; the caller
> removes it after judging that no holder is alive; opening never removes
> it.

## Publication, deletion and name transitions

**REQ-reference-files-lock-scope** (invariant): The supplied coordination lock hold MUST remain
held across all steps of a batch, including their durability work and
any restoration, without the reference store requesting a nested hold.

**REQ-reference-files-prepare** (invariant, refines REQ-reference-batch-checked): A batch
MUST complete its checks against freshly read values before making its
first reference or history change, using native locks wherever their
paths are accessible before the batch's deletions.

**REQ-reference-files-delete-first** (behavior, refines REQ-reference-stepwise): A files
batch MUST apply deletion updates before updates that install values,
using unsigned-byte reference-name order within each class.

**REQ-reference-files-install** (behavior, refines REQ-filesystem-publish-rename): Installing
a loose value MUST atomically rename a complete file into the loose
path, with that rename being the update's instant of visibility.

**REQ-reference-files-delete-packed-first** (behavior): Deleting a name with both
packed and loose values MUST remove its packed record by replacing
`packed-refs` before unlinking the loose file, retaining both locks.

**REQ-reference-files-delete-instant** (behavior): A deletion MUST take effect at
the loose unlink when a loose value shadows its packed value, or at
the packed-file replacement when only the packed value exists.

**REQ-reference-files-delete-one** (invariant): Removing several packed-only
references in a batch MUST preserve the declared per-update steps,
rather than require callers to treat all packed deletions as a group.

**REQ-reference-files-packed-replace** (wire): Replacement of `packed-refs` MUST
write complete replacement bytes to `packed-refs.new` and atomically
rename that file to `packed-refs` while retaining `packed-refs.lock`.

**REQ-reference-files-prune** (behavior): Empty-directory pruning after a deletion
MUST remove empty ancestor directories within admitted reference subtrees
under the store root and `logs/`, while preserving the store root,
`logs/`, any directory excluded by path-exclusion or rejected by member-filter
predicates, and any directory matched by an empty-directory retention predicate
when set (opted into via `config/stores` to preserve `refs/` and `logs/refs/`
together with their immediate children).

**REQ-reference-files-create-recheck** (invariant): Each creation MUST recheck its
expectation and loose and packed name conflicts under its own native
reference lock when its step comes, after earlier deletions.

**REQ-reference-files-create-race** (behavior): A creation whose recheck finds a
native writer has taken the expected-absent name or introduced a name
conflict MUST fail between steps with already exists or name conflict,
respectively, reporting the updates already applied.

**REQ-reference-files-transition-parent** (behavior): A creation at a loose path
occupied by a directory MUST install its value loose, whether direct or
symbolic, only after completed descendant steps have released their
locks and the now-empty directory at that path has been removed.

**REQ-reference-files-transition-log-path** (behavior): A creation whose history path
is a directory before loose installation MUST remove that directory
before installing the loose value, under the creation's reference
lock, clearing only empty directories and descendant logs whose
references are confirmed absent in both loose and packed storage under
each descendant's exclusively created `<loose-path>.lock`, held from
that check through the log's unlink and released afterwards, with this
clearing following release of completed descendant steps' locks and
preceding removal of the creation's loose-path directory.

**REQ-reference-files-transition-reoccupied** (behavior): Any creation whose loose
or history directory removal before loose installation, or loose
installation itself, is blocked by a native writer's descendant
reference MUST fail between steps with name conflict, reporting the
updates already applied.

**REQ-reference-files-transition-lock** (behavior): A creation whose loose or history
path preparation before loose installation, or loose installation
itself, is blocked by a descendant's native lock without a descendant
reference or any non-lock entry outside reference membership MUST retry
within the caller's loose lock wait bound, failing between steps with
lock held carrying the obstructing lock path and the updates already
applied if that bound expires.

**REQ-reference-files-transition-obstruction** (behavior): A creation whose loose or
history path preparation, directory removal, or loose installation
itself is obstructed MUST select the first applicable case in this
order: a descendant reference, failing with name conflict under
REQ-reference-files-transition-reoccupied; an entry outside reference membership
that is not a lock, failing between steps with storage failure carrying
that entry's path without retrying the obstruction; a descendant's
native lock alone, retrying within the bound under
REQ-reference-files-transition-lock. The storage failure reports the updates
already applied and, if loose installation has occurred, this update
as unapplied after restoration under REQ-reference-files-log-restore.

**REQ-reference-files-transition-directory-retry** (behavior): A creation whose loose
installation meets a directory holding only empty directories or
leftover logs MUST repeat its whole path preparation and retry within
the caller's loose lock wait bound, without restarting that bound,
clearing logs under REQ-reference-files-transition-log-path before removing
directories under REQ-reference-files-transition-parent, with
REQ-reference-files-transition-reoccupied and REQ-reference-files-transition-lock applying on
every pass.

**REQ-reference-files-transition-directory-timeout** (behavior): A creation whose
loose lock wait bound expires with a directory re-made during the
operation still obstructing its loose installation and holding only
empty directories or leftover logs MUST fail between steps with lock
held carrying that directory's path and the updates already applied.

**REQ-reference-files-transition-log-directory** (behavior): A creation whose history
write meets a directory at its history path after loose installation
MUST, except the obstruction in REQ-reference-files-transition-obstruction, clear the
leftover logs and empty directories, including that directory, without
descendant locks, then write its history under its retained reference
lock, keeping its installed loose value in place throughout that
clearing and history write.

> REQ-reference-stepwise permits a failed creation after completed deletions;
> REQ-reference-live-batch owes success when its conditions continue to hold.
> Native git can create a child despite the parent's sibling `.lock`
> file. A creation therefore checks the state at its own step rather
> than relying on the earlier whole-batch check. In the reverse
> direction, a loose-file rename cannot replace a directory that a
> native writer has reoccupied. Direct and symbolic parents follow
> the same rule, without promotion into packed references.
> These endings apply to every creation, including when the descendant
> appears after its recheck. A descendant lock alone can prevent
> directory removal without making a name conflict; that obstruction
> consumes the loose lock wait bound, not a storage-failure ending.
> An entry outside reference membership that is not a lock, such as
> `.DS_Store` or `.swp`, is handled by REQ-reference-files-transition-obstruction:
> storage cannot take the value at the obstructed path. Retrying cannot
> clear that obstruction.
> The corresponding directory under `logs/` is cleared before removing
> the loose-path directory, under the same conflict and lock-wait rules.
> Holding each descendant's native lock makes its log leftover at the
> unlink: native git cannot create that reference and append its first
> history entry between the absence check and the unlink. Failure to
> acquire that lock follows REQ-reference-files-transition-lock; a descendant
> reference appearing follows REQ-reference-files-transition-reoccupied.
> A failed native descendant write can leave an empty loose directory,
> or a history directory containing a leftover log, after releasing its
> lock. Before loose installation, these require preparation again,
> not just another rename. A succession of short native locks can
> consume the loose lock wait bound while leaving a re-made directory
> obstructing installation. Expiry then reports lock held with that
> directory's path, even though no native lock remains when checked.
> This inference holds for git and this library, which re-make `refs/`
> directories only to create a lock; a directory re-made by any other
> writer is outside it.
> After loose installation, the installed file prevents creation of a
> descendant reference or its native lock. A directory encountered at
> the history path then contains only leftover logs and directories
> unless an outside entry obstructs it. Clearing those leftovers
> requires neither descendant locks nor restoration and reinstallation
> of the reference, and does not end with lock held or name conflict.
> An outside entry such as `.DS_Store` instead invokes
> REQ-reference-files-log-restore before reporting storage failure with that entry's
> path and the update as unapplied. Other storage failures during
> clearing or history writing also invoke restoration; uncertain
> restoration remains outcome unknown.

## History publication and durability

**REQ-reference-files-log-after-value** (invariant, refines REQ-reference-batch-entries):
Installation of a batch update's new history bytes MUST follow the
update's reference change while its reference locks remain held, with
history transfers instead governed by REQ-reference-files-history-transfer.

**REQ-reference-files-log-complete** (invariant): Publication of history bytes MUST
expose only complete old or new reflog contents to library readers.

**REQ-reference-files-log-restore** (behavior): Failure to install an update's
required history MUST restore its previous reference and history under
the retained native locks before reporting that update as unapplied.

**REQ-reference-files-data-sync** (invariant, refines REQ-filesystem-publish-bytes): Each
file installed by rename MUST have its complete contents synced before
that rename.

**REQ-reference-files-name-sync** (invariant, refines REQ-reference-batch-durable): A
batch MUST sync each affected containing directory after its last
rename, unlink or directory creation, including all newly created
ancestors through the reference storage root, before success.

**REQ-reference-files-delete-sync-order** (invariant): A deletion that removes a
packed value hidden by a loose value MUST make the packed removal
durable before its loose unlink can become durable.

**REQ-reference-files-step-durable** (invariant): A batch MUST make each completed
step and its history effects durable before applying a later step
that relies on it.

**REQ-reference-files-restore-durable** (invariant): A restored update MUST have
both its restored value and restored history durable before being
reported unapplied.

**REQ-reference-files-barrier-files** (behavior, refines REQ-reference-barrier): Every
batch update and history step in `stores/reference/files` MUST make
its loose reference, `packed-refs`, reflog, transfer-temporary, and
parent-directory changes crash-durable via lockfiles (`fsync` + atomic
rename + parent-directory sync) before returning, without requiring a
separate post-hoc barrier call.

> Every batch-update step syncs its written files and containing
> directories via lockfiles before returning.
> Native git can publish a reference's own reflog before its rename.
> Publishing batch history after the value here deliberately follows the
> parent contract; history transfers install their inherited log first,
> as native rename does. Durability here is mandatory, unlike native
> configurable reference fsync. A failure after visibility whose crash
> result is not established is outcome unknown, including failed
> restoration.

## Explicit maintenance

**REQ-reference-files-pack-success** (behavior): Successful reference packing MUST
leave every reference value and every retained history entry unchanged.

**REQ-reference-files-pack-eligible** (behavior): Reference packing MUST select only
valid, non-excluded loose direct references (honoring configured packed-name
exclusions and any configured validator enumeration filter) matching any
supplied include name-matching predicate (or all such references when no
include predicate is supplied) and no supplied exclude name-matching predicate,
with exclusions winning, for addition to `packed-refs`.

**REQ-reference-files-pack-prune** (invariant): Pruning a packed reference's loose
copy MUST occur only under its reference lock after verifying the
loose value still equals the durably installed packed value.

**REQ-reference-files-pack-unlock** (invariant): Packing MUST release
`packed-refs.lock` before acquiring loose locks for pruning, checking
the current packed copy again under each loose lock.

**REQ-reference-files-pack-guarantee** (invariant, refines REQ-operations-guarantee-named):
Packing MUST execute in ordered phases over one atomic packed-refs replacement
under REQ-reference-files-packed-replace and individual atomic loose-file removals,
making the replacement durable before pruning under REQ-reference-files-pack-prune
and REQ-reference-files-pack-unlock, syncing each removal before the next step and
reporting replaced, removed, retained and unattempted items on a stop.

**REQ-reference-files-pack-measure** (behavior): A read-only packing inquiry MUST
take explicit include and exclude name-matching predicates,
an object source and cancellation, and return the observed `packed-refs`
byte size, zero if absent, and the count of eligible loose direct
references (excluding symbolic, broken, and packed-name- or
enumeration-filter-excluded references, such as `HEAD` and private names in
`gitdir`) whose targets exist in that source, matching any supplied include
predicate (or all eligible references when none is supplied) and no supplied
exclude predicate, with exclusions winning.

**REQ-reference-files-pack-auto** (behavior): Packing inquiry MUST compute its
positive loose-reference threshold through an optional auto-pack policy
(defaulting to a logarithmic policy with minimum floor 16 that scales
monotonically with observed `packed-refs` kibibyte size), report auto packing
due when the eligible loose count is at least that threshold, and return the
count, byte size and threshold separately.

**REQ-reference-files-pack-measure-ending** (behavior): Inquiry MUST finish with
its measurements when finite required reads succeed, or with corrupt,
storage failure, a required object-source error or cancelled with
partial measurements, checking initial cancellation before reads,
taking no writer locks and preserving files, histories and times.

> Includes and excludes are supplied as compiled name-matching predicates:
> native `pack-refs` porcelain compiles its
> `--include` / `--exclude` patterns (defaulting to `refs/tags/*`, or all
> references under `--all`) using case-sensitive wildmatch without its
> pathname flag (see [maintenance](../porcelain/maintenance.md)).
> Existing packed entries remain packed regardless of those filters.
> Inquiry counts loose copies even when already packed. Measurements
> are observations, not reservations; packing rechecks before removal.
> Native packing commits packed-refs, releases its lock, then prunes
> loose copies individually. Mandatory durability here is stronger than
> native configurable fsync; neither gives an all-files transaction.

**REQ-reference-files-expire-success** (behavior): Files expiry MUST implement
REQ-reference-history-expire.

**REQ-reference-files-expire-hold** (invariant): History expiry MUST keep its
supplied coordination lock hold from before reading the locked history through
durable completion of its withdrawal of history roots.

**REQ-reference-files-expire-publish** (behavior): Expiry publication MUST follow
REQ-reference-files-history-delete-set.

**REQ-reference-files-expire-cleanup-guarantee** (invariant): Expiry MUST execute
in ordered phases over retained-transfer cleanup and the selected-set deletion,
each history restoration, roll-forward value publication, temporary
adoption or safe removal atomic and durable before the next dependent
step, reporting restored histories, installed values and adopted,
retained and removed temporaries on a stop.

**REQ-reference-files-maintenance-explicit** (invariant): Opening, reading and
ordinary batches MUST NOT perform history expiry or reference packing
as automatic maintenance.

## Opening and operation endings

**REQ-reference-files-open-success** (behavior): A successful open MUST yield a
files reference store over the supplied directories and hash format,
without changing existing files.

**REQ-reference-files-open-outcomes** (behavior): Opening that ends MUST end in
success, invalid name, corrupt, storage failure or cancelled, each with
its defined cause present in the supplied options or the metadata needed
to open the store.

**REQ-reference-files-open-live** (behavior): Opening with valid options MUST succeed
when the supplied reference directories are readable, metadata it needs
decodes, storage answers without failure and cancellation remains
unraised, including an absent `packed-refs` or absent `logs/`.

**REQ-reference-files-open-cancel** (behavior): Opening with valid options begun with
cancellation already raised MUST fail with cancelled before inspecting
storage.

**REQ-reference-files-reference-outcomes** (behavior, refines REQ-reference-outcomes): An
inherited reference operation MUST use the parent's permitted endings,
with lock wait expiry reported as in REQ-reference-files-lock-timeout,
failed storage demands before visibility as storage failure, and
uncertain durability after visibility as outcome unknown.

**REQ-reference-files-reference-live** (behavior): Reference operations MUST meet
the parent's success-owed conditions without requiring references to
be loose, packed, or written by this library rather than native git.

**REQ-reference-files-reference-precedence** (behavior): Reference operations MUST
apply the parent's invalid-name, cancellation and batch-error ordering
before choosing among other errors whose causes they encounter.

**REQ-reference-files-maintenance-outcomes** (behavior): Packing, packing inquiry and
history expiry that end MUST end in success, invalid name, lock held,
corrupt, storage failure, cancelled or outcome unknown, each only with its
defined cause present, with packing inquiry also admitting required
object-source errors and expiry also admitting the parent's
history-operation input and reference errors, never history selection
changed, and the reference and repository check errors of transfer
cleanup when that cleanup installs a reference.

**REQ-reference-files-maintenance-live** (behavior): Packing or history expiry MUST
succeed when its names are valid, records it needs decode, locks become
available within their bounds, storage succeeds and cancellation
remains unraised, with expiry also meeting REQ-reference-history-live and
its transfer cleanup's reference and repository checks.

**REQ-reference-files-maintenance-precedence** (behavior): Packing and history
expiry MUST reject an invalid supplied name before cancellation already
raised, and an already raised cancellation before storage access.

## Interoperation

**REQ-reference-files-git-read** (wire): Every native-format file this store writes
MUST be readable by the pinned Git oracle in a repository of the same hash format.

**REQ-reference-files-git-write** (behavior): This store MUST read the pinned Git oracle's loose
values, symbolic references, packed values and reflogs in the forms
specified here, including files without packed traits and no-tab
empty-message reflog lines.

> The full serial-batch and [object removal](../object/removal.md)
> guarantees are between cooperating library callers. Native writers
> honour their own `.lock` files, not in-process library batch exclusion.
> Native readers can observe completed prefixes of a files
> batch. Native collection has git's grace-period limits. A filesystem unable to provide
> atomic replacement or durable file and directory sync does not
> silently receive a weaker contract.
