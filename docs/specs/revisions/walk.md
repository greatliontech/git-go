# Walking commits

A commit walk, ancestry check, and merge-base calculation operate directly on
commit values via their bound object reader (reading commit parents lazily),
requiring no separate store parameter; shallow boundaries (`.git/shallow`),
grafts (`.git/info/grafts`), replacements (`refs/replace/`), and `commit-graph`
parent acceleration compose transparently by wrapping the object reader in a
parent-override overlay (see [commit-graph files](commit-graph.md)).
Tree-based history selection uses [comparison](../trees/compare.md) and
[pathspecs](../trees/pathspec.md). The baseline is the pinned Git oracle with
commit-graph and bitmap acceleration disabled. Native-git comparisons
throughout this document use the conditions in REQ-revision-walk-native.

## Terminology

**walk definition** (term): ordered starting commit values,
ordered excluded commit values, an order, first-parent
selection, optional time
bounds, skip and maximum counts, an optional oldest count, reversal,
boundary reporting, optional parent-count bounds, an optional message
filter, optional side filters, patch-equivalence marking or omission,
maximal-only, no-walk and reference-history settings, and optional
symmetric-side, ancestry-path and history-simplification settings,
including a rename-following single-path limit.

**message filter** (term): ordered message patterns, author patterns,
committer patterns and reflog-message patterns with one pattern
engine, basic, extended, fixed or Perl-compatible, a case-folding
choice, an all-match choice and an inversion choice.

**reference history traversal** (term): a walk setting replacing
ancestry traversal by the entries of the starting references'
histories, each start carrying a reference name and an index, date or
absent selector.

**patch-equivalent** (term): of a commit in a symmetric pair, having a
stable patch id equal to that of a commit on the other side.

**commit walk** (term): an operation invoking a callback (or iterator)
with selected commit values and requested decorations from a
walk definition.

**graph cycle** (term): the error kind caused by a selected
parent edge closing a path back to its own commit in the effective
graph among commits read, after the traversal's cuts, independently of
visit order; equivalently, a strongly connected component of more than
one commit or a commit on its own ancestry through a self-edge. Its
data carries the ordered commit ids of a cycle, including the repeated
endpoint; encountering a shared ancestor alone is not a cycle.

**invalid walk options** (term): the error kind caused by an unknown
order or simplification mode, a negative skip or maximum count,
side reporting without a symmetric pair, or implicit ancestry-path
selection with neither an excluded tip nor a symmetric pair, or rename
following without exactly one path or with unsupported pathspec magic;
also both side filters at once, patch-equivalence omission together
with marking, an oldest count together with a skip or a maximum count,
maximal-only together with boundary reporting, an unknown pattern
engine or no-walk order, reflog-message patterns without a reference
history traversal, or a reference history traversal together with an
excluded id, a side filter, patch-equivalence marking or omission,
ancestry-path selection, reversal or an absent history selector that
names no readable history.

**excluded tip** (term): an excluded commit of the walk
definition, or a merge base of its symmetric pair, which git marks
excluded and bottom alike.

## Selection

**REQ-revision-walk-projection-inputs** (structural): A walk MUST require only
the capabilities of its selected stages: topology for reachability,
committer time for default/date or Git-compatible topological ordering
or time selection, both times
for native author-date ordering's initial and ready-queue rules, and
explicit object/tree providers for selected non-graph filters.

**REQ-revision-walk-topology-order** (behavior): A directly selected topology-only
ordering MUST place no parent before a selected child, choosing the least
discovery rank among eligible vertices before emission filters and count
limits, without using times or tree associations for that ordering.

**REQ-revision-walk-topology-rank** (behavior): Discovery rank MUST be the first
encounter position in breadth-first enumeration of the positive effective
graph: seed distinct tips in caller order, take pending vertices in that
order, append each newly encountered parent in supplied parent order and
apply the selected cuts, with excluded vertices never emitted and no
timestamp-based initial ranking.

**REQ-revision-walk-selection-stage** (structural): Programmatic walk composition
MUST admit a supplied emission predicate over explicitly selected vertex
projections, with rejection affecting emission rather than parent descent
unless an independent traversal-cut policy is selected.

**REQ-revision-walk-selection-callback** (behavior): A supplied predicate MUST
receive immutable selected fields and cancellation under the architecture
callback contract, returning selection or failure with its vertex and
original cause retained rather than mapping failure to exclusion.

