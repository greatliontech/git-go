# Sequences without a worktree

A sequence plan is data; running it in Tier 1 `merge` composes index-free
[tree merges](trees.md) and [commit preparation](commit.md) over narrow
object-reader, commit, and tree capabilities. Planning
uses Tier 1 [walks](../revisions/walk.md),
[ancestry](../revisions/ancestry.md),
[reference history](../references/reflog.md), and
[comparison](../trees/compare.md). No staging index, workspace files, detached
`HEAD`, or `.git/rebase-merge` / `.git/sequencer` state-file I/O is needed.
The native baseline is the pinned Git oracle.

Tier 1 `merge` exposes two layered execution surfaces:
stateless single-step cherry-pick, revert, and rebase-step primitives
returning structured conflict, tree, and commit results from one step with
zero todo-plan cursor or state-file I/O (so server-side PR rebase and
database-backed state machines compose steps directly), and multi-step
sequencer execution (`rebase`, `cherry-pick`, `revert`, plus the `am`
cursor lifecycle consumed by Tier 3 `porcelain/patchmail`) layered on top,
while `.gitconfig` translation lives in Tier 3 `config/repo` and `.git`
worktree state persistence layers on top in [worktree operations](worktree.md).

## Terminology

**sequence** (term): a Git-profile ordered, inspectable instruction list with
operation kind rebase, cherry-pick, revert or am and resolved options.
Rebase has twelve instructions: pick, reword, edit, squash, fixup,
exec, break, drop, label, reset, merge and update-ref. A cherry-pick or
revert sequence holds ordered applications of its operation's commits.
An am sequence holds ordered mail application steps, which the
applying-patches specification defines.

**REQ-merge-sequence-am-kind** (structural): A sequence of operation kind am MUST
run under this specification's cursor, resume value, stop, continue,
skip, finish and abandon rules with its steps, their application and
commit preparation, hook roles, stop reasons, history messages and
native state defined by the applying-patches specification, having no
todo text form and no instruction other than a mail application step.

> Am is a sequence whose steps come from mail rather than from
> commits; git implements it apart from the sequencer, with its own
> `rebase-apply` state, and the two share stop, continue, skip and
> abort shapes. Making it a fourth kind gives it one lifecycle here and
> leaves what differs, the step and its files, to the specification
> that owns patches.

**sequence resume value** (term): the immutable state returned at a
stop, containing the plan, cursor, completed outcomes, current tip,
pending step and message, labels, replacement map, reference
expectations and collected updates, with generated objects and explicit
source/provider binding requirements. A persisting invocation's object store is
an execution binding, not intrinsic state. The value alone is neither a
persisted recovery record nor a collection root.

**invalid sequence** (term): the error kind whose cause is invalid
instruction syntax or arguments, an inadmissible option combination,
an unavailable required callback, a missing commit under error policy,
an invalid label or label use, a fixup or squash without a preceding
commit, an invalid mainline, duplicate final-reference targets, or an
invalid continuation answer; its data identifies the position, input
and validation reason.

**sequence function failed** (term): the error kind whose cause is an
exec function reporting failure, carrying its position, command data,
output and original failure; a stopped result can carry this failure
without failing the whole sequence invocation.

**empty continuation refused** (term): the error kind whose cause is
continuation of a conflicted or empty stopped application proposing no
new commit and no explicit skip.

**stable patch id** (term): the repository-hash-format digest of a
commit's normalized parent-to-commit difference under the rules below,
independent of file order, author, dates and message, defined only for
commits with at most one visible parent.

## Plans and todo text

**REQ-merge-sequence-programmatic-model** (structural): Git sequence profiles MUST
accept directly constructed instructions or parsed todo input,
retaining command-specific policy without
making that instruction grammar the only programmatic sequence API.

**REQ-merge-sequence-instructions** (structural): A plan MUST represent the twelve
rebase instructions with their complete arguments: commit id and
trailing subject text for pick, reword, edit, squash, fixup and drop
(plus optional caller-supplied replacement message bytes for reword,
squash and fixup); plain, `-C` or `-c` fixup wire message mode; command
bytes for exec; no argument for break; label name for label; label,
admitted external commit or new-root marker for reset; ordered merge
targets with optional `-C` or `-c` original commit, trailing oneline and
optional caller-supplied replacement message bytes; and reference name
for update-ref.

**REQ-merge-sequence-todo-read** (wire): Todo reading MUST accept git's full
commands and `p/r/e/s/f/x/b/d/l/t/m/u` aliases respectively, blank
lines, comment-prefix lines, LF and CRLF lines and final unterminated
lines, resolving commit operands through the supplied revision
expression dependencies rather than treating the subject as an id.

**REQ-merge-sequence-todo-noop** (wire): Todo reading MUST accept native `noop`
as an empty-list sentinel, without adding a thirteenth semantic
instruction; revert-list text uses native `revert <id> <subject>`
as the application spelling for the revert operation kind.

**REQ-merge-sequence-todo-write** (wire): Todo rendering MUST use LF-terminated
commands, one space between command, flags and operands, the supplied
unique object abbreviations or full ids, and the commit's first-line
subject (or preserved trailing text from a parsed todo line), with native
Git's generated default `pick <id> # <subject>` wire form for rebase
and its originally empty commits suffixed by a space and the comment
prefix followed by ` empty`, a blank line after every update-ref line,
and `pick <id> <subject>` or `revert <id> <subject>` without `#` for
cherry-pick or revert todo lists respectively.

