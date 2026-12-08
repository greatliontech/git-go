# Stash

Stash composes [porcelain](compositions.md),
[commit creation](../merge/commit.md),
[tree merging](../merge/trees.md),
[worktree operations](../merge/worktree.md),
[index edits](../worktree/index-changes.md),
[reference history](../references/reflog.md) and
[revision expressions](../revisions/expressions.md).
Pure 2/3-parent stash commit capture and tree-merge application live in Tier 1
(`worktree`, powering both `worktree` autostash and `porcelain/stash`), while
`refs/stash` reflog stack operations, default message formatting, and
export/import workflows live in Tier 3 (`porcelain/stash`).
Its commit topology is an intrinsic interchange format. The baseline
is the pinned Git oracle, including stash export and import.

## Values and format

**stash entry** (term): a commit W whose tree records saved tracked
content, with ordered parents H, I and optionally U: H is the base
commit, I records the saved index with H as its sole parent, and U
records included untracked content with no parents.

**stash stack** (term): the newest-first reference history of
`refs/stash`, each entry's new id naming a saved stash; the reference
names the newest retained stash, and a cleared stack has no reference.

**stash export form** (term): a chain rooted at the fixed empty
export commit, each following commit having the empty tree and two
ordered parents, the previous export commit then a stash entry.

**invalid stash** (term): the error kind caused by a selected object
lacking the stash-like fields required by the requested operation,
or an export/import operand failing the topology, header or message
checks below, carrying the object id and failed check.

**stash precondition failed** (term): the error kind caused by push
without an initial commit, an unmerged capture index,
an unmatched push pathspec, a destructive stack operation naming an
object rather than a retained stack entry, or a selected index
restoration patch that cannot apply, carrying the operation and cause.

**stash selection empty** (term): the error kind whose cause is
hunk-filtered capture selecting no change, distinct from an unfiltered
no-change outcome.

**REQ-stash-inputs** (structural): Each stash operation MUST take
its repository, required worktree or reference view, selected entry
or history position, resolved options, pathspec, rules, conversions,
merge and patch values, identities, times, cancellation and optional
event sink, without discovering ambient inputs inside core steps.

**REQ-stash-composition** (invariant, refines REQ-porcelain-composition):
Stash MUST compose the named object, index, history, patch and
stash-application operations under the porcelain composition contract.

**REQ-stash-topology** (wire): Newly built stash entries MUST have
exactly the H/I or H/I/U parent order of the stash entry term, with
the index commit's sole parent H and the untracked commit parentless,
including an empty U tree when untracked inclusion was selected but
no eligible untracked file exists.

**REQ-stash-build** (behavior): Stash commit construction MUST use
the commit builder through preparation with explicit empty permissions,
verbatim message bytes, resolved native identities and times, encoding
and no signing or ordinary commit hooks, persisting the trees and commits
via object persistence before updating `refs/stash`.

**REQ-stash-message** (wire): Default W message bytes MUST be
`WIP on B: A S`, with no added final LF, where B is the short branch
name or `(no branch)` when detached, A the resolved unique abbreviation
of H and S its native oneline subject; a nonempty supplied message M
instead gives `On B: M`, preserving M's final-LF fact.

**REQ-stash-parent-messages** (wire): I and U messages MUST be
respectively `index on B: A S` and `untracked files on B: A S`, each
followed by LF, independently of a custom W message.

**REQ-stash-identity** (behavior): Compatibility stash identity
resolution MUST use the commit identity and clock inputs, with native
fallback `git stash <git@stash>` where stash's permitted fallback is
needed, and abbreviation from `core.abbrev` under patch abbreviation's
unique-id rules.

**REQ-stash-base** (invariant, refines REQ-worktree-base-unchanged):
Push, apply and pop MUST leave HEAD's commit and branch attachment
unchanged, taking H from the current HEAD commit rather than pairing
an unrelated commit with the saved index.

## Capturing and pushing