**REQ-revision-walk-selection-order** (behavior): A supplied emission predicate
MUST run once per candidate surviving the existing selection filters,
in pre-count output order after time, parent-count and message filtering
and before skip, maximum or oldest counts, with predicate-rejected
candidates excluded from counts and not used to seed boundary derivation
but still eligible to appear as boundary parents of emitted results under
the ordinary boundary rules, without suppressing descent.

**REQ-revision-walk-selection-short-circuit** (invariant): A predicate MUST NOT
run for a candidate already rejected by an earlier filter or after the
requested finite maximum has been satisfied, with maximum zero invoking
no predicate, skipped candidates still evaluated, and reversal applied
after predicate selection and count/boundary processing.

**REQ-revision-walk-inputs** (structural): A commit walk MUST accept a walk
definition (with starting and excluded commit values whose bound object reader
may be wrapped in parent-override overlays for shallow/graft boundaries or a
promisor reader for fetch-on-miss) and a cancellation signal as explicit inputs,
together with the pathspec and attribute rules for path selection and the set
of commit ids for decoration simplification when used.

**REQ-revision-walk-graph** (invariant): Commit traversal MUST read each commit's
tree and ordered parents (preserving multiplicity and order and respecting
shallow/graft parent-override overlays) under `REQ-object-view-commit-links`,
and its committer and author timestamps under `REQ-object-view-commit-people`.

**REQ-revision-walk-reach** (behavior): Without history simplification or
ancestry-path selection, the selected set before time and count
limits MUST be commits reachable from any starting commit,
including those starting commits, less every commit reachable from any
excluded commit, including those excluded commits.

**REQ-revision-walk-promised-cut** (behavior):
Without fetch-on-miss, a promised commit absent from the store MUST
be removed from both the visible vertex set and every incident edge,
including when supplied as a positive or negative tip, before
reachability and boundary membership are determined.

**REQ-revision-walk-promised-report** (behavior):
A completed walk MUST report every absent promised commit it met,
each with the started and excluded sides on which it was encountered,
deduplicating ids while retaining both sides when both apply; the set
encountered is not an exact result, since acceleration can change how
far the walk reads.

**REQ-revision-walk-exact** (invariant): Default exclusion MUST remove every reachable
excluded commit regardless of committer or author time.

> Native Git's limited-walk queue uses a five-step heuristic allowance when the remaining
> queue is uninteresting and older than its last interesting commit.
> An older excluded chain hiding a newer common ancestor can exhaust
> that allowance before marking the common ancestor. Git then emits
> it. Exact exclusion deliberately differs in that case.

**REQ-revision-walk-first-parent** (behavior): First-parent selection MUST follow
only the first stored parent on the starting side, while exclusion
continues to follow all parents.

**REQ-revision-walk-symmetric** (behavior): A symmetric pair A and B MUST select
the union of their reachable sets less their intersection, with the
first-parent setting affecting positive traversal as above and the
common exclusion computed from their full visible ancestry.

**REQ-revision-walk-sides** (behavior): Symmetric-side reporting MUST identify
each non-boundary result as left when reached from A's selected
traversal and right otherwise.

**REQ-revision-walk-once** (invariant): A walk MUST yield each commit id at most
once, including repeated tips, repeated parent links and boundaries.

**REQ-revision-walk-cycle** (behavior): A default walk MUST end as graph cycle whenever
one exists in the effective graph among the commits it has read,
regardless of visit order or deduplication, naming the cycle
and respecting the selected traversal's
cuts and read bounds without an eager scan of unvisited history.

> Replacement overlays can introduce cycles into stored acyclic
> history. With B a child of A and replacement A' having parent B,
> replacing A by A' makes B->A->B. Native default walks terminate with
> B and A, while native topological and date-ordered walks terminate
> empty; the named cycle error here is a deliberate divergence.

**REQ-revision-walk-shallow** (invariant): A walk MUST
cut the edges from each shallow-boundary commit to its parents, even
when those parents are held, without removing the boundary commit.

## Orders and limits

**REQ-revision-walk-default-order** (behavior): Without parent rewriting, default
ordering MUST repeatedly select the greatest committer time among
discovered pending commits, initially inserting distinct starting tips
in stable descending committer-time order and discovering parents in
stored order.