**REQ-merge-sequence-todo-comments** (wire): Todo text round-tripping without edits
MUST retain original command spellings, whitespace, comments and line
endings, while canonical todo serialization uses the explicit
full/abbreviated command choice without interactive editor `# Commands:`
help prose.

**REQ-merge-sequence-todo-exec** (behavior): Parsing exec MUST preserve all command
bytes after its separating whitespace without executing them, with
execution later delegated to the supplied function.

**REQ-merge-sequence-plan-inputs** (structural): Planning MUST take branch tip and
name, upstream and onto inputs, graph and object sources, shallow and
promised-history values, reference history and branch inventory when
needed, object-id abbreviation width, root, keep-base, fork-point,
rebase-merges and cousins values, autosquash, reapply, initially-empty,
exec and update-refs options, tree-merge strategy and ordered strategy
options, resolved identities, times and encoding
when a synthetic root is needed, and cancellation.

**REQ-merge-sequence-selection** (behavior): Ordinary planning MUST select
`upstream..branch` with exact exclusion, traversing all parents but
omitting merge commits from the emitted list, in reversed graph
topological order under the walk contract, not first-parent order.

**REQ-merge-sequence-onto** (behavior): Onto MUST select the starting tip for
execution, defaulting to upstream without changing which commits the
upstream exclusion selects.

**REQ-merge-sequence-root** (behavior): Root planning MUST use onto as the left
boundary of `onto...branch`, selecting its branch-only side in the
ordinary planning order and cherry-marking against its onto-only side
under REQ-merge-sequence-upstream, with an explicit onto excluding every commit
reachable from it rather than selecting all branch ancestors.

**REQ-merge-sequence-root-onto** (behavior): Root planning without an explicit onto
MUST build the native unsigned synthetic squash-onto commit through the
commit builder, with no parents, the empty tree, an empty message,
encoding under REQ-merge-commit-encoding and resolved current author and committer
identities and times, returning its bytes and id as the plan's onto
and using its built fields for planning without writing storage.

**REQ-merge-sequence-root-exec** (behavior): Execution of a plan with a synthetic
squash-onto MUST retain that commit and its empty tree as in-memory objects,
persisting them before instructions only in persisting mode, retaining its id as onto for
finish history while treating a current tip equal to it as unborn for
application, so a pick there creates or reuses a parentless root.

> Without an explicit onto, the synthetic commit supplies the planning
> boundary but is not a parent of the replayed root. Current identities,
> times and encoding are resolved inputs when building that boundary.

**REQ-merge-sequence-keep-base** (behavior): Keep-base MUST use the sole merge
base of upstream and branch as onto while retaining upstream for
selection, default reapply to true and fork-point to false, refusing
zero or multiple bases and combinations with explicit onto or root
as invalid sequence.

**REQ-merge-sequence-fork-point** (behavior): Enabled fork-point planning MUST
compute all best bases of the branch against distinct commit tips in
the upstream's retained history, including its oldest old value and
subsequent new values, accept a sole base only if it is one of those
tips, and use it as an additional exclusion, falling back to upstream
when none qualifies.

**REQ-merge-sequence-fork-no-history** (behavior): Fork-point computation with no
retained commit tips MUST use the upstream's current tip as its sole
candidate, rather than treating missing history as a read failure.

**REQ-merge-sequence-fork-default** (behavior): Tier 3 `config/repo`
compatibility planning option translation MUST default fork-point on when
upstream is obtained from tracking rather than explicitly supplied, and off
(the uninitialized boolean default) for explicit upstream, root or keep-base,
subject to the configured `rebase.forkPoint` setting and explicit option.

**REQ-merge-sequence-plan-report** (behavior): Planning MUST return instructions,
resolved boundaries and original reference expectations, omitted
already-upstream and initially-empty ids with reasons, and inherited
shallow and promised-cut reports, plus any synthetic onto's built
objects, without changing storage.

## Patch equivalence

**REQ-merge-sequence-patch-input** (behavior): Patch identity MUST compare a
commit's tree against its sole parent's tree or no tree at a root,
using recursive files-only comparison with rename detection off,
native binary classification and no external diff or text conversion.

**REQ-merge-sequence-patch-normalize** (wire): Each changed file's digest input
MUST follow git's stable internal patch-id bytes: `diff--git`, `a/`
and old path, `b/` and new path with git whitespace removed;
newfilemode, deletedfilemode or oldmode then newmode with six-digit
octal modes where applicable; then `---a/<old>+++b/<new>`, replacing
the absent side by `---/dev/null` or `+++/dev/null`, with whitespace
removed from paths, and the Myers three-context-line difference with
whitespace, hunk headers and missing-newline notices removed, or the
full old and new hexadecimal object ids instead of text headers and
hunks for binary content, using null ids for absent sides; whitespace
here is SP, HT, LF and CR, excluding VT and FF.

**REQ-merge-sequence-patch-sum** (wire): A stable patch id MUST be the sum of each
file's independently hashed digest, starting from zero and adding
digest bytes from offset zero with carry toward increasing offsets,
discarding final carry, using the repository's SHA-1 or SHA-256 hash.