**REQ-stash-capture-check** (behavior): Capture MUST require an
existing HEAD commit and writable index
tree, and reject an unmatched tracked push pathspec when untracked
inclusion is absent before publishing a stash.

**REQ-stash-selection** (behavior): Ordinary capture MUST save the
entire index tree as I, derive W from that tree with selected tracked
file changes and deletions applied after inbound conversion, and leave
index entries outside a supplied pathspec represented as they were in
the saved index rather than substituting H's entries.

**REQ-stash-untracked** (behavior): Untracked capture MUST use
clean's unrecorded-path, pathspec and ignore selection under the
requested untracked mode (excluding ignored files when capturing
untracked paths only, or including ignored files when capturing all
unrecorded paths), building U from those file bytes after inbound
conversion and without descending protected nested repositories or
recording submodule worktree content.

**REQ-stash-staged** (behavior): Staged-only capture MUST use the
index tree for W as well as I, saving staged changes rather than
unstaged content, rejecting staged-only mode combined with untracked or
ignored-file inclusion as invalid porcelain options and returning no
staged change as no change.

**REQ-stash-no-change** (behavior): Push or create finding no
selected tracked change and no requested untracked content MUST return
an explicit no-change result without a new stash or stack update,
except an empty hunk-filtered selection follows REQ-stash-patch-options.

**REQ-stash-push-order** (behavior): Push MUST capture and publish
the stash objects, store W on the stack with required history, then
perform the selected cleaning and tracked reset, retaining the saved
entry when a later worktree step fails.

**REQ-stash-push-cleanup** (behavior): Ordinary whole-tree push
MUST select clean with single-level force, directories and the chosen untracked
mode only when untracked inclusion was selected, then compose the whole
hard reset to H without submodule recursion under REQ-porcelain-reset-order,
REQ-porcelain-reset-history and REQ-porcelain-reset-cleanup, including ORIG_HEAD and
operation-state withdrawal, with keep-index mode then selecting
no-overlay restoration from I for the selected paths when I is nonempty.

**REQ-stash-path-cleanup** (behavior): Path-limited push MUST limit
cleanup to its selected paths through index add, selected binary
comparison against H and reverse index-and-file application under
REQ-patch-apply-reverse, REQ-patch-apply-index-profile and REQ-patch-apply-install-files,
then select no-overlay restoration from I for those paths when
keep-index mode was selected and I is nonempty, composing
REQ-porcelain-restore-index and REQ-porcelain-restore-worktree and retaining all
other file changes and staged entries.

**REQ-stash-staged-cleanup** (behavior): Staged-only push MUST
remove its saved staged difference by reverse patch application to
files under REQ-patch-apply-reverse and REQ-patch-apply-install-files, retaining
unrelated unstaged changes, and reset selected index
entries to H unless keep-index was selected, reporting an application
failure without deleting the already stored entry.

**REQ-stash-push-guarantee** (invariant): Push MUST execute in ordered phases
over object persistence, any historyless-reference deletion,
the required-history repository stack batch, selected clean removals,
whole hard reset under REQ-porcelain-reset-guarantee (reference update
including ORIG_HEAD, index/file installation and operation-state
withdrawal) or reverse patch installation, and any keep-index restore,
with capture checks refused before publication and each step retaining
its named guarantee and completed-step record.

> A blanket hard reset is wrong for path-limited and staged-only push.
> Native whole push with untracked inclusion cleans before reset.
> Reverse application computes its result before installation, under
> [patch application](patches.md), with a whole-selection refusal when
> any selected patch is inapplicable.

## Storing and reading the stack

**REQ-stash-push-historyless** (behavior): Push finding an existing
`refs/stash` with no history under REQ-reference-history-exists MUST delete
that reference through a repository batch expecting its observed
value, then store W through the required-history update expecting
absence, making the first entry's old id the absent id, encoded as
zero by the layout.