**REQ-revision-walk-date-ties** (behavior): Without parent rewriting, equal
priorities in a time-ordered pending set MUST be resolved by earliest
insertion: default order inserts equal-committer-time starting tips
in caller order; date and author-date order insert the commits ready
at the start in their default-order positions, with caller order
deciding only committer-time ties among starting tips, and insert
newly eligible parents in stored order behind pending equal-time
commits.

> Default order is a date-priority traversal, not a global date sort.
> A newer parent discovered behind an older child appears later; a
> parent already discovered through another tip can precede its child.

**REQ-revision-walk-date-order** (behavior): Without parent rewriting, date order
MUST yield no parent before any selected child, choosing greatest
committer time among eligible commits, with the insertion tie rule
above.

**REQ-revision-walk-author-order** (behavior): Without parent rewriting,
author-date order MUST yield no parent before any selected child,
choosing greatest graph author time among eligible commits, with the
insertion tie rule above.

**REQ-revision-walk-topological-sequence** (behavior): Without parent rewriting,
Git-compatible topological order MUST yield the most recently made eligible commit
first, with eligibility requiring every selected child to have been
yielded, parents becoming eligible in stored order, and the commits
ready at the start ranked in their default-order positions, the first
in that order yielded first unless a newly eligible commit precedes
it.

> This specifies observable tie resolution, not a required container:
> in graph-order topological traversal, the initial zero-indegree stack
> is reversed so the first default-order tip is popped first, whereas
> subsequent newly eligible parents push onto that LIFO stack in stored
> parent order without reversal. Date and author-date orders use stable
> priority-queue ties instead of a LIFO stack.

**REQ-revision-walk-streaming** (behavior): In default order without exclusion,
history simplification, ancestry-path selection, reversal or boundary
collection, a walk MUST yield each retained result before popping the
next pending commit, having read graph data only for the starting
tips, commits popped so far and their immediate parents entered in
the pending set.

**REQ-revision-walk-collection** (behavior): A walk in topological order, with
reversal or with boundary collection MAY yield nothing before the
final result sequence is decided, and yields no result out of its
place in that sequence.

**REQ-revision-walk-count-streaming** (invariant): Skip and maximum count MUST
preserve the read bound of REQ-revision-walk-streaming wherever it applies,
without requiring collection of the remaining sequence.

> Thus the first k results need only the popped prefix, including
> skipped or time-rejected commits, and its immediate queued parents,
> besides the starting tips needed to initialise ordering. Exclusion,
> date order and author-date order promise no read bound beyond finite
> completion. Topological order, reversal and boundary collection have
> the stronger collection rule above; skip and maximum count alone do
> not require collection.

**REQ-revision-walk-time** (behavior): Supplied time bounds MUST retain exactly
commits whose graph committer time is at least the lower bound and at
most the upper bound, with either missing bound unrestricted.

**REQ-revision-walk-time-traversal** (invariant): A time-rejected commit MUST NOT
prevent selection of a reachable ancestor whose time passes the bounds,
unless the walk was asked for the pruning lower bound.

**REQ-revision-walk-time-prune** (behavior): A walk asked for the pruning lower
bound MUST stop traversing at each commit whose committer time is below
the bound, selecting neither it nor what is reachable only through it,
matching Git's pruning lower-bound traversal; the exact lower bound stays
the default.

> Native conformance compares exact lower bounds against Git's
> non-pruning lower-bound filter rather than its pruning lower-bound cut.
> Contradictory bounds select nothing rather than being invalid options.

**REQ-revision-walk-counts** (behavior): Skip and maximum count MUST apply to the
ordered, time- and path-selected non-boundary sequence, first removing
the skip prefix and then retaining at most the maximum, with defaults
zero and unlimited respectively and maximum zero selecting nothing.

**REQ-revision-walk-boundary** (behavior): Requested boundary output MUST contain
the distinct parents of emitted non-boundary commits that were not
themselves emitted, using stored parents, or rewritten parents where
parents are rewritten, after shallow and promised cuts, including
omissions due to first-parent selection, exclusion, time bounds or
count limits.

**REQ-revision-walk-boundary-order** (behavior): Boundaries MUST follow the
ordinary sequence, marked separately from left and right, ordered by
collecting distinct unemitted candidate parents in first-encounter order
across emitted commits' parent lists used for boundary membership,
reversing that candidate list, and topologically sorting it under the
selected sort mode (graph order for default and topological orders,
committer-date priority for date order, and author-date priority for
author-date order).

