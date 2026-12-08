# Explicit maintenance

Maintenance is a
[porcelain composition](compositions.md) governed by
[operations](../contracts/operations.md). Its repository parts come
from [assembly](../repository/assembly.md) and the
[directory layout](../repository/directory.md), with geometric-repack and
auto-GC threshold planners exposed as pure functions alongside stateful task
runners. The pinned Git oracle is the
native baseline. A plan answers a question; running it is another call.

## Values and boundaries

**maintenance task** (term): an explicit request for the gc composition,
collection,
repacking with a scheme, packing references, compacting reftables,
writing a commit-graph, writing bitmaps, writing, expiring or verifying a MIDX,
prefetching remote objects, expiring reference history,
pruning worktrees,
refreshing index fingerprints, expiring rerere recordings, or writing
static-serving files, together with that operation's inputs.

**maintenance plan** (term): immutable data listing the considered
tasks, each task's due or not-due decision, its measured reason and
resolved inputs at inquiry time; a due decision is neither a lock nor
authority to delete and does not reserve the later execution decision.

**thresholds** (term): explicit count limits, cutoffs and
grace periods used to decide which tasks are due; Git's defaults are
ready-made values rather than ambient state read by core operations.

**repack scheme** (term): a rewrite selection under removal, with
explicit cruft, filtering, size, batching and retention choices
subordinate to that contract; it selects stored forms to rewrite,
not permission to remove additional objects except when explicit
promisor eviction is selected under the removal contract.

**task record** (term): a maintenance task's result naming the objects,
packs, references, histories, indexes, registrations and files it
created, rewrote, retired or removed, its unchanged and retained items,
and the update summaries and per-item results of its constituent steps.

**REQ-maintenance-inputs** (structural): Maintenance operations MUST take the
repository, selected tasks, thresholds, evaluation time, relevant
worktrees, dependency options, finite wait bounds, cancellation and
optional event sink as explicit inputs under REQ-porcelain-inputs.

**REQ-maintenance-compose** (invariant, refines REQ-porcelain-composition): Maintenance
MUST use the operations of its dependencies without adding an
independent storage format, publication mechanism or exclusion rule.

**REQ-maintenance-no-implicit** (invariant, refines REQ-operations-no-implicit): A task
MUST run only by an explicit maintenance request or an explicitly
selected post-operation maintenance composition.

**REQ-maintenance-no-detach** (invariant, refines REQ-operations-nothing-outlives): A
maintenance call MUST leave no owned task, process or timer running
after returning.

**REQ-maintenance-events** (behavior): A task MUST forward progress and messages
as events with task and phase data, retaining actionable outcomes in
its result or error independently of whether a sink was supplied.

## Asking what is due

**REQ-maintenance-storage-capabilities** (behavior): A selected task or inquiry
requiring physical pack inventory, sidecars or directory
measurements MUST check that capability explicitly and report capability
unavailable when absent, without making semantic collection, history
expiry or other independent tasks require pack-backed storage.

**REQ-maintenance-plan-readonly** (invariant): Plan inquiry MUST change no
repository state, including locks, file times, object ages, histories,
indexes, accelerators, configuration and previous-maintenance logs.

**REQ-maintenance-plan-success** (behavior): A successful inquiry MUST return
one decision for every considered task, identifying the measured
quantity, its source, the threshold and comparison, the result, and
whether a count is exact or a lower bound obtained
by stopping once the comparison was decided.

**REQ-maintenance-plan-observation** (behavior): Inquiry MUST retain each part's
read-consistency contract, describing observations made during the
call rather than promising a repository-wide snapshot or reservation.

**REQ-maintenance-plan-failure** (behavior): An inquiry unable to obtain a
required measurement MUST propagate the responsible read error with
the incomplete plan, rather than report that task as not due.

**REQ-maintenance-gc-threshold** (behavior): Collection inquiry MUST report due
exactly when G is positive and either the local loose-object count exceeds G or
P is positive and the count of local packs without a keep mark exceeds P, with
defaults G=6700 for `gc.auto` and P=50 for `gc.autoPackLimit`.

**REQ-maintenance-loose-sample** (behavior): Collection inquiry MUST count
local loose objects via directory listing up to G + 1 without reading object
payloads and compose REQ-object-directory-measure-packs for its local non-keep
pack count, retaining REQ-object-directory-measure-readonly and
REQ-object-directory-measure-endings.

> A nonpositive `gc.auto` disables both collection heuristics. Stopping
> once the count reaches G + 1 yields a lower bound when more loose
> objects remain. The pack count includes cruft packs and excludes
> keep-marked packs, not merely large packs.

**REQ-maintenance-task-thresholds** (behavior): The native per-task auto limits
MUST mean never due at zero, always due below zero, and due when the
measured count is at least the limit above zero, using the following
default limits and quantities, subject to each task's feature gate
and the geometric row's split-or-count comparison.

| Native task | Default | Count |
|---|---:|---|
| loose-objects | 100 | Local loose objects, including packed copies |
| incremental-repack | 10 | Packs not covered by the loaded MIDX |
| geometric-repack | 6700 | Ordinary split or local loose-object count below |
| commit-graph | 100 | Reachable commits outside the loaded graph |
| reflog-expire | 100 | Expiry candidates in the selected HEAD log |
| worktree-prune | 1 | Registrations eligible for pruning |
| rerere-gc | 512 | Store inquiry's stale-variant count |

**REQ-maintenance-geometric-measure** (behavior): Positive-limit geometric
inquiry MUST report due when the ordinary group has a nonempty split
under REQ-object-removal-rewrite-geometric and REQ-object-removal-rewrite-extend, using
pack-index entry counts and REQ-object-directory-round-selection, or the local
loose-object count via directory listing exceeds `limit`, with default
split factor 2 and no promisor-only split triggering the condition.

