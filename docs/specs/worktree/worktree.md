# Worktrees

A Git worktree (opened directly over narrow object, reference, workspace, and
index store capabilities, or attached to a repository as one repository with
zero or more worktrees) combines four parts: a workspace (realized over a
confined filesystem tree or in memory as a copy-on-write tree overlay without a
filesystem), an index store yielding index snapshots, a private view of
references (`HEAD` and per-worktree refs), and the state of any operation in
progress. A repository has zero or more worktrees; the main one shares the
repository's own view and each linked one has a view of its own. A directory on
disk with git's `.git/worktrees/<id>/` administrative layout beside it
([directory.md](directory.md)) is one way to hold and register the parts; an
in-memory tree workspace or standalone worktree without a `.git/worktrees/<id>`
registry is another. This document defines the worktree and its workspace, how
`HEAD` and the index move across worktree operations, the administrative
worktree registry and its operations when managing registered worktrees, and
the root object IDs and durability a worktree provides. The index, status,
checkout and the rules that read files are specified separately against it.

The contract has the four parts of the store specifications: what
success means; the errors an operation can end in, each allowed only
when its cause is present; when success is owed; and the errors owed
ahead of the others.

## Terminology

**worktree** (term): the composition of a workspace, an index store, a view of
references, and an operation state, either opened standalone or attached to a
repository and listed in its administrative worktree registry
([directory.md](directory.md)).

**main worktree** (term): the worktree whose view is the repository's
own; a repository has at most one.

**linked worktree** (term): a worktree other than the main one, with a
view of its own.

**operation state** (term): the part of a worktree that records an
operation in progress: which operation, the step it reached, the
commits it works from and toward, the branch it detached `HEAD` from,
and the branches it will move.

**operation in progress** (term): an operation recorded in a worktree's
operation state that has neither concluded nor been abandoned: a
merge, a rebase, a cherry-pick or revert sequence, an application of
mailed patches, a bisection, a stash
application; the operation state is specified with merging and
sequencing.

**worktree storage** (term): the place a worktree's workspace is
rooted, apart from where its index, operation state and registration
live.

**would lose work** (term): the error kind whose cause is that a
removal of a worktree would discard, without the caller having
authorised it, a file the worktree's workspace holds that is not what
the index records for it or that the index does not record, ignored or
not; an index whose tree differs from `HEAD`'s tree, or the empty
tree where `HEAD` is unborn; or an operation in
progress.

**worktree locked** (term): the error kind whose cause is that an
operation would remove or move a worktree whose registration is
locked, without the caller having unlocked it.

**not registered** (term): the error kind whose cause is that a
worktree-registry operation on an existing registered worktree named one
the repository's worktree registry does not list.

**worktree exists** (term): the error kind whose cause is that adding or
moving a worktree named a path the registry already lists or that
holds an entry, or a registration name already taken.

**main worktree refused** (term): the error kind whose cause is that a
removal or a move named the main worktree.

## The parts

**REQ-worktree-parts** (structural): A worktree MUST consist of a workspace
(either confined to a filesystem tree or backed by a filesystem-free
copy-on-write tree overlay), an index store, a view of references, and an
operation state, each meeting its own specification, the library requiring of a
part no more than that specification states.

**REQ-worktree-view-main** (invariant): The main worktree's view MUST be the
repository's own view.

**REQ-worktree-view-linked** (invariant): A linked worktree's view MUST route
its private names to its own reference store and the shared names to
the repository's, as references define private and shared names.

**REQ-worktree-explicit** (structural): Every operation on a worktree MUST
take the worktree as an input; the library has no current worktree.

**REQ-worktree-reads** (invariant): Opening a worktree, reading its index or
its operation state, and asking its status MUST change no file, no
index entry and no fingerprint it records.

**REQ-worktree-file-tree** (structural): A worktree MUST reach its working
files only through its workspace (either confined to the worktree's root as the
file tree specification requires, or over an in-memory tree overlay).

> The index and the operation state are values with storage: git's `.git/index`
> and state files in git's formats for a worktree in a directory, or in-memory
> state for a standalone or tree-overlay worktree. In-memory workspaces and
> memory-backed file trees give callers and tests a complete worktree with no
> OS disk and keep checkout, status, and merge from assuming an OS path.

## HEAD and worktree transitions

**REQ-worktree-commit-parent** (invariant): An operation that makes a commit
from a worktree's index MUST give the commit the worktree's `HEAD`
commit as its first parent, or as the commit whose parents it takes for
an amend, and install the commit by a batch whose update names `HEAD`'s
target branch expecting the old commit, or no reference when `HEAD` is
unborn, together with a check of `HEAD` itself expecting it to name that
branch; when `HEAD` is detached, the update names `HEAD` itself
expecting the old commit.

**REQ-worktree-from-base** (invariant): A checkout, a reset or a restore of a
worktree whose update depends on the baseline MUST compute that comparison
from the commit `HEAD` resolves to (or the empty tree when `HEAD` is
unborn).