**REQ-stash-store** (behavior): Store MUST validate that its id
provides W's tree, a first parent's commit/tree and a second parent's
tree, publish any owned unpublished objects before reference use, and
ask a repository batch to set `refs/stash` to W with a required
history entry, using the supplied message or `Created via "git stash
store".` when absent.

**REQ-stash-history** (invariant): Every changed push, store or
imported stash MUST request history for `refs/stash` regardless of
`core.logAllRefUpdates`, with push using W's message after native
history whitespace normalization and with identity and time explicit.

**REQ-stash-store-guarantee** (invariant): Store MUST give the
repository batch's atomic or per-reference guarantee over reference and
history, with any earlier object publication separately reported.

**REQ-stash-create** (behavior): Create MUST perform tracked
capture and object persistence alone, returning W or no change,
without cleaning files, moving HEAD or writing `refs/stash` history.

**REQ-stash-create-guarantee** (invariant): Create MUST execute in
ordered phases over atomic object writes and publication, with no
reference or worktree alteration and unreachable published objects
retained under the object store's lifecycle.

**REQ-stash-select** (behavior): Entry selection MUST accept a typed
stack ordinal (defaulting to zero when omitted), a revision expression
or an explicit object id, resolve the target commit, and retain
whether the target names a live `refs/stash` stack position or only an
unstacked stash-like commit.

**REQ-stash-list** (behavior): Listing the stash stack MUST return
ordered structured stash-entry records newest first, each carrying its
stack ordinal, stash commit object id, reflog identity, timestamp and
message, returning an empty list for an absent stack without writing,
formatting display lines or deriving stack order from commit ancestry.

**REQ-stash-show** (behavior): Inspecting a stash entry MUST compare
H's tree with W's tree and return structured tree-comparison entries,
per-file diffstat counts and optional uncolored patch bytes, using the
combined W/U tree as the new side when untracked inclusion is selected,
or U against the empty tree for untracked-only inspection, with
`stash.showStat`, `stash.showPatch` and `stash.showIncludeUntracked`
supplying compatibility defaults.

> Stack listing and entry inspection are read-only; changing-operation
> guarantees do not apply. Ordinary native apply/store accept stash-like
> fields less strictly than export/import's topology checks. The
> generated form remains exactly two or three parents.
>
> Repeated store of the same W changes no reference and appends no
> history in native Git. This agrees with repository batches' unchanged
> update rule; requiring history does not manufacture a new stack
> position when there was no reference change.

## Applying and popping

**REQ-stash-apply-check** (behavior): Apply MUST resolve and read
its stash-like operands and compose REQ-merge-worktree-stash-admission before
changing the worktree, retaining the parent's
operation precondition failed ending for an unmerged index.

**REQ-stash-apply-overlap** (behavior): Apply MUST compose
REQ-merge-worktree-stash-overlap for admission alongside other operations and
preservation of their state, retaining that requirement's refusals.

**REQ-stash-apply-merge** (behavior): Apply MUST merge H's tree as
base, the pre-application current index tree as ours and W's tree as
theirs through tree merging, with labels under REQ-merge-worktree-stash-labels.

**REQ-stash-labels** (behavior): Explicit label-ours,
label-theirs and label-base inputs MUST pass to REQ-merge-worktree-stash-labels
as its explicit replacements, retaining its equal-base rule.

**REQ-stash-apply-index** (behavior): Index restoration, when
enabled by explicit option or `stash.index=true`, MUST first apply the
H-to-I binary difference to the current index as a candidate restored
index through REQ-patch-apply-index-profile's cached target and REQ-patch-apply-binary,
skipping it when H's tree equals I's or the current index already equals
I, and refusing a failed patch as stash precondition failed.

**REQ-stash-index-preflight** (behavior): Index restoration MUST
also plan native's intermediate index reset to HEAD and the subsequent
merge installation before changing the live index, refusing as
checkout conflict when that installation would overwrite file changes
exposed by the reset, including unrelated staged content.