**REQ-maintenance-loose-measure** (behavior): Loose-objects inquiry MUST count
local loose objects through directory listing, including loose objects whose
ids also have packed copies, without reading object payloads.

**REQ-maintenance-incremental-measure** (behavior): Incremental-repack inquiry
MUST compose REQ-object-directory-measure-uncovered across the supplied object
sources, retaining separately identified source measurements, with
`core.multiPackIndex=false` making the native task not due.

**REQ-maintenance-graph-measure** (behavior): Commit-graph inquiry MUST count
distinct parseable commits reached from peeled reference tips by
walking parents outside the loaded graph, stopping descent at graph
coverage and reporting the `core.commitGraph` setting separately from
the count condition.

**REQ-maintenance-graph-enable** (behavior): Execution of the native
commit-graph task with `core.commitGraph=false` MUST return an
unchanged task record, even if its count condition was due.

**REQ-maintenance-fetch-graph** (behavior): Translation of
`fetch.writeCommitGraph` MUST select a separate explicit post-fetch
graph-writing step, not change the maintenance commit-count threshold
or authorize graph writing in core fetch.

**REQ-maintenance-history-measure** (behavior): History-expiry inquiry MUST
report its HEAD-only native estimate separately from the all-selected-histories
execution scope, counting an original entry if older than
the total cutoff, or older than the unreachable cutoff with either
nonzero id peeling to a commit, without preparing reachability marks.

**REQ-maintenance-worktree-measure** (behavior): Worktree-prune inquiry MUST
compose REQ-repository-directory-prune-inquiry and REQ-repository-directory-prune-native-count, retaining
REQ-repository-directory-prune-inquiry-readonly and REQ-repository-directory-prune-inquiry-endings and
reporting native candidates separately from REQ-worktree-directory-prune-select's
executable subset, without granting permission to remove roots.

**REQ-maintenance-files-refs-measure** (behavior): Files-reference auto inquiry
MUST compose REQ-reference-files-pack-measure, REQ-reference-files-pack-auto and
REQ-reference-files-pack-measure-ending with all-reference selection for the
maintenance task, retaining counts, packed size and threshold as data.

**REQ-maintenance-reftable-measure** (behavior): Reftable pack-refs inquiry
MUST compose REQ-reftable-auto-select and REQ-reftable-auto-ending, reporting due
exactly when a contiguous compaction range is selected.

**REQ-maintenance-rerere-measure** (behavior): Rerere-gc inquiry MUST use the
store inquiry in [porcelain/rerere.md](rerere.md) and report due at its count
>= limit, with zero disabled, negative forced and default limit 512.

> Inherited divergence: native worktree inquiry can count unreadable
> registrations that library pruning retains to preserve roots; its
> native count is an estimate of work, not execution authority.

**REQ-maintenance-extra-due** (behavior): Tasks without a native automatic
condition, including fingerprint refresh, bitmap writing and static
file writing, MUST be due only by explicit selection or a supplied
condition, with that selection or condition named as the reason.

> Native prefetch has no automatic due condition and is omitted by
> auto-filtered runs. History inquiry is an estimate, not the set
> prepared expiry removes.

## Selection and order

**REQ-maintenance-explicit-order** (behavior): An explicitly ordered task list
MUST run all foreground parts first, preserving requested order
within each phase, then all remaining parts in requested order,
independently of `maintenance.<task>.enabled`, subject to the selected
auto filter and ending rules, with foreground parts being gc's
reference packing and history expiry under REQ-maintenance-gc, `pack-refs` and
`reflog-expire`.

> This deliberately departs from an unqualified "run in the order
> given": a mixed list runs foreground tasks first, matching native Git's
> phased ordering when `commit-graph` and `pack-refs` are both requested.

**REQ-maintenance-auto-evaluation** (behavior): An auto run MUST evaluate each
selected task's condition when its part starts against then-current
state after earlier parts, including reevaluation for gc's second
phase, rather than reuse inquiry decisions as execution decisions.

**REQ-maintenance-auto-hook** (behavior): An auto run MUST invoke a supplied
pre-auto-gc function once for its run-wide decision, after the first
due condition and before any task work, with cancellation and
immutable repository, task and condition data, ending as a
hook-refused run result with the hook's data and every selected task
skipped on refusal, without invoking that function for inquiry or a
non-auto run.

**REQ-maintenance-gc-auto-hook** (behavior): A maintenance auto run reaching
gc's remaining phase with its condition still due MUST invoke the
supplied pre-auto-gc function again before that phase's first step,
using REQ-maintenance-auto-hook's callback inputs, with refusal skipping only
gc's remaining steps, retaining its completed foreground records and
the hook's refusal data while other selected tasks continue; a
standalone auto gc run uses only the initial run-wide call.

**REQ-maintenance-hook-programs** (behavior): A pre-auto-gc adapter MUST follow
REQ-merge-commit-programs and REQ-merge-commit-own-hooks in [hooks](../merge/commit.md),
requiring program permission for a native script and none for a caller
function, retaining program refusal or execution failure and supplied
output destinations without rolling back arbitrary callback effects.

**REQ-maintenance-native-order** (behavior): A native auto selection without
explicit task order MUST retain the foreground/background phase order
of native Git as data, executing both phases synchronously: gc's
foreground steps, `pack-refs` and `reflog-expire` first, then
`loose-objects`, `incremental-repack`, `geometric-repack`, gc's remaining
steps, `prefetch`, `commit-graph`, `worktree-prune` and `rerere-gc`, omitting
tasks not selected or not due.