**REQ-merge-sequence-patch-empty** (behavior): Patch identity MUST return the zero
digest for an empty difference and an explicit undefined result for a
merge commit, without confusing either with a failed content read.

**REQ-merge-sequence-upstream** (behavior): Unless reapply is enabled, planning
MUST omit a nonempty selected commit whose stable patch id equals
that of a non-merge commit on the left-only side of
`upstream...branch`, or `onto...branch` for root planning, recording
the matching ids and reason.

**REQ-merge-sequence-reapply** (behavior): Reapply MUST disable only patch-id
omission, retaining ancestry exclusion and execution's empty policy.

**REQ-merge-sequence-patch-failure** (behavior): A required patch-id read or
comparison failure MUST fail planning with its original kind and id,
without treating an unreadable change as unequal or already upstream.

> Stable means file-order independence, not a hash of the resulting
> tree and not whitespace-insensitive merging. Native rebase uses Git's
> internal patch-id computation, which hashes raw paths rather than
> patch-quoted paths, omits extra empty context after a final binary
> record, and uses the repository's hash algorithm (SHA-1 or SHA-256)
> rather than standalone patch-id's text parser.

## Merge plans and transformations

**REQ-merge-sequence-merge-plan** (behavior): Rebase-merges planning MUST
preserve the selected range's merge topology by binding the `onto` boundary
commit (when present) to label `onto`, emitting `label onto`, labeling
second-or-later in-range merge parents and shared in-range ancestor branch
points, emitting each branch chain in topological order after a section
header and `reset` to its boundary parent (or `onto` / `[new root]` under
REQ-merge-sequence-cousins), and emitting `merge -C <id>` instructions for
non-omitted merge commits referencing their ordered targets.

**REQ-merge-sequence-label-generation** (behavior): Generated labels MUST prefer
local branch decorations over sanitized merge subjects, name shared branch
points `branch-point`, sanitize candidate base names to valid single-component
reference labels capped at the configured maximum base label length (defaulting
to `234` bytes to preserve suffix and lockfile headroom) with `rev-<short>`
fallback when sanitization yields empty text and numeric collision suffixes
(`-2`, `-3`, ...), and emit `# Branch <label>` section headers with blank-line
separation.

**REQ-merge-sequence-cousins** (behavior): No-rebase-cousins, the default, MUST
retain external branch points by resetting to their original ids,
whereas rebase-cousins rebases those chains onto onto; root chains use
`[new root]` unless cousins or root-with-onto selects onto.

**REQ-merge-sequence-autosquash** (behavior): Autosquash MUST scan native UTF-8
subjects in list order, strip repeated fixup!, squash! and amend!
prefixes and intervening whitespace to locate the target by first
exact earlier subject, then earlier resolved commit name, then first
earlier subject prefix, moving matched commits after their target's
existing chain in encounter order and leaving unmatched ones as picks.

**REQ-merge-sequence-autosquash-command** (behavior): A matched `fixup!`,
`squash!` or `amend!` commit MUST become respectively fixup, squash
or fixup -C, with an already rearranged fixup/squash list refused as
invalid sequence when autosquash is requested again.

**REQ-merge-sequence-update-plan** (behavior): Update-refs planning MUST insert
an update-ref for each other local branch whose tip is a selected
commit, excluding branches checked out in any worktree, retaining
native decoration order and placement through subsequent autosquash.

**REQ-merge-sequence-exec-plan** (behavior): Requested exec commands MUST be
inserted in supplied order after each pick or merge and its following
fixup/squash chain, after autosquash, before the next non-fixup
instruction, including before an immediately following update-ref.

**REQ-merge-sequence-transform-order** (behavior): Planning MUST perform native
update-ref insertion before autosquash and exec insertion after it,
so reference placeholders move with the instruction list as git's do.

**REQ-merge-sequence-config** (behavior): Core Tier 1 sequence planning,
single-step replay and multi-step execution MUST accept plain-value typed
options (whose uninitialized defaults mean literal off/`false`/`0` without
tri-state option pointers, paired with explicit default option constructors)
without `git config` key names, while Tier 3 `config/repo` compatibility translation
maps `rebase.abbreviateCommands`, `rebase.maxLabelLength`, `rebase.autoSquash`,
`rebase.rebaseMerges`, `rebase.updateRefs`, `rebase.missingCommitsCheck`,
`rebase.rescheduleFailedExec`, `rebase.forkPoint` and `pull.twohead` to
resolved typed options with explicit options taking precedence, using native
defaults and refusing invalid values before execution; `pull.twohead` supplies
its first strategy token (the bytes before the first space, or `ort` when
absent) to the typed strategy field consumed by REQ-merge-sequence-strategy
and REQ-merge-sequence-merge-strategy.

## Validation

**REQ-merge-sequence-validation** (behavior): Before persisting any objects, execution
MUST validate the complete edited plan for unknown commands, malformed
flags, missing operands, invalid names, mainline range where known,
fixup/squash without a preceding commit-producing instruction, and
unavailable required callbacks, reporting invalid sequence with all
detected positions and reasons.

**REQ-merge-sequence-missing-check** (behavior): Edited-plan validation MUST
compare original commit ids with those still represented, including
explicit drop, and implement ignore, warn or error missing-commit
policy, default ignore: warn returns omitted ids as notices and error
refuses the plan as invalid sequence.

