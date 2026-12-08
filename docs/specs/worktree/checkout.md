# Checkout

A checkout in Tier 1 `worktree` moves a worktree's workspace
(filesystem-backed via `stores/worktree/fs` over `lib/filetree` or
filesystem-free in-memory tree workspaces) and `index` from its current `HEAD`
tree to a target commit over narrow object-reader and `index` capabilities,
with zero `.gitconfig`, `.gitmodules`, or `os/exec` dependencies. Git decides each path by a fixed table: a local change is kept
where the path is the same in both trees, and the whole operation is refused
where a change, staged or in a file, or an untracked file would be
overwritten; files the new tree no longer has are removed; unsafe paths are
refused whatever the options; nothing is written through a symbolic link. This
document defines the checkout: its plain-value inputs, the plan it makes before
touching a file and the conflicts the plan lists, how applying is bound to the
state the plan was made from, batch promisor prefetch of missing promised
blobs, the optional `0160000` gitlink submodule callback seam, path safety,
what the file tree cannot hold, the order of writes, whether the whole is
atomic or per-file, sparse checkouts, and exporting a tree into a file tree
with no worktree at all.

The contract has the four parts of the store specifications: what
success means; the errors an operation can end in, each allowed only
when its cause is present; when success is owed; and the errors owed
ahead of the others.

## Terminology

**checkout** (term): the operation that moves a worktree's index and
files from its current `HEAD` tree, or from no tree, to the tree of a
target commit, or to the empty tree, given the worktree, the target,
the rules and conversions that apply to its paths, and options.

**checkout mode** (term): which of native Git's update rules a checkout plans
by: the two-tree update (the default: a path the same in both trees
keeps its local state); the reset update, which overwrites every path
to the target, local changes and untracked files in its way discarded,
as `git read-tree --reset -u` and `reset --hard` do; the merge update,
which keeps paths whose unconflicted index entry already equals the
target tree (preserving unstaged file changes there) and updates or
removes remaining paths to match the target tree whenever their working
files match the index, as `reset --merge` and single-tree `read-tree -m -u`
do; and the path-limited update, which touches only the paths of a
given pathspec from a given source, a tree or an index stage, adding
and rewriting them and, in its no-overlay form, removing paths of the
pathspec the source lacks, as `restore` and `checkout -- <paths>` do,
leaving `HEAD` unchanged.

**checkout plan** (term): what a checkout computes before changing
anything: for each path it will touch, the checkout action; and every
checkout conflict it found; bound to the index snapshot and the
fingerprints it was computed from.

**checkout action** (term): one of: write the target's content for the
path; remove the path; keep the path's file as it is; change only the
index entry for the path.

**checkout conflict** (term): the error kind whose cause is that the
action a checkout or an export plans for a path would write, remove or
re-enter it while, without the caller having authorised discarding it,
the file is not what the index records for it, or the index records
something other than the current tree's entry, or a file the index does
not record, ignored or not, stands at the path, beneath it, or at a
leading component of it, or, on a tree that cannot be read, a path the
export itself adds stands at the path or at a leading component of it;
or that the worktree's index holds a conflicted path, or its operation
state holds an operation in progress other than a
bisection or a notes merge, whose operation state owns no file of the
worktree and which, as in git, block no checkout.

**stale plan** (term): the error kind whose cause is that, when a
checkout plan was applied, the index, `HEAD`, the
target or a file the plan was bound to differed from what the plan was
computed from.

**unsafe path** (term): the error kind whose cause is that an
operation was asked to write, remove or record a path that with its
mode is not an admitted tree path as the object builders
specification defines one, or that is `.gitmodules`, `.gitattributes`
or `.gitignore` in any of their spellings as a symbolic link, or a path
whose writing or removal would pass through a symbolic link.

**sparse set** (term): a set of tree paths a checkout is limited to;
paths outside it stay in the index, carrying the skip flag, and are not
written.

**export** (term): the operation that writes a tree's files into a file
tree, with no worktree, no index and no current tree.

## Planning

