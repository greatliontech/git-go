# A worktree in a directory

This realises [worktrees](worktree.md) with native Git's directories
and private files. [Repository location](../repository/directory.md)
owns discovery and reading the registration links; this document owns
registration changes. [File trees](filesystem.md) govern path access,
capabilities and file publication. Index contents belong to the
[index file](index-file.md); reference contents belong to
[files](../references/files.md) or
[reftable](../references/reftable.md).

## Terminology and paths

**invalid worktree input** (term): the error kind caused by an empty
or unsafe registration identifier, an unencodable location-link path,
contradictory main/linked, branch/detached or relative-path inputs, or
a request to repair the main worktree as a linked worktree.

**worktree location mismatch** (term): the error kind caused by a move
or removal finding existing storage whose `.git` does not identify
the registration being acted on, including a missing location file,
or by repair finding an existing `.git` entry identifying another
registration or repository.

**worktree has submodules** (term): the error kind caused by a move or
removal naming a worktree with a submodule repository under the
registration directory's `modules/`.

**REQ-worktree-directory-main-paths** (wire): The main worktree MUST use the worktree
storage selected by repository location, normally the repository
directory's parent or effective `core.worktree`, with `index`
and operation state in its repository directory.

**REQ-worktree-directory-linked-paths** (wire): A linked worktree MUST keep its private
administrative files in `<common>/worktrees/<id>/` and its repository
location file at `<worktree>/.git`.

**REQ-worktree-directory-main-refs** (structural, refines REQ-worktree-view-main): The main
worktree MUST use the repository's own reference store, including its
`HEAD` and private references.

**REQ-worktree-directory-linked-refs** (structural, refines REQ-worktree-view-linked): A
linked worktree MUST use its selected reference layout's private
store under its registration directory, routing shared names to the
common store.

> In files, private `HEAD`, `ORIG_HEAD` and `refs/bisect/`,
> `refs/worktree/` and `refs/rewritten/` occupy the view directory;
> their logs use its `logs/`. In reftable, the private reference values
> and history occupy its `reftable/` stack. The recognition `HEAD` is
> then a dummy, not the worktree's reference value.

**REQ-worktree-directory-operation-paths** (wire): Operation-state files and auxiliary
files such as `FETCH_HEAD` MUST occupy the worktree's repository
directory, with their contents, membership and creation governed by
the operation that owns them.

**REQ-worktree-directory-preserve-state** (invariant): Listing, locking, unlocking and
moving MUST leave operation-state and auxiliary-file bytes unchanged.

**REQ-worktree-directory-worktree-config** (wire): Per-worktree configuration supplied
at add MUST occupy `config.worktree` only with `worktreeConfig`
enabled, using the configuration store's publication rules.

**REQ-worktree-directory-sparse-init** (wire): Clone's cone sparse initialization MUST
set extensions.worktreeConfig=true in common config, then write
core.sparseCheckout=true and core.sparseCheckoutCone=true in the main
worktree's config.worktree and `/*\n!/*/\n` in its info/sparse-checkout,
using configuration editing and atomic file publication under
REQ-filesystem-publish-bytes, all durable before initial sparse checkout and
retained across reopening, within clone's prepared destination and
population guarantee.

**REQ-worktree-directory-commondir-write** (wire): A newly added linked registration
MUST write `commondir` as `../..` followed by newline.

**REQ-worktree-directory-gitdir-write** (wire): A linked registration's written
`gitdir` MUST contain the path to the worktree's `.git` file and one
newline, absolute unless relative paths were requested, in which case
it is relative to the registration directory.

**REQ-worktree-directory-dotgit-write** (wire): A written worktree `.git` file MUST
contain `gitdir: `, the registration-directory path and one newline,
absolute unless relative paths were requested, in which case it is
relative to the worktree root.

**REQ-worktree-directory-relative-format** (invariant): Relative links MUST be
published only after repository format 1 with
`extensions.relativeWorktrees=true` is durable in common `config`.

**REQ-worktree-directory-link-input** (behavior): A path containing NUL, CR or LF, or
ending in whitespace that the backlink reader would strip, MUST fail
a requested link write with invalid worktree input before publication.