**REQ-maintenance-strategy** (behavior): Unscheduled compatibility selection MUST
use case-insensitive strategy names, `geometric` by default and `gc` for
either `gc` or `incremental`, applying `maintenance.<task>.enabled`
overrides when there is no explicit task list.

> The `geometric` strategy selects `geometric-repack`, `commit-graph`,
> `pack-refs`, `reflog-expire`, `worktree-prune` and `rerere-gc`. The internal
> scheduled default is empty, but configured `none` is not a strategy.

**REQ-maintenance-strategy-invalid** (behavior): Translation of an unknown
strategy, including configured `none`, MUST fail as invalid
configuration with its origin rather than silently select no tasks.

**REQ-maintenance-post-command** (behavior): Explicit post-operation
maintenance MUST ask for a plan and either return that point-in-time
plan to the caller or synchronously run the selected tasks with
start-time auto evaluation before returning, preserving the preceding
operation's result if maintenance fails.

**REQ-maintenance-schedule-select** (behavior): Scheduled frequency selection
(`hourly`, `daily` or `weekly`) MUST select enabled tasks whose configured
frequency is at least as frequent as the request, ordering `hourly` above
`daily` above `weekly` above `none`, treating frequency names
case-insensitively and unknown configured frequencies as `none`, and
refusing an unknown requested frequency or combination with auto-threshold
filtering or an explicit task list as invalid porcelain options before work.

**REQ-maintenance-schedule-defaults** (behavior): Scheduled selection MUST
default to no tasks without a selected `maintenance.strategy`, otherwise
use the following frequencies, apply `maintenance.<task>.enabled`
overrides to eligibility and `maintenance.<task>.schedule` overrides to
frequency independently, and run the selected tasks in the ordinary
native phase order below without auto-threshold filtering.

| Strategy | Hourly | Daily | Weekly |
|---|---|---|---|
| gc | none | gc | none |
| incremental | commit-graph, prefetch | loose-objects | pack-refs |
| geometric | commit-graph | geometric-repack, pack-refs | rerere-gc |

**REQ-maintenance-schedule-additional** (behavior): Incremental strategy MUST
also schedule `incremental-repack` daily, and geometric strategy also
schedule `reflog-expire` and `worktree-prune` weekly, with weekly runs
including daily and hourly tasks and daily runs including hourly tasks.

**REQ-maintenance-schedule-order** (behavior): Scheduled execution MUST run
gc's foreground steps, `pack-refs` and `reflog-expire` first, then `prefetch`,
`loose-objects`, `incremental-repack`, `geometric-repack`, gc's remaining
steps, `commit-graph`, `worktree-prune` and `rerere-gc`, omitting unselected
tasks while retaining each task's feature gates.

**REQ-maintenance-register** (behavior): Repository registration MUST compose
atomic configuration editing to set repository-local `maintenance.auto=false`
and set `maintenance.strategy=incremental` only when no strategy is configured,
then add the canonical worktree path, or git directory for a bare
repository, to `maintenance.repo` in the supplied global or explicit target
configuration file without duplicating an existing value. The already-present
check reads `maintenance.repo` values across all supplied configuration
scopes, not only the destination file.

**REQ-maintenance-unregister** (behavior): Repository unregistration MUST remove
all exact `maintenance.repo` values matching that canonical path from the
supplied global or explicit target configuration file, leave local maintenance
settings unchanged, and refuse absent registration as porcelain precondition
failed unless force mode selects unchanged success.

## Task compositions

**REQ-maintenance-gc** (behavior): The `gc` task MUST compose, in order,
reference packing under REQ-maintenance-pack-refs when `gc.packRefs` selects it,
history expiry under REQ-maintenance-history, worktree pruning under
REQ-maintenance-prune-worktrees, rerere expiry under REQ-maintenance-rerere, pack rewriting
and unreachable-object collection under REQ-maintenance-gc-repack and
REQ-maintenance-collection over the object store
(when the object store exposes physical pack capabilities under
REQ-maintenance-storage-capabilities), pack-garbage cleanup under REQ-maintenance-pack-garbage,
and reachable commit-graph writing under REQ-maintenance-graph when
`gc.writeCommitGraph` and `core.commitGraph` enable it, with only reference
packing and history expiry forming its foreground part.

**REQ-maintenance-gc-repack** (behavior): A non-auto `gc`, or an auto `gc` whose
local non-keep pack count exceeds its positive `gc.autoPackLimit`,
MUST invoke a pack rewrite and removal round over the object store
with all-into-one repacking under REQ-maintenance-repack-selection,
separate cruft pack generation (`.mtimes`) by default under
REQ-object-directory-round-cruft, resolved pack exclusions under REQ-maintenance-keep-choice and
`gc.bigPackThreshold`, and loosen-unreachable with the resolved prune cutoff
when `gc.cruftPacks` is false.

**REQ-maintenance-gc-loose-only** (behavior): A `gc` auto phase due solely to its
loose-object count MUST invoke a pack rewrite round over the object store with the loose-into-one
rewrite selection (REQ-object-removal-rewrite-loose) and no bitmap writing, packing loose
objects into a new pack while leaving existing packs untouched.

**REQ-maintenance-pack-garbage** (behavior): Pack-garbage cleanup over
the object store MUST remove unreferenced temporary and
staged pack artifacts (`tmp_pack_*`, `tmp_idx_*`) under REQ-object-directory-round-orphans
without discarding an authoritative `.idx` whose `.pack` is missing.

**REQ-maintenance-collection** (behavior): Unreachable-object collection
(standalone prune and `gc` pruning) MUST invoke an unreachable-object removal round
over the object store with the repository's reachability
root set from REQ-repository-roots (references, reflogs, and attached worktrees'
`HEAD`, `index`, and operation state) and the resolved grace cutoff (`mtimes`),
without requiring a cross-store barrier call on the reference store or worktrees.