**REQ-checkout-options-plain** (structural): Checkout and export option values
MUST use plain scalar values and optional capability callbacks whose
uninitialized defaults mean literal off/unset (two-tree mode unless an explicit
mode is selected, discard/overwrite permissions `false`, no sparse-set change,
no read-only rule, and no submodule handler) without nullable scalar tri-state
option pointers or `git config` lookups, paired with explicit default option
constructors where standard presets apply.

**REQ-checkout-plan-first** (behavior): A checkout MUST compute its checkout
plan before changing any file or the index, yielding the plan to the
caller on request without applying it.

**REQ-checkout-from-base** (invariant, refines REQ-worktree-from-base): A checkout
plan whose update depends on the baseline MUST use the worktree's `HEAD`
commit's tree (or the empty tree when `HEAD` is unborn) as its current tree;
a baseline-independent path update uses its explicit source,
index snapshot and working observations without reading `HEAD`.

**REQ-checkout-rules** (behavior): Under the default two-tree update (matching
the pinned Git oracle's `read-tree -m -u` with two trees and `checkout`
without `--merge` over baseline tree `H`, target tree `T`, index `I` and
workspace files, subject to REQ-checkout-ignored), the checkout action for
each path MUST be:

- For an unconflicted index entry `I`: keep `I` and leave the workspace file
  untouched when `(!H && !T)`, `(!H && T && I == T)`, `(H && T && H == T)`,
  or `(H && T && H != T && I == T)`; when `H && !T && I == H`, require the
  workspace file to match `I` (or be absent) with no unrecorded files inside
  a directory at the path (otherwise checkout conflict) and remove the path
  from workspace and index; when `H && T && I == H && I != T`, require the
  workspace file to match `I` (or be absent) with no obstructing unrecorded
  entry (otherwise checkout conflict) and write `T` to the workspace (unless
  sparse-skipped) and set `T` in the index; for any other unconflicted `I`,
  refuse with checkout conflict.
- When `I` is absent: if `H && T` (staged deletion) and not an initial
  checkout, keep absent when `H == T` and refuse with checkout conflict when
  `H != T`; if `T` is otherwise present, require no obstructing unrecorded
  workspace entry (otherwise checkout conflict) and write `T` to the
  workspace (unless sparse-skipped) and set `T` in the index; if `T` is
  absent, require no unrecorded workspace entry to be lost and keep absent.
- When `I` is conflicted: refuse with checkout conflict under whole-worktree
  checkout (while raw two-tree `read-tree -m -u` without whole-index conflict
  refusal replaces conflicted stages with `T` when `H == T` and `T` is
  present, removes them when `H == T` and `T` is absent, and refuses when
  `H != T`).

**REQ-checkout-keep-local** (invariant): A path whose entry is the same in the
current and the target tree MUST keep its file and its index entry as
they are, changes staged or in the file included, unless a sparse set
change takes the path out of or into the set or the checkout mode is
the reset update or, for a path whose index entry differs from the
current tree, the merge update.

**REQ-checkout-mode-rules** (behavior): Under the reset, merge or path-limited
update, the checkout action for each path MUST match the pinned Git oracle's
update for the same trees, index, files and pathspec (subject to
REQ-checkout-ignored), naming every discard the mode makes in the plan:

- **Merge update** (single-tree one-way merge without reset, as single-tree
  `read-tree -m -u` and `reset --merge` compute over index `I` and target
  tree `T`): when `T` is absent, keep absent if `I` is absent (refusing if an
  unrecorded entry would be lost) and otherwise require any unconflicted `I`
  to match its workspace file (or be absent) with no unrecorded directory
  contents (otherwise checkout conflict) before removing the workspace file
  and index entry; when `T` is present and unconflicted `I == T`, keep `I`
  and leave the workspace file untouched; when `T` is present and `I` is
  absent, require no obstructing unrecorded workspace entry (otherwise
  checkout conflict) and write `T` (unless sparse-skipped) and set `T` in the
  index; when `T` is present and `I` is conflicted, require no unrecorded
  files inside an existing directory at that path (otherwise checkout
  conflict) before replacing conflicted stages with `T` and writing `T`
  (unless sparse-skipped); when `T` is present and
  unconflicted `I != T`, require the workspace file to match `I` or be absent
  (verifying actual file state even when `assume-unchanged` is set, otherwise
  checkout conflict) and write `T` (unless sparse-skipped) and set `T` in the
  index.