**REQ-stash-apply-clean** (behavior): Clean tracked application
MUST install the merged files and the successfully reconstructed
index when index restoration was needed, otherwise restore the
pre-application index entries for previously tracked paths while
retaining newly added paths in the index as git does, using
REQ-merge-worktree-stash-inputs and REQ-merge-worktree-stash-phases for installation.

**REQ-stash-apply-untracked** (behavior): Apply MUST restore U's
files through safe outbound writing after the tracked merge result,
including after a tracked conflict, leaving occupied untracked
destinations untouched and returning stopped-incomplete when
restoration is recorded incomplete under REQ-merge-worktree-stash-phases, carrying
every path not restored and its reason together with applied tracked
and untracked paths and any tracked conflicts.

**REQ-stash-apply-conflicts** (behavior): A conflicted application
MUST return a stopped result with unresolved stages, marker content
and the stash id retained, with index restoration reported incomplete
rather than substituting I for the conflicted index.

**REQ-stash-apply-rerere** (behavior): Like-git application MUST
select the rerere recorder after conflict installation when resolved
`rerere.enabled` enables it, with the native existing-rr-cache default
when that key is absent and `rerere.autoupdate` selecting index updates,
through REQ-merge-worktree-stash-rerere, while core takes that recorder choice as
an explicit input and never infers it from MERGE_RR, with no recorder
when neither the key nor rr-cache enables it and autoupdate false by
default.

**REQ-stash-apply-retire** (behavior): Apply MUST compose
REQ-merge-worktree-stash-conclude and REQ-merge-worktree-stash-retirement under
REQ-merge-worktree-stash-liveness, including reported incomplete outcomes under
REQ-merge-worktree-stash-phases, preserving enclosing operation state without
requiring a commit or an explicit continue.

**REQ-stash-pop** (behavior): Pop MUST apply the selected stack
entry and drop that same entry only after clean complete application,
retaining it after conflict, incomplete untracked restoration or any
other application failure.

**REQ-stash-apply-guarantee** (invariant, refines REQ-merge-worktree-stash-guarantees):
Apply MUST give stash application's
guarantee over files, index, owned references and operation state,
including tracked and untracked installation and recovery, with its
before-images, projection ownership and abandonment checks, and
read-time retirement writing nothing.

**REQ-stash-pop-guarantee** (invariant): Pop MUST execute in ordered phases
over recoverable application and the separate stack deletion, reporting
a successfully applied stash even when dropping subsequently fails.

> Index restoration means applying H-to-I changes onto the current
> index, not replacing it with I and losing intervening committed work.
> Native index-restoring apply can unstage unrelated staged content
> before its merge refuses; the installation preflight here refuses
> before that change. Stash application creates no `MERGE_HEAD` and
> needs no merge commit.

## Dropping, clearing and branching

**REQ-stash-drop-selection** (behavior): Drop MUST select one
retained stack history position, refusing an arbitrary object operand
as stash precondition failed even when its topology is stash-like,
capturing the selected entry and complete history expectations before
application when used by pop or branch, so a concurrent stack change
refuses deletion rather than retargeting the ordinal.

**REQ-stash-drop-result** (behavior): Successful drop MUST remove
only that history entry through REQ-repository-history-operation and
REQ-reference-history-delete-entry, selecting REQ-reference-history-rewrite and
REQ-reference-history-update-tip with delete-if-empty, under the captured
reference, ordered-history and existence expectations, retaining the
layout's native oldest-entry rule and deleting the reference and log
when none remain.

**REQ-stash-clear-result** (behavior): Successful clear MUST remove
the entire stash history and `refs/stash` through
REQ-repository-history-operation and REQ-reference-history-remove with reference
deletion selected and captured reference and history expectations,
return the removed ids and succeed unchanged when the stack is absent,
without deleting the stash objects themselves.

**REQ-stash-drop-clear-guarantee** (invariant, refines REQ-repository-history-guarantee):
Drop and clear MUST give the repository
history operation's atomic guarantee within one layout publication
unit and per-unit guarantee across units, reporting the removed and
rewritten entries, reference state, log existence and completed steps,
with a changed selection refused as history selection changed.

