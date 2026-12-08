# Bisection

Bisection composes [operations](../contracts/operations.md),
[commit-graph data](../revisions/commit-graph.md),
[walks](../revisions/walk.md), [ancestry](../revisions/ancestry.md),
[porcelain](compositions.md), [operation state](../merge/worktree.md)
and [native state files](../merge/state-files.md). Pure stateless and virtual
DAG candidate selection (`revision/bisect`) lives in Tier 1 over narrow object
capabilities, while `.git/BISECT_*` state files, `refs/bisect/*`, and worktree
checkout sessions live in Tier 3 (`porcelain/bisect`).
The native baseline is the pinned Git oracle without graph accelerators.

## Values

**bisection** (term): a good-commit set, optional bad commit, skipped
set, bad and good terms, pathspecs, first-parent choice, starting
branch or detached commit, expected test commit and ancestry-check
state, independent of a checkout or command interpreter.

**bisection choice** (term): a tagged answer: waiting for endpoints,
next candidate, first bad commit, merge base requiring a test, bad
merge base, inconsistent endpoints, no testable commit, or ambiguous
first bad among skipped commits; counts and evidence accompany it.

**test function** (term): a pure caller predicate receiving a candidate
commit and cancellation and returning a structured verdict (`good`,
`bad`, `skip` or `abort`) with optional diagnostic data; it can evaluate
candidates without a worktree.

**bisection log** (term): ordered start, classification and diagnostic
records with original argument spellings and commit subjects, encoded
by the native BISECT_LOG contract for replay.

**bisection test failed** (term): the error kind caused by a caller test
predicate returning an unrecognized verdict or an operational test
failure, carrying the candidate commit and underlying cause.

**REQ-bisect-inputs** (structural): Bisection operations MUST receive their
graph, boundary and fetch choices, state, path-selection source and
rules, resolved options, optional repository and worktree, test
function, finite wait bounds and cancellation as explicit values.

**REQ-bisect-pure** (invariant): Computing a choice MUST change no graph,
repository, worktree or supplied bisection value, including when the
graph contains virtual commits.

## Choosing a commit

**REQ-bisect-waiting** (behavior): Automatic advancement MUST return
waiting until both a bad and at least one good commit are supplied,
with explicit next admitting an empty good set only when the caller
explicitly authorizes searching from the visible roots.

**REQ-bisect-bases** (behavior): Before ordinary selection, an unvalidated
bisection MUST check every good tip's ancestry against bad and, when
any is not ancestral, examine the ordered many-tip merge bases of bad
against the good tips through ancestry's exact operations.

**REQ-bisect-base-choice** (behavior): Merge-base examination MUST process
bases in ancestry order, returning bad merge base when a base equals
bad and was the expected test, inconsistent endpoints when it equals
bad otherwise, passing explicit good bases, reporting skipped bases
as uncertainty notices, and returning the first remaining base for
testing before ordinary selection.

**REQ-bisect-base-validation** (behavior): Examination finishing without
a required test or inconsistent result MUST return validated ancestry,
including unrelated histories with no common base and skipped-base
notices, without claiming that a skipped base was good.

**REQ-bisect-selection** (behavior): Ordinary selection MUST use the walk
from bad excluding the union of all good ancestry, retaining the
walk's exact exclusion, shallow and promised cuts and path-history
simplification, with non-TREESAME retained commits as candidates.

**REQ-bisect-weight** (behavior): Each candidate's weight MUST be the
number of distinct candidates reachable from it, including itself,
through the selected graph, with N the total candidate count and
distance equal to min(weight, N minus weight).

**REQ-bisect-first-parent** (behavior): First-parent selection MUST follow
only the first parent on the positive side and in weight computation,
retaining all-parent exclusion and all-parent preliminary ancestry
and merge-base validation.

**REQ-bisect-all-order** (behavior): All-candidate output MUST sort by
descending distance then ascending full object id, retaining each exact
reachable candidate weight separately.

**REQ-bisect-single-order** (behavior): Without skips, single selection
MUST compute exact reachable candidate weights across the visible graph
and return the candidate maximizing `min(weight, N - weight)`, breaking
ties by ascending full object id so single selection agrees with the
top all-candidate entry.

**REQ-bisect-skips** (behavior): With any skips, selection MUST compute
the full distance-sorted list and remove skipped candidates from
eligibility without removing them from ancestry or counts, taking
the first candidate when that original first candidate was not
skipped, otherwise applying the skip-away rule below.

