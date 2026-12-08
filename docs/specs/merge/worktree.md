# Operations in a worktree

This is the operation-state part of
[worktrees](../worktree/worktree.md).
It composes [tree merging](trees.md), [commit creation](commit.md) and
[sequence instructions](sequence.md) with an index and files. Sequence
execution without a worktree remains a different operation: its delayed
publication rules do not apply to this worktree form. The native baseline
is the pinned Git oracle. [State files](state-files.md) define directory storage.

## Values and storage

**REQ-merge-worktree-computation-boundary** (structural): Worktree workflows MUST
consume merge results, prepared in-memory commits and explicit sequence steps
without requiring the underlying computations to own a worktree, while
retaining the installation and recovery guarantees of this document.

**REQ-merge-worktree-state-distinction** (invariant): A computational continuation
or non-worktree checkpoint MUST NOT stand in for the worktree operation
record that protects a started installation or reference transition.

**operation record** (term): the immutable value describing operations
in progress in one worktree, their nesting, installation phase and
recovery data. A recorded sequence can contain a current application step;
bisection can coexist with another operation without owning its step.

**operation state store** (term): the worktree state-file layer (realized
directly over the worktree's Git directory via [state-files.md](state-files.md)
codecs and atomic lockfile replacement, or in-process memory frames for
memory-backed worktrees) that reads and atomically updates operation
state under standard Git lockfiles.

**operation exclusion** (term): the worktree-wide writer hold taken
by changing library operations, represented in a directory by the
worktree operation lock specified in state-files.md.

**merge abandonment refused** (term): the error kind caused by an
abandonment whose before-image restoration would overwrite an
untracked file, or by a merge abandonment whose reset would overwrite
an unstaged change to any stage-0 path that differs between the
current index and the reset target, under Git's merge-reset overwrite rules.

**operation not ready** (term): the error kind caused by concluding,
advancing or starting a nested step while an installation, abandonment
or recorded reference transition still needs recovery.

**operation busy** (term): the error kind caused by starting an
operation incompatible with an operation already in progress under
the overlap rules below.

**stash application** (term): a non-committing worktree installation
of saved stash content, including switch autostash restoration, with
its own recovery frame but no native merge-parent or pick-head file;
an operation in progress during installation and while the ready
frame's installed-conflict liveness predicate below holds.

**operation precondition failed** (term): the error kind caused by an
index or file cleanliness rule below failing, a requested continuation,
abandonment or inspection of a pending step having no matching
operation, or native state lacking
information required for the requested recovery.

**recovery state changed** (term): the error kind caused by recovery,
conclusion or abandonment finding a reference, index, native state
file or touched file unequal to every recorded state permitted at
that transition boundary.

**native progress beyond recovery** (term): the error kind caused by
recovery, continuation or saved-image abandonment finding native
progress beyond a private frame's last ready point, whose undo images
therefore no longer cover the operation's worktree changes.

**REQ-merge-worktree-record** (structural): An operation record MUST contain its
kind, original HEAD name and value, participating heads,
onto, original tip, detached-from branch, branches to move and their
expectations, prepared message, resolved options, remaining plan,
current step and installing or ready phase, obtaining persisted operation
data in directory storage exclusively from Git's native state files
(`state-files.md`) without writing proprietary sidecar files into `.git/`,
while retaining in-process transition and stash-application frames in
memory during active library execution.

**REQ-merge-worktree-recovery-data** (structural): An in-process transition record
MUST retain expected HEAD, before and after index entries,
original undo images, the before and
after state of each touched path, pending native-state and reference
changes, and any named concluding commit, with enough content to
reproduce either path state rather than fingerprints alone, while a
directory worktree without an active in-process frame uses native
state-file recovery and abandonment (`REQ-merge-worktree-abandon-provenance` and
`REQ-merge-worktree-abandon-native`).

**REQ-merge-worktree-path-state** (structural): A saved path state MUST distinguish
absence, kind, mode and content, including symbolic-link target bytes
and created or removed directory paths, optionally retaining a
fingerprint supplied by the file tree for comparison.

**REQ-merge-worktree-path-content** (structural): A saved image reproducible from
a held blob through a recorded deterministic conversion MUST store
that blob id and conversion, storing exact bytes only when no held
blob with such a conversion reproduces the image without rerunning
an external program or caller function.

**REQ-merge-worktree-sequence-images** (invariant): Before a sequence step first
changes a path not yet in that sequence's original path images, the
record MUST durably add its before-image to that set, retaining each
path's first image across completed steps until the sequence ends.

**REQ-merge-worktree-nesting** (invariant): A step's conclusion MUST clear only
that step's state, retaining its enclosing sequence until that
sequence's completion or abandonment, including an edit stop with
instructions remaining.

**REQ-merge-worktree-store** (structural, refines REQ-worktree-parts): Worktree operation
state MUST be read and updated symmetrically through the native state-file
codecs (`state-files.md`) over a writable state tree — either a confined
repository state directory or an in-memory state tree — without requiring a host
filesystem path, failing mutating operations with capability unavailable when
only a read-only state reader is supplied instead of writing to a hidden shadow
tree, and sharing per-worktree state and in-process operation coordination
across repeated lookups from the same worktree registry.

**REQ-merge-worktree-store-atomic** (invariant): Each state-file replacement MUST
use atomic lockfile or temporary-file write, `fsync` and atomic rename so
every reader observes either the complete old or complete new state file,
including after a crash, never a mixture.

**REQ-merge-worktree-store-durable** (invariant): State-file updates MUST become
durable before any dependent worktree, index or reference write relying
on their recovery information becomes visible.