**REQ-stash-branch** (behavior): Stash branch MUST create and
switch to the requested new branch at H, apply the entry with index
restoration, then drop it only after a clean application and only
when the original operand identified a stack position.

**REQ-stash-branch-guarantee** (invariant): Stash branch MUST execute
in ordered phases over switch, apply and conditional drop, retaining a newly
created branch and the original stash when application stops or fails.

> Equal timestamps do not identify stack entries. The captured history
> expectation prevents a concurrent push from making drop remove a
> different entry at the same ordinal. Clear removes the log itself,
> not merely its readable entries or its reference.

## Export and import

**REQ-stash-export-root** (wire): Export's root MUST contain the
empty tree, no parents, author and committer both
`git stash <git@stash> 1000684800 +0000`, and an empty message,
with commit creation's selected encoding header and no signature.

**REQ-stash-export-entry** (wire): Each nonroot export commit
MUST contain the empty tree, previous export commit as first parent,
selected stash as second parent, the stash's author and committer
fields unchanged, and message `git stash: ` followed by its complete
message with LF appended only when it lacks one, with the selected
commit encoding and no copied extra headers or signatures.

**REQ-stash-export-order** (behavior): Export MUST select stack
history newest first when no operands are given, otherwise operands
in caller order, reverse that list for chain construction and return
the final tip, using the fixed root itself for an empty selection.

**REQ-stash-export-topology** (behavior): Export and import MUST
validate each selected stash as exactly two or three commit parents,
with I's sole parent equal to H and optional U parentless, failing as
invalid stash on a topology mismatch rather than exporting arbitrary
merge commits.

**REQ-stash-export-compose** (behavior): Export MUST build the
stash export form through commit preparation and object persistence,
optionally update a caller-supplied target reference via a repository
batch, and return the exported tip object id as structured data with
no stack mutation.

**REQ-stash-export-guarantee** (invariant): Export MUST execute
in ordered phases over object persistence and any final repository
batch, retaining published objects if that batch fails.

**REQ-stash-import-validate** (behavior): Import MUST resolve its
operand to a commit, validate the complete first-parent chain before
stack changes, require the empty tree at every link, two parents and
the message prefix `git stash: ` at every nonroot, and a parentless
root with both fixed identity/date fields from the export root rule.

**REQ-stash-import-root** (behavior): Import MUST accept a root
meeting those native structural and identity checks independently of
its message or extra headers, without imposing canonical exported
bytes as an additional admission check.

**REQ-stash-import-compose** (behavior): Import MUST reverse the
validated tip-to-root stash list and store each stash oldest first,
using that stash's own message, appending to the existing stack
without changing worktree files, HEAD or the index.

**REQ-stash-import-guarantee** (invariant): Import MUST execute
in ordered phases over its required-history repository batches, with whole
chain validation refused before the first stack change and every
applied, failed and unattempted imported entry reported.

> Export's root identity and date are fixed even when caller time
> differs. Export link identities come from the stash, not the caller.
> Import does not require each wrapper's message suffix to equal its
> stash message; it validates the prefix and stores the stash's own
> message. Identical consecutive entries coalesce under the
> unchanged-update rule rather than creating duplicate stack positions.

## Endings and conformance

**REQ-stash-config** (behavior, refines REQ-config-core): Compatibility
translation MUST resolve stash.index for apply/pop, stash.showStat,
stash.showPatch and stash.showIncludeUntracked for show, core.abbrev,
i18n.commitEncoding and dependency rule, conversion, merge and patch
keys, including rerere.enabled and rerere.autoupdate, preserving
explicit options ahead of configuration.

**REQ-stash-patch** (behavior): Hunk-filtered capture MUST take a
non-interactive hunk-selection function under REQ-patch-apply-hunk-filter,
compare H to selected tracked worktree content after inbound conversion,
apply only the selected hunks to H to construct W's tree, and retain the
entire pre-capture index tree as I, rather than capturing the whole file
or using I as W's unselected baseline.