**REQ-worktree-directory-id-input** (behavior): A caller-supplied registration id
MUST be one nonempty path component, neither `.` nor `..`, with no
separator or NUL and not beginning with `.`, otherwise failing with
invalid worktree input.

**REQ-worktree-directory-id-choice** (behavior): Without a supplied id, add MUST use
git's reference-component sanitisation of the destination basename,
then append the smallest positive decimal suffix making it unused
when the unsuffixed name is occupied.

## Publication and cooperating operations

**REQ-worktree-directory-file-publication** (invariant, refines
REQ-filesystem-publish-bytes): Every changed location or lock-reason file MUST
be published by rename from a complete synced temporary file beside
it, with its containing directory synced before success, except the
create-only initializing marker specified by REQ-worktree-directory-add-marker.

**REQ-worktree-directory-coordination** (invariant, refines REQ-worktree-concurrent): A
registration-changing operation MUST coordinate through in-process
synchronization and standard Git directory creation and lockfiles
(`worktrees/<id>/`, `locked`, `index.lock`, `HEAD.lock`,
`tables.list.lock`) from its final checks through its changes and
durability, never creating a proprietary registry coordination sidecar
file.

**REQ-worktree-directory-coordination-read** (behavior): A read MUST obtain coherent
registration data without creating coordination files, retrying within
the caller's wait bound an acquisition crossed by a cooperating
registration change, ending with lock held carrying the registration
path when that bound expires.

**REQ-worktree-directory-coordination-bound** (behavior): Coordination acquisition MUST
use the caller's wait bound and report lock held with the obstructing
path if it cannot acquire the required hold within that bound.

**REQ-worktree-directory-hold-order** (invariant): An operation needing registry
coordination and part-specific exclusions MUST take
in-process registry coordination, the worktree operation lockfiles the
state-files specification names, `index.lock`, reference coordination
and the view's `HEAD` exclusion in that order, omitting holds it does
not need and never creating a proprietary index process-lock file.

> The `locked` file is a persistent user lock, not writer exclusion;
> `locked` containing `initializing\n` protects a new registration from
> `worktree prune` during initialization, and individual part `.lock`
> files (`index.lock`, `HEAD.lock`, `tables.list.lock`) protect index
> and reference changes.

## Adding a linked worktree

**REQ-worktree-directory-add-check** (behavior, refines REQ-worktree-add-exists): Add MUST
check destination and identifier occupancy under registry coordination
before claiming a registration, leaving an occupied destination or
explicitly occupied id unchanged with worktree exists.

**REQ-worktree-directory-add-branch** (behavior, refines REQ-worktree-add-checked-out): Add
MUST complete the repository's checked-out-branch check before claiming
the registration directory, respecting the caller's explicit override.

**REQ-worktree-directory-add-validation** (invariant): Add MUST complete all input
validation and refusal checks, including supplied-id occupancy and
cancellation, before claiming the registration directory.

**REQ-worktree-directory-add-stage** (invariant): Add MUST claim `worktrees/<id>/`
with a create-only directory creation, trying the next numeric suffix
on collision for an inferred id or reporting worktree exists for a
supplied id, without replacing an existing directory.
With a distinct reference storage root, this includes removing any
unregistered leftover `<reference-root>/worktrees/<id>/` directory
having no matching `<common>/worktrees/<id>/` registration before either
claim, then claiming `<reference-root>/worktrees/<id>/` create-only
before populating the new view, with no inherited private reference or
history.

**REQ-worktree-directory-add-head** (wire, refines REQ-worktree-add): The prepared private
reference store MUST contain symbolic `HEAD` to the supplied branch,
without creating that branch, or direct `HEAD` to the supplied detached
commit, in the selected reference format.

**REQ-worktree-directory-add-reftable** (wire): A new reftable registration MUST carry
the reference layout's initial private table stack and recognition
dummies `HEAD` containing `ref: refs/heads/.invalid` and newline and
`refs/heads` containing `this repository uses the reftable format`
and newline.

**REQ-worktree-directory-add-index** (wire, refines REQ-worktree-add): The prepared
registration MUST contain an empty index.