- **Reset update** (single-tree one-way reset, as `read-tree --reset -u` and
  `reset --hard` compute): when `T` is absent, unconditionally remove any
  workspace entry and index entry; when `T` is present and unconflicted
  `I == T`, keep `I` in the index and, if not sparse-skipped and the
  workspace file is absent or differs from `I` (ignoring `assume-unchanged`),
  rewrite the workspace file to `T`; when `T` is present and `I` is absent,
  conflicted or differs from `T`, discard any obstructing workspace entry,
  write `T` (unless sparse-skipped), and set `T` in the index.
- **Path-limited update** (as `checkout <source> -- <pathspec>` and `restore`
  with overlay or no-overlay compute): for each path matched by the pathspec
  in the source tree or index stage, write the source entry to the workspace
  (when updating workspace) and set stage-0 in the index (when updating
  index), discarding local changes at matched paths; for tracked index paths
  matched by the pathspec that are absent from the source, leave them
  untouched in overlay mode and remove them from the index (and workspace
  when updating workspace) in no-overlay mode.

**REQ-checkout-empty-target** (behavior): A checkout toward the empty tree
MUST plan the removal of every recorded path as the mode's rules give
it, leaving the index empty, so that an orphan branch's start and a stash's clean state are
checkouts.

**REQ-checkout-conflicts-listed** (invariant): A checkout plan MUST list every
checkout conflict its cause names, each with its path and which part of
the cause it meets.

**REQ-checkout-conflict-refuses** (behavior): A checkout whose plan lists a
checkout conflict MUST fail with the checkout conflict error, carrying
the conflicts, without changing any file or the index.

**REQ-checkout-ignored** (invariant): A file the rules ignore MUST count as a
checkout conflict like any untracked file when the checkout would
overwrite or remove it.

> Git refuses a checkout that would overwrite a staged change or a
> modified file at a path the two trees differ on, and keeps both where
> the trees agree; here the same, with the staged case stated, since a
> file can match the index while the index differs from both trees.
> Git overwrites an ignored untracked file in the way without asking;
> here being ignored does not make a file disposable, and
> git-compatible porcelain offers the discard as an explicit option. A
> listed divergence. Git also refuses a checkout over a conflicted index
> and over a merge or rebase in progress; here both are conflicts. The
> oracle for the actions is a two-tree update of the same state,
> compared file by file and entry by entry.

## Path safety and what a tree can hold

**REQ-checkout-unsafe** (behavior): A checkout or an export of a tree holding
an unsafe path MUST fail with the unsafe path error, carrying the path,
before writing or removing anything, whatever its options.

**REQ-checkout-no-link-write** (invariant): A checkout or an export MUST NOT
write or remove through a symbolic link in a leading component of a
path.

**REQ-checkout-not-representable** (behavior): A checkout or an export whose
target holds two paths differing only in letter case or Unicode
normalisation on a file tree that folds them, or a name the tree
reserves, MUST fail with the not representable error, naming them,
before writing any of them.

**REQ-checkout-unheld-properties** (behavior): On a file tree that holds no
symbolic links, a checkout or an export MUST write a symbolic link entry
as a regular file holding the link's target, and on one that holds no
executable bits write an executable entry as a regular file, the index
keeping the entry's mode in both cases.