**REQ-stash-patch-options** (behavior): Hunk-filtered capture MUST
default keep-index on unless explicitly disabled, take precedence over
staged-only mode, refuse untracked or ignored-file inclusion as invalid
porcelain options, and fail as stash selection empty without stack
publication when the hunk-selection function selects no change.

**REQ-stash-patch-cleanup** (behavior): After storing a hunk-filtered
stash, push MUST compose REQ-porcelain-restore-patch's reverse application of
the selected H-to-W hunks to files, retaining unselected file edits and
the saved entry on cleanup failure, and retain the live index when
keep-index is on, otherwise reset every index entry under the supplied
pathspec to H (or all entries when no pathspec is supplied, including
paths with no selected hunk) followed by explicit index metadata refresh
under the ordinary multi-phase push guarantee.

> Hunk-filtered stash capture compares against HEAD rather than only
> unstaged index-to-worktree differences, and selecting no hunks fails as
> stash selection empty rather than returning an unfiltered no-change
> outcome.

**REQ-stash-outcomes** (behavior, refines REQ-porcelain-outcomes): Stash
MUST specialize porcelain endings as complete, no-change, empty-list
or stopped-conflict data, or stopped-incomplete data carrying paths
not restored and their reasons, adding invalid stash, stash selection
empty and stash precondition failed only for their stated causes and
retaining
dependency errors from expression, history, object, builder, store,
comparison, conversion, patch application, index, checkout, merge,
operation state,
configuration and repository operations.

**REQ-stash-errors** (behavior): Every failure MUST retain its
operation, phase, selected id or position, responsible path or field,
dependency kind and data, published ids, stack changes, applied paths
and any retained operation record or unknown outcome.

**REQ-stash-precedence** (behavior, refines REQ-porcelain-precedence):
Stash MUST apply porcelain admission precedence with capture validation
before object publication, import validation before stack changes and
application checks before stash installation, retaining each later
step's snapshot and expectation checks.

**REQ-stash-live** (behavior, refines REQ-porcelain-live): Stash MUST return
its specified result under porcelain's success conditions for its
selected capture, comparison, conversion, commit construction, object
persistence, reference-history query or update, patch computation and
installation, clean, reset, restore, switch, tree merge and recoverable
stash-application operations, including conflicts and recorded
incomplete restorations as stopped results.

**REQ-stash-cancel** (behavior, refines REQ-porcelain-cancel): Stash
cancellation MUST retain completed publication and stack changes in
porcelain's completed-step report, including a saved entry when
worktree cleanup stops and an applied entry when drop stops.

**REQ-stash-record** (behavior): Results MUST distinguish captured,
published, stored, applied and dropped entries and all file/index
effects, retaining notices as data independently of event delivery.

**REQ-stash-no-implicit** (invariant, refines REQ-porcelain-no-implicit):
Stash MUST limit its selected effects to the steps named here,
including explicitly selected rerere, without implicit signing, hook
execution, fetch, submodule recursion or index refresh.

**REQ-stash-native** (wire): For matching admitted state, resolved
identities, times, abbreviations, encoding and conversion inputs,
new stash and export commits MUST have the pinned Git oracle's bytes and ids,
including the different final-LF rules for W, I, U and export links.

> Oracles: stash push across untracked/ignored-inclusion, keep-index,
> staged-only, hunk-filtered, pathspec and custom-message options;
> create and store; apply and pop with and without index restoration;
> branch, drop, clear, list and show; export (with and without target
> reference installation) and import. Compare persisted commit and tree
> objects, index stages, `refs/stash` reflog entries, worktree file
> bytes and operation state after each ending with fixed author and
> committer identities and timestamps. The private recoverable
> installation, strict path and conversion checks and base acceptance
> retain their governing contract differences.