**REQ-merge-worktree-store-remove** (invariant): State-file removal at conclusion,
quit or abort MUST occur only after all file, index and reference writes
whose completion it records are durable.

**REQ-merge-worktree-read** (behavior): Reading operation state MUST return every
detected operation and its phase without changing files, references
or index fingerprints.

**REQ-merge-worktree-exclusion** (invariant, refines REQ-worktree-concurrent): Changing
library operations on one worktree MUST serialize under its operation
exclusion, including index edits, commits, checkout, sequence steps
and recovery, acquiring it before reading operation state for a write
and releasing it at every returned stop.

**REQ-merge-worktree-exclusion-order** (invariant, refines REQ-worktree-directory-hold-order):
The index edits of REQ-worktree-base-unchanged, checkouts of
REQ-worktree-base-target and commits of REQ-worktree-base-commit MUST take the
worktree operation lock in the directory hold order, including when
an operation record exists, without reacquiring a hold in a substep.

**REQ-merge-worktree-post-install-phase** (structural): A managed transition MUST distinguish
ordinary preparation, explicitly exclusive candidate preparation when selected,
installation and designated post-installation computation, allowing
the selected recorder to observe actual installed content and stage its derived
objects through the borrowed same-store scope before candidate/index publication,
without moving installed-input semantics into preflight or reacquiring exclusions.

> Exclusive candidate preparation uses REQ-merge-commit-held-staging before installation;
> post-installation computation still waits for actual installed content. Both
> borrow the admitted same-store scope, but neither
> phase implies that ordinary preparation or receipt can run under those holds.

**REQ-merge-worktree-post-install-callback** (behavior): A selected post-installation callback
MUST receive its declared held-lock context, immutable/read-only inputs and
cancellation, with no synchronous operation that reacquires a held write
exclusion, its resulting converted bytes and effect intents retained before
dependent writes so recovery replays recorded effects rather than completed
external conversions or recorder invocations.

**REQ-merge-worktree-post-install-evidence** (behavior): Conformance MUST exercise conflicted
stash installation followed by successful rerere replay with autoupdate and a
supplied inbound conversion, validating installed-input ordering, same-store hold
reuse, publication before index replacement, cancellation/partial effects and
recovery from retained results without repeating completed conversion work.

> The operation exclusion is distinct from the persistent user lock
> named `locked`. Waiting has a caller-supplied finite bound. A returned
> stop keeps its record, not a live lock while awaiting a later continuation.
> An active explicitly exclusive preparation can run synchronous selection
> or hook callbacks under its declared exclusions; those holds end when
> the composition returns.

## Starting and installing

**REQ-merge-worktree-inputs** (structural): Installation MUST take the worktree,
merge or sequence inputs, resolved checkout conversions and rules,
fast-forward and no-commit choices, caller-supplied message inputs,
writable object store, finite lock-wait bound, cancellation and optional
event sink.

**REQ-merge-worktree-head-index** (behavior): An operation pairing the index with HEAD
MUST verify the current HEAD reference
before preparing a commit or installing a sequence step.

**REQ-merge-worktree-clean-index** (behavior): A real merge, including no-commit
merge, and a committing cherry-pick or revert MUST refuse as operation
precondition failed when the index tree differs from HEAD's tree,
including a staged change on an untouched path or a conflicted index.

**REQ-merge-worktree-clean-rebase** (behavior): Starting rebase MUST refuse as
operation precondition failed when tracked files or index differ from
HEAD unless autostash is selected, treating untracked obstructions
under the checkout conflict rule rather than stashing them implicitly.

**REQ-merge-worktree-autostash** (behavior): Selected autostash MUST preserve the
dirty index and tracked files in a published, recorded stash before
cleaning them, apply it on completion or abandonment, and retain its
id with a reported conflict if restoration cannot complete cleanly.

**REQ-merge-worktree-exempt** (behavior): An up-to-date or fast-forward merge MUST
use checkout's local-change rules rather than the clean-index rule,
retaining the merge-start ORIG_HEAD update even without installation.

**REQ-merge-worktree-no-commit** (behavior): No-commit cherry-pick and revert MUST
use the current index tree as ours without requiring it to equal HEAD.

**REQ-merge-worktree-preflight** (invariant): Cleanliness, overlap, path safety,
representability and local-overwrite checks MUST finish before any
installation change to files, index, references or operation state,
apart from the separately recorded merge-start ORIG_HEAD transition.

**REQ-merge-worktree-local** (behavior): Installation MUST preserve unstaged
changes on untouched paths and refuse as checkout conflict when its
planned changes would overwrite local work without authorization.

**REQ-merge-worktree-plan** (behavior): Installation MUST compute the tree merge
and a snapshot-bound file installation plan before recording intent,
using checkout's path decisions, conversions, safe publication and
revalidation rules with the merge result tree as the target content.

**REQ-merge-worktree-plan-owner** (structural): The installation plan MUST belong
to the recorded merge step, not start an independent checkout over
that step, retaining the pending base rather than adopting a result
tree as a new commit base.

> This reuses checkout's planning and file-writing machinery, not the
> public checkout operation: that operation takes a target commit and
> refuses a merge already in progress. An interrupted independent
> checkout retains its own resume and abandon rules unchanged.

**REQ-merge-worktree-publish** (invariant): Objects named by the index, operation
state or AUTO_MERGE MUST be successfully published and durable before
those roots become visible.

**REQ-merge-worktree-intent** (behavior): Before its first installation write, an
operation MUST durably record the step in phase installing with its
complete recovery data.

