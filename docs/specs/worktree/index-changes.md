# Changing the index

The worktree index changes by a small set of edits, each all or nothing: set an
entry directly by mode and id; add paths from the workspace (filesystem-backed
via `stores/worktree/fs` or in-memory tree workspaces), converting and
persisting their content to the object store; remove entries; change an entry's
flags; resolve a conflicted path to one entry; reset entries from a tree
(whole-tree load or path-scoped reset); partially stage selected, split or
edited patch hunks. This document defines those edits, what each records about
fingerprints, which files an add selects and skips, how content reaches the
object store before the index names it, what a failed add leaves, and writing a
tree from the index.
Git's `add` of a pathspec also removes tracked paths under it that the
workspace no longer holds. Removing and moving files, unstaging and
interactive staging compose these edits with checkout, comparison and
supplied selection functions in porcelain.

The contract has the four parts of the store specifications: what
success means; the errors an operation can end in, each allowed only
when its cause is present; when success is owed; and the errors owed
ahead of the others.

## Terminology

**index edit** (term): one of the operations that mutate a worktree's
index and atomically persist it: a direct set, an add
from the workspace, a removal, a flag change, a resolution, a
reset from a tree (whole-tree load or path-scoped reset), or partial staging
through selected patch application.

**hunk selection** (term): a caller-supplied function receiving
immutable
path patch data, its ordered hunks and cancellation, returning the
selected hunks, possibly split or replaced with edited hunks, and
explicit choices for mode, presence and other indivisible path changes.

**partial staging** (term): an index edit applying selected changes
from a supplied two-sided patch to an index snapshot, without changing
the worktree files or `HEAD`.

**direct set** (term): the index edit that places
an entry with a given path, mode value, object id and stage number,
recording no fingerprint.

**add from the file tree** (term): the index edit that, for each path a
pathspec selects in the worktree's workspace, converts the file's bytes
as the inbound conversions for the path produce them, persists the resulting
blob to the object store, and sets the entry with the
file's mode and the stored object's id, recording the file's
fingerprint.

**ignored path refused** (term): the error kind whose cause is that an
add named, explicitly and not through a pattern, a path the rule set
ignores and no index entry records, without the caller having forced
its addition.

**nothing matched** (term): the error kind whose cause is that a
pathspec item of an add matched no path in the file tree, a directory
counting as a path, and no index entry without the skip flag, every
path it matched through a pattern being skipped as ignored counting as
none.

**skipped path refused** (term): the error kind whose cause is that an
add named a path whose index entry carries the skip flag, or gave a
pathspec item that matched only such entries, without the caller
having asked to add skipped paths.

**nested repository** (term): a directory in the worktree's file tree
that holds a repository of its own and that no index entry records as
a submodule.

## Direct edits

**REQ-index-change-set** (behavior): A direct set that succeeds MUST leave an
entry with exactly the path, mode value, object id and stage number
given, carrying no fingerprint, every entry of another path unchanged
except as REQ-index-change-set-directory-file replaces, a set at stage number 0
replacing the path's other stages and recording them in the resolution
record, and a set at stage number 1 to 3 replacing a stage-0 entry of
the path.

**REQ-index-change-set-directory-file** (behavior): A direct set whose path is a
leading directory of an existing entry's path, or lies under an
existing entry's path, MUST replace the entries it conflicts with when
the caller asked for replacement and fail with the invalid entry error
otherwise; an add in the same case replaces them, the file tree being
authoritative.

**REQ-index-change-set-no-store** (invariant): A direct set MUST NOT read the
object store or the file tree, so that a caller holding ids needs
neither.

**REQ-index-change-set-valid** (behavior): A direct set meeting the invalid entry
cause MUST fail with the invalid entry error, changing nothing.

**REQ-index-change-remove** (behavior): A removal that succeeds MUST leave no
entry at each path given, at any stage number, every other entry
unchanged and the file tree untouched, recording a conflicted path's
stages in the resolution record.

**REQ-index-change-flags** (behavior): A flag change that succeeds MUST leave the
named entries with exactly the entry flags given and everything else of
them unchanged.

**REQ-index-change-resolve** (behavior): A resolution that succeeds MUST replace a
conflicted path's entries with one entry at stage number 0 holding the
mode and id the caller chose, recording the former stages in the
resolution record.