> Path safety is not an option. The list is git's with its protections
> always on: a `.git` component in any of the spellings some
> filesystems treat as equal to it, `..`, `.`, an empty component, a
> component over 4096 bytes, a write through a link, `.gitmodules` as a
> link in any of its spellings; the object builders specification owns
> the list as the admitted tree path term and checkout applies it, with
> the file tree's confinement behind it. Git's index checks HFS
> spellings only under `core.protectHFS` and has no length check, a
> listed divergence. Two paths a tree folds together are a collision
> git warns about and lets one win; here it is detected and refused, a
> listed divergence. Links and executable bits a tree cannot hold are
> written as git writes them where `core.symlinks` or `core.filemode`
> is false.

## Applying

**REQ-checkout-bound** (behavior): Applying a checkout plan MUST compare the
index, `HEAD`, and each file the plan touches, the ones it removes
included, and the selected conversions and policy context, with the observations the plan was bound to
before the first change, and compare each file again before it is
replaced or removed, failing with the stale plan error, and changing
nothing further, when any differs, the one move of `HEAD` a switch
composition made after planning excepted.

**REQ-checkout-promisor-prefetch** (behavior): Before writing workspace paths
during checkout application (and during export), `worktree` MUST collect the
object ids of all regular-file and symbolic-link blobs planned for workspace
materialization (excluding kept entries, removals, sparse-skipped entries
carrying the skip flag and `0160000` gitlink entries) and batch-prefetch any
missing promised blobs up front via promisor batch prefetching when the backing
object reader supports promisor batching, rather than issuing N+1 serial
single-blob fetches as workspace files are written.

**REQ-checkout-promisor-prefetch-preflight** (invariant): Batch promisor
prefetch in checkout and export MUST run only after planning, path-safety,
representability and bound-state preflight checks pass and before the first
workspace removal or file write, so a refused or plan-only call performs no
blob prefetch and a prefetch failure or cancellation leaves workspace files
and the index unchanged.

**REQ-checkout-submodule-seam** (structural): Checkout options MUST expose a
narrow optional submodule handler callback seam for `0160000` (gitlink)
entries so callers such as Tier 3 `porcelain/submodule` or GUI controllers can
inspect and update submodules in-band without `worktree` importing
`.gitmodules`, submodule configuration or `os/exec`:

- When no submodule handler is supplied (the uninitialized default), checkout
  updates `0160000` gitlink entries in the superproject index, creates an
  empty directory when materializing an absent gitlink path or removes an
  empty directory when deleting a gitlink, and leaves an existing submodule
  directory untouched without treating subrepository `HEAD` drift or dirty
  subrepository files as a superproject checkout conflict.
- When a submodule handler is supplied, checkout invokes it during planning for
  each added, modified or removed `0160000` gitlink (supplying the path, old
  id, new id, and checkout mode) before mutating any workspace path (refusing
  before workspace writes if the handler reports a checkout conflict or error)
  and invokes its in-band update callback during application for each planned
  gitlink transition.

**REQ-checkout-write-whole** (behavior): Each file a checkout writes MUST be
published through whole-entry replacement, so that no reader sees a partly
written file, using the publication-by-rename protocol for the supplied
directory adapter without requiring rename from a direct semantic target.

**REQ-checkout-interference** (invariant): Checkout MUST retain the selected
conditional or checked mutation guarantee and writer scope in its plan and
result, refusing an unavailable stronger guarantee before mutation and never
claiming a directory check followed by rename is conditional against external
writers that do not participate in its exclusion.

**REQ-checkout-order** (behavior): A checkout MUST perform its removals before
its writes, remove each directory its removals leave empty, and replace
the index once, at the end, with the target's entries for the paths it
changed, the kept entries as they were, and fresh fingerprints for the
files it wrote.

**REQ-checkout-base** (invariant, refines REQ-worktree-base-target): A checkout of
the whole worktree that succeeds MUST leave the index entries aligned with
the target commit's tree and kept local entries.

**REQ-checkout-conversions** (behavior, refines REQ-content-filter-apply-checkout): A
checkout MUST write each file's bytes as the outbound conversions the
filters specification selects for its path produce them.