**REQ-bisect-skip-away** (behavior): Skip-away MUST derive a
deterministic zero-based index in `[0, C)` solely from the unskipped
candidate count `C` (biased toward higher-distance candidates while
spreading away from contiguous skipped clusters, without 32-bit
overflow), choosing that unskipped candidate unless it is bad, in which
case it chooses its predecessor when present or the first candidate
otherwise.

> The skip-away seed is the unskipped candidate count `C`, never a
> hash, clock, or process-global random state, and exact DAG midpoint
> selection avoids approximate large-history shortcuts.

**REQ-bisect-terminal-choice** (behavior): Selection MUST return ambiguous
with the native tried-list order when only skipped candidates remain
or bad is selected with skipped alternatives, first bad when bad is
selected alone, inconsistent endpoints when exclusion removes bad,
and no testable commit when path selection leaves no candidate.

**REQ-bisect-parent-verdicts** (behavior): A first-bad answer MUST carry
stored parents in order, distinguishing explicit good, good by
excluded ancestry, skipped, unknown and outside the selected
first-parent or path search, without inventing test outcomes for
parents omitted by the search.

**REQ-bisect-counts** (behavior): A next answer MUST carry structured
integer counts: total candidate count `N`, the chosen candidate's actual
weight, the pre-skip first choice's weight `R`, good-half count
`N - R - 1`, bad-half count `R - 1`, remaining-half count
`max(R, N - R) - 1`, and the estimated remaining step count (zero for
`N` below three, otherwise `floor(log2(N) - 0.5)`).

**REQ-bisect-boundaries** (behavior): Choices MUST retain every inherited
shallow and omitted-promised report, qualifying an answer as one for
the visible graph rather than certifying unavailable history.

## Porcelain and state

**REQ-bisect-terms** (behavior): Term selection MUST default to bad/good,
establish new/old when those commands first select terms, or accept
explicit distinct custom terms passing native reference-name and
reserved-command checks, forbidding bad/new as good terms or good/old
as bad terms and refusing mixed established vocabularies as
invalid porcelain options; terms inspection returns the chosen pair.

**REQ-bisect-start** (behavior): Start MUST resolve all endpoints and
pathspecs before changes, reset a previous bisection when present,
then record the return branch or detached id, pathspecs, selected
terms, first-parent and no-checkout choices through the worktree
`.git/BISECT_*` state files and `refs/bisect/*` references before recording
initial classifications and advancing.

**REQ-bisect-bare** (behavior): Start in a bare repository MUST force
no-checkout mode, retaining its repository reference view and native
bisection state without requiring working files or an index.

**REQ-bisect-native-state** (behavior): Directory state MUST compose
REQ-merge-state-bisect-start through REQ-merge-state-bisect-reset for BISECT_START,
BISECT_NAMES, BISECT_TERMS, BISECT_LOG, BISECT_ANCESTORS_OK,
BISECT_FIRST_PARENT, BISECT_EXPECTED_REV, BISECT_RUN, BISECT_HEAD,
BISECT_RESET_WHEN_FOUND and the private-view refs/bisect namespace.

**REQ-bisect-classify** (behavior): Good, bad and skip MUST resolve their
operands, defaulting to BISECT_HEAD in no-checkout mode or HEAD
otherwise, expand skip ranges through walks, submit the corresponding
classification reference changes as a repository batch, append the
native log records and request automatic advancement, admitting only
one bad operand and retaining multiple good or skip operands.

**REQ-bisect-invalidate** (behavior): Classification differing from the
recorded expected commit MUST invalidate ancestry validation and the
expected revision before a subsequent choice, as native bisection
does, with both changes covered by the recorded transition.

**REQ-bisect-next** (behavior): Next MUST compute the choice, record its
expected commit before moving the testing position, then compose
detached switch for checkout mode or a repository batch moving
BISECT_HEAD for no-checkout, retaining every dependency refusal.

> Active bisection state alone blocks no checkout under checkout's
> conflict term: native branch switching emits an advisory "you are
> switching branch while bisecting" warning rather than refusing
> checkout, and native `bisect start c8 c0` checks out c4 with
> `BISECT_LOG` already present.

**REQ-bisect-reset** (behavior): Reset MUST return to its explicit target
or recorded starting branch's current tip or detached id through
switch before withdrawing bisection-owned references and files,
leaving other operations untouched, with no-checkout reset omitting
switch and an absent bisection returning unchanged.