**REQ-worktree-base-unchanged** (invariant): Adding, removing or moving
entries, setting entries directly, a restore or a reset limited to
paths, and a stash push, apply or pop MUST leave `HEAD`
unchanged.

**REQ-worktree-base-target** (invariant): A checkout or switch of the whole
worktree, a reset in any of git's five modes, and a fast-forward merge
MUST leave `HEAD` at the target commit or branch, a soft reset keeping
the index entries by the caller's explicit request.

**REQ-worktree-base-commit** (invariant): A commit, attached or detached, an
amend, the conclusion of a merge that is not a fast-forward, and each
committed step of a cherry-pick, revert or rebase MUST advance `HEAD`
(or its target branch) to the commit made.

**REQ-worktree-base-pending** (invariant): While a merge is pending, while a
sequence is preparing or stopped, and while a rebase has not finished,
`HEAD` MUST stay where the last committed step, or the
commit rebased onto, left it.

**REQ-worktree-base-finish** (invariant): Finishing a rebase MUST update the
rebased branch to the last commit made and reattach `HEAD` to that
reference name.

**REQ-worktree-base-abandon** (invariant): Abandoning an operation in progress
MUST restore `HEAD` (commit and reference name) to the state the
operation began from.

**REQ-worktree-base-first** (invariant): A worktree just added, or a clone
before its first checkout, MUST have an empty index until its first
checkout populates it.

**REQ-worktree-base-unborn** (invariant): Entering an unborn or orphan branch
MUST set `HEAD` symbolic to that unborn branch, the root commit
made there then creating the branch.

**REQ-worktree-base-rename** (invariant): A worktree renaming its own branch
MUST keep the branch's commit and repoint `HEAD` to the new reference
name.

**REQ-worktree-own-update** (invariant): The own updates of a worktree, as the
repository specification exempts them from the checked-out branch
rule, MUST be exactly the updates of operations on that worktree that
move `HEAD` or the branch it names: REQ-worktree-base-target,
REQ-worktree-base-commit, REQ-worktree-base-finish, REQ-worktree-base-abandon,
REQ-worktree-base-unborn and REQ-worktree-base-rename.

> The invariant all of this serves: a commit made from a worktree's
> index has as its parent the commit `HEAD` resolved to when the commit
> was prepared, verified by the reference batch's compare-and-swap check
> on `HEAD` and its target branch. A branch checked out in two
> worktrees through the add override can be committed to from either
> only with the override, since a commit is an own update of one
> worktree alone; git allows it, a listed divergence.

## The registry

**REQ-worktree-registered** (invariant): A linked worktree managed through a
repository's worktree registry ([directory.md](directory.md)) MUST have
its registration durably recorded before registry management operations act on
it; standalone worktree instances operate directly on their supplied object,
reference, workspace, index, and operation-state stores without requiring a
registry entry.

**REQ-worktree-unavailable** (invariant): A registered worktree whose
worktree storage cannot be reached MUST stay registered, with its
index, operation state and registration readable, and keep what it
holds; only an explicit removal or prune unregisters it.

**REQ-worktree-add** (behavior): Adding a worktree that succeeds MUST register
it at the path given, give it a view whose `HEAD` names the branch
given, existing or not, or is detached at the commit given, an empty
index, and no
operation in progress, writing no file into its file tree.

**REQ-worktree-add-exists** (behavior): Adding a worktree at a path the
registry lists or that holds an entry, or under a registration name
already taken, MUST fail with the worktree exists error.

**REQ-worktree-add-checked-out** (behavior): Adding a worktree whose `HEAD`
would name a branch checked out in another worktree MUST fail with the
checked-out branch error unless the caller overrides.

**REQ-worktree-move** (behavior): Moving a worktree that succeeds MUST change
the registered path of its worktree storage to the path given, the
file tree moving with it, failing with worktree exists where the path
holds an entry.

**REQ-worktree-list** (behavior): Listing worktrees MUST yield every
registration with its path, its `HEAD`, whether it is locked and the
lock's reason, whether it is still initialising or being removed, and
whether its worktree storage could be reached.

**REQ-worktree-remove** (behavior): Removing a worktree that succeeds MUST
unregister it and remove its files, its index and its operation state,
leaving the shared parts of the repository unchanged.

**REQ-worktree-remove-refuse** (behavior): Removing a worktree MUST fail with
the would lose work error when its cause is present.

**REQ-worktree-add-guarantee** (invariant, refines REQ-operations-guarantee-named):
Adding a worktree MUST record a claimed registration marked as initialising
covering the registry and the worktree storage so an interrupted addition can
be abandoned: a definite
failure abandons it by cleaning up, a crash leaves it for the caller to
abandon by unlocking it and then removing or pruning it, and a listing
reports it as initialising meanwhile.

**REQ-worktree-move-guarantee** (invariant, refines REQ-operations-guarantee-named):
Moving a directory worktree MUST proceed in three ordered atomic steps,
renaming storage, publishing the destination's .git link and publishing
the registration's back link, with completed steps reported and repair
available after interruption.