**REQ-merge-worktree-install-order** (behavior): Installation MUST perform the
plan's removals and whole-file writes before replacing the index once
with clean stage-0 entries and the merge's unresolved higher stages,
writing conflicted file contents with the configured conflict-marker
style from content merging.

**REQ-merge-worktree-auto-merge** (behavior): An ort installation MUST record its
result tree as AUTO_MERGE where the native operation writes that
reference, including a conflicted merge, without treating that tree
as a resolution of the index's conflicts.

**REQ-merge-worktree-ready** (behavior): Installation MUST mark the step ready
only after files, index, required native state and root updates have
become durable.

**REQ-merge-worktree-not-ready** (behavior): Concluding, advancing or starting a
nested step while recovery is pending MUST fail as operation not
ready, retaining the record for explicit recovery.

**REQ-merge-worktree-stop** (behavior): A ready conflicted installation MUST
return a successful stopped result carrying its conflicts, messages,
settlements and step position, leaving resolution to index edits.

> Recording native merge state after installation leaves a crash
> window in which commit loses the second parent. Recording it before
> installation lets native commit create a two-parent commit with the
> old tree. Two phases close both windows for library entry points.

## Concluding and committing

**REQ-merge-worktree-commit-input** (behavior, refines REQ-worktree-commit-parent): A
worktree commit MUST use the index tree and HEAD commit as its first
parent, adding the merge record's ordered remaining parents only for
a merge conclusion, taking the HEAD commit's parents for an amend,
and using a sole HEAD parent for sequencer pick, revert or am commits
even when MERGE_HEAD coexists.

**REQ-merge-worktree-merge-parents** (behavior): Merge parent assembly MUST peel
recorded tag heads to commits and apply tree merging's native head
reduction and ordering before giving parents to the commit builder,
retaining original tag ids separately for native state and mergetags.

**REQ-merge-worktree-conflicts** (behavior): A worktree commit or continuation
requiring a tree MUST fail as unmerged while conflict stages remain,
carrying the conflicted paths without clearing operation state.

**REQ-merge-worktree-resolution** (behavior): Resolving a path MUST use the index
edit's stage replacement and resolve-undo rules, with no change to
HEAD or implicit advancement of the sequence.

**REQ-merge-worktree-prepare-commit** (behavior): Committing conclusion MUST prepare
its commit object and persist it to the object
store before naming it durably in the operation record.

**REQ-merge-worktree-record-commit** (invariant): The complete concluding reference
transition, including its commit id, old expectations, new values and
history inputs, MUST be durable in the record before the first
reference update is requested.

**REQ-merge-worktree-commit-retry** (behavior): A conclusion finding an already
named concluding commit MUST enter recovery of that transition rather
than run commit preparation or pre-commit callbacks again.

**REQ-merge-worktree-conclude-batch** (behavior): Committing conclusion MUST submit
its reference changes in one repository batch with the expected HEAD
value and HEAD-name check, supplying own-update authority only
for the worktree whose HEAD moves with them.

**REQ-merge-worktree-conclude-base** (behavior): After the batch's HEAD move,
committing conclusion MUST complete any pending index replacement
before withdrawing the
step record.

**REQ-merge-worktree-orig-head** (behavior): ORIG_HEAD updates MUST occur through
recorded repository batches at merge start, rebase's initial reset
and standalone am start under state-files.md, never at rebase finish,
merge conclusion, ordinary commit, amend, cherry-pick or revert.

> A nested merge can replace ORIG_HEAD during a stopped rebase. Rebase
> finish retains that value rather than rewriting the rebase's
> original tip; only a worktree-less rebase writes it at finish.

**REQ-merge-worktree-orig-start** (behavior): A merge start that resolves HEAD and
the requested heads after admission MUST record the pre-merge HEAD in
ORIG_HEAD before its fast-forward, up-to-date or real-merge path,
including when later cleanliness or overwrite checks refuse it.

**REQ-merge-worktree-orig-guarantee** (invariant, refines REQ-operations-guarantee-named):
The merge-start ORIG_HEAD update MUST be recoverable over that reference
and operation state, recording its expected old and new values before
publication and completing or undoing it after interruption, with a
completed update retained and reported on later merge refusal.

**REQ-merge-worktree-history** (wire): Committing and sequence transitions MUST
use commit.md's context-specific history wording, including attached
branch steps, detached rebase steps, finish and reattachment.

**REQ-merge-worktree-manual-rebase** (behavior): Manual commit or amend during a
stopped rebase MUST retain the rebase directory's files, including
amend, leaving their consumption to sequence continuation.

**REQ-merge-worktree-native-head-index** (behavior): Continuing an operation imported
from native state MUST read the current HEAD and native operation
state files directly without requiring any separate acceptance step.

> Native commit can finish a ready library merge, and library
> operations can continue a native conflict directly from native
> operation state files and HEAD. Reading native state itself needs no
> extra step.

## Sequences and overlap

### Notes-reference merge

**notes merge record** (term): operation state for a conflicted merge
of notes histories, whose subject is the notes reference and native
notes-merge state, independent of HEAD, the index and working files.

**REQ-merge-worktree-notes-record** (structural, refines REQ-merge-worktree-record): A notes
merge record MUST identify kind notes merge, its destination notes
reference, local and remote notes commits, selected base commit or
absence, strategy, partial tree and prepared message, and conflicted
annotated-object ids with base, local and remote note ids or absence,
retaining non-note path conflicts from the notes domain separately.