**REQ-merge-sequence-label-check** (behavior): Labels MUST satisfy native
one-component reference-name checks under `refs/rewritten/`, with
reset and merge targets either previously defined labels or explicitly
resolved external commit operands, and repeated label definitions
replacing the in-memory label as git's label operation does.

**REQ-merge-sequence-reference-check** (behavior): Final update targets MUST be
resolved and captured with stored-value expectations before executing
instructions, coalescing repeated instructions naming the same
reference with the last executed placeholder winning, and refusing
distinct names resolving to the same destination or colliding with
the primary branch or `ORIG_HEAD` as invalid sequence.

**REQ-merge-sequence-options** (behavior): Option validation MUST reject unknown
enum values, negative mainline numbers, root with fork-point, the
keep-base exclusions above and fast-forward cherry-pick combined with
explicit message replacement, signoff, origin recording or no-commit
semantics.

> No-commit cherry-pick and revert apply to an index and belong to the
> worktree composition. The core equivalent is tree merging without
> commit creation. Strategy selection is an explicit value;
> apply-backend
> command-line options are not rebase plan options.

## Stateless single-step operations and executing applications

**REQ-merge-sequence-single-step** (structural): Tier 1 `merge` MUST expose
stateless single-step cherry-pick, revert and rebase-step operations over
pure object-reader, commit and tree capabilities (plus
commit-graph ancestry when needed) with zero multi-step todo plan, cursor,
staging index, `worktree`, assembled repository handle,
`.git/rebase-merge/` or `.git/sequencer/` state-file I/O.

**REQ-merge-sequence-single-step-result** (behavior): Each stateless
single-step cherry-pick, revert or rebase-step invocation MUST evaluate
fast-forward commit reuse eligibility, initial and resulting empty-tree
policies, three-way tree merging (`REQ-merge-tree-pick-inputs` or
`REQ-merge-tree-revert-inputs`), and in-memory commit preparation
(`REQ-merge-commit-prepare-inputs`), returning a structured result carrying:

- on clean completion, the resulting unpersisted tree, any prepared
  unpersisted or reused commit (with newly built trees, blobs and
  commit bound in memory for caller persistence to an object persister), and
  step disposition (`rewritten`, `reused`, `empty_dropped` or `empty_kept`);
- on unresolved conflict or empty-application stop, the tentative/partial
  tree, index-free structured conflict descriptors
  (`REQ-merge-tree-conflict-descriptors`, without mandatory `<<<<<<<` blob
  markers unless `merge/text` presentation is opted into), settlements,
  notices and assembled commit-message metadata, without mutating references
  or writing state files.

**REQ-merge-sequence-step-layering** (invariant): Multi-step sequencer
execution and worktree sequence state persistence MUST layer directly on top
of the stateless single-step cherry-pick, revert and rebase-step rules
rather than duplicating divergent merge, reuse, authorship, trailer or
empty-commit logic, ensuring server-side PR rebase and database-backed state
machines stepping commits individually observe identical tree, conflict and
commit results.

**REQ-merge-sequence-execution-modes** (structural): Sequence execution MUST offer
computational and explicitly persisting modes, with computational mode using
in-memory objects and no writable object store, and persisting mode persisting those
objects to its supplied object store without changing their identities.

**REQ-merge-sequence-effect-binding** (invariant): A branch or ORIG_HEAD update
MUST be collected only when an explicit final reference binding requests
it, with an update-ref instruction retaining its own explicit target and
expectation and a branchless computation inventing no reference target.

**REQ-merge-sequence-run-inputs** (structural): Execution MUST accept a validated
sequence, current tip or unborn state, optional reference bindings,
object and graph inputs, an explicit execution mode, a writable object store
only for persisting mode, merge values and resolvers,
resolved identity and time providers, commit message and signing
values, hook and exec functions, cancellation and event sink, without
spawning an interactive editor.

**REQ-merge-sequence-strategy** (behavior): Pick-like applications MUST use the
selected REQ-merge-tree-strategies value and ordered
REQ-merge-tree-strategy-options (with explicit default option constructors
selecting `ort` and Tier 3 `config/repo` supplying `pull.twohead` translation
under REQ-merge-sequence-config), with `recursive` naming `ort` and `subtree`
selecting `ort` adjustment, retaining each strategy's admission and
custom-function protocol.

**REQ-merge-sequence-merge-strategy** (behavior): Merge instructions MUST
select `ort` for one other head and `octopus` for several when the explicit
default strategy or `ort`/`recursive` with no strategy options is supplied,
otherwise honoring the explicitly selected strategy and its options for one
head and for several alike, and retain REQ-merge-tree-octopus-conflict's
stopping rule and stated differences, with revert always using `ort` as native
sequencer does even when another strategy was supplied.

**REQ-merge-sequence-strategy-retained** (invariant): A sequence and its resume
value MUST retain resolved strategy and ordered option values across
every stop and continuation, including worktree recording through the
native strategy and strategy-option state fields, without re-reading
changed configuration to decide a pending step.

**REQ-merge-sequence-pick** (behavior): A rewritten pick MUST merge the picked
commit's selected parent tree as base, current tree as ours and picked
tree as theirs through REQ-merge-tree-pick-inputs, then prepare a commit whose
sole parent is the current tip, or no parent when that tip is unborn.