**REQ-revision-walk-reverse** (behavior): Reversal MUST reverse the entire final
sequence after skipping, maximum count and boundary collection, so
reversed boundaries precede reversed ordinary results.

## Filters on candidates

Filters decide, for each commit the traversal reaches, whether it is a
result. They read graph data, the commit's stored bytes and, for
patch equivalence, trees.

**REQ-revision-walk-filter-order** (behavior): Each reached commit MUST pass, in
this order, the time bounds, the parent-count bounds and the message
filter before counting toward skip and maximum counts, with side
filters and patch-equivalence omission applied to the collected
selected set before any of them.

**REQ-revision-walk-parent-bounds** (behavior): Parent-count bounds MUST retain a
commit exactly when the number of its parents in the overlaid graph
after shallow and promised cuts is at least the lower bound and, when
an upper bound is set, at most the upper bound, with lower bound zero
and no upper bound by default.

**REQ-revision-walk-message-text** (behavior): The message filter MUST match
against the commit's stored bytes re-encoded from its `encoding`
header into the supplied target encoding (comparing encoding names
case-insensitively with UTF-8 spellings such as `utf8` and `UTF-8`
treated as equal), with `reflog ` and the current history entry's
message prepended as a header line during a reference history traversal,
the `author ` and `committer ` headers rewritten through the supplied
mailmap when mailmap rewriting is enabled, and the supplied notes text
appended after the message when notes matching is enabled.

**REQ-revision-walk-message-header** (behavior): An author, committer or
reflog-message pattern MUST match only the header line with that
field name, after the field name and space and, for author and
committer, with the bytes after the last `>` removed, and a message
pattern only lines after the header's empty line; a commit passes when
for every field with patterns some pattern matches its line and, when
message patterns exist, the message passes REQ-revision-walk-message-body.

**REQ-revision-walk-message-body** (behavior): The message patterns MUST pass when
some line matches some pattern, when every pattern matches some line
under the all-match choice, or when no line matches any pattern under
the inversion choice, inversion leaving header patterns unaffected.

**REQ-revision-walk-message-engines** (behavior): Patterns MUST compile through
the supplied [POSIX provider](../contracts/regex.md) as BRE by default
or ERE, or through the supplied Perl-compatible provider, in newline mode, with the
case-folding choice applied, fixed patterns compared as bytes with
ASCII case folding when selected, and a locale-independent comparison
whenever the target encoding is not UTF-8.

**REQ-revision-walk-message-predicate** (structural): Direct walk construction
MUST accept supplied predicates for author, committer, message and
reflog-message selection, using the same stage ordering and field
selection without regex syntax or compilation.

**REQ-revision-walk-message-callback** (structural): Predicates MUST receive
the selected exact bytes and cancellation and return match, no match or
failure with its cause preserved.

**REQ-revision-walk-message-profile** (behavior): Exact Git selection MUST choose its
native-libc or PCRE2 profile explicitly; a missing provider is capability
unavailable, not an empty walk.

> Native Git compiles these patterns in newline-matching mode, matches
> each line separately, and forces locale-independent byte comparison
> for a non-UTF-8 target encoding. During reference history traversal, the synthesized `reflog `
> header line is the only line reflog-message patterns inspect. Author
> and committer matching strips bytes after the closing `>` so patterns
> never match the trailing timestamp, and message-pattern inversion lists
> commits with no matching body line without inverting header patterns.

**REQ-revision-walk-side-filters** (behavior): The left-only filter MUST retain
only non-boundary results reached from the symmetric pair's left
traversal under REQ-revision-walk-sides and the right-only filter only the
others, without a symmetric pair the left filter retaining nothing and
the right filter everything.

**REQ-revision-walk-patch-equivalence** (behavior): Patch-equivalence marking and
omission MUST compute the stable patch id of each non-boundary
selected commit with at most one parent under REQ-merge-sequence-patch-input
through REQ-merge-sequence-patch-sum, using the walk's pathspec, recursive
comparison and no rename detection, and call a commit patch-equivalent
when a commit on the other side of the symmetric pair has the same id,
with no commit equivalent when either side is empty or the commit is a
merge.

**REQ-revision-walk-patch-equivalence-effect** (behavior): Marking MUST retain
patch-equivalent commits as equivalent and mark other non-boundary
results as inequivalent, while omission removes patch-equivalent commits
from both sides; patch-equivalence, symmetric left/right side and
boundary membership are returned as structured commit-walk metadata on
each yielded entry.

