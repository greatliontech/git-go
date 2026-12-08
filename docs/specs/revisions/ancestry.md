# Merge bases and ancestry

Ancestry traversal uses commit graph data (commit parent links and
committer timestamps, with parent-override overlays for shallow boundaries,
grafts, replacements and `commit-graph` acceleration). The answers are
for the visible graph, with shallow commits parentless and absent
promised commits removed under [walking commits](walk.md). The native
baseline is the pinned Git oracle without commit-graph or bitmap acceleration.

## Terminology

**merge base** (term): a common ancestor for which no distinct common
ancestor is its descendant; ancestry includes the commit itself.

## Answers

**REQ-ancestry-inputs** (structural): Each ancestry operation MUST accept
its commit values (whose bound object reader may be wrapped in parent-override
overlays for shallow/graft boundaries or `commit-graph` acceleration, or a
promisor reader for fetch-on-miss) and a cancellation signal as explicit inputs.

**REQ-ancestry-bases** (behavior): The merge bases of two commits MUST be
all their best common ancestors, without duplicates, with an empty
successful result for unrelated histories.

**REQ-ancestry-order** (behavior): Default ordered merge bases MUST be ordered by descending
graph committer time, with equal-time ties broken deterministically
rather than left nondeterministic.

**REQ-ancestry-unordered** (structural): An unordered merge-base request MUST
return the same complete best-common-ancestor set using topology alone,
without applying the ordered result's time and tie policies.

**REQ-ancestry-topology-inputs** (structural): Default is-ancestor, ahead-and-behind
counts, independent selection and unordered merge bases MUST accept a
standalone topology source without tree or timestamp capabilities, with
ordered base requests requiring their selected ordering projections.

**REQ-ancestry-ties** (behavior): Default ordered equal-time bases MUST resolve
ties deterministically from the supplied argument and stored parent order
under REQ-conformance-nonwire-heuristics, rather than depending on hash-map
iteration order or object-id sorting.

**REQ-ancestry-redundant-order** (behavior): Removing redundant candidate
bases MUST filter surviving candidates in discovery order and apply a
final stable descending committer-time sort, preserving equal-time
survivors' relative order.

> Equal-time bases are not simply sorted by argument position: the
> arguments seed discovery, whose parent order decides subsequent
> ties. Swapping equal-time criss-cross tips with opposite parent
> lists can reverse the bases. Distinct-time bases remain newest first.

**REQ-ancestry-single** (behavior): A single-base request MUST return the
first base in the all-bases order or absence, together with whether
the complete list contained more than one base.

**REQ-ancestry-is-ancestor** (behavior): An ancestry check of A against B
MUST return true exactly when A is reachable from B, including A=B
for visible commits, and false as a successful answer otherwise.

**REQ-ancestry-counts** (behavior): Default ahead-and-behind of A relative to B MUST
return the cardinalities of ancestors(A) minus ancestors(B), then
ancestors(B) minus ancestors(A), each set including its tip.

**REQ-ancestry-counts-exact** (invariant): Default ahead-and-behind counts MUST be
independent of timestamp ordering and free of heuristic exclusions.

> Native symmetric ahead-and-behind traversal uses a five-step heuristic
> cutoff that can count a common ancestor on one side when its timestamp
> is newer than a long excluded chain reaching it. Here exact set
> cardinalities govern even then, a deliberate divergence.

**REQ-ancestry-independent** (behavior): Independent selection MUST return
the distinct supplied commits not reachable from another distinct
supplied commit, retaining first-occurrence input order as native
independent selection does without generation numbers.

**REQ-ancestry-independent-empty** (behavior): Independent selection of
an empty input MUST succeed with an empty result.

**REQ-ancestry-many** (behavior): Bases of A against a nonempty sequence
B1 through Bn MUST be the best elements of the intersection of
ancestors(A) with the union of ancestors(B1) through ancestors(Bn),
with ordered requests using the same discovery and redundancy rules as
two-way bases and unordered requests requiring topology alone.