**REQ-merge-sequence-mainline** (behavior): Applying a merge by cherry-pick or
revert MUST require a one-based mainline selecting a present parent,
refusing omission or an out-of-range parent as invalid sequence;
mainline one is accepted for a one-parent commit.

**REQ-merge-sequence-revert** (behavior): Revert MUST use the reverted tree as
base, current tree as ours and selected parent tree as theirs under
REQ-merge-tree-revert-inputs, using an empty theirs tree at a root and a newly
resolved author as well as committer rather than the reverted author.

**REQ-merge-sequence-revert-message** (wire): Default revert messages MUST be
`Revert "S"` followed by two LFs, `This reverts commit H.` and LF,
with full reverted id H; reverting a subject beginning `Revert "`
but not nested `Revert "Revert "` substitutes `Reapply "` for that
prefix, and reverting a merge replaces the period after H with
`, reversing\nchanges made to P.` and LF for full mainline-parent id P.

**REQ-merge-sequence-author** (behavior): Rewritten pick-like commits MUST retain
the original author name, email, date and zone, except squash/fixup
retains the first combined commit's author, while every rewrite obtains
the supplied new committer identity and time.

**REQ-merge-sequence-date-options** (behavior): Date options MUST apply ignore-date
by replacing author time with the supplied current time and apply
committer-date-is-author-date by selecting the resulting author time
as committer time, either option forcing rewriting rather than reuse.

**REQ-merge-sequence-message** (behavior): A normal pick MUST preserve the source
message under native sequencer subject/body extraction and resolved
encoding conversion, apply requested origin and signoff additions,
then use the selected cleanup without silently retaining an old
signature on a rewritten commit.

**REQ-merge-sequence-origin** (wire): Origin recording MUST append
`(cherry picked from commit H)` and LF with the source's full id H,
using REQ-merge-commit-footer-append.

**REQ-merge-sequence-signoff** (wire): Signoff MUST append
the trailer under REQ-merge-commit-signoff for the new committer, without
inferring author approval.

**REQ-merge-sequence-reuse** (behavior): Enabled reuse MUST retain the original
id when the selected parent is the current tip, or both are root and
unborn, and no requested message, identity, date or signature change
requires rewriting; uninitialized options leave reuse disabled, explicit
default option constructors enable reuse for rebase and fast-forward
cherry-pick while leaving ordinary cherry-pick off, and revert never reuses
the reverted commit.

**REQ-merge-sequence-force** (behavior): Force-rebase or no-ff MUST disable reuse
for every application, without changing selected commits or disabling
empty handling.

**REQ-merge-sequence-empty-initial** (behavior): Originally empty commits MUST
be kept by rebase unless keeping initial empty commits is disabled
(`no-keep-empty`, with explicit default rebase options enabling it), and be
refused by ordinary cherry-pick unless allow-empty, keep-redundant-commits or
`empty=keep` permits them, with eligible fast-forward reuse exempt.

**REQ-merge-sequence-empty-result** (behavior): A formerly nonempty application
whose clean result equals the current tree MUST follow drop, keep or
stop: drop records the reason without a commit, keep prepares an empty
commit, and stop returns an empty-application resume value.

**REQ-merge-sequence-empty-defaults** (behavior): Explicit default option
constructors MUST select newly-empty `drop` for an unmodified generated rebase
plan, `stop` when executing a caller-supplied or modified rebase plan, or
`keep` for an unmodified rebase plan with exec steps, and `stop` (the
uninitialized default) for cherry-pick and revert; `keep-redundant-commits` selects
`keep` and permits initially empty picks.

**REQ-merge-sequence-prepare-only** (invariant): Each step MUST persist its new
objects only in explicitly persisting mode after
commit preparation, with computational mode retaining in-memory objects alone
and neither mode invoking creation's reference batch or
post-commit notification before an explicit finalization request.

## Sequence hooks

**REQ-merge-sequence-pre-rebase** (behavior): Rebase execution MUST call the
selected pre-rebase function once at start before persisting any objects,
passing the upstream spelling or literal `--root` as the hook's first
argument, the branch argument only when explicitly supplied, resolved
sequence context and cancellation, unless explicitly skipped, refusing a
failed answer as hook refused.

**REQ-merge-sequence-commit-hooks** (behavior): Each newly created instruction
commit of a rebase, cherry-pick or revert sequence MUST run its
selected prepare-commit-msg function in preparation,
with message bytes and native source and reused-commit arguments under
REQ-merge-commit-message-source, applying its answer before final
cleanup, like-git encoding repair, building and signing; reused commits
run no commit-creation hook, while pre-commit and commit-msg run in
REQ-merge-commit-hook-order for reword, `merge -c` steps and merge steps
supplying replacement messages and are otherwise skipped as in native
sequencer creation with no-verify.

**REQ-merge-sequence-post-hooks** (behavior): At finalization after object persistence
and any bound reference batch,
execution of a rebase, cherry-pick or revert sequence MUST deliver
selected post-commit notifications for created instruction commits in
creation order, then for rebase with rewritten
pairs a post-rewrite notification with action `rebase` and the native
ordered old-to-new rewritten pairs,
including each combined original mapped to its final combined id,
returning hook failures as reports without refusing completed updates.