**REQ-worktree-directory-add-marker** (wire, refines REQ-filesystem-create-only): Add MUST
create `locked` only if absent and write `initializing` and newline
directly into it, without rename, immediately after claiming the
registration directory and before populating its other files,
keeping that marker until its location links are durable.

**REQ-worktree-directory-add-marker-check** (behavior): Before publishing `.git`, add
MUST verify that `locked` exists and `gitdir` still names this add's
`.git` path, ending with outcome unknown carrying the registration id,
both locations and the observed marker and backlink states if either
check fails.

**REQ-worktree-directory-add-registration** (invariant, refines REQ-worktree-registered):
Add MUST populate and make durable every initial administrative file
and directory entry, including the final registration name, before
publishing the worktree's `.git` location file last.

**REQ-worktree-directory-add-no-checkout** (invariant, refines REQ-worktree-add): Add MUST
leave the worktree's content tree empty, creating only its storage
root and administrative `.git` entry, without performing checkout.

**REQ-worktree-directory-add-finish** (behavior): Successful add MUST leave the
initializing marker removed, or replaced by the caller's requested
persistent lock reason, with that change durable.

**REQ-worktree-directory-add-before-publication** (behavior): Add abandoned before
claiming its registration directory MUST remove only its own prepared
files and empty storage root, reporting storage failure with any
cleanup paths it could not remove.

**REQ-worktree-directory-add-after-publication** (behavior): Add unable to finish after
claiming its registration directory, with a definite failure and its
ownership intact, MUST remove its claimed directory and its own
prepared files, location file and empty storage root durably before
reporting the error that prevented completion, unless cleanup fails.

**REQ-worktree-directory-add-cleanup-failure** (behavior): Definite failure to clean up
an abandoned add MUST report storage failure carrying the original
error, registration id and paths left behind.

**REQ-worktree-directory-add-unknown** (behavior): Add whose changes may have taken
effect but whose durability cannot be established MUST report outcome
unknown with the id, both locations, completed steps and whether its
marker is absent, initializing, replaced, removed or of unknown
durability, leaving remaining state for explicit repair or removal.

> Native git creates the final registration directory first, writes
> `locked`, creates the worktree directory, writes `gitdir` then `.git`,
> writes `commondir`, creates its reference store and `HEAD`, copies
> applicable configuration, optionally checks out, then unlocks.
> Native `worktree prune` has the same window between directory
> creation and `locked` creation; the marker check detects its removal
> before `.git` publication. A torn marker still counts as locked.
> A native add racing into the same id and destination path is not
> excluded by these checks: native git does not take registry
> coordination, and the marker and backlink can match after reuse.
> Publishing complete administrative data before `.git` here prevents
> that file from exposing an unfinished registration. `.git` is
> administrative metadata, excluded from the worktree's content tree.
> Native `add --no-checkout` leaves no index; the explicit empty index
> here has the same entries.

## Listing and persistent locks

**REQ-worktree-directory-list** (behavior, refines REQ-worktree-list): Listing MUST combine
the repository directory's discovery-defined registrations with each
view's reference-store `HEAD`, lock reason bytes, whether `locked`
holds the `initializing` marker, whether `removing` is present, and
storage reachability, without pruning or repairing any registration.

**REQ-worktree-directory-list-reachability** (behavior): Listing MUST distinguish a
missing backlink target, inaccessible storage and a target whose
`.git` does not point back, reporting the observed condition rather
than treating a stale backlink as an absent registration.

**REQ-worktree-directory-lock-path** (wire): A persistent user lock MUST occupy
`locked` in that worktree's repository directory, including the main
worktree's directory.

**REQ-worktree-directory-lock-bytes** (wire, refines REQ-worktree-lock): Locking MUST publish
exactly the caller's reason bytes, including an empty reason, replacing
an existing reason rather than treating an existing lock as an error.

**REQ-worktree-directory-unlock** (behavior, refines REQ-worktree-lock): Unlocking MUST remove
`locked` and sync its directory, succeeding unchanged when it is absent.