**REQ-checkout-read-only** (behavior): A checkout given a read-only rule, a
function of a path and its attributes answering whether the file is to
be marked read-only, MUST set the mark as the rule answers on every
file it writes where the file tree holds read-only marks, clear it
where the rule answers no, and fail with not representable where the
rule answers yes and the tree holds no such mark; with no rule given it
touches no mark.

> The rule is how the `lockable` attribute of Git LFS reaches
> checkout without the core knowing LFS: the LFS specification supplies
> a rule answering yes for paths carrying `lockable`, as `git lfs`
> makes such files read-only until locked.

**REQ-checkout-head-separate** (structural): A checkout MUST NOT move the
worktree's `HEAD`; switching branches is composed in porcelain of a
reference update and a checkout as REQ-checkout-switch orders them.

**REQ-checkout-switch** (behavior): A composition that moves `HEAD` and checks
out MUST plan the checkout to the target before moving `HEAD`,
the unsafe path check and the not representable check
included, refuse before moving `HEAD` when the plan lists a conflict or
either check fails, then move `HEAD`, and
then apply the plan, which accepts that one move.

**REQ-checkout-switch-undo** (behavior): A switch whose apply fails with any
error before its first file change, or whose all-at-once commit on an
atomic worktree fails other than with outcome unknown, MUST put `HEAD`
back to the value it moved it from, expecting the value it wrote, before
reporting the error; where the
undo's update fails, or the commit ended with outcome unknown, the error
reports that `HEAD` stands at the target.

> A plan is bound to the state it was made from so that an edit made
> after planning is not overwritten. A directory cannot make the final
> rename itself conditional, which leaves the same very small window git
> has; a memory tree has none. A switch plans before it moves `HEAD` so
> that a refusal leaves `HEAD` where it was, as git's does.

## Atomic or per-file installation

**REQ-checkout-atomic** (behavior): On an in-memory tree-backed worktree,
a checkout MUST make every file change and the index replacement visible
at one moment or none of them.

**REQ-checkout-resumable** (behavior): On a filesystem worktree (`stores/worktree/fs`), a checkout MUST
apply its planned removals and whole-file writes entry by entry under
`index.lock` exclusion and replace the index atomically at the end,
reporting completed file changes if interrupted.

**REQ-checkout-interrupted** (invariant): A checkout interrupted after its
first file change on a non-atomic worktree MUST leave the files it
updated and the old index in place, reporting the paths already changed.

> An in-memory tree-backed worktree changes its files and its
> index at one moment, and a checkout into it is atomic. On a filesystem
> worktree (`stores/worktree/fs`), files are written by temporary-file rename
> before `index.lock` is renamed over `index`, matching native Git's
> on-disk layout without proprietary sidecar files.

## Sparse checkouts

**REQ-checkout-sparse** (behavior): A checkout given a sparse set MUST write
only the paths within it, keeping every other path of the target in the
index with the skip flag and absent from the file tree.

**REQ-checkout-sparse-widen** (behavior): A checkout that changes a sparse
set MUST write the paths newly within it, clearing their skip flag, and
remove the paths no longer within it, setting the flag, subject to the
same conflicts.

## Exporting

**REQ-checkout-export** (behavior, refines REQ-content-filter-apply-export): Exporting a
tree into a workspace (backed on disk by Tier 2 `stores/worktree/fs` over
`lib/filetree` or in memory by a tree-backed workspace) MUST write the tree's
files into the given workspace as a checkout from no tree would, with the same
path safety, batch promisor prefetch (`REQ-checkout-promisor-prefetch` and
`REQ-checkout-promisor-prefetch-preflight`), outbound conversions,
unheld-property handling and not representable refusals, writing no index and
recording nothing, differing from a checkout only in how it writes, as the
rules below state. (Note: tar and zip archive generation in Tier 1
`transport/archive`, specified in
[../porcelain/archive.md](../porcelain/archive.md), streams tree
entries directly to the archive writer without materializing or exporting
through a workspace.)

**REQ-checkout-export-occupied** (behavior): An export that would overwrite
an existing file MUST fail with the checkout conflict error unless the
caller authorised overwriting.