**REQ-maintenance-repack-safety** (invariant): Pack rewriting over
the object store MUST write and durably index replacement
packs before retiring superseded packs or
loose objects (REQ-object-removal-only-rounds, REQ-object-removal-retire-order, and REQ-object-directory-round-kept).

**REQ-maintenance-repack-options** (behavior): Pack-writing options MUST pass
typed reuse permissions, delta depth, sliding-window size, search-size and
window-memory bounds, thread count, maximum pack size, name-hash version,
path-walk, delta-island, and OFS-delta options through the repack
rewrite options to the pack writer and delta search engine, keeping
`objects/info/alternates` read-only (REQ-object-directory-alternates-readonly).

**REQ-maintenance-repack-selection** (behavior): Repacking (REQ-maintenance-repack-task) MUST
invoke the object store's pack-rewrite capability with the
selected rewrite policy (all-into-one, geometric, loose-into-one, or MIDX
batch) under REQ-object-removal-rewrite-inputs through REQ-object-removal-rewrite-output and
REQ-object-removal-retain-all, using REQ-object-directory-round-selection and REQ-object-directory-round-cruft for
directory pack grouping, with unreachable-object deletion occurring only when
explicitly requested by `gc`, standalone prune, geometric all-into-one fallback,
or promisor-eviction repacking.

**REQ-maintenance-repack-task** (behavior): Explicit repack task execution MUST run
the pack rewrite round with the resolved rewrite policy over
the object store, installing replacement `.pack`, `.idx`,
`.rev` and `.mtimes` files before retiring redundant packs and loose objects.

**REQ-maintenance-geometric-task** (behavior): The `geometric-repack` task MUST
compute the ordinary pack group's geometric split under
REQ-object-removal-rewrite-geometric, REQ-object-removal-rewrite-extend and REQ-object-directory-round-selection
with its resolved split factor, running a geometric repack over the object store when the
split selects a subset of eligible ordinary packs, or an all-into-one
repack with cruft pack separation and `gc.pruneExpire` cutoff when
all packs merge, followed in either case by multi-pack-index writing
when `core.multiPackIndex` is true.

**REQ-maintenance-midx** (behavior): Explicit MIDX tasks MUST compose multi-pack-index writing,
covered-pack expiry, and verification over the object store's multi-pack-index capability under
REQ-object-directory-midx-inputs through REQ-object-directory-midx-precedence, REQ-object-directory-midx-expire
through REQ-object-directory-midx-expire-endings, and REQ-object-directory-midx-verify.

**REQ-maintenance-loose-task** (behavior): The `loose-objects` task MUST run over
the object store by first retiring
loose objects already covered by local packs (`prune-packed`), then packing a
batch of remaining loose objects (up to the resolved batch size, default
50000, zero unlimited) into a new pack, leaving newly
packed loose copies until a subsequent retirement pass as native Git does.

> Native prune-packed also counts packs in alternates as coverage.
> Retain-all retirement here requires a durable local replacement,
> because borrowed availability does not constitute local holding.

**REQ-maintenance-incremental-task** (behavior): `incremental-repack` MUST
return unchanged with a notice when `core.multiPackIndex` is false,
otherwise compose nonincremental multi-pack-index writing, covered-pack expiry,
then multi-pack-index batch repacking (REQ-object-directory-midx-repack) over the object store with byte
budget equal to the second largest observed pack size plus one (saturating
without overflow, and capped by any caller-supplied positive maximum byte
budget), observing every pack including alternate, keep-marked, promisor
and cruft packs, treating a missing second pack as size zero, and leaving
final covered-pack expiry to an explicit later task.

**REQ-maintenance-filter-task** (behavior): Filtered repacking MUST pass the
parsed object filter and the selected underlying repack scheme to
REQ-object-removal-rewrite-filter, with an optional external pack-prefix destination
and an omitted destination selecting a separate local pack, retaining local
protected copies and reporting them explicitly rather than claiming that
export evicted them.

**REQ-maintenance-drop-filtered** (behavior): Promisor-eviction repacking MUST
select REQ-promisor-evict-inputs through REQ-promisor-evict-compose and
REQ-object-removal-rewrite-evict instead of ordinary filtered-pack retention,
require all-into-one rewrite mode (with or without unreachable loosening) and a
`blob:limit=<n>` object filter, refuse an external filter destination,
explicit bitmap writing, absent promisor configuration, an in-progress
merge, rebase, am, cherry-pick, revert or bisect, or a selected blob
named by the current worktree index as invalid porcelain options for
incompatible options and porcelain precondition failed for state before
changes, suppress configured bitmap writing and imply redundant-source
retirement on a real run, reporting every protected retained object.

**REQ-maintenance-drop-dry-run** (behavior): Dry-run promisor eviction MUST
require promisor-eviction mode and return its checked selected object ids
without a removal round, pack write, age change or reference change,
applying the same filter, promisor, operation-state and current-index
admission checks.

**REQ-maintenance-prefetch** (behavior): The prefetch task MUST compose
REQ-transport-client-prefetch through REQ-transport-client-prefetch-endings for every configured
remote not marked `skipFetchAll`, with pruning enabled, tags and
`FETCH_HEAD` writing disabled, submodule recursion disabled and progress
quiet exactly when the maintenance run is quiet, retaining per-remote
fetch and reference outcomes; explicit selection runs it, while
auto-filtered runs have no prefetch due condition.

**REQ-maintenance-expire-to** (behavior): Cruft expiry with an export
destination pack prefix MUST pass that prefix to REQ-object-directory-round-expire-to
in the separately selected removal round, with no export implied by a
pure retain-all rewrite and no deletion before export durability.