**REQ-revision-walk-oldest-count** (behavior): An oldest count N MUST retain the
last N non-boundary results of the ordered sequence in order, followed
by every requested boundary, in place of the first-N maximum count.

**REQ-revision-walk-maximal-only** (behavior): Maximal-only selection MUST retain
only selected commits that are not an ancestor of another commit the
traversal reached.

**REQ-revision-walk-no-walk** (behavior): No-walk selection without an excluded
id MUST yield exactly the distinct starting commits without their
ancestors, in descending committer-time order with ties in supplied
order for the sorted choice and in supplied order for the unsorted
choice, each still subject to the filters above and to skip and
maximum counts; an excluded id cancels no-walk selection.

**REQ-revision-walk-reflog-start** (behavior): Direct Tier 1 reference history
traversal MUST accept already-resolved reference-name and selector pairs over
supplied reference history readers, with opt-in Tier 3 Git compatibility
start resolution (`syntax/revparse` / `porcelain`) resolving each start's
spelling by trying, in order, the name itself, the
reference it resolves to, `refs/<name>` and `refs/heads/<name>`, then
git's history guessing rules for the spelling, taking the first with
at least one readable entry under REQ-reference-history-read, an empty name
meaning the branch `HEAD` names; an index selector `@{n}` begins at
the entry n positions from the newest, a date selector at the newest
entry whose moment is not after the date, and an absent selector at
the newest entry, a selector past the entries dropping that start.

**REQ-revision-walk-reflog-sequence** (behavior): The traversal MUST repeatedly
yield, among the starts' current entries, the entry with the greatest
moment, the earliest start winning ties, advancing that start to its
next older entry, and skip an entry whose new id is absent or not a
commit, so a commit can be yielded once per entry naming it.

**REQ-revision-walk-reflog-result** (behavior): Each reference history result
MUST carry the resolved reference name, the entry's position counted
from the newest entry, its moment and offset, identity and message,
and whether its start had a date selector, with time bounds compared
against the entry's moment rather than the commit's time.

> Reference history traversal is incompatible with reversal and with
> history-limiting walk options; the options check above refuses those
> combinations before reads.

## History limited to paths

Path selection compares trees, not commit messages or identities.
Here TREESAME to a parent means no selected difference against that
parent's tree; a root is compared against no tree. Decoration selection
overrides this comparison as specified below. Parent relevance
throughout simplification uses exact exclusion with the explicit
excluded-tip exception, as defined below; a symmetric pair's merge
bases are excluded tips, as git marks them. Time and count limits apply
after path selection, not to the ancestry used for parent rewriting.

**REQ-revision-walk-path-stage** (structural): History path selection MUST be a
stage over graph traversal using the supplied pathspec, object source
and attribute rules, without adding fields to graph data.

**REQ-revision-walk-path-comparison** (behavior): Tree-based TREESAME decisions
MUST use recursive files-only comparison with rename and copy
detection off, including mode changes and the comparison's pathspec
pruning rules, with rename-following selection governed separately
below.

**REQ-revision-walk-follow-inputs** (structural): Rename following MUST accept one
path, literal or top-level pathspec magic, comparison values and merge
comparison mode, retaining its path state within the individual walk.

**REQ-revision-walk-follow-pair** (behavior): At a followed parent-to-child
comparison yielding exactly one addition at the current path, following
MUST search the full trees through comparison's rename pairing, with
unchanged copy sources available as native follow does, retaining a
rename or copy whose destination is that path and using its source
path for the parent's history; no pair leaves the path unchanged.

**REQ-revision-walk-follow-merges** (behavior): Following MUST traverse ancestry
without ordinary fixed-path TREESAME pruning, suppress unchanged
comparisons from output, omit merge output unless the selected merge
comparison mode includes it, and propagate a path to each stored parent
by a separate parent comparison, with first-parent restricting traversal
to the first parent rather than being implied by following.

**REQ-revision-walk-follow-state** (behavior): Follow-path propagation MUST apply
native Git's per-commit rename-following path rules: restore a remembered path before
comparing a commit, remember the resulting path for a sole parent, and
at a merge independently compare each parent from the current path
after selected merge comparisons, using fresh native diff defaults
for those propagation comparisons; a later propagation to an already
remembered parent replaces its previous path.