**REQ-checkout-export-adds** (behavior, refines REQ-filesystem-create-only): An export
MUST write each file or symbolic link once, whole, only if absent via
REQ-filesystem-create-only and REQ-filesystem-add-atomic unless the caller authorised
overwriting, in which case an existing file is replaced via
REQ-checkout-write-whole.

**REQ-checkout-export-order** (behavior): An export MUST add entries in the
order the tree lists them, each directory that is not itself left out
by an exclusion the export is given and holds an entry added before the
first entry beneath it, left out or not, and before its next sibling, so
that a tree keeping entries in the order added holds them in git's tree
order.

**REQ-checkout-export-stepwise** (behavior): An export MUST perform preflight
path safety, representability and occupation
checks before any mutation, the occupation check made against the paths it will add where
the tree cannot be read, and then add entries one by one, each entry
added being one atomic step on a writable tree, reporting at any ending
the entries it added.

> An export writes a tree's files into the given workspace with the
> same path safety and conversions as a checkout, and never asks it to
> remove existing files unless overwriting is authorised. On a
> directory, non-overwriting export uses complete-entry exclusive addition:
> a competing entry created after preflight causes that add to refuse,
> not permission to replace it. Explicit overwrite instead uses complete
> replacement under its selected guarantee.
> An export into a directory that fails leaves the entries it added,
> which it reports; there is no export record and no resume, a second
> export finding the entries occupied. On a tree that cannot be read
> an occupied path is a path the export itself adds twice, or adds
> beneath a file or link it adds, which the check over its own path set
> refuses before any byte is written.

## How an operation ends

**REQ-checkout-outcomes** (behavior): A checkout or an export that ends MUST
end in success or in failure with an error of one of these kinds:
checkout conflict, stale plan, unsafe path, not representable,
not registered, program refused, a kind the filters
specification names, a kind a caller-supplied submodule handler returns,
a kind the file tree names, a kind the object
source names, corrupt, storage failure, outcome unknown, cancelled.

**REQ-checkout-truthful** (invariant): A checkout or an export MUST NOT fail
with an error of any of those kinds unless the cause, or the condition
for reporting it, that the term defining the kind states was present.

**REQ-checkout-kinds** (behavior): The checkout conflict, stale plan and
unsafe path errors MUST each be distinguishable by a caller from every
other and from every error kind the other specifications define.

**REQ-checkout-error-data** (behavior): A checkout conflict error MUST carry,
as data, each conflicting path and the part of the cause it meets; a
stale plan error the paths or parts that changed; an unsafe path error
the path and which rule refused it.

**REQ-checkout-cancel** (behavior): A checkout or an export that
REQ-worktree-not-registered-first does not fail, asked while its cancellation
signal is raised, MUST fail with the cancelled error before reading the
target or changing anything.

**REQ-checkout-unsafe-before-change** (behavior): A checkout or an export
MUST decide the unsafe path and not representable checks while
planning and fail with that error before any file is written or
removed, whatever other conflicts the plan lists.

**REQ-checkout-cancel-late** (behavior): A checkout whose cancellation signal
is raised after its first change MUST stop at a file boundary, leaving
the state REQ-checkout-interrupted describes, and fail with the cancelled
error.

**REQ-checkout-live** (behavior): A checkout asked of a worktree while its
cancellation signal is not raised MUST succeed when its plan lists no
conflict, the target holds no unsafe path and nothing the workspace
cannot hold, the index, `HEAD` and files are as the plan was bound to,
the objects it reads decode, the conversions succeed, the storage
beneath the workspace and the index does not fail, and the signal is
not raised before it ends; an export likewise, with no index and no
`HEAD` among its conditions.

## Concurrency

**REQ-checkout-concurrent** (invariant): A worktree MUST meet every
requirement of this document for a checkout running beside reads of the
worktree, a checkout applied over an index, a `HEAD` or a file another
operation changed since the plan failing with the stale plan error
rather than applying within its declared comparison and writer scope,
with checked mutation retaining its explicitly reported external-writer window.