**REQ-maintenance-pack-refs** (behavior): Packing references MUST compose
REQ-reference-files-pack-success through REQ-reference-files-pack-guarantee for files references
(compiling supplied include and exclude pattern lists, defaulting to
`refs/tags/*` unless all-references mode or explicit include patterns are
supplied, into name-matching predicates using case-sensitive wildmatch
without its pathname flag), or REQ-reftable-compact-success and
REQ-reftable-compact-guarantee for a selected contiguous reftable range, with
auto selection from REQ-maintenance-reftable-measure and separate requested
cleanup retaining REQ-reftable-cleanup-guarantee, preserving values and
retained history.

**REQ-maintenance-graph** (behavior): Commit-graph writing MUST compose
REQ-commit-graph-selection and the graph writer with explicit reachable,
all-held or supplied-commit selection, split, changed-path, size-multiple
and maximum-count choices, retaining its shallow no-op and
separate expiry operation, supplying a shared REQ-object-removal-maint-hold to
the writer under REQ-object-removal-graph-hold-input through publication.

**REQ-maintenance-bitmaps** (behavior): Bitmap writing MUST compose
REQ-bitmap-write-explicit over a durably installed pack or MIDX and its
validated position mapping, retaining bitmap-writing refusal when
that mapping or selected-commit closure is unavailable, supplying a
shared REQ-object-removal-maint-hold under REQ-bitmap-inputs from target selection
through durable publication.

**REQ-maintenance-history** (behavior): History expiry MUST compose repository
history operations under REQ-repository-history-operation and
REQ-reference-history-delete-set with the predicate below and no history
expectation, supplying checked history expectations only for an
explicit ordinal-set selection under REQ-reference-history-check,
publishing once per layout unit under
REQ-reference-history-set-publication, REQ-reference-files-history-delete-set or
REQ-reftable-history-delete-set and retaining files transfer-temporary cleanup.

**REQ-maintenance-history-policy** (behavior): Native expiry policy MUST select
each cutoff from explicit options first, then the first matching
`gc.<pattern>` entry in configuration order using native wildmatch
without pathname mode, then never for unconfigured `refs/stash`,
otherwise the general cutoff, with absent fields in a matching
pattern meaning never and defaults total 90 days, unreachable 30 days.

**REQ-maintenance-history-predicate** (behavior): The expiry predicate MUST
select an original entry when it is older than the total cutoff, or
older than the unreachable cutoff and either expiry is unconditional
or a nonzero old or new id peels to a commit outside the prepared
reachable set, with absent and noncommit ids not themselves satisfying
the latter test and never-expire matching no age.

**REQ-maintenance-history-reachability** (behavior): Expiry preparation MUST
use commit ancestry from the named reference's peeled tip, or all
direct reference tips for a worktree-qualified or ordinary `HEAD`,
selecting unconditional unreachable expiry when a non-`HEAD` tip does
not peel to a commit or the unreachable cutoff is no later than the
total cutoff, through reference reads, object peeling and graph walks.

**REQ-maintenance-history-stale** (behavior): Selected stale-fix mode MUST also
select an entry with a nonzero old or new id that cannot peel to a
complete commit whose parents and tree contents exist, using object
reads and link traversal, preserving operational read failures rather
than turning them into permission to delete history.

> Inherited divergence: selection uses original entries before any
> rewrite under REQ-reference-history-delete-set. Native files expiry with
> history relinking can instead test the relinked old id. Native files reading
> skips malformed log lines; this composition retains the corrupt
> ending of the history reader.

**REQ-maintenance-prune-worktrees** (behavior): Worktree pruning MUST compose
REQ-worktree-prune and the layout's pruning operation with the explicit
cutoff, retaining REQ-worktree-directory-prune-guarantee and eligibility recheck before
unregistering a worktree.

**REQ-maintenance-refresh** (behavior): Fingerprint refresh MUST compose
REQ-index-refresh and index replacement, retaining entry content and flags
and reporting matching and nonmatching paths.

**REQ-maintenance-rerere** (behavior): Rerere-gc MUST compose the rerere store's
explicit expiry in [porcelain/rerere.md](rerere.md) with resolved `gc.rerereResolved`
and `gc.rerereUnresolved` values, retaining its eligibility, publication,
guarantee and result rules rather than removing cache files here.

## Static-serving files

**REQ-maintenance-static-explicit** (invariant): Static-serving file updates
MUST occur only as a separately selected task, never automatically
because collection, repacking or a reference write succeeded.

**REQ-maintenance-static-compose** (behavior): Static-file updating MUST
compose REQ-repository-directory-static-inputs through REQ-repository-directory-static-concurrency,
including both-file preflight, `info/refs` then `info/packs` publication
and `info/rev-cache` cleanup, with reference encoding under
REQ-repository-directory-info-refs and REQ-repository-directory-info-refs-peel and pack encoding, ordering
and force under REQ-object-directory-info-packs through REQ-object-directory-info-packs-endings.

**REQ-maintenance-static-authority** (invariant): Static advertisements MUST
remain derived output, with local lookup retaining
REQ-object-directory-info-packs-read and reference-store authority.

> Divergence: static serving itself is not a library transport; the
> helper writer is usable by external servers and the static transport
> examples. Native repack updates these files unless advertisement
> updates are suppressed; here that is an explicit additional task.
> Inherited divergences are lexical new-pack ordering, preserving
> surviving order even on force or obsolete entries, and preflighting
> both advertisements before either changes. Native update-server-info
> can replace `info/packs` after `info/refs` generation fails; this
> operation leaves both intact.