**REQ-merge-sequence-hook-programs** (behavior): Hook invocation MUST follow
REQ-merge-commit-programs and REQ-merge-commit-own-hooks, with selected post-hook program
permissions checked before explicit staged finalization under
REQ-merge-commit-post-permission rather than required for computation alone,
reporting explicit skips rather than treating denied permission as one.

> Native post-commit runs after each commit's reference update;
> Worktree-less execution uses the shared finalization boundary,
> including publication-only finalization with an empty reference-change
> record. Prepare-commit-msg runs while each commit is built because
> its replacement bytes affect the commit id. Post-rewrite's native
> program receives `rebase` as an argument and LF-terminated
> `<old-id> <new-id>` pairs on stdin; post-commit takes no arguments.

## Worktree recorder slots

These slots belong to the [worktree form](worktree.md); the core
sequence neither fabricates files nor records rerere state.

**REQ-merge-sequence-rerere-input** (structural): Worktree sequence execution MUST
accept an explicit optional rerere recorder with its resolved inputs
for conflicted pick, revert and rebase steps, with am using its mail
application slot instead of a second invocation here.

**REQ-merge-sequence-rerere** (behavior): Each conflicted worktree step MUST run
the selected recorder after conflict installation and at continuation
with the resolved files, capturing its index, file and rerere-tracking
(`MERGE_RR` in directory storage) effects in that step's transition
before publishing them and recording that it ran so recovery replays
saved effects without invoking it again, under REQ-rerere-worktree-guarantee.

**REQ-merge-sequence-rerere-clear** (behavior): Worktree rebase skip and abandonment
MUST call the selected recorder's clear for that operation's tracked
paths after control checks pass, capturing tracking withdrawal in the
control transition before publication and before consuming the step or
withdrawing its state, under REQ-rerere-worktree-guarantee and
REQ-rerere-clear-recovery; rebase quit and cherry-pick or revert abort,
skip and quit invoke no rerere clear.

## Editing and combining commits

**REQ-merge-sequence-reword** (behavior): Reword MUST prepare a rewritten commit
using the caller-supplied replacement message bytes on the instruction
(failing as invalid sequence when no replacement message is supplied),
even when ordinary pick would reuse the original id, without spawning an
interactive editor.

**REQ-merge-sequence-combine** (behavior): Squash and fixup MUST apply the next
commit's change to the current tree and amend the preceding combined
commit using that commit's parents, preserving the first author and
mapping all combined original ids to the final combined id.

**REQ-merge-sequence-squash-template** (wire): Persisted squash message state
(`message-squash`) MUST use native C-locale text with the configured
comment prefix and exact blank-line placement:
`# This is a combination of N commits.`,
`# This is the 1st commit message:`, then successive
`# This is the commit message #n:` sections separated from bodies
by an empty line, replacing `#` with the supplied comment prefix.

**REQ-merge-sequence-fixup-message** (behavior): Plain fixup MUST retain the
previous message, while `-C` and `-c` take the fixup commit's message
(unless overridden by caller-supplied replacement message bytes),
removing an `amend! ` subject prefix from the replacement; after a
squash in the same chain, a flagged fixup contributes its message as
squash does rather than discarding preceding squash text.

**REQ-merge-sequence-skipped-message** (wire): Discarded message sections in
`message-squash` MUST use `The 1st commit message will be skipped:` or
`The commit message #n will be skipped:` under the comment prefix,
commenting their body lines as native composition does, and comment
`fixup!`, `squash!` and `amend!` subjects where native squash
composition does before strip cleanup.

**REQ-merge-sequence-combine-editor** (behavior): A combined chain MUST use
caller-supplied combined message bytes when provided on the step, and
otherwise apply strip cleanup to the composed `message-squash` buffer for
chains containing squash or use the retained/replacement fixup message
directly, without spawning an interactive editor.

## Control instructions and stopping

**REQ-merge-sequence-edit** (behavior): Edit MUST complete its application before
returning an edit stop with the new current tip, accepting a caller's
replacement commit on continuation and recording that replacement.

**REQ-merge-sequence-break** (behavior): Break MUST return a stop before executing
the following instruction, leaving the current tip unchanged.

**REQ-merge-sequence-exec** (behavior): Exec MUST call the supplied function with
command bytes, current tip, read access through the artifact/source view and
cancellation, accepting an existing commit id or a returned commit artifact
and its dependency artifacts, and continue only after checking the commit
through the resulting read-only artifact/source view.

**REQ-merge-sequence-exec-failure** (behavior): A failed exec MUST return a
stopped result carrying sequence function failed, preserving the
pre-exec tip, with the failed instruction pending on continuation
only when reschedule-failed-exec is true, otherwise consumed.

**REQ-merge-sequence-functions** (behavior): Caller exec functions MUST run without
program permission, while like-git exec adapters obtain program
permission before running the configured shell command and fail with
program refused if denied rather than silently skipping it.

**REQ-merge-sequence-label** (behavior): Label MUST bind its name to the current
tip in sequence memory, with no `refs/rewritten/` reference written.

**REQ-merge-sequence-tip-required** (behavior): Label, update-ref, squash or fixup
with an unborn current tip MUST fail as invalid sequence at that
instruction, retaining all previously completed step outcomes.