> Git appends a newline to command-line reasons, refuses repeated lock
> and unlock requests, and refuses main-worktree lock and unlock.
> The parent's total lock operation permits these requests here; native
> `worktree list` does not report a main worktree's private marker.

## Moving

**REQ-worktree-directory-move-check** (behavior, refines REQ-worktree-refusal-order): Move
MUST finish its main-worktree, persistent-lock and occupied-destination
checks in the parent's order before changing either location link.

**REQ-worktree-directory-location-ownership** (behavior): A move or removal of existing
storage MUST verify its `.git` identifies the selected registration
before destructive traversal, failing with worktree location mismatch
and leaving that storage untouched when the identification fails; a
removal finding storage with no `.git` at the path the registration's
`gitdir` names treats it as this registration's only when the
registration holds the `removing` marker, partly removed storage, or
when the storage is an empty directory, the root an interrupted add
left, and fails with worktree location mismatch otherwise.

**REQ-worktree-directory-submodules-refuse** (behavior): A move or removal whose
registration holds a submodule repository under `modules/`, or whose
index holds a populated gitlink entry wherever that child's repository
is mapped, MUST fail with worktree has submodules before any deletion
or rename, even when the caller authorises loss of work, so that no
mapped repository's reverse link is left naming a vanished child.

> Native git also refuses such a move, even with force, and refuses
> removal without force. Native forced removal skips the submodule
> check and deletes the absorbed repositories; refusing that removal
> here is a divergence that preserves those repositories.

**REQ-worktree-directory-move-tree** (behavior, refines REQ-worktree-move): Move MUST rename
the complete storage directory to the absent destination before
updating links, preserving file bytes, the registration id and all
private administrative state.

**REQ-worktree-directory-move-links** (behavior): After the storage rename, move MUST
publish the destination `.git` link and then the registration's
`gitdir` backlink, using the chosen absolute or relative representation.

**REQ-worktree-directory-move-durable** (behavior): Successful move MUST sync both
storage parents and both changed link directories, including any
created ancestors, before reporting the new path.

**REQ-worktree-directory-move-unsupported** (behavior): A storage move unavailable as
an atomic directory rename, including a cross-device move, MUST fail
with storage failure before changing links rather than copy and delete
the tree as an implicit fallback.

**REQ-worktree-directory-move-interrupted** (behavior): A move interrupted after its
storage rename MUST report outcome unknown with old and new paths,
the registration id and the links known to have changed, preserving
the registration for explicit repair.

## Removal and pruning

**REQ-worktree-directory-remove-check** (behavior, refines REQ-worktree-refusal-order):
Removal MUST perform the parent's not-registered, cancellation, main,
locked and would-lose-work checks before deleting anything, including
ignored files and operation state in the loss check.

**REQ-worktree-directory-remove-exclusion** (invariant, refines REQ-worktree-concurrent):
Removal MUST hold `index.lock` and the view's `HEAD` exclusion from
before the would-lose-work check through deletion of those records,
using `HEAD.lock` for files or the private stack's `tables.list.lock`
for reftable, under exclusive in-process registry coordination.

**REQ-worktree-directory-remove-refresh** (invariant, refines REQ-worktree-remove): Removal
MUST verify that the affected `HEAD`, index and operation-state records
can be read when checking for uncommitted work before deleting any of
those records.

**REQ-worktree-directory-prune-refresh** (invariant, refines REQ-worktree-prune): Prune MUST
verify that the registration's links and index metadata are readable
under REQ-worktree-directory-prune-unknown before deleting any of the registration's
records.

**REQ-worktree-directory-refresh-failure** (behavior): A failed root or state read
during removal or prune MUST leave that registration and its records in
place, propagating the responsible part's error rather than deleting
unreadable records.

**REQ-worktree-directory-remove-marker** (wire, refines REQ-worktree-remove-guarantee):
Removal MUST, after its checks including the ownership check and before
deleting anything, create `removing` in the registration directory and
make it durable, the marker being the record that a removal is in
progress.

**REQ-worktree-directory-remove-order** (behavior, refines REQ-worktree-remove): Removal
MUST delete the worktree storage, its `.git` after every other entry,
and make its removal durable before deleting the registration directory
and syncing `worktrees/`.