**REQ-merge-worktree-notes-subject** (invariant): Notes-merge installation,
conclusion, abandonment and recovery MUST touch neither worktree
index nor working files nor HEAD, applying the
ordinary transition rules only to the notes reference and owned
administrative state, without index cleanliness checks.

**REQ-merge-worktree-notes-phases** (behavior, refines REQ-merge-worktree-intent): Notes merge
MUST record durable installing intent with before/after native state
and reference images, publish required objects before projecting their
roots, then mark ready after native projection is durable, returning
the conflict data alongside that installed state.

**REQ-merge-worktree-notes-overlap** (behavior, refines REQ-merge-worktree-overlap): Notes
merge MUST coexist with every other operation kind, including an
independent checkout whose active-operation test disregards notes
merge, refusing as operation busy only the installation of a conflict
when this view already holds a notes-merge record, a NOTES_MERGE_REF, a
NOTES_MERGE_PARTIAL or a nonempty NOTES_MERGE_WORKTREE, or another view
holds a notes merge on the same reference, while a merge that completes
without a conflict proceeds, as git's does, and pending transitions
retain operation-not-ready precedence.

> Native Git checks for a pending notes merge only on the manual-conflict
> path (when materializing `NOTES_MERGE_WORKTREE` conflict entries and before
> writing `NOTES_MERGE_REF`): with a conflicted merge pending, an
> ours-strategy notes merge completes and moves the reference, leaving the
> pending state in place. A second conflict into another
> destination in the same worktree while its NOTES_MERGE_WORKTREE is
> empty, as after a conflict of non-note entries alone, is refused here
> where git would overwrite its single NOTES_MERGE_REF and
> NOTES_MERGE_PARTIAL, losing the first; with that directory nonempty
> git refuses too. A listed divergence.

**REQ-merge-worktree-notes-conclude** (behavior): Concluding a ready notes merge
MUST apply resolved note entries
to its partial mapping, rebuilding the notes tree, preparing and
publishing a commit with local then remote merge parents and the
native prepared message, recording the destination transition before
moving it with its local-parent expectation and native notes history
message, then clearing owned native state and withdrawing the frame.

**REQ-merge-worktree-notes-abandon** (behavior): Abandoning a notes merge MUST
record cleanup intent, removing
only its native notes-merge state and withdrawing its frame, leaving
the destination reference and all coexisting operations untouched,
without requiring that reference still equal the local parent.

**REQ-merge-worktree-notes-retirement** (invariant): A ready notes merge MUST
remain in progress until conclusion or abandonment, with no index-
resolution retirement or quit form, and unrelated HEAD, index or
sequence changes neither retiring it nor establishing native progress
beyond its recovery coverage; native removal of its own state is
observed as conclusion or abandonment under native reconciliation.

**REQ-merge-worktree-notes-recovery** (behavior): Notes-merge recovery MUST use
the frame's recorded native-file and reference transitions with the
current native files, offering completion or undo of installation
and completion of recorded conclusion or abandonment, refusing other
subject changes as recovery state changed and never rerunning a
resolver or constructing a second already-recorded concluding commit.

**REQ-merge-worktree-notes-guarantee** (invariant, refines
REQ-operations-guarantee-named): Notes-merge installation, conclusion,
abandonment and recovery MUST be recoverable over the notes reference
and owned operation state, with the durable transition its first
alteration and repository batches retaining their publication units.

> Native notes merge needs no clean index and does not use MERGE_HEAD:
> a conflicted notes merge leaves HEAD and staged index entries
> unchanged, and ordinary checkout and merge state coexist with it.
> Another conflict installation refuses a nonempty
> NOTES_MERGE_WORKTREE, even for a different destination in that view;
> another worktree's NOTES_MERGE_REF also protects the same destination.
> Native checks can leave partial objects or projection files on
> refusal; library preflight instead precedes installation intent.

### Non-committing stash installation

**REQ-merge-worktree-stash-record** (structural): A stash-application frame MUST
retain the stash commit, merge-base tree, index-restoration choice and
completion state, untracked-restoration choice and completion state,
effective three labels, whether rerere was selected
and ran, its owning autostash operation when present, and the ordinary
installation and undo images, including prior and installed AUTO_MERGE
values, the installed index's entry-content checksum and its installed
unmerged entries by path, stage, mode and object id, without merge
parents to commit, deriving those installed-image fields from the
installation transition's final after-index including rerere effects.

**REQ-merge-worktree-stash-inputs** (structural): Stash installation MUST accept
the resolved stash data, planned tracked merge and index restoration,
untracked restoration plan, explicit labels and rerere recorder choice,
using the existing installation inputs, exclusion and root protection.

**REQ-merge-worktree-stash-admission** (behavior): Stash installation MUST refuse
an unmerged index as operation precondition failed before change,
admitting staged changes through a current index tree as ours rather
than applying real merge's clean-index rule, with index restoration
planned and checked before installing any of its effects.

**REQ-merge-worktree-stash-labels** (behavior): Stash installation MUST default
ours, theirs and base to `Updated upstream`, `Stashed changes` and
`Stash base`, accept explicit replacements, and replace ours with
`Version stash was based on` when ours equals the stash base tree.

**REQ-merge-worktree-stash-phases** (invariant): Stash installation MUST use the
ordinary durable installing intent, before/after states and ready
boundary for tracked files, index and requested untracked restoration,
retaining a conflict or incomplete restoration as a reported stop,
with untracked state pending before its writes, restored once all are
durable and incomplete once a stopped partial restoration is recorded
for reporting, carrying every untracked path not restored and its
reason in the stopped result; that reported incomplete outcome counts
as finished for retirement, as does a conflict's incomplete index
restoration, neither being pending work to replay over later edits.