**REQ-revision-walk-follow-native** (behavior): Rename-following membership,
paths and ordering MUST equal the pinned Git oracle's single-path rename-following
log traversal with matching tips, ordering, root and merge-output
choices, subject to the graph and exact exclusion qualifications of
REQ-revision-walk-native and the non-wire inexact rename-similarity
tie-break qualifications of REQ-tree-compare-native and
REQ-conformance-nonwire-heuristics, without replacing this mode by
fixed-path simplification or a single global renamed path.

**REQ-revision-walk-path-default** (behavior): Default path simplification MUST
follow only the first relevant TREESAME parent of a merge when one
exists, following all parents otherwise, subject to first-parent
selection which compares and follows only the first parent; a parent
is relevant exactly when it is itself an excluded tip or is not
reachable from any excluded tip, independently of when exclusion is
read.

> Native Git's parent-relevance test checks whether a commit has already
> been marked excluded at the moment its child is visited, with an
> exception for explicit bottom tips. Here that exception remains,
> but exact exclusion decides every other parent's relevance. For R0
> with children P and Q, E1 on P, E on E1, and M with parents (P,Q),
> let f be 0 at R0, 2 at Q and 1 elsewhere. The committer times of
> R0, P, Q, E1, E and M are
> T+10, T+30, T+35, T+40, T+50 and T+60 respectively.
> Git's walk from M excluding E restricted to path f emits nothing
> because P is still relevant when M is visited; excluding E1 instead
> emits M Q. Here both emit M Q.
> This is a deliberate divergence even with honest timestamps.
> For I with f=0, children A with f=a and B with f=b, and M=(A,B)
> with f=a, all with increasing times, walking M excluding A on path f
> emits nothing both here and in git: excluded tip A remains relevant
> for simplification, though excluded from output.

**REQ-revision-walk-path-density** (behavior): Dense selection, the default, MUST
omit TREESAME commits except those retained by full-history parent
rewriting or show-pulls, where a commit is TREESAME when unchanged
against every relevant parent remaining after simplification, or
against all remaining parents when none is relevant, or against no
tree at a root.

**REQ-revision-walk-path-full** (behavior): Full-history selection MUST follow
every selected parent without the default TREESAME-parent diversion,
retaining dense commits that differ from at least one relevant parent,
or one parent when none is relevant.

**REQ-revision-walk-path-rewrite** (behavior): Requested dense parent rewriting
MUST give each displayed commit the nearest retained ancestor along each
followed parent chain, stopping at an excluded commit, a non-TREESAME
commit or a merge without a unique relevant parent, bypassing other
TREESAME commits through their sole parent or sole relevant parent,
dropping a chain ending at a non-excluded TREESAME root, and removing
duplicate parents in first-occurrence order; first-parent selection
uses the first parent as the bypass candidate.

**REQ-revision-walk-path-sparse-parents** (behavior): Sparse selection MUST display
the followed parents after any simplify-merges replacements, without
further parent bypass or deduplication.

> Under these parent-rewriting rules, retained ancestry is path-selected
> ancestry, not necessarily emitted ancestry: excluded endpoints and
> parents omitted by time or count limits can still be displayed.
> Original graph parents remain distinct from the displayed list.

**REQ-revision-walk-path-rewrite-sequence** (behavior): With parent rewriting and
exclusion, ancestry-path selection, simplify-merges or a non-default
order, the sequence MUST use the chosen order's traversal and tie
rules above on the followed history before displayed-parent
rewriting and commit replacement, omitting removed commits in place.

> In those modes the walk decides its order before rewriting the
> displayed parents. Default order without those modes instead inserts
> newly discovered ancestors into the active committer-date priority
> queue while rewriting each parent chain; REQ-revision-walk-native
> governs that sequence.

**REQ-revision-walk-path-full-rewrite** (behavior): Full history with parent
rewriting MUST additionally retain every merge connecting at least
two relevant parents, even when TREESAME, with its displayed parents
rewritten under the selected density's rule, unless simplify-merges
replaces that merge.

> Without exclusions this keeps every walked merge, matching native
> full-history parent rewriting. With exclusions it keeps the merges
> tying together relevant ancestry, explicit excluded tips included.

**REQ-revision-walk-path-sparse** (behavior): Sparse selection MUST retain every
walked commit remaining after any simplify-merges replacements,
without undoing the default diversion to a TREESAME parent, matching
native sparse traversal with the chosen traversal mode.