**REQ-merge-sequence-reset** (behavior): Reset MUST set the in-memory tip to its
resolved label or external commit, or to unborn for `[new root]`,
without changing references or deleting persisted objects.

**REQ-merge-sequence-merge** (behavior): Merge MUST merge the current tip with
its ordered resolved targets using the tree-merge strategy and bases,
then prepare a commit with the native reduced ordered parents and
caller-supplied replacement message bytes, original `-C`/`-c` commit
message, or git's default merge message generated from labels or
supplied oneline when no original commit or replacement message is given.

**REQ-merge-sequence-merge-reuse** (behavior): Merge reuse MUST retain an original
merge only when native fast-forward conditions hold for its current
first parent and ordered other parents and no rewrite option, `-c` wire
flag or explicit message replacement requires a new commit, retaining
original conflict resolutions only in that unchanged-id case.

**REQ-merge-sequence-merge-unborn** (behavior): Merge with an unborn current tip
MUST adopt its first resolved target as current tip before combining
any remaining targets, matching native new-root merge handling.

**REQ-merge-sequence-merge-author** (behavior): A rewritten merge with an original
commit operand MUST retain that commit's author under the date-option
rules, while a merge without one resolves a new author and author time.

**REQ-merge-sequence-update-ref** (behavior): Update-ref MUST record the current
tip as that reference's final value while preserving its originally
captured expectation, without writing it at that instruction.

**REQ-merge-sequence-drop** (behavior): Drop MUST consume its instruction without
a tree merge or commit, reporting an explicit-drop outcome.

**REQ-merge-sequence-conflict** (behavior): An unresolved tree-merge conflict MUST
return a stopped successful result carrying the tentative/partial tree,
index-free structured conflict descriptors (`REQ-merge-tree-conflict-descriptors`,
without mandatory `<<<<<<<` blob markers unless `merge/text` presentation is
opted into), settlements, notices, position and resume value, without
consuming the pending application.

**REQ-merge-sequence-continue** (behavior): Continuing a conflict stop MUST
accept an explicit settled tree or replacement commit, validate it
through the required tree, builder and source contracts, and finish
the pending application before advancing its cursor.

**REQ-merge-sequence-no-silent-loss** (behavior): Continuing a stopped application
with no replacement commit and a tree equal to its pre-step tree MUST
fail as empty continuation refused while preserving the resume value,
regardless of the original drop policy, unless an empty commit is
explicitly requested or the caller explicitly skips the step.

**REQ-merge-sequence-skip** (behavior): Explicit skip MUST restore the pre-step
in-memory tip for a pending application, record its skipped outcome
and advance exactly that instruction, without deleting persisted objects.

**REQ-merge-sequence-resume-use** (behavior): Continuation MUST leave its input
resume value immutable and return a new result or resume value, with
resource bindings supplied for that invocation and original reference
expectations unchanged, retaining generated in-memory objects independently of
any writable object store used by an earlier invocation.

**REQ-merge-sequence-resume-dependencies** (invariant): A resume value MUST retain
generated objects for its declared lifetime and identify borrowed input
dependencies separately, allowing a different writable object store or
computational-only continuation when those dependencies are available
without pretending caller-owned input bytes survive an expired owner.

## Finishing and abandoning

**REQ-merge-sequence-finish** (behavior): Explicit persisting finalization MUST ensure
the generated objects have been persisted in its supplied object store,
then ask one repository batch for any explicitly bound branch
and collected update-ref intents with their original expectations, with no
batch when that set is empty and rebase's ORIG_HEAD intent included only
under its explicit reference binding.

**REQ-merge-sequence-compute-finish** (behavior): Computational completion MUST
return objects and intents without invoking object persistence,
reference batches or post-publication hooks, even when the caller has
previously persisted a prefix through another explicit operation.

**REQ-merge-sequence-finish-check** (behavior): A final expectation failure MUST
retain its batch error and leave every reference unchanged when the
batch's whole check refuses, with no automatic retry against new tips.

**REQ-merge-sequence-final-history** (wire): The final branch update MUST carry
the branch and separate HEAD finish messages of REQ-merge-commit-history-rebase
for rebase, or the last effective cherry-pick/revert action's history
message for those operations, or the applying-patches specification's
am message for am, with each update-ref target carrying
REQ-merge-commit-history-rebase's update-ref message, subject to repository
history policy and no-entry behavior for unchanged updates.

**REQ-merge-sequence-head-history** (behavior, refines REQ-reference-batch-history):
Final publication MUST retain the reference store's automatic HEAD
history rule when its view's HEAD names the updated branch, using the
separate HEAD finish message carried by a rebase branch update under
REQ-merge-commit-history-rebase, without a second conflicting HEAD update.

**REQ-merge-sequence-result** (behavior): Completion MUST return the new tip,
original-to-replacement map, ordered per-instruction outcomes,
automatic settlements, omitted and dropped commits with distinct
reasons, artifacts and collected intents, with publication, final batch
and post-hook records only for effects actually requested and performed.

**REQ-merge-sequence-map** (behavior): Replacement data MUST distinguish rewritten,
reused and combined commits from explicit drops, initially empty,
newly empty, skipped and already-upstream omissions, carrying the
surviving tip or matching upstream ids as provenance without claiming
that an omitted commit was newly created.