## Configuration and option translation

**REQ-maintenance-config** (behavior, refines REQ-config-core): Compatibility translation
MUST resolve the following keys into explicit values, preserving
origins and explicit-option precedence, without core configuration
reads or silently ignoring a requested unsupported effect.

| Keys | Resolved values |
|---|---|
| gc.auto, gc.autoPackLimit | Collection count thresholds |
| gc.pruneExpire | Removal grace/cutoff; default two weeks |
| gc.worktreePruneExpire | Prune cutoff; default three months |
| gc.reflogExpire | General history cutoff; default 90 days |
| gc.reflogExpireUnreachable | Unreachable cutoff; default 30 days |
| gc.<pattern>.reflogExpire* | Per-reference expiry selection |
| gc.rerereResolved | Rerere resolved expiry; default 60 days |
| gc.rerereUnresolved | Rerere unresolved expiry; default 15 days |
| maintenance.auto | Opted-in post-operation plan request |
| maintenance.<task>.auto | Native per-task count limit |
| maintenance.<task>.enabled | Task selection override |
| maintenance.strategy | Strategy selection above |
| maintenance.<task>.schedule | Frequency under REQ-maintenance-schedule-select |
| maintenance.repo | Registered repository paths in supplied config |
| maintenance.loose-objects.batchSize | Loose batch count, 50000 |
| maintenance.geometric-repack.splitFactor | Factor, 2 |
| core.commitGraph | Native graph-task execution switch |
| core.multiPackIndex | Incremental task and geometric-task MIDX write |
| fetch.writeCommitGraph | Explicit post-fetch graph step |
| gc.writeCommitGraph | Graph step in selected gc composition |
| gc.packRefs | Reference step, including notbare choice |
| pack.window, pack.depth | Search window and output depth |
| repack.useDeltaBaseOffset | REQ-pack-write-options ofs-delta permission |
| gc.cruftPacks | Cruft separation or unreachable loosening |
| gc.aggressiveWindow, gc.aggressiveDepth | Aggressive 250, 50 |
| repack.writeBitmaps | Explicit additional bitmap task |
| repack.updateServerInfo | Explicit static-file selection |
| receive.autogc | Opted-in post-receive plan; default true |

**REQ-maintenance-pack-config** (behavior, refines REQ-config-core): Compatibility
translation MUST resolve the following keys into explicit values,
preserving origins and explicit-option precedence, reporting a key
with no behavioural effect as a resolved value rather than an error.

| Keys | Resolved values |
|---|---|
| pack.compression, core.compression | REQ-pack-write-compression level |
| pack.indexVersion | Pack index version (1 or 2) |
| pack.allowPackReuse | Accepted; no effect on written objects |
| pack.deltaCacheSize, pack.deltaCacheLimit | Accepted; writer memory |
| pack.useBitmapBoundaryTraversal | REQ-bitmap-boundary-traversal |
| pack.useSparse | REQ-object-walk-sparse-marking for a revision-selected pack |
| pack.preferBitmapTips | REQ-bitmap-preferred-tips |
| pack.writeBitmaps | Synonym of repack.writeBitmaps |
| pack.writeBitmapHashCache | REQ-bitmap-sections-config |
| pack.writeBitmapLookupTable | REQ-bitmap-sections-config |
| pack.readReverseIndex | REQ-config-reverse-read-choice |
| pack.writeReverseIndex | Reverse index per written pack; true |
| gc.recentObjectsHook | REQ-maintenance-recent-hook |
| bitmapPseudoMerge.<name>.* | REQ-bitmap-pseudo-config |
| commitGraph.* | REQ-commit-graph-config |

> `pack.allowPackReuse` chooses whether git copies whole runs of a
> bitmapped pack verbatim and the delta cache keys bound its search
> memory; neither changes the objects a pack represents, which is all
> the writer promises about bytes. The compression level resolves from
> explicit option, `pack.compression`, `core.compression`, then the
> compressor's default level.

**REQ-maintenance-recent-hook** (behavior): Translation of
`gc.recentObjectsHook` MUST run each configured value through the
shell under program permission before a round that removes objects or
loosens unreachable ones, read its output as lines each holding one
full hexadecimal id and nothing else, fail the task when a program
exits nonzero or writes another line, drop ids the store does not
hold, and supply the remaining ids as roots of that round, so that
they and everything reachable from them are kept.

**REQ-maintenance-prune-options** (behavior): Standalone prune options MUST
supply each additional root revision or object id as a root of the
collection round, and map promisor-object exclusion to a round whose
walk fetches nothing on a miss and treats promised absences as boundaries.

> Git treats the hook's objects as recent, their age read as now; a
> round keeps a root and its closure whatever its age, the same
> retention. Git's prune traversal with promisor-object exclusion skips
> promisor objects entirely, so an object reachable only through one is
> unprotected; here the objects held through promisor packs are roots
> under REQ-object-directory-kept-roots and their closure is kept, an inherited
> difference.

**REQ-maintenance-expiry** (behavior): Translation of `gc.pruneExpire`,
`gc.worktreePruneExpire`, `gc.reflogExpire`, `gc.reflogExpireUnreachable`,
their per-reference variants, `gc.logExpiry` and explicit expiry-date
options MUST compose REQ-config-expiry through REQ-config-expiry-shared
with supplied evaluation time and timezone, retaining special values
and conversion errors with origin, converting a finite prune cutoff
to `max(0, round start minus cutoff)` grace, never-expire to
retain-all and positive infinity to zero grace, with standalone
prune without an explicit expiry cutoff selecting positive infinity
rather than `gc.pruneExpire`'s two-week default.

> A round still protects roots, pins and objects written after the
> round start snapshot with zero grace. Immediate expiry never bypasses
> active-write safety.

