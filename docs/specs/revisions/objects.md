# Walking objects

Object traversal combines a [commit walk](walk.md) with the trees and
blobs its commits reach. Objects come from the supplied
[object source](../object/source.md), interpreted under
[views and links](../object/views.md).

## Terminology

**object walk** (term): a yielded sequence of object ids reached from a
commit walk and optional explicit object roots, with optional
first-reached paths, exclusion strength, a filter and an omitted-object
report.

**missing policy** (term): an object walk's choice for an object the
traversal requires that is absent and not a promised leaf: fail, omit
or report.

**invalid object filter** (term): the error kind caused by an unknown
filter, invalid numeric limit or depth, unknown object type, malformed
combined-filter encoding, or a sparse value resolving successfully to
something other than a single blob, or to a blob without a valid
sparse-checkout specification; failure to evaluate the value is an
expression error instead.

**tree depth** (term): of a tree a traversal reaches, the number of
directory entries followed from the traversal's root tree to reach
it, the root having depth zero.

**tree too deep** (term): the error kind whose cause is that a
traversal would enter a tree whose tree depth exceeds the limit the
traversal was given.

## Reachability and exclusion

**REQ-object-walk-projection-inputs** (structural): Object traversal MUST request
tree associations for the commits whose trees it traverses, independently
of the commit walk's topology and ordering projections, reporting
capability unavailable instead of substituting an empty tree for a
standalone topology source lacking that association.

**REQ-object-walk-inputs** (structural): Core object walk MUST accept the commit
walk's definition and inputs, an object source, optional explicit object
roots (commits, trees, blobs, tags or object ids passed directly by
the caller), the filter, exact or lower-bound exclusion mode, sparse or
full exclusion marking, the missing policy, a typed tree depth limit,
path and omission-report requests, and the cancellation signal as
explicit pure typed inputs, with zero dependency on repository
worktrees or indexes (`1 Repository : 0..N Worktrees`; higher-level
root-gathering and textual filter adapters compose reference-history
roots, worktree-index roots and `sparse:oid` revision resolution above
the core walk).

**REQ-object-walk-history-roots** (behavior): A higher-level helper or caller
gathering history roots MUST collect every non-absent old and new
object id from the supplied reference history sources (from the
repository's reference store and any explicitly supplied linked worktree
reference stores under `1 Repository : 0..N Worktrees`) and pass them as
explicit object roots to the object walk, reading each object and
leaving out with a notice an id no longer held.