**REQ-merge-worktree-stash-overlap** (behavior): Stash application MUST admit a
ready merge, rebase, pick, revert, am or bisection when its index and
overwrite checks pass, preserving the other operation's state, with
an unrecovered installation refused as operation not ready and an
independent checkout still governed by checkout's overlap refusal,
except for AUTO_MERGE's explicitly recorded projection replacement.

**REQ-merge-worktree-stash-auto-merge** (behavior): A stash installation producing
AUTO_MERGE MUST replace that shared projection while retaining its
previous value as undo data, restoring that value on withdrawal when
an enclosing operation remains and the stash value is still current,
otherwise removing only its own value, with abandonment refusing a
different current value as recovery state changed and automatic
conclusion preserving a natively removed or replaced projection.

**REQ-merge-worktree-stash-liveness** (invariant): A ready stash frame with no
pending transition MUST count as in progress exactly while the index has
at least one unmerged entry and every such entry matches an installed
entry of that frame by path, stage, mode and object id; an unmerged
entry outside that set belongs to other work and retires this frame.

**REQ-merge-worktree-stash-conclude** (behavior): Concluding a ready stash
application MUST retire only its frame automatically when its liveness
predicate is false, once tracked installation and untracked restoration
have finished or recorded their reported incomplete outcomes, at clean
completion or before the next state consultation applies admission,
including checkout, commit, merge, stash application and status,
without a caller conclusion request, commit preparation, HEAD move or
base change, leaving pop's stack deletion a separate step.

**REQ-merge-worktree-stash-retirement** (behavior): State consultation MUST report
a ready frame with no pending transition whose liveness predicate is
false as retired, omitting it from active operations without read-time
writes, with the first
changing library operation finding it retired durably withdrawing it
under exclusion before its own work, as state withdrawal on quit does,
preserving unrelated native state and never restoring undo images.

**REQ-merge-worktree-stash-retirement-window** (invariant): Before that durable
withdrawal, a native re-conflict satisfying the liveness predicate
MUST be allowed to report the frame in progress again, regardless of
an earlier read reporting retirement, imposing no admission refusal
beyond native's unmerged-index refusals, including switch refusal,
with saved-image undo still subject to the installed-index check.

**REQ-merge-worktree-stash-abandon-index** (behavior): Ready stash abandonment
MUST refuse as recovery state changed before recording undo or writing
anything when the current index's entry-content checksum differs from
the recorded after-installation checksum, comparing expanded path,
stage, mode, id and flags rather than stat data or index-file bytes,
including when native re-conflict has made an old frame live again.

**REQ-merge-worktree-stash-abandon** (behavior): Abandoning a stash application
MUST remain available until retirement, restoring its saved
pre-application index and touched path images only after the
installed-index and ordinary abandonment checks pass, through the undo
transition, retaining the enclosing operation and saved stash, without
undoing a completed switch or fabricating a persisted native stash-abort
record.

**REQ-merge-worktree-stash-rerere** (behavior): A selected rerere recorder MUST
run after conflict installation, with its resulting index, file and
MERGE_RR effects captured by the same transition before publication,
recording whether it ran so recovery replays saved effects rather than
calling it again or inferring success from MERGE_RR's presence.

**REQ-merge-worktree-stash-guarantees** (invariant, refines
REQ-operations-guarantee-named): Stash installation, abandonment and recovery
MUST be recoverable over files, index, owned references and operation
state through the existing transition record, with conclusion's
retirement write instead atomic over the private record, after any
owned projection cleanup under its recovery guarantee; read-time
retirement writes nothing and records no withdrawal.

**REQ-merge-worktree-switch-autostash** (behavior): Switch autostash restoration
MUST use stash-application state with target, `local` and old-branch
labels, using the resolved unique abbreviation of the old commit as
base label when starting detached, applying the stash before moving
HEAD to the target and preserving a conflicted autostash on the stash
stack before deleting its transient reference, with conclusion delayed
until the switch's recorded HEAD/base transition and cleanup complete.

**REQ-merge-worktree-switch-autostash-guarantee** (invariant, refines
REQ-operations-guarantee-named): Switch autostash preparation MUST advance in
ordered phases across object publication, transient-reference installation and cleaning
and target-file installation under their existing guarantees, retaining
the transient stash as a root after a stop before stash intent, with
stash installation and the subsequent HEAD/base move and cleanup
covered by its recoverable transition once that intent is durable.

> Native stash apply during an unmerged merge refuses because no index
> tree can be written. Resolving the index permits it even with
> MERGE_HEAD present; head-file presence alone is not an overlap ban.
> Native stash has neither a continuation command nor an abort record.
> The library's frame supplies those recovery and abandonment semantics.
> A later ordinary commit has no extra parent from this frame; any
> independently retained merge still has its own parents.
> Index resolution reports a completed stash application retired even
> when marker text remains. Native re-conflict before the next library
> writer can make the frame appear live again; reads cannot durably
> remember its earlier retirement. Foreign conflict stages retire it,
> and a changed installed index refuses undo even for matching stages.
> Before stash intent, a switch's saved reference protects local work
> but is not a stash recovery frame. That prefix advances in phases rather
> than promising continuation from a record not yet created.

**REQ-merge-worktree-sequence-rebase** (behavior): Worktree rebase MUST detach HEAD
before replay at the last reusable pick in the initial pick chain,
ignoring intervening noop, drop and comment lines, or onto when none
is reusable, and advance detached HEAD
after each later committed step, recording the original branch and
all final update targets.