**REQ-maintenance-config-execution** (behavior): Translation MUST preserve
`gc.autoDetach`, `maintenance.autoDetach`,
`gc.logExpiry` and an observed `gc.log`
as policy information only,
without detaching, installing timers, creating logs or suppressing an
explicit task merely because a previous native run logged an error.

> Divergence: native auto gc with detachment enabled skips on a
> nonempty `gc.log` whose mtime is at least the resolved `gc.logExpiry`
> cutoff, default one day ago. Results and caller-owned policy replace
> that hidden log state here. Native `maintenance.autoDetach` falls back
> to `gc.autoDetach`, then true. `receive.autogc` is the receive-pack
> key; `receive.autoMaintenance` is not an alternative native alias.

**REQ-maintenance-options** (behavior): Maintenance and task options MUST
expose typed auto-threshold filtering, phased ordered task selection,
quiet progress suppression, commit-graph selection, split mode,
changed-path Bloom filters, size-multiple, maximum-commit count and
expiry time, and worktree prune cutoff.

**REQ-maintenance-repack-translation** (behavior): Repack options MUST
represent rewrite mode (loose-into-one default, all-into-one, geometric
or MIDX batch), cruft-pack grouping and separate cruft expiry, redundant
source retirement, local-only object scope, per-round pack exclusions,
subsequent MIDX write, bitmap write and forced static advertisement
replacement as explicit typed task choices, with reuse controls
distinguishing disabled delta reuse from disabled object-and-delta reuse
and explicit window and depth bounds passed to the pack writer, with no
automatic static advertisement update.

**REQ-maintenance-repack-retirement** (behavior): Repacking MUST retire
replaced packs and loose objects only when retirement is explicitly
enabled, retaining original stored forms otherwise, defaulting rewrite
mode to loose-into-one, and allowing object filtering as a modifier of
loose-into-one, all-into-one or geometric rewrites, with explicit pack
exclusions and copy-kept-objects permission passed independently to the
round.

**REQ-maintenance-repack-alternates** (behavior): Repacking without
local-only restriction MUST permit selected reachable alternate-only
objects to be imported into local packs before the selected rewrite,
retaining their promisor provenance and leaving the alternate list
intact; local-only mode restricts selection to locally held objects,
with no write to a lender in either mode and import publications
reported as preceding steps.

**REQ-maintenance-keep-choice** (behavior): A per-round keep-pack exclusion
choice MUST resolve to the eligible pack set through
REQ-object-removal-rewrite-exclusions for this round without changing durable marks,
with keep-largest-pack selecting a largest local noncruft pack by byte
size, lexical basename breaking ties, an empty candidate set selecting
nothing, and existing keep marks always retained.

> Forcing an explicit run grants no bypass of library exclusion.
>
> Divergence: gc resolves configured and explicit exclusions without a
> RAM heuristic. Native too-many-packs auto gc with `gc.bigPackThreshold`
> unset selects a largest noncruft pack, then clears that exclusion
> when total RAM is unknown or estimated repack memory is strictly
> below half of total RAM. At or above half with known RAM it keeps
> the pack. The library does not infer an exclusion from that
> machine-dependent estimate.

**REQ-maintenance-excluded-options** (behavior): Repack options MUST map
loosen-unreachable mode and its cutoff to REQ-object-removal-rewrite-loosen,
keep-unreachable mode to REQ-object-removal-rewrite-keep-unreachable,
pack-loose-unreachable mode to REQ-object-removal-rewrite-pack-loose,
delta-reuse-disabled and object-and-delta-reuse-disabled modes to reuse
permissions, thread count, window-memory and max-pack-size bounds to
writer inputs, max-cruft-size to the cruft limit,
combine-cruft-below-size to REQ-object-directory-cruft-combine, object filter and
external destination to REQ-maintenance-filter-task, cruft export prefix
to REQ-maintenance-expire-to, and MIDX output selection to a subsequent
MIDX write.

**REQ-maintenance-repack-search** (behavior): Repack options MUST map
name-hash version (default 1) to REQ-pack-write-name-hash-one or
REQ-pack-write-name-hash-two, path-walk mode to REQ-pack-write-path-walk, and explicit
delta-islands enablement or `repack.useDeltaIslands` to
REQ-pack-write-island-marks through REQ-pack-write-island-core with ordered `pack.island`
patterns and `pack.islandCore`, rejecting unsupported hash versions or
invalid patterns before rewriting, and forcing hash version 1 with a
notice for bitmap output as Git does, without promising Git's compressed
bytes.

**REQ-maintenance-path-walk-filter** (behavior): Path-walk translation MUST
retain path batching for no filter, `blob:none`, `blob:limit`, `tree:0`,
`object:type`, cone-compatible `sparse:oid` and combinations of those,
otherwise use ordinary enumeration with a notice, preserving the
selected filter and object set rather than refusing filtered repacking.

**REQ-maintenance-repack-switches** (behavior): Explicit bitmap-writing,
MIDX-writing and copy-kept-objects options MUST take precedence ahead of
`repack.writeBitmaps`, `core.multiPackIndex` and
`repack.packKeptObjects`; when neither an explicit copy-kept-objects
choice nor `repack.packKeptObjects` is set, copy-kept-objects is true
exactly when bitmap writing is explicitly enabled and no MIDX is
requested.

> All-into-one repacking with retirement and explicit bitmap writing in
> the presence of a `.keep` pack and unset `repack.packKeptObjects`
> copies that pack's objects into the new bitmapped pack while retaining
> the original `.keep` pack.