**REQ-index-change-reset** (behavior): A reset from a tree that succeeds MUST
leave, for each path the pathspec selects, the entry the tree holds, or
no entry where the tree holds none, with no fingerprint on an entry it
changed and the fingerprints of unchanged entries and of entries
outside the pathspec kept, `HEAD` unchanged, and a pathspec
item that matches nothing changing nothing.

> A reset of the whole worktree to a commit moves `HEAD` and
> is a composition with checkout, as the worktree specification's
> transition rules say; the reset here is the path-limited one that proposes a
> tree's entries without moving `HEAD`.

## Partial staging

**REQ-index-change-partial** (behavior): Partial staging MUST compute the selected
patch through REQ-patch-apply-hunk-filter against the supplied index snapshot,
persist its resulting blobs to the object store and replace the index
once under REQ-patch-apply-install-index, leaving every unselected change and
entry intact and returning selected, edited and skipped hunk data.

**REQ-index-change-partial-checks** (invariant): Partial staging MUST finish
selection and applicability checks for all selected paths before
object persistence or index replacement, retain index-replaced detection at
installation, and leave files and `HEAD` unchanged on every
ending, with persisted objects reported if index installation fails.

**REQ-index-change-partial-fingerprint** (behavior): A partially staged entry
MUST carry no fingerprint unless its resulting content and mode are
established equal to the current file, retaining untouched entries'
fingerprints rather than treating a selected hunk as a whole-file add.

**REQ-index-change-partial-endings** (behavior): Partial staging MUST additionally
admit errors of required patch construction and application, and
comparison operations, succeed when selection returns valid applicable
hunks and those dependencies and index publication succeed, and stop
on cancellation under the active dependency's guarantee.

> Selection is a function over data. A terminal menu, including native
> split and edit commands, belongs to the like-git program.

## Adding from the file tree

**REQ-index-change-add-select** (behavior): An add MUST select the paths the
pathspec matches in the file tree, descending directories, and the
paths of index entries without the skip flag that the pathspec matches
and the file tree no longer holds, which it removes, skipping each
selected file-tree path that the rule set ignores and no index entry
records unless the caller forces its addition, and reporting the paths
skipped and removed.

**REQ-index-change-add-tracked** (invariant): An add MUST NOT skip or refuse a
path an index entry records on account of the rule set ignoring it.

**REQ-index-change-add-explicit-ignored** (behavior): An add naming explicitly,
not through a pattern, an ignored path no index entry records MUST
fail with the ignored path refused error, carrying the path, unless
the caller forces its addition.

**REQ-index-change-add-nothing** (behavior): An add given a pathspec item that
matches nothing MUST fail with the nothing matched error, carrying the
item, the ignored path refused error being owed first where an item
names an ignored untracked path explicitly and the skipped path refused
error where an item names a skip-flag path or matches only skip-flag
entries.

**REQ-index-change-add-flags** (behavior): An add MUST clear intent to add on an
entry it writes, fail with the skipped path refused error when its
cause is present, leave skip-flag entries a pattern matches untouched
otherwise, and treat an entry carrying assume unchanged like any
other.

**REQ-index-change-add-content** (behavior, refines REQ-content-filter-apply-add): An add
MUST persist to the object store, for each regular file, the bytes the inbound
conversions for its path produce, and for each symbolic link its target
as the blob's content.

**REQ-index-change-add-mode** (behavior): An add MUST record a regular file's
mode from the file tree's executable bit where the tree holds one, and
keep the mode the index already records for the path where it does not,
`100644` for a path with no entry.

**REQ-index-change-add-nested** (behavior): An add that meets a nested repository
MUST record it as a submodule entry at the commit its `HEAD` resolves
to, descending no further, and report that it did; one whose `HEAD`
resolves to no commit fails the add with the invalid entry error,
carrying the path.

**REQ-index-change-add-in-submodule** (behavior): An add naming a path within a
recorded submodule's path MUST fail with the invalid entry error,
carrying the path and the submodule.

**REQ-index-change-add-publish-first** (invariant): An add MUST persist the
added blob objects to the object store before it replaces the index, so
that the index never names, other than by a submodule entry, an object
the store does not hold.

**REQ-index-change-add-fingerprint** (behavior, refines REQ-index-fingerprint-kept):
An add MUST record on each entry it writes the fingerprint the file
tree gave for the file whose bytes it converted.

**REQ-index-change-add-one-replacement** (invariant): An add of any number of
paths MUST replace the index once, after persisting all added blobs.

**REQ-index-change-add-atomic** (invariant): An add that fails for any path MUST
leave the index unchanged, whatever objects it persisted beforehand.