**REQ-merge-worktree-rebase-reuse-start** (behavior): Initial pick reuse MUST
follow [sequence.md](sequence.md)'s reuse policy and scan the leading todo
prefix when fast-forward reuse is enabled — passing over `noop`, `drop` and
comment/blank lines and advancing the running base id (starting at `onto`)
across `pick` instructions whose commit has a single parent equal to that
running base id (stopping before any root commit, merge commit or other
instruction) — moving that entire scanned prefix into `done` before the single
initial detach (and recording the final reused commit id in `rewritten-pending`
when immediately followed by `squash` or `fixup`), without per-pick reference
or history updates for that reused prefix.

**REQ-merge-worktree-rebase-start-history** (wire, refines
REQ-merge-commit-history-rebase): The initial detach MUST use
`rebase (start): checkout O` with the original onto spelling O even
when the actual detached tip is the last initially reused pick.

**REQ-merge-worktree-sequence-pick** (behavior): Worktree cherry-pick and revert
sequences MUST preserve HEAD's attachment and advance the current
branch after each committed step, or detached HEAD if already detached.

**REQ-merge-worktree-sequence-step** (behavior): Every step installing content
MUST use installing and ready phases and publish its objects before
moving its reference, including reset and merge instructions.

**REQ-merge-worktree-sequence-label** (behavior): Rebase label instructions MUST
write the current tip to the view's refs/rewritten/<label>, recording
each name for deletion when the rebase ends.

**REQ-merge-worktree-sequence-finish** (behavior): Rebase finish MUST record and
apply the original branch and update-ref transitions, then reattach
HEAD and record its final base name, preserving recoverable progress
across every batch boundary before withdrawing the sequence.

**REQ-merge-worktree-sequence-empty** (behavior, refines REQ-merge-sequence-no-silent-loss):
Continuing a stopped conflicted or empty application without a
replacement commit or tree change MUST
fail as empty continuation refused unless an empty commit or explicit
skip is requested, retaining the pending step.

**REQ-merge-worktree-sequence-control** (behavior): Worktree sequence execution
MUST apply sequence.md's instruction, message, author, reuse, empty,
edit, break and explicit-skip semantics, substituting persisted stops
and per-step publication for worktree-less resume values.

**REQ-merge-worktree-overlap** (behavior): Starting operations MUST apply native
Git's closed list of incompatible detected combinations below,
with other combinations admitted subject to readiness, cleanliness,
input and storage checks rather than a blanket active-operation ban.

- New merge with MERGE_HEAD or CHERRY_PICK_HEAD present.
- New rebase with rebase-merge or rebase-apply present, including am.
- A pick/revert request needing a new sequencer directory with an
  existing sequencer directory, including an existing todo. A single
  explicit commit without a revision walk uses the standalone path.
- New am input with rebase-apply present; am's internal rebasing setup
  uses the enclosing apply-backend rebase's directory instead.
- Independent checkout with another operation recorded, under
  checkout's own conflict rule rather than operation busy.

**REQ-merge-worktree-overlap-unmerged** (behavior): Unmerged entries MUST prevent
a new merge, pick, revert, rebase or stash application through its index
precondition,
including no-commit applications needing an index tree.

**REQ-merge-worktree-overlap-nested** (behavior): A ready rebase stopped without
unmerged entries MUST permit standalone or multi-commit cherry-pick
and revert, merge and am when their admission checks pass, retaining
the rebase plan while recording each separately owned nested step or
sequence; bisection alone blocks none of these starts.

**REQ-merge-worktree-overlap-single** (behavior): A standalone pick or revert
inside an existing pick/revert sequence MUST retain that sequence's
todo and original head, subject to the same clean-index and unmerged
checks as a standalone application without an outer sequence.

**REQ-merge-worktree-overlap-merge** (behavior): With MERGE_HEAD present and the
index equal to HEAD, an admitted pick, revert or am MUST make its own
single-parent commits and retain MERGE_HEAD, while an admitted rebase
removes merge state through its initial reset without treating the
old merge as an extra parent or a sequence to resume afterward.

**REQ-merge-worktree-overlap-stale-heads** (behavior): A stopped revert resolved
to HEAD MUST permit otherwise admissible merge, cherry-pick and rebase
while retaining the stale REVERT_HEAD as native git does, reporting
that detected revert state without making it an extra commit parent.

**REQ-merge-worktree-overlap-pick-head** (behavior): A stopped cherry-pick resolved
to HEAD MUST permit otherwise admissible rebase, cherry-pick or
revert, with successful native-equivalent transitions clearing or
replacing CHERRY_PICK_HEAD, while its presence still prevents merge.

**REQ-merge-worktree-overlap-ownership** (invariant): Overlapping operations MUST
retain separately owned plans and undo data, with only the selected
operation continued, abandoned or quit, except for native transitions
that explicitly replace or clear coexisting state; head files alone
do not establish parent-child ownership between independent stops.

**REQ-merge-worktree-overlap-refuse** (behavior): An incompatible detected
combination MUST fail as operation busy before installing anything,
carrying all detected kinds and the obstructing record, except the
independent checkout's own checkout conflict ending.

**REQ-merge-worktree-roots** (structural, refines REQ-worktree-roots): Worktree operation
state MUST expose its reachability roots to the repository's worktree
root source, yielding every commit, tree and blob referenced by native
operation state files (`MERGE_HEAD`, `CHERRY_PICK_HEAD`, `REVERT_HEAD`,
`REBASE_HEAD`, `ORIG_HEAD`, `AUTO_MERGE`, `rebase-merge/`, `rebase-apply/`,
`sequencer/`, `NOTES_MERGE_PARTIAL`) and any active in-memory operation
state, including while the worktree's files are unavailable.