**REQ-merge-sequence-abandon** (behavior): Abandoning an unfinished sequence MUST
release its operation-owned resources and change no reference, leaving
the caller's object store and any persisted unreachable objects
under their own lifecycle and collection contracts.

> There is no native worktree-less rebase. Both native finish messages
> are reproduced, but no rebase start, per-step or reset entries are
> written: they record detached-HEAD moves that never happen here and are
> not selected effects of this composition. Explicit history append remains
> a separate reference operation.
> HEAD's finish entry records original tip to final tip, where native
> reattachment records final tip to itself. Worktree-less cherry-pick
> and revert also write one final branch entry, whereas native execution
> writes one per effective commit. Intermediate step reports retain
> the native messages as data. The
> [worktree operations](worktree.md) form writes git's per-step entries
> for all three operations.

## Endings and guarantees

**REQ-merge-sequence-guarantee** (invariant, refines REQ-operations-guarantee-named):
Persisting execution MUST leave reference state unchanged on refusal until
its final batch, then provide that batch's atomic or multi-step guarantee,
with object persistence separately governed by its
own contract and reported as effects beside the reference subject.

**REQ-merge-sequence-no-early-visibility** (invariant): Before finishing, execution
MUST publish no references, write no index, worktree or
operation-state files, and perform no implicit cache or maintenance
write, with explicit callback side effects outside this guarantee.

**REQ-merge-sequence-stop-result** (behavior): A stopped result MUST identify
conflict, edit, break, empty application or failed exec, or for am a
reason the applying-patches specification defines, as its reason
and carry all completed outcomes and the state needed to continue,
skip where applicable or abandon, rather than report sequence stopped
as an error kind.

**REQ-merge-sequence-outcomes** (behavior): Planning, parsing, validation,
execution, continuation or abandonment MUST end in its specified
complete or stopped result, invalid sequence, empty continuation
refused, hook refused, program refused, cancelled, or an error permitted
by a required revision, ancestry, walk, comparison, object read, tree
merge,
commit preparation, object persistence or repository batch, each only with
its defined cause.

**REQ-merge-sequence-error-data** (behavior): Failure MUST retain its position,
phase, cause and completed step results, retained objects, persistence
state when bound and explicit absence otherwise, and any
persisted objects or applied, unapplied and unknown final updates,
without claiming rollback of a multi-step or outcome-unknown batch.

**REQ-merge-sequence-precedence** (behavior): An execution or continuation MUST
reject initially detectable
invalid sequence and id-format errors first, then already-raised
cancellation before reads or callbacks, retaining required
dependencies' own precedence when invoked.

**REQ-merge-sequence-plan-precedence** (behavior): Parsing and planning MUST
reject initially detectable syntax and option errors before
cancellation or dependency reads, with cancellation preceding any
remaining work once those checks pass.

**REQ-merge-sequence-live** (behavior): Each operation MUST return its specified
complete or stopped result when inputs are valid, needed objects and
identities are available, all required dependency operations succeed,
callbacks give admissible answers or an admitted exec stop, and
cancellation remains unraised.

**REQ-merge-sequence-finite** (behavior): Each invocation MUST finish for a finite
plan and finite required history once dependencies and callbacks
answer or fail or cancellation stops them, without interpreting a
stop as an internal wait for user input.

**REQ-merge-sequence-cancel** (behavior): Observed cancellation MUST stop before
the next non-cleanup request and report completed object persistence, following
object-persistence and final-batch point-of-no-return rules when
those phases have begun.

**REQ-merge-sequence-release** (behavior): Every ending MUST release owned
per-call streams and locks and stop and join owned programs, leaving a
caller-owned store under its own lifecycle and resources transferred
to returned objects or continuations under their declared lifetimes.

## Interoperation

**REQ-merge-sequence-native-plan** (behavior): Generated todo text MUST match
native Git's rebase todo grammar, commit selection, instruction ordering,
update-refs, autosquash and exec placement for matching history, typed
options, branch inventory and object-id abbreviations (without interactive
editor `# Commands:` help prose) where the walk's exact-exclusion and
promised-history qualifications agree with git, while sanitized label names
follow REQ-merge-sequence-label-generation.

**REQ-merge-sequence-native-commits** (behavior): Completed sequences MUST produce
native Git's commit ids for matching admitted inputs, fixed identities
and times, merge options, reuse policy, caller-supplied message
replacements and signer results, successful prepare-commit-msg answers
and like-git message encoding repair, except explicit
empty-continuation refusal and inherited builder, merge, translation and
exact-history differences.

> Native conformance compares generated `.git/rebase-merge/git-rebase-todo`
> instruction lines (excluding `# Commands:` help comments) across
> autosquash, rebase-merges, update-refs and exec combinations, and
> compares rebase, cherry-pick and revert commit bytes and ids
> independently of worktree state, probing originally empty and newly
> empty commits separately.
> Continuation divergence: if a rebase conflict is resolved, staged and
> then stashed before continuing, native Git succeeds and drops the
> picked commit; continuation here refuses unless explicitly skipped.
> Required patch-id reads fail; git's comparator has an unequal-on-error
> fallback for recoverable failures, although missing blobs can be fatal
> there too. No early publication, callback control and checked-out
> branch protection are deliberate differences from native execution.