**REQ-worktree-directory-remove-unavailable** (behavior): Explicit removal of missing
worktree storage MUST proceed through the same staged-state and
operation-state loss checks, treating absence as having no remaining
content files to delete.

**REQ-worktree-directory-remove-partial** (behavior): Failure after any deletion MUST
report storage failure with the removed paths and remaining
registration, or outcome unknown when durability of completed changes
cannot be established, without reporting unchanged state.

**REQ-worktree-directory-prune-input** (structural): Prune MUST take an explicit
cutoff time, with a supplied infinity value corresponding to native
`worktree prune` without `--expire`, and accept the shared expiry
conversion's never-expire value as epoch-zero cutoff, not as a
request to skip pruning.

**REQ-worktree-directory-prune-select** (behavior): Prune MUST select only unlocked
linked registrations with both definitely missing worktree storage
and a missing `gitdir` target, whose index is absent or has mtime no
later than the cutoff, rechecking eligibility immediately before
withdrawal under coordination, with a zero cutoff still admitting
absent indexes and indexes dated no later than epoch zero.

**REQ-worktree-directory-prune-unknown** (behavior): Prune MUST retain registrations
whose links or root records cannot be read, reporting the decoding or
storage error rather than inferring that their worktrees are gone.

**REQ-worktree-directory-prune-report** (behavior, refines REQ-worktree-prune-reachable):
Prune MUST report every registration kept, with reachable, locked,
newer-than-cutoff or unreadable as the reason.

**REQ-worktree-directory-prune-delete** (behavior): For each selected registration,
prune MUST create the `removing` marker in `worktrees/<id>/` and make
it durable, then remove the registration directory's contents entry by
entry without following symlinks under REQ-filesystem-remove-moment, remove
`worktrees/<id>` and sync `worktrees/`, never creating a proprietary
prune-residue directory.

**REQ-worktree-directory-prune-guarantee** (invariant, refines
REQ-operations-guarantee-named): Prune MUST proceed in ordered phases across selected
registrations, with each registration marked `removing` durably before
its entry-by-entry removal under REQ-worktree-directory-prune-delete, reporting withdrawn,
retained, failed and unattempted registrations and paths separately,
with uncertain post-removal durability reported as outcome unknown and
cancellation stopping between steps after the active step's durability.

> Native prune recursively deletes administrative directories; marking
> `removing` before deletion makes interrupted prune recoverable without
> introducing non-standard directories in `.git/`.
> Native remove without force deletes ignored files. Locked
> registrations are skipped silently by native prune even with verbose
> output. Those differ from the parent contract here. Native prune also
> discards some malformed or unreadable registrations; this layout
> preserves their potentially unreadable roots instead. A reachable
> storage directory with only its `.git` missing stays registered here;
> native prune considers the missing `.git` sufficient. Native
> `worktree prune --expire=never` still removes invalid registrations;
> zero restricts the index-age comparison, not those structural checks.
> This layout retains its stronger unreadable-root and
> definitely-missing-storage rules even with that cutoff.

## Repair

**REQ-worktree-directory-repair-explicit** (structural): Repair MUST be an explicit
operation taking a registration id and its caller-confirmed storage
location, never a side effect of opening or listing.

**REQ-worktree-directory-repair-check** (behavior): Repair MUST refuse an existing
`.git` entry identifying a different registration or repository with
worktree location mismatch before changing either location link.

**REQ-worktree-directory-repair-links** (behavior): Successful linked repair MUST
publish `.git` at the confirmed storage and then `gitdir` in the
existing registration, with both links naming each other durably and
without changing the index, `HEAD`, lock reason or operation state.

**REQ-worktree-directory-repair-main** (behavior): Repair of the main worktree MUST
fail with invalid worktree input before changing any files, since
repair acts on linked registrations.

**REQ-worktree-directory-repair-partial** (behavior): Failure after repair publishes
one link MUST report outcome unknown carrying both paths and the
known completed publication, leaving the other parts unchanged.

> Git's `worktree repair` also discovers moved locations from its
> arguments and repairs worktrees after a common-directory move.
> Discovery and iteration over those candidates are porcelain; the
> explicit linked repair here supplies its link-writing operation.