**REQ-object-walk-index-roots** (behavior): A higher-level helper or caller
gathering index roots MUST collect every blob an index entry other than
a submodule entry names (with the entry's path and mode) and every
cache-tree node with a recorded id as a tree (with its path) from
explicitly supplied worktree index snapshots (`1 Repository : 0..N Worktrees`)
and pass them as explicit object roots to the object walk, without the
core object walk depending on worktree or index packages.

> Reference-history and index root-gathering helpers supply these
> additional roots above the core walk, optionally scoped to a single
> worktree; pruned reference-history entries are skipped with a
> structured notice rather than failing the walk.

**REQ-object-walk-graph** (invariant): The commit
part of an object walk MUST use graph data only, with trees and tags
read separately for object traversal.

**REQ-object-walk-links** (behavior): Object reachability MUST include each
selected commit, its tree and recursively every tree and blob linked
from it, and each explicit tag root and the object it targets, with
submodule entries contributing no traversal into another repository.

**REQ-object-walk-once** (invariant): An object walk MUST emit an object id at
most once, even when reached at multiple paths or depths.

**REQ-object-walk-lower-bound** (invariant): Ordinary exclusion, with or without
an object accelerator, MUST include every positive reachable object
not reachable from the excluded side, subject to filtering and the
reported promised cuts, permitting additional positive reachable trees
and blobs that the excluded side also reaches, but no unrelated object
and no excluded commit.

> Positive reachability here uses the requested positive traversal and
> its commit limits before subtracting excluded ancestry. Negative
> object reachability includes every excluded commit's tree closure.
> Boundary decorations do not make excluded commits positive roots.

**REQ-object-walk-plain-exclusion** (behavior): Ordinary traversal without an
object accelerator MUST use unaccelerated object-walk nearest
excluded-commit tree marking, subject to exact commit exclusion,
rather than promising subtraction of every older excluded tree.

**REQ-object-walk-exact** (behavior): Requested exact exclusion MUST return
precisely the positive reachable object set minus the full excluded
reachable object set before filtering, including older excluded trees
and blobs, with no timestamp cutoff, with or without acceleration,
bounded by reported promised cuts: absent promised objects and their
unseen descendants contribute to neither reachable set, so a cut on
the excluded side cannot exclude objects known only from the positive
side.

**REQ-object-walk-sparse-marking** (behavior): Sparse exclusion marking MUST
group the root trees of the walk's boundary commits and, recursively,
their subtrees by path, descend a path only while it holds both an
excluded and a non-excluded tree, mark the entries of each excluded
tree it visits excluded, and leave other paths unvisited, so that the
walk keeps REQ-object-walk-lower-bound while possibly holding more trees and
blobs the excluded side also reaches than full marking admits.

**REQ-object-walk-depth** (behavior): Object traversal MUST apply a nonnegative
typed tree depth limit to the trees it descends and fail with tree too
deep, naming the tree, instead of entering a tree whose depth exceeds
that limit, while compatibility translation maps `core.maxTreeDepth` (default
2048) and `pack.useSparse` (default true) into typed object-walk options.

> Sparse marking, enabled by default when compatibility translates
> `pack.useSparse` for revision-selected pack enumeration, skips paths
> whose trees are all excluded; full marking visits excluded trees
> without that path-level shortcut.

> If C0 holds a blob, C1 replaces it, and C2 restores it, unaccelerated
> object traversal of C1..C2 lists C2 and the restored
> tree and blob, despite C1 reaching both through C0. Ordinary exclusion
> permits that answer; exact exclusion returns C2 alone. Native Git has
> no plain-walk exact-exclusion option.

**REQ-object-walk-shallow** (invariant): Object walks
MUST follow no parents of shallow-boundary commits while still
traversing their trees when the filter permits.

**REQ-object-walk-order** (behavior): Without object acceleration, traversal
MUST visit selected commits in the commit walk's order (queuing each
commit's root tree onto the pending object list as the commit is visited),
then drain pending non-commit objects in queued order — explicit object
roots in supplied order followed by queued commit root trees, or
immediately after each commit when in-commit-order traversal is selected —
dereferencing tag targets and recursively visiting stored tree entries
depth-first in entry order.

**REQ-object-walk-path** (behavior): Path-bearing output MUST carry the first
path at which that object is accepted for output, with the empty path
for a commit's root tree and an explicit absence for objects lacking a
path, preserving path bytes rather than git's display quoting and
using the explicit-root paths specified below.

**REQ-object-walk-root-path** (behavior): An explicit object root MUST carry
the expression's path for a tree-path expression (`d` for `HEAD:d`),
an empty path for a tree obtained without a path (`HEAD^{tree}`),
and the supplied name for a named tag root (`vt`), with descendants
extending the root tree's path and commits carrying no path, when
paths are supplied rather than marked unavailable by acceleration.

**REQ-object-walk-paths-required** (behavior): A request requiring paths MUST
use path-bearing traversal rather than an accelerator that cannot
provide the same first accepted paths.

## Filters

**REQ-object-walk-filter-value** (structural): Object filters MUST be reusable
values supplied to the walk, independent of ambient configuration.

**REQ-object-walk-filter-construct** (structural): Filters MUST admit direct
construction of type, size, depth, sparse selection and combinations
without filter strings.

**REQ-object-walk-sparse-direct** (structural): A direct sparse filter MUST accept a blob id
or an explicit sparse selection without a revision-expression round
trip.

**REQ-object-walk-filter-adapters** (structural): The Pack Protocol v2 `filter`
wire-spec codec MUST parse and format protocol filter strings (`blob:none`,
`blob:limit=<n>`, `tree:<d>`, `object:type=<kind>`, `sparse:oid=<value>`,
`combine:<f1>+...+<fn>`) to and from typed object-filter values as a
standalone machine-protocol codec, without making wire strings a
prerequisite for local object walks.

**REQ-object-walk-filter-provider** (structural): A local supplied filter MUST
distinguish emission from descent, with unknown subtree
interest permitting traversal, and retain failure and cancellation.

**REQ-object-walk-filter-unencodable** (behavior): An unencodable local filter
MUST be refused as capability unavailable
before a protocol exchange requiring its wire encoding.

**REQ-object-walk-filter-none** (behavior): With no filter, the walk MUST retain
every object selected by its exclusion mode.

**REQ-object-walk-provided** (behavior): Explicit positive roots MUST bypass
filters by default, including explicitly supplied commit tips, unless
the caller enables the typed filter-provided-objects walk option.

**REQ-object-walk-blob-none** (behavior): A blob-omission filter (encoded on the
Pack Protocol v2 wire as `blob:none`) MUST omit every blob subject to
filtering without requiring its content.

**REQ-object-walk-blob-limit** (behavior): A blob-size filter MUST take a pure
nonnegative integer byte threshold `n` locally and omit blobs whose
uncompressed content size is at least `n` bytes (admitting `0` and
retaining smaller blobs); the Pack Protocol v2 `blob:limit=<n>` wire
codec parses and formats decimal byte counts and accepts binary `k`, `m`
and `g` unit suffixes on wire decode.

**REQ-object-walk-tree-depth** (behavior): A tree-depth filter (encoded on the
Pack Protocol v2 wire as `tree:<d>`) MUST take a nonnegative integer
depth `d` and omit trees and blobs whose minimum encountered depth is at
least `d`, counting a commit's root tree at zero and each tree entry one
deeper, so zero keeps no implicit trees or blobs and one keeps only root
trees.

**REQ-object-walk-depth-revisit** (behavior): An object first encountered too
deeply MUST remain eligible for a later shallower occurrence, without
re-emitting an object already accepted.

> Native `tree:2` can print the same tree again when first encountered
> as a subtree and later as a root. The once-per-id contract
> deliberately deduplicates those rows; later shallow traversal finds
> descendants that were previously too deep.

**REQ-object-walk-type** (behavior): An object-type filter (encoded on the Pack
Protocol v2 wire as `object:type=tag|commit|tree|blob`) MUST take a
typed object kind and emit only that kind among filtered objects while
following other kinds as needed to reach it.

**REQ-object-walk-sparse** (behavior): A sparse-blob filter (encoded on the Pack
Protocol v2 wire as `sparse:oid=<value>`) MUST read its patterns from
the resolved pattern blob, parse them through the caller-supplied
path-pattern parser capability (failing preflight with capability
unavailable per REQ-architecture-provider-preflight when absent), and
retain all trees and commits but only blobs accepted at some reached path
by Git's non-cone sparse-checkout pattern semantics, including negation
and directory inheritance.

**REQ-object-walk-sparse-expression** (behavior): When decoding a Pack Protocol v2
`sparse:oid=<value>` wire filter string, Tier 1 `revision` MUST evaluate its
operand through an explicit caller-supplied [revision expression](expressions.md)
resolver callback (supplied in Tier 3 by `syntax/revparse`, with direct
storage-format hex blob ids resolved natively when no expression resolver is
supplied) with the blob disambiguation hint, the caller's form restriction and
the same supplied dependencies, preserving expression error kinds, including
revision form refused and missing revision dependency.

**REQ-object-walk-sparse-direct-evaluation** (behavior): A directly supplied sparse
blob id MUST be read through its supplied object source with blob-type and
pattern validation, while an explicit sparse selection uses its selected
path-selection capability without a blob or expression evaluation, retaining
the applicable source, selection, provider and cancellation failures.

**REQ-object-walk-sparse-direct-evidence** (behavior): Conformance MUST exercise direct
sparse blob ids without expression dependencies and explicit sparse selections
without any pattern blob, comparing equivalent selections with the Pack
Protocol v2 wire codec and retaining failures without falling back to an
ambient sparse file.

> A Pack Protocol v2 `sparse:oid=<value>` wire string is client-supplied
> input: its expression has exactly the same form restrictions as a bare
> expression, including nested forms. `sparse:oid=HEAD:sp` needs
> permission for a tree path; `sparse:oid=:sp` needs permission for an
> index path and an index.

**REQ-object-walk-sparse-source** (invariant): A sparse object filter MUST NOT
read a host path or worktree sparse-checkout file in place of its
supplied pattern blob.

**REQ-object-walk-combine** (behavior): A combined object filter (encoded on the
Pack Protocol v2 wire as `combine:<f1>+...+<fn>` with percent-encoded
subfilter strings) MUST take an ordered sequence of typed subfilters and
reproduce Git's event-wise combined-filter acceptance on traversal
events, requiring every subfilter to accept an event with its own seen
and skipped-subtree history.

> This is native event-wise combination, not an independently computed
> intersection of final per-filter object sets. A subfilter that
> already marked a tree seen can prevent a later shallower occurrence
> from being accepted by the combination. The lower-bound promise is
> qualified by the requested filter's acceptance, including this rule.

**REQ-object-walk-filter-native** (behavior): On held readable objects, native
filter acceptance MUST equal the pinned Git oracle's object-walk filtering
(`rev-list --objects --filter=...`), with
the specified roots, traversal and filter values, deduplicating output
ids as required above.

## Omitted and absent objects

**REQ-object-walk-omitted** (behavior): When the caller enables the typed
omission-report walk option, the walk MUST return the final set of
omitted object ids that native Git's object-filter omission tracking
(`--filter-print-omitted`) records for the same filter events, each id once, with ids subsequently
accepted removed from that report as the filter dictates.

**REQ-object-walk-omitted-type** (behavior): The type filter MUST report no
omitted ids, as native `object:type=` does even when it suppresses
objects; a combination reports the union of its subfilters' reports.

> The omitted report is not a universal enumeration of every unseen
> object. Native type filtering does not collect omissions. Depth
> filtering with omission reporting explores held omitted subtrees
> to enumerate their known descendants; without it those subtrees can
> be pruned.

**REQ-object-walk-promised** (behavior, refines REQ-promisor-walk): Tree and blob
traversal without fetch-on-miss reaching an absent promised id MUST
treat it as a leaf left out of the yielded object sequence, appearing
only in the reports, without an implicit fetch or an absence failure.

**REQ-object-walk-promised-report** (behavior): An absent promised tree or blob
encountered by the walk MUST appear by id in its promised-leaf report
regardless of whether omission reporting was requested, identified as
promised rather than claimed as a read object, with any requested
omission report following the filter's reporting rules using only
available type, path, depth or size evidence.

**REQ-object-walk-promised-unknown** (behavior): When available evidence cannot
decide a filter for an absent promised object, the walk MUST report
that id as an unclassified promised leaf, not invent its size,
contents or descendants.

**REQ-object-walk-missing-policy** (structural): An object walk MUST take a
missing policy, fail by default, applying to every absent non-promised
object the traversal requires, roots included, once the object's id is
known.

**REQ-object-walk-missing-omit** (behavior): Under omit or report, an absent
non-promised tree, blob or tag MUST be left out of the yielded object
sequence as a leaf whose links are unknown, without an implicit fetch
and without failing the walk.

**REQ-object-walk-missing-commit** (behavior): Under omit or report, an absent
non-promised commit reached as a tip or parent MUST be a cut of the
commit walk, reported like a promised cut.

**REQ-object-walk-missing-report** (behavior): Under report, the walk MUST
yield with its successful end a report naming each absent object once,
with the first path at which it was reached where a path is known and
the type the referring entry or link expected, or that no type is
known for a root.

**REQ-object-walk-commit-error** (behavior): A missing
non-promised or unreadable commit required by the commit walk MUST
fail the object walk under the commit-walk contract, retaining its error
kind and id, unless REQ-object-walk-missing-commit admits the absence.

> The typed missing policies fail, omit and report correspond to native
> missing-object handling modes (failing on non-promised missing objects,
> omitting missing leaves silently, or recording each missing id with its
> reached path and expected object kind as structured report data), while
> promised leaves remain governed by REQ-object-walk-promised. Every policy other
> than fail disables fetch-on-miss.

**REQ-object-walk-commit-promised** (behavior):
An object walk MUST preserve its commit walk's promised cuts and
started/excluded report alongside its object-traversal promised leaves.

> A filter can avoid a read altogether, such as blob:none avoiding
> blob content; this is not permission to turn a failed required read
> into success. Fetch-on-miss, when explicitly supplied by repository
> composition, keeps that repository operation's fetching contract.

## Accelerators and endings

**REQ-object-walk-accelerator** (structural): Object traversal MUST accept an
object-reachability accelerator, including directory bitmap data,
as an optional input rather than a requirement of the object source.

**REQ-object-walk-accelerator-paths** (behavior): An object accelerator that
supplies no paths MUST mark paths unavailable rather than invent them.

**REQ-object-walk-accelerator-graph** (invariant): Object acceleration MUST
preserve the commit walk's exact commit membership, preserving the commit
walk's sequence when an explicit commit ordering or reversal is requested and
otherwise permitting target-position commit emission.

**REQ-object-walk-accelerator-correspondence** (invariant): A reachability
shortcut MUST establish target association, roots, filters and traversal cuts
for the selected trust mode before suppressing ordinary reads, cross-checking
authoritative objects when verified trust is selected.

**REQ-object-walk-accelerator-damage** (behavior): Absent or undecodable
accelerator data MUST cause fallback to ordinary traversal or a
truthful corrupt or storage failure error, never unchecked omissions.

**REQ-object-walk-outcomes** (behavior): Running an object walk MUST end with a
yielded result sequence and successful completion, or one of these error
kinds: invalid object filter, invalid walk options, invalid comparison
options, graph cycle, invalid pathspec, attribute rules unavailable,
capability unavailable, invalid expression, unknown revision, ambiguous id,
revision form refused, missing revision dependency, invalid name, unresolvable,
does not exist, missing, promised, corrupt, malformed, unexpected object type,
tree too deep, outside root, format mismatch, invalid lookup argument,
invalid prefix, stale, collision detected, length out of range, storage
failure, cancelled, or a caller callback error.

**REQ-object-walk-truthful** (invariant): An object walk MUST NOT report an
error unless its defined cause or reporting condition is present,
subject to input precedence and promised-leaf handling.

**REQ-object-walk-filter-first** (behavior): Invalid filter syntax or value
MUST fail before traversal and ahead of cancellation, except failures
requiring expression evaluation or a sparse-pattern blob read;
sparse-expression syntax, form and dependency checks still precede
cancellation under the expression contract, while required reads
occur only after cancellation checks.

**REQ-object-walk-cancel** (behavior): A request begun with cancellation raised
MUST fail as cancelled before further reads or output after input
errors owed ahead of cancellation have been excluded.

**REQ-object-walk-read-errors** (behavior): A required non-commit traversal
read or interpretation that fails, other than an admitted promised
leaf or an absence the missing policy admits, MUST fail the walk with
its error kind and object id: missing
for absent non-promised objects, unexpected object type for a read
yielding a type other than expected, malformed for unreadable content
of the expected type, and the source's kind for other read failures,
with no rows derived from a tree whose entries fail decoding.

**REQ-object-walk-complete** (behavior): A successful end MUST certify that
the walk has yielded its complete permitted result, its final
promised-leaf report and any requested final omitted report.

**REQ-object-walk-terminal** (invariant): An object walk that fails or stops
early when a caller callback returns an error MUST yield no later
object.

**REQ-object-walk-live** (behavior): Valid object-walk requests MUST succeed
when all required reads succeed with readable expected types or
admitted promised leaves, the underlying commit walk completes
successfully, required filters and transformations return successful
answers, and cancellation remains unraised.

**REQ-object-walk-finite** (behavior): Each request MUST finish for finite
reachable objects when every required dependency request finishes.

**REQ-object-walk-release** (behavior): When an object walk completes, fails, or
stops on a callback error, it MUST close all internal streams it opened
during traversal.

**REQ-object-walk-state** (invariant): An object walk
MUST own its traversal and filter state independently of concurrent
walks and reused filter values.

> Native conformance compares object walks against the pinned Git oracle's object
> enumeration in the conformance contract's oracle environment
> (REQ-conformance-env-accelerators) with matching roots, exclusions,
> filter specifications, provided-object filtering and omission reporting,
> and with bitmap acceleration disabled. Missing-object probes disable
> lazy fetching and compare promisor tree/blob leaf behavior. Exact mode
> is checked against complete positive and negative reachability sets, not
> native limited exclusion.
>
> Deliberate divergences: `tree:2` output is deduplicated by id even
> when native git repeats a tree; exact exclusion subtracts the full
> visible excluded closure, unlike native plain-walk exclusion.