**REQ-merge-worktree-root-barrier** (behavior, refines REQ-worktree-barrier): Every native
state-file write or removal MUST make its file and parent-directory
mutations crash-durable via atomic lockfile publication (`fsync` + atomic rename +
parent-dir sync) before returning, so root installation and withdrawal
are immediately durable without a separate barrier pass.

## Recovery, abandonment and quit

**REQ-merge-worktree-recover-install** (behavior): Recovery of installing state
MUST offer completion or undo from the recorded images, recognizing
each before-state as pending and each after-state as already applied
without rerunning a resolver or external program.

**REQ-merge-worktree-recover-check** (behavior): Recovery MUST validate HEAD,
index, native projection and touched paths against the recorded
permitted states before changing them, ending as recovery state
changed on any other value and retaining the record, only for an
installing phase or a pending transition rather than a ready stop's
historical undo data.

**REQ-merge-worktree-recover-index** (behavior): Recovery index comparison MUST
compare expanded entries by path, mode, object id, stage and flags,
excluding stat cache, extensions and serialized file bytes, so native
status refreshing stat data alone does not change recovery state.

**REQ-merge-worktree-recover-content** (behavior): Recovery path comparison MUST
follow [checkout](../worktree/checkout.md) materialization rules, comparing
saved content after its recorded conversion, kind and mode unless evidence
fully establishes that comparison, without treating stat-cache assumptions
as proof, interpreting inability to read as absence or comparing a converted
file to raw blob bytes.

**REQ-merge-worktree-recover-reference** (behavior): Recovery of a named commit
MUST complete cleanup when the reference is already at that commit,
repeat the expected update when at the recorded old value, and refuse
as recovery state changed otherwise, never prepare another commit.

**REQ-merge-worktree-recover-set** (behavior): Recovery of several reference
updates MUST reconcile every recorded update and atomic group,
continuing only the unapplied groups of a multi-step batch and checking
the recorded HEAD name as well as resolved commit.

**REQ-merge-worktree-abandon** (behavior): Abandoning a merge or sequence with a
retained library frame MUST refuse as native progress beyond recovery
before any change when native progress exceeds its last recorded ready
point, otherwise restore its original HEAD and base, original index and
the before-state of every path any of its steps changed after its
abort checks pass, also resetting files at every merge stage-0 path
where the current index differs from the reset target, then clear its
step and sequence state, leaving other untouched files as they stand
at abandonment and preserving unrelated operations, with native-style
abandonment, for a library frame outgrown by native progress,
available only by explicit request under REQ-merge-worktree-abandon-native.

**REQ-merge-worktree-abandon-provenance** (behavior): Abandoning an operation in
progress that has no library frame, one native git started or whose
frame was retired, MUST follow REQ-merge-worktree-abandon-native's rules without
an explicit request, there being no saved images to restore from.

**REQ-merge-worktree-abandon-merge-check** (behavior): Merge abandonment MUST
apply Git's merge-reset overwrite checks before recording undo or
changing anything, refusing as merge abandonment refused with the
affected paths when an unstaged edit to any stage-0 path whose index
entry differs from the reset target would be overwritten, including
paths the merge never touched, while resetting both file and index
for staged-only edits on those paths when the checks pass.

**REQ-merge-worktree-abandon-untracked** (behavior): Abandonment restoring saved
before-images MUST refuse as merge abandonment refused with the
affected paths before recording undo or changing anything when an
untracked file now obstructs a restoration, including at a path the
operation deleted from the index.

**REQ-merge-worktree-abandon-intent** (behavior): Explicit abandonment of ready
state MUST, after its abort checks pass, record the current path and
index images for every path the undo changes as the undo transition's
before-state, so intentional resolutions can be
discarded without confusing them with changes during crash recovery.

> After a merge conflicts on f and cleanly adds a, editing a without
> staging makes native merge abandonment refuse with `Entry 'a' not
> uptodate`, retaining the merge. Staging the edit allows abort to
> discard it. The same check applies to an untouched u: a staged-only
> edit resets both file and index; a staged edit followed by another
> unstaged edit refuses. An unstaged edit on an untouched path whose
> index entry still equals the reset target survives. Recreating d as
> an untracked file after the merge deleted it makes abort refuse with
> `Untracked working tree file 'd' would be overwritten by merge`.

**REQ-merge-worktree-abandon-native** (behavior): Native-style abandonment MUST
use Git's operation-specific native abandonment semantics and
original-tip records through the native files, including git's loss
of unstaged edits where that abort discards them, whether saved images
are absent or native progress has invalidated their coverage, refusing
as operation precondition failed when required native records are
missing rather than inventing a snapshot.

> Native rebase abandonment performs a hard reset and discards unstaged
> edits even on untouched paths; native cherry-pick abandonment keeps
> them. Saved-image abandonment preserves untouched unstaged edits,
> subject to the merge reset checks above. Explicit native-style
> abandonment has native git's semantics instead, including for a
> library-started operation whose native progress has outgrown its saved
> images.

**REQ-merge-worktree-quit** (behavior): Explicit quit of a ready operation other
than notes merge MUST
withdraw its state without changing HEAD, index or files, saving a
pending autostash as native quit does and retaining unrelated outer
or bisection state.