**REQ-worktree-move-provider** (behavior): Moving a non-directory worktree
MUST use its provider's declared relocation and registration publication
boundary, atomic when joined and otherwise in ordered phases with
recoverable location data, without inventing .git link files.

**REQ-worktree-remove-guarantee** (invariant, refines
REQ-operations-guarantee-named): Removing a worktree MUST write a marker of removal in
progress into the registration before the first deletion so an interrupted
removal can be completed: a stop leaves
the marked registration with the paths removed so far reported, and
asking the removal again completes it, a directory storage's `.git` being
deleted last and directory storage lacking `.git` accepted only under the
marker or as the empty root an interrupted add left, absent storage being
treated as already removed.

**REQ-worktree-remove-main** (behavior): A removal or a move naming the main
worktree MUST fail with the main worktree refused error; detaching it
is the layout's affair.

**REQ-worktree-lock** (behavior): Locking a worktree that succeeds MUST record
the lock and the reason given, unlocking removing them.

**REQ-worktree-locked-refuse** (behavior): A removal or a move of a locked
worktree MUST fail with the worktree locked error.

**REQ-worktree-prune** (behavior): Pruning a worktree whose worktree storage
cannot be reached MUST unregister it and remove its administrative
registration directory, leaving the shared parts of the repository
unchanged.

**REQ-worktree-prune-reachable** (behavior): Pruning MUST NOT unregister a
worktree whose worktree storage can be reached, nor a locked one,
reporting each it left registered.

> Adding a worktree writes no working file: checking the branch out into
> it is a checkout, composed with the add in porcelain as
> `git worktree add` does. `git worktree remove` without force deletes
> ignored files; here `would lose work` protects untracked and ignored
> files unless forced. Git's prune passes over a locked worktree without
> a word; here it reports each registration it left in place. A missing
> path may be an unmounted disk.

## Reachability roots and durability

**REQ-worktree-roots** (structural): A worktree MUST supply, as reachability
root sources for object-store maintenance and integrity checking, the local
object IDs referenced by its `HEAD`, its index entries and resolution-undo
(`REUC`) records, and its operation state, excluding gitlinks (`0160000`) naming
another repository and retaining referenced undo objects even when `HEAD` no
longer reaches them.

**REQ-worktree-barrier** (behavior): Persisting a worktree's index, `HEAD`
reference updates, or operation-state files on disk MUST use atomic lockfile
publication (write temporary file, `fsync`, rename, and directory `fsync`) so
that every committed change to `HEAD`, `.git/index`, and operation-state files
outlasts a crash without requiring a separate post-hoc barrier call.

## Exporting without a worktree

**REQ-worktree-export** (structural): Writing a tree's files into a file tree
MUST be an operation that takes no worktree and no index, with the same
path safety as a checkout, as the checkout specification says.

## How an operation ends

**REQ-worktree-outcomes** (behavior): A worktree operation of this document
that ends MUST end in success or in failure with an error of one of
these kinds: would lose work, worktree locked, not
registered, worktree exists, main worktree refused, checked-out branch,
storage failure, outcome unknown, cancelled, or a kind the file tree,
the index or the layout's specification names.

**REQ-worktree-truthful** (invariant): A worktree operation MUST NOT fail with
an error of any of those kinds unless the cause, or the condition for
reporting it, that the term defining the kind states was present.

**REQ-worktree-kinds** (behavior): The would lose work, worktree
locked, not registered, worktree exists and main worktree refused
errors MUST each be distinguishable by a caller from every other and
from every error kind the other specifications define.

**REQ-worktree-error-data** (behavior): A would
lose work error MUST carry, as data, the paths, the staged state or the operation that would
be lost; a worktree locked error the lock's reason; a not registered or
worktree exists error the worktree or path named.

**REQ-worktree-not-registered-first** (behavior): A worktree-registry operation
naming an existing worktree that the repository's registry does not list
MUST fail with the not registered error whatever else it was given and
whether or not its cancellation signal is raised.

**REQ-worktree-cancel** (behavior): An operation on a worktree asked while its
cancellation signal is raised MUST fail with the cancelled error before
changing any part.

**REQ-worktree-refusal-order** (behavior): A removal or a move that
REQ-worktree-cancel does not fail MUST report, before changing any part, main
worktree refused, then worktree locked, then worktree exists for a
move, then would lose work for a removal, the first whose cause is
present.

**REQ-worktree-live** (behavior): A worktree operation of this document asked
while its cancellation signal is not raised MUST succeed when the causes
of would lose work, worktree locked, worktree exists, main worktree
refused and checked-out branch, and of the kinds the layout's
specification names, are absent, the parts' records decode, the storage
beneath them does not fail, and the signal is not raised before it ends.

## Concurrency

**REQ-worktree-concurrent** (invariant): A worktree MUST meet every
requirement of this document for any number of operations asked at the
same time, from any number of processes sharing its parts.