**REQ-index-change-guarantee** (invariant, refines REQ-operations-guarantee-named): Every
index edit, a direct set, an add, a removal, a resolution, MUST be
atomic, its subject being the index, altered by one replacement; the
objects an add persists beforehand are an object-store operation.

**REQ-index-change-add-unsafe** (behavior): An add that names, or finds while
descending a directory, a path that with the entry's mode is not an
admitted tree path, as the object builders specification defines one,
MUST fail with the unsafe path error, and not with invalid entry,
changing nothing.

**REQ-index-change-add-conflicted** (behavior): An add of a conflicted path MUST
replace its stages with the one entry it adds, recording the resolution
as REQ-index-change-resolve does.

> Many files are persisted to the object store and then installed in one
> index replacement.
> Objects a failed add persisted are harmless and removal collects them
> in time. Git adds the other paths and exits 1 when a named path is
> ignored, and is silent about ignored paths a pattern matched unless
> every match was ignored; here the add is all or nothing and the result
> names the skipped paths, a listed divergence in the first half. A
> tracked file an ignore rule matches is added, as in git. A directory
> that is itself a repository is added as a submodule entry, with a
> warning in git; here the result says so.

## Writing a tree

**REQ-index-change-write-tree** (behavior, refines REQ-index-tree): Writing a tree
from the index MUST build the index tree, root and subtrees, through
path tree building and persist every tree of it to the object store,
yielding the root's id, and end in success or with unmerged, a kind
object persistence can end in, a kind the index store's layout
names, lock held, corrupt, storage failure, outcome unknown or
cancelled.

## HEAD preservation

**REQ-index-change-base-unchanged** (invariant, refines REQ-worktree-base-unchanged):
An index edit of this document MUST NOT change `HEAD`.

## How an operation ends

**REQ-index-change-outcomes** (behavior): An index edit that ends MUST end in
success or in failure with an error of one of these kinds: ignored path
refused, nothing matched, skipped path refused, unsafe path, invalid
entry, index replaced, lock held, invalid pathspec, attribute rules
unavailable, program refused, a kind the filters specification names, a
kind the file tree names, a kind object persistence can end in,
corrupt, storage failure, outcome unknown, cancelled, or the additional
partial-staging dependency errors of REQ-index-change-partial-endings.

**REQ-index-change-truthful** (invariant): An index edit MUST NOT fail with an
error of any of those kinds unless the cause, or the condition for
reporting it, that the term defining the kind states was present.

**REQ-index-change-kinds** (behavior): The ignored path refused, nothing matched
and skipped path refused errors MUST each be distinguishable by a
caller from every other and from every error kind the other
specifications define.

**REQ-index-change-result** (behavior): An index edit that succeeds MUST report
what it added, updated, removed and skipped, each by path.

**REQ-index-change-input-first** (behavior): An index edit given an invalid
pathspec, a named path with a component failing the per-entry name
checks of an admitted tree path, or an input meeting the invalid entry
cause MUST fail with that error, the unsafe path error for a path an
add names, before reading the file tree or the store, whether or not
its cancellation signal is raised.

> The mode-dependent part of worktree path admission—refusing
> `.gitmodules`, `.gitattributes` or `.gitignore` as a symbolic link—needs
> the file tree's answer for a path an add names; it is refused as
> REQ-index-change-add-unsafe says, before any entry changes.

**REQ-index-change-cancel** (behavior): An index edit that REQ-index-change-input-first does
not fail, asked while its cancellation signal is raised, MUST fail with
the cancelled error before changing anything.

**REQ-index-change-live** (behavior): An index edit other than partial staging,
asked with valid inputs while
its cancellation signal is not raised MUST succeed when every pathspec
item matches a path, no explicitly named untracked path is ignored
without force, no named skip-flag path, and no item matching only
skip-flag entries, is given without leave to add skipped paths, no path
found is unsafe, the conversions succeed, object persistence
meets its conditions for success, the index's exclusion becomes
available within the wait bound given and the index is not replaced
under an optimistic snapshot, the storage beneath the file tree and the
index does not fail, and the signal is not raised before it ends.

## Concurrency

**REQ-index-change-concurrent** (invariant): A worktree MUST meet every
requirement of this document for index edits asked beside reads, an
edit made from a snapshot another edit replaced since failing with the
index replaced error or waiting on the index's exclusion, as the index
specification says of each snapshot kind.