**REQ-bisect-reset-sharing** (behavior): Worktree reset MUST supply explicit
shared-branch reattachment authorization to checkout so reset can
reattach the recorded or requested branch despite another worktree
having it checked out, without authorizing later changes to that other
worktree's base or bypassing repository batch protections.

**REQ-bisect-reset-found** (behavior): Reset-on-found MUST select the
recorded original position by default or the found commit for found,
invoke reset only after a first-bad result and refuse combination
with no-checkout as invalid porcelain options.

**REQ-bisect-log** (behavior): Log inspection MUST return decoded records
and exact native bytes without changes, retaining native initial
classification comments before the shell-quoted start command,
later classification comments followed by unquoted full-id commands,
waiting comments and the final first-bad comment under state-files.

**REQ-bisect-replay** (behavior): Replay MUST decode the native quoted
argument grammar as data, reject unsupported commands as invalid
porcelain options, reset the old bisection, apply recorded start,
terms and classifications in order and advance after replay,
without executing log text as a shell program.

> Replay parses `BISECT_LOG` records as structured data rather than
> executing log text through a shell.

## Testing and endings

**REQ-bisect-run** (behavior): Automated bisection MUST repeatedly obtain a
candidate, invoke the caller-supplied test predicate, apply its
structured `good`, `bad` or `skip` verdict and advance until a terminal
choice, `abort` verdict, cancellation or dependency failure, returning
`abort` as a stopped result retaining state and diagnostics without
spawning shell commands, editors or external processes.

**REQ-bisect-virtual** (behavior): Virtual bisection MUST return updated
immutable state and logs for each classification and run step over
the supplied graph, without administrative files, reference writes
or checkout, admitting caller-owned state across returned stops.

**REQ-bisect-guarantee** (invariant): Worktree bisection transitions MUST
retain REQ-merge-worktree-state-operation's durable transition protocol and
REQ-merge-state-guarantees and REQ-merge-state-projection-guarantee for state, reference
and checkout changes, retaining repository batch publication units,
switch admission and recovery, with replay and run reporting their
completed transition sequence and current recorded stop.

**REQ-bisect-result** (behavior): Every changing ending MUST report
classifications, choice, completed reference and history changes,
checkout and state effects, test outcomes and retained recovery data,
including a classification completed before next refuses.

**REQ-bisect-outcomes** (behavior, refines REQ-porcelain-outcomes): Bisection MUST
specialize porcelain endings as complete, waiting, stopped, unchanged
or choice data, adding only bisection test failed for its stated
cause, with absent active bisection state or unauthorized missing endpoints using
the common precondition ending and required dependency errors retained.

**REQ-bisect-precedence** (behavior, refines REQ-porcelain-precedence): Bisection
MUST apply common admission with operation readiness and dependency
checks before the relevant classification, checkout or reset step.

**REQ-bisect-live** (behavior, refines REQ-porcelain-live): Bisection MUST return
its specified choice or transition result under common success
conditions for graph, walk, ancestry, classification, switch, state
and test-function operations, including waiting and stopped results.

**REQ-bisect-finite** (behavior, refines REQ-operations-ends): Each request MUST
finish on finite
history and operands when required calls finish, with run consuming
a previously unclassified candidate on each continuing iteration.

**REQ-bisect-cancel** (behavior, refines REQ-porcelain-cancel): Bisection MUST
retain completed classifications, test outcomes and the current stop
in the common cancellation report, including retained recovery state.

**REQ-bisect-oracle** (behavior): For matching visible histories and
options where the inherited exact walk agrees with native selection,
exact candidate weights, all-candidate order, optimal unskipped
midpoints, `.git/BISECT_*` state files, bidirectional `BISECT_LOG`
replay, and isolated first-bad commits MUST interoperate with the
pinned Git oracle, while non-wire skip-away indices and exact midpoint
selection without approximate shortcuts may pick different intermediate
candidates per REQ-conformance-nonwire-heuristics.

> Oracles compare all-candidate exact weights and ordering, optimal
> unskipped midpoints, `.git/BISECT_*` state bytes, bidirectional
> `git bisect replay` interoperability, final branch restoration, and
> isolated first-bad commits on linear, merged, skipped, and
> first-parent histories. Exact exclusion and accelerator independence
> retain walk.md's divergences.