**REQ-revision-walk-path-simplify-merges** (behavior): Simplify-merges selection
MUST produce the full-history parent-rewritten graph reduced by the
parent and commit replacement rules below, resolving parents before
children and repeating until every replacement is resolved, then
applying the chosen density rule.

**REQ-revision-walk-path-simplify-order** (behavior): Simplify-merges, including
decoration simplification, MUST use topological order when the walk
otherwise requests default order, preserving a requested date or
author-date order.

**REQ-revision-walk-path-simplify-parents** (behavior): Simplify-merges parent
replacement for a non-excluded commit MUST substitute each considered
parent's own simplification in parent order, remove duplicate ids
retaining the first occurrence, and, when several parents remain,
drop parents that are ancestors of
another parent or roots TREESAME to no tree, except retaining the
first TREESAME parent if those removals would drop every parent to
which the child is TREESAME.

**REQ-revision-walk-path-simplify-collapse** (behavior): After parent replacement,
simplify-merges MUST replace a non-excluded TREESAME commit by its
sole parent, or its sole relevant parent when several remain, unless
show-pulls retains it, leaving all other commits as their own
replacements; under first-parent selection the first parent is the
replacement candidate.

> TREESAME roots disappear from dense output; a surviving merge with
> several relevant parents remains even if TREESAME to all of them.
> For I followed independently by A and B, each changing f to the same
> value, M=(A,B) with that value remains under simplify-merges for path f.
> It is not replaced merely because both comparisons are TREESAME.

**REQ-revision-walk-path-show-pulls** (behavior): Show-pulls selection MUST
additionally retain a merge that default simplification follows
through a parent other than its first, whether because the first is
not TREESAME or because it is TREESAME but irrelevant, and, under
parent rewriting or simplify-merges, a merge that differs from its
first parent and is TREESAME to a later one, including after
simplify-merges reduces its parent list; comparisons use the parents
considered by the selected traversal before rewriting.

> Under Git's pull-retaining merge filter, the merge brings the later
> parent's change into the first parent's line. A merge TREESAME to its
> first parent but different from a later parent did not pull that change;
> one whose first parent is TREESAME but excluded is kept all the
> same, since native Git skips an irrelevant TREESAME parent and then follows
> the next one without marking the merge TREESAME (for example, walking M
> excluding E on path f with P excluded through E gives M Q).
> Full history without parent rewriting keeps its ordinary density
> rule, and first-parent selection does not compare later parents.

**REQ-revision-walk-path-remove-empty** (behavior): Remove-empty selection MUST
cut the outgoing parent edges of a parent whose selected tree is
empty when a compared parent-to-child change consists only of
additions of selected paths, ending further traversal through that
parent as though it were a root without changing its stored graph
data.

> Under remove-empty pruning, paths vanish when walking backward
> across their addition, and history beyond the empty parent is cut.
> The empty parent itself remains subject to density and rewriting;
> it is not an unconditional vertex deletion. Sparse non-merge commits
> have no tree comparison and therefore do not trigger this cut.

**REQ-revision-walk-path-decoration** (behavior): Decoration simplification MUST
apply full history with simplify-merges using supplied commit ids as
non-TREESAME against every parent, other non-root commits as TREESAME
when no pathspec is supplied, and ordinary path comparisons otherwise,
with roots compared against no tree, retaining supplied commits and
the merges needed to connect the surviving history except for roots
omitted by the chosen density rule.

**REQ-revision-walk-path-decoration-input** (invariant): Decoration selection MUST
read no references, using only the supplied commit-id set.

> Native decoration simplification also decorates HEAD. Its oracle
> repository supplies exactly the requested decorations, with HEAD
> unborn or pointing at a supplied id. With a pathspec, the result also
> retains path changes; an undecorated nonempty root can remain because
> root comparison is still against no tree, and a decorated empty root
> is omitted in dense mode.

**REQ-revision-walk-ancestry-path** (behavior): Ancestry-path selection MUST
retain exactly the selected commits that are an anchor or an ancestor
or descendant of an anchor through commits in the selected set,
allowing the anchor endpoint itself outside that set, using the
excluded tips, a symmetric pair's merge bases included, as anchors
when none is supplied, retaining nothing where no excluded tip
exists, with both ancestor and descendant membership decided exactly
rather than by visit-time flag propagation.