**REQ-merge-worktree-quit-all** (behavior): Quitting every operation in progress of
a worktree at once, as git's reset without paths does, MUST withdraw
the merge, standalone pick and revert, sequence step and squash state
and stash-application state and `AUTO_MERGE`, saving a pending
autostash in the same state-withdrawal operation, leaving am, rebase
and bisection and notes-merge frames
unless the caller names them.

**REQ-merge-worktree-state-operation** (behavior): Changes to an am or bisection
record MUST preserve the other active frames and follow their native
file transitions, with file installation and reference moves entering
the same durable transition protocol before changing the worktree.

## Endings and guarantees

**REQ-merge-worktree-install-guarantee** (invariant, refines
REQ-operations-guarantee-named): Installation MUST be recoverable over files,
index, references and operation state, with installing intent its
first alteration and completion or undo available after interruption.

**REQ-merge-worktree-conclude-guarantee** (invariant, refines
REQ-operations-guarantee-named): Committing conclusion MUST be recoverable over
that same
subject, with the recorded commit transition as its recovery record
and the repository batch retaining its atomic or multi-step guarantee.

**REQ-merge-worktree-abandon-guarantee** (invariant, refines
REQ-operations-guarantee-named): Abandonment MUST be recoverable over its named
worktree changes, recording undo direction and expected states before
alteration and offering completion after interruption.

**REQ-merge-worktree-quit-guarantee** (invariant, refines
REQ-operations-guarantee-named): Quit MUST be recoverable over operation state
and autostash references, recording quit intent before withdrawal and
offering completion after interruption.

**REQ-merge-worktree-step-guarantee** (invariant, refines
REQ-operations-guarantee-named): Sequence advancement MUST be recoverable over
files, index, references and operation state, recording the step before
alteration and offering completion or abandonment after interruption.

**REQ-merge-worktree-recovery-guarantee** (invariant, refines
REQ-operations-guarantee-named): Recovery MUST be recoverable over the interrupted
transition's subject, retaining its record and chosen direction until
completion, with another recovery call able to complete it.

**REQ-merge-worktree-replace-guarantee** (invariant, refines
REQ-operations-guarantee-named): Native state-file replacement (and in-memory
operation-state replacement) MUST be atomic over each replaced file or
in-memory record, including replacement by an empty value.

> A whole conclusion cannot promise atomicity on a files reference
> store: reference batches there advance in phases, and file and index
> changes do not join them. Its commit update is atomic within its
> reference group; the enclosing durable state files cover the rest.

**REQ-merge-worktree-changes** (behavior): Success MUST report changed paths,
index replacement, base changes, state changes, object publication,
reference and history updates, completed steps and any stopped step.

**REQ-merge-worktree-outcomes** (behavior): An operation MUST end in its specified
complete or stopped result, operation not ready, operation busy,
operation precondition failed, merge abandonment refused,
recovery state changed, native progress beyond recovery, unmerged,
empty continuation refused,
unknown operation in progress, cancelled,
or an error of a required tree merge, checkout, index, worktree,
state-file, commit, sequence, object store or repository batch.

**REQ-merge-worktree-truthful** (invariant): Failure MUST occur only with its
kind's stated cause present, retaining dependency kinds and data.

**REQ-merge-worktree-error-data** (behavior): The new error kinds MUST be mutually
distinguishable and carry the operation, phase and step, failed
precondition or differing part, expected and observed states where
available, completed changes and the recovery record left behind.

**REQ-merge-worktree-precedence** (behavior): Operations MUST reject an
unregistered worktree first, then initially invalid explicit inputs,
then already-raised cancellation before reads, then not-ready,
incompatible-operation, HEAD and cleanliness refusals before
planning, retaining dependencies' path-safety precedence.

**REQ-merge-worktree-live** (behavior): An operation MUST produce its complete or
stopped result when inputs and operation state are valid, all applicable
preconditions pass, needed objects and images decode, required
callbacks and storage succeed, locks become available within their
bound and cancellation remains unraised.

**REQ-merge-worktree-cancel** (behavior, refines REQ-operations-cancel-after): Cancellation
MUST stop before the next nonessential action, leaving no subject
change before intent and a durable recovery record afterward, or a
reported completed merge-start ORIG_HEAD transition before installation,
finishing any already-visible atomic publication's durability work.

**REQ-merge-worktree-native** (invariant): With native git sharing a directory,
the cross-process guarantee MUST be git's own between two native
processes, while library-only interleavings retain the guarantees above.

> Even index.lock does not stop merge/cherry-pick/revert/rebase quit,
> update-ref, symbolic-ref, or soft reset before merge state exists.
> Native rebase continuation can consume a cursor whose step was never
> installed; worktree remove can delete a clean-looking or forced tree.
> After a crash, native commit before recovery can lose a parent, keep
> the old tree or commit markers. Native merge quit followed by commit
> already exhibits the lost-parent case between two native processes.
> Native commit also has a window after moving its reference and before
> withdrawing MERGE_HEAD; native observers can see the new commit with
> old merge state during that window here too.
>
> Oracle: compare native state files, staged index entries, file bytes,
> HEAD and branch values after each stop, commit, continuation,
> abandonment and quit, fixing identities, dates, labels, abbreviations
> and caller-supplied messages.
> Deliberate differences are resumability and readiness checks,
> explicit empty-continuation refusal and
> installation preflight leaving files and index untouched. Both write
> ORIG_HEAD at an admitted merge start; native refused merge can also
> write AUTO_MERGE and refresh its index. Inherited path/store admission
> differences remain those of the governing specifications.