**REQ-maintenance-unmapped-config** (behavior): Translation MUST resolve
`pack.threads`, `pack.packSizeLimit` and `pack.windowMemory` to writer
inputs, `repack.packKeptObjects` to copy-keep permission,
`gc.maxCruftSize` to the cruft limit, `gc.bigPackThreshold` to exclusion
of noncruft packs at least that size, `gc.repackFilter` and
`gc.repackFilterTo` to filtered repacking,
`maintenance.loose-objects.batchSize` to its count,
`repack.cruftWindow`, `repack.cruftWindowMemory`, `repack.cruftDepth` and
`repack.cruftThreads` to the cruft pack's writer inputs,
`repack.midxMustContainCruft` to whether a written MIDX covers cruft
packs, and `pack.usePathWalk`, also where `feature.experimental` sets it,
to REQ-pack-write-path-walk, preserving origin and explicit-option precedence,
with zero size thresholds disabled.

**REQ-maintenance-repack-admission** (behavior): Repack option validation MUST
refuse incompatible loosen-unreachable, keep-unreachable and cruft-pack
choices, an external filter destination without an object filter,
geometric mode combined with all-into-one, loosen-unreachable or
cruft-pack mode, and incremental bitmap output without MIDX as invalid
porcelain options before changes, clamp a positive maximum pack size
below one MiB to one MiB with a notice, and accept pure integer byte
counts on core repack options separate from `.gitconfig` scaled-size
translation.

**REQ-maintenance-layer-options** (behavior): Incremental MIDX writing on
standalone MIDX or repack tasks MUST select layer publication, resolving
`repack.midxSplitFactor` to the layer compaction factor (default two,
minimum two) and `repack.midxNewLayerThreshold` to newest-layer geometric
eligibility (default eight, minimum one), under REQ-object-directory-midx-layer-write
through REQ-object-directory-midx-layer-compaction, reporting invalid configured
bounds with their origin before changes.

**REQ-maintenance-big-pack-count** (behavior): Gc exclusion from a positive
`gc.bigPackThreshold` MUST on the too-many-packs auto path be replaced
by exclusion of the single largest local noncruft pack when the count
of threshold-selected packs is at least `gc.autoPackLimit`; manual gc
uses threshold selection unless an explicit keep-largest-pack override
selects that single pack or explicitly disables pack-size exclusion,
both ignoring the threshold, retaining durable keep marks in the
eligible pack set and reporting the resolved exclusions.

## Exclusion, guarantees and endings

**REQ-maintenance-exclusion** (invariant): Maintenance MUST use each selected
dependency's coordination and layout locks, preserving REQ-object-removal-no-nest and
rewrite-before-retirement, without holding an additional outer maintenance
lock around a removal round that acquires its own holds.

**REQ-maintenance-native-lock** (behavior): Maintenance MUST leave native
`objects/maintenance.lock` and `gc.pid` untouched and apply its
dependencies' exclusion, without treating those files as library
lock ownership or automatically removing them.

> Divergence: a native `maintenance.lock` does not itself suppress these
> operations. Native explicit maintenance skips with a warning when
> `objects/maintenance.lock` exists and auto maintenance skips silently,
> while plain native `gc` does not acquire that lock at all. In-process
> maintenance coordination orders cooperating library writers; native
> writers retain REQ-object-directory-git-write's native concurrency limitations and
> their actual per-part lock conflicts.

**REQ-maintenance-task-guarantee** (invariant, refines REQ-operations-guarantee-named):
A changing task MUST retain its dependency's guarantee over its
subject, with compound effects advancing in ordered phases across the
dependency's named atomic, recoverable or preflight-validated steps.

**REQ-maintenance-run-guarantee** (invariant): Running several tasks MUST advance
in ordered phases across their fully expanded dependency steps, retaining
nested task records instead of claiming that a compound task is one atomic
step or that the run is automatically recoverable as a single unit.

**REQ-maintenance-run-success** (behavior): A successful run MUST return task
records for every selected task, including unchanged tasks, naming
all rewrites, removals and retained forms or files.

**REQ-maintenance-run-stop** (behavior): A run stopped by failure or cancellation
MUST report completed, failed, uncertain and unattempted tasks and
steps, stopping before the next nonessential step under the active
dependency's cancellation guarantee.

**REQ-maintenance-outcomes** (behavior): Inquiry or execution MUST end only in
its specified plan, task records or hook-refused run result, invalid
porcelain options, porcelain precondition failed, invalid configuration,
program refused, cancelled,
or an error permitted by a required hook,
repository, object, reference, graph, bitmap, worktree, index or
file-tree or configuration operation or rerere expiry in
[porcelain/rerere.md](rerere.md),
retaining that error's cause and data.

**REQ-maintenance-precedence** (behavior): Maintenance MUST apply
REQ-porcelain-precedence before reads, rejecting excluded selections before
the first change and retaining each dependency's own input-error
order, including REQ-object-removal-rewrite-invalid, REQ-object-removal-pack-options-invalid
and precious-store refusal for an invoked removal round, with the
state-dependent REQ-maintenance-gc-loose-only check made at each phase's
start-time evaluation before that phase changes anything.

**REQ-maintenance-live-plan** (behavior): Inquiry MUST return its complete plan
when inputs are valid, all required finite measurements succeed
and cancellation remains unraised, including an empty task selection.

**REQ-maintenance-live-run** (behavior): Execution MUST return its specified
task records when inputs are valid, the selected hook accepts, all
selected dependencies meet their success conditions and cancellation
remains unraised, with hook refusal instead yielding its specified
run result.

**REQ-maintenance-finite** (behavior): Maintenance MUST finish when its inputs
are finite, callbacks and storage answer and required records stop
being replaced, or cancellation is raised, subject to completing the
active publication's guaranteed ending.