> For C followed by I followed by D, and E also on I, the selection
> D excluding E contains only D. Anchor C retains nothing because I is
> outside the selected set; anchor I retains D by its direct edge to I. A
> symmetric pair of unrelated histories with no excluded id has no
> merge base and so no anchor: the walk succeeds empty, where native git
> dies with "no bottom commits" on an unrelated symmetric pair, a listed
> divergence; the options check cannot refuse it, since finding the
> merge bases needs reads.
> Native Git's single-pass parent-marking propagation can miss an ancestor
> when its child was processed before the anchor passed its mark on.
> With equal times, let G be parent of P, P parent of C and T2, C
> parent of T1, X parent of Z, and TA=(T1,Z). With anchor C on starting
> tips TA and T2 excluding X, native git gives TA T1 P C; swapping the
> starting tips gives TA P T1 C. Both omit G. Here G remains selected in
> both cases because C reaches G through selected P, a deliberate
> divergence from git's visit-time marking. Removing exclusion X still
> loses G in git, so the exact-ancestry qualification also applies to
> walks without exclusions.

**REQ-revision-walk-native** (behavior): Membership, displayed parents and
sequence in every mode and order, with or without parent rewriting,
MUST equal the pinned Git oracle's commit-walk traversal for the same ordered tips
and typed walk options, or single-path rename-following traversal under
REQ-revision-walk-follow-native, where followed history is acyclic and native Git's
ancestry marking agrees with ancestry decided exactly, both without
exclusions and, with exclusions, wherever its execution also agrees
with exclusion without a five-step heuristic cutoff and parent relevance decided
exactly with the excluded-tip exception, using non-pruning lower time
bounds by default, subject to the graph's shallow and promised cuts and
the inherited comparison and path-domain differences.

> Rewriting parents can change the sequence as well as the displayed
> parents; REQ-revision-walk-path-rewrite-sequence states when ordering precedes
> rewriting. Where the stated exactness conditions change the answer,
> Git's output is not the expected value: the explicit selection,
> simplification and ordering rules govern.

## Endings and ownership

**REQ-revision-walk-outcomes** (behavior): Running a walk MUST end in a yielded
result sequence and successful completion, invalid walk options, graph
cycle, an error permitted by graph requests, format mismatch, invalid
lookup argument, an error of a required path-selection operation, or a
caller callback error, each only with its defined cause.

**REQ-revision-walk-options-first** (behavior): Invalid walk options MUST fail
before reads and ahead of cancellation.

**REQ-revision-walk-id-first** (behavior): With valid options, supplied tip
commit values MUST be checked for absence, zero id, and hash-format
consistency before cancellation or graph reads.

**REQ-revision-walk-cancel** (behavior): After preceding input checks, starting or
advancing a walk with cancellation raised MUST fail as cancelled before
further reads or callback invocations.

**REQ-revision-walk-read-failure** (behavior): A required
graph read that fails other than an admitted promised-leaf result
MUST fail the walk with its error kind and commit id rather than
supply a truncated successful history.

**REQ-revision-walk-terminal** (invariant): A walk that fails or stops early when a
caller callback returns an error MUST yield no later commit.

**REQ-revision-walk-complete** (behavior): A successful end MUST certify that
every result in the selected, ordered and limited sequence, including
requested boundaries and the promised-cut report, has been yielded.

**REQ-revision-walk-live** (behavior): A default walk with valid inputs MUST complete
successfully when its required graph and path-stage reads succeed or
give admitted promised cuts, required predicates and transformations
return successful answers, their content is finite, the effective graph
among commits read contains no graph cycle and cancellation remains unraised.

**REQ-revision-walk-finite** (behavior): Each walk request MUST finish for finite
reachable history when every required dependency request finishes.

**REQ-revision-walk-release** (behavior): When a walk completes, fails, or stops on
a callback error, it MUST close all internal streams it opened during
traversal.

**REQ-revision-walk-state** (invariant): Each walk MUST
own its traversal state so concurrent walks cannot affect each other's
membership, ordering or endings.

**REQ-revision-walk-accelerators** (invariant):
Every successful commit sequence MUST be identical with and without
transparent graph accelerators.

**REQ-revision-walk-path-acceleration** (invariant): Path-selection acceleration,
including Bloom filters, MUST change only how much is read, never
the successful membership, displayed parents or sequence.

> Native conformance runs the pinned Git oracle's commit walks with commit-graph and
> bitmap acceleration disabled across default, date, author-date and
> topological orders, reversal, first-parent, boundary and symmetric-side
> options, including equal timestamps, timestamp inversions and count
> limits.