**REQ-ancestry-many-empty** (behavior): Bases of A against an empty
sequence MUST return A alone when visible and an empty result when
A is an absent promised tip cut from the graph.

> This is ordinary multi-argument `merge-base`, not octopus: the
> hypothetical merge of the other tips need not actually exist.

**REQ-ancestry-octopus** (behavior): Octopus bases MUST be all best common
ancestors of every supplied tip, with default ordered output matching
unaccelerated all-bases octopus order: start with the
first tip, then for each subsequent tip concatenate its ordered bases
against each current candidate in candidate order, the new tip as
the first argument and the candidate as the second, and finally
remove duplicates and redundant ancestors while preserving survivor
order.

**REQ-ancestry-octopus-small** (behavior): Octopus bases for zero or one
tip MUST be respectively an empty result or that tip alone when
visible, with an absent promised singleton yielding an empty result.

**REQ-ancestry-shallow-report** (behavior): Each successful ancestry result
MUST carry whether the supplied shallow boundary is nonempty, even
when no member of that boundary was needed to establish the answer.

**REQ-ancestry-shallow** (invariant): Every ancestry
answer MUST use the graph with the edges from each shallow-boundary
commit to its parents cut, including parents whose objects remain
held, without removing the boundary commit.

**REQ-ancestry-graph-only** (invariant): Ancestry
operations MUST read no commit fields beyond graph data (ordered parent
ids and committer timestamp).

**REQ-ancestry-accelerators** (invariant):
An accelerator MUST change no successful ancestry answer, count or
ordered list, including equal-time merge-base order.

**REQ-ancestry-promised** (behavior): Ancestry
operations without fetch-on-miss MUST compute answers after cutting
absent promised commits and their incident edges from the graph,
including promised input tips.

**REQ-ancestry-promised-report** (behavior):
Every ancestry result MUST carry the id of every absent promised
commit left out and each side, started or excluded, on which it was
met, with every input treated as a started side for operations with
no excluded side.

## Endings

**REQ-ancestry-outcomes** (behavior): A graph-only ancestry operation MUST
end in success, format mismatch (or invalid/absent commit input),
graph cycle as defined in [walking commits](walk.md), or an error
permitted for a required parent-graph request, each only with its defined cause.

**REQ-ancestry-cycle** (behavior): A default ancestry operation MUST fail as graph
cycle whenever one exists in the effective graph among the commits it
has read, naming the cycle independently of visit order or
deduplication, after shallow and
promised cuts and without an eager scan of unvisited history.

**REQ-ancestry-input-first** (behavior): Supplied commit values MUST
be checked for absence, zero/unset id and hash-format consistency across
inputs before cancellation or parent-graph access.

**REQ-ancestry-cancel** (behavior): With input errors excluded, an ancestry
request begun with cancellation raised MUST fail as cancelled before
graph access.

**REQ-ancestry-no-skip** (behavior): Failure of a
required graph read, other than an admitted promised cut, MUST fail
the operation with the same error kind and commit id, rather than
return an ancestry answer or partial bases.

**REQ-ancestry-live** (behavior): Valid graph-only ancestry requests MUST
succeed when
the required graph reads succeed or give admitted promised cuts, the
effective graph among commits read contains no graph cycle and
cancellation remains unraised.

**REQ-ancestry-finite** (behavior): Ancestry requests MUST finish on finite
graphs when every required graph request finishes.

**REQ-ancestry-isolation** (invariant): Ancestry
operations MUST keep their traversal state independent of every other
operation using the object source.

> Native conformance compares against the pinned Git oracle's merge-base and
> ahead-and-behind queries with commit-graph and bitmap acceleration
> disabled. Native exit status 1 for no base or false ancestry corresponds
> to a successful empty or false answer here. Fork-point resolution
> through reference history belongs to rebase, not these graph-only
> operations.