## Durability and reachability roots

**REQ-worktree-directory-roots** (structural, refines REQ-worktree-roots): The directory
layout MUST supply `HEAD` through the selected reference view, expanded
index entries and `REUC` records through the worktree index (`index-file.md`),
and operation-state object IDs through their owning reader, including
while worktree storage is unavailable.

**REQ-worktree-directory-barrier-refs** (behavior, refines REQ-worktree-barrier): Reference
updates on a worktree's reference view MUST commit through the
reference store's atomic lockfile and directory-fsync durability
(covering routed `HEAD` values and reflog/reftable history rather than
only the loose or dummy `HEAD`).

**REQ-worktree-directory-barrier-files** (behavior, refines REQ-worktree-barrier): Persisting
`.git/index`, referenced shared split indexes, and operation-state files
in the directory layout MUST use atomic lockfile publication (write temporary
file, `fsync`, atomic rename, and directory `fsync` of the repository or
registration directory).

**REQ-worktree-directory-barrier-races** (invariant): Lockfile acquisition (`index.lock`,
`HEAD.lock`, `tables.list.lock`) and atomic rename with directory `fsync`
MUST serialize concurrent writers so that every committed change is
durable on disk when its operation returns.

> Durability concerns index, reference, and operation-state updates as
> they are persisted through atomic lockfiles. Operation-state formats decide
> which files carry object IDs; this layout does not guess roots from
> arbitrary hexadecimal text in private files.

## Endings and interoperation

**REQ-worktree-directory-success** (behavior): A successful registry operation MUST
leave its specified file changes durable and return its registration
result, including skipped registrations for prune and availability
data for list.

**REQ-worktree-directory-outcomes** (behavior, refines REQ-worktree-outcomes): Registry
operations MUST end in success or a parent worktree error, invalid
worktree input, worktree location mismatch, worktree has submodules,
lock held, corrupt, or an error from the file tree, configuration,
reference, index or object operation they required, each only with its
defined cause present.

**REQ-worktree-directory-error-data** (behavior): Invalid worktree input MUST be
distinguishable from every other error kind and carry the rejected
identifier, path or contradictory input.

**REQ-worktree-directory-location-error** (behavior): Worktree location mismatch MUST
be distinguishable from every other error kind and carry the storage
path, expected registration and observed `.git` state.

**REQ-worktree-directory-submodules-error** (behavior): Worktree has submodules MUST be
distinguishable from every other error kind and carry the registration
and submodule repository paths that prevent the operation.

**REQ-worktree-directory-precedence** (behavior): Registry operations MUST apply the
parent's not-registered, already-cancelled and refusal ordering before
worktree has submodules, then worktree location mismatch, then other
applicable layout failures, validating new identifiers and link
representations before publishing changes.

**REQ-worktree-directory-live** (behavior): A registry operation MUST succeed when
its parent preconditions and these layout inputs are satisfied, its
parts decode, required locks become available within their bounds,
storage operations succeed and cancellation remains unraised.

**REQ-worktree-directory-cancel-before-change** (behavior): Cancellation before an
operation's first visible change MUST abandon only its own prepared
files and report cancelled, unless cleanup fails.

**REQ-worktree-directory-cancel-after-change** (behavior, refines
REQ-filesystem-publish-late-cancel): Cancellation after a visible registry
change MUST finish durability of that change before ending, reporting
success only if the complete operation finishes, otherwise its stated
partial or outcome-unknown ending with completed steps.

**REQ-worktree-directory-native-read** (wire): Written linked registrations and
location files MUST be readable by the pinned Git oracle's `worktree list`,
`lock`, `move`, `remove` and `prune` in the selected reference format.

**REQ-worktree-directory-native-write** (behavior): Registry reads MUST accept native
absolute or relative location links, locks with empty or nonempty
reasons, absent indexes after no-checkout add, per-worktree config,
files and reftable private stores, and unavailable worktree storage.

**REQ-worktree-directory-private-leftovers** (invariant): Opening and listing MUST
leave native lock files, unknown private files and temporary files
alone, without treating them as content files or operation state.
