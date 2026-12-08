# Blame and describe

These read-only questions compose [line differences](../trees/lines.md),
[tree comparison](../trees/compare.md), [walks](../revisions/walk.md),
[ancestry](../revisions/ancestry.md), [object views](../object/views.md)
and the supplied [reference view](../references/store.md).
Pure bare-store line-origin attribution (`revision/blame`) and commit/blob
reference description (`revision/describe`) live as separate single-mechanism
packages in Tier 1 over narrow object, reference, and pattern capabilities,
while `blame.*` configuration/ignore-revs file loading and live worktree
dirty/broken wrappers live in Tier 3 (`porcelain/blame`, `porcelain/describe`).
The native baseline is the pinned Git oracle without graph or bitmap acceleration.
Options arrive resolved under
[configuration](../repository/configuration.md).
Results are structured attribution and description values, with no
terminal or porcelain text rendering.

## Terms

**blame range** (term): a nonempty contiguous interval of selected
final-file lines attributed to one origin, carrying commit id (or
synthetic uncommitted worktree origin), original path, original and
final zero-based line starts, line count, group boundary, parentless
root flag, history-cutoff boundary flag, ignored and unblamable flags
and optional previous commit and path provenance.

**invalid blame options** (term): the error kind caused by an unknown
mode, invalid threshold, malformed or unresolved line selector,
inconsistent reverse endpoints or invalid parent-override list bytes.

**blame path unavailable** (term): the error kind caused by the starting
path being absent or not a blob-bearing file or symbolic link.

**description** (term): a structured result carrying the matched
reference and tag/display name (when a reference matched), tag-name
mismatch flag, peeled commit id, commit distance, suffix object id and
unique abbreviated id (or abbreviated-id fallback), dirty and broken
worktree flags, canonical `<tag>-<distance>-g<abbrev>` (or exact-name /
fallback) identifier string, and candidate-search metadata; blob
description additionally carries its introducing commit, tree path and
`<commit-identifier>:<path>` string.

**invalid describe options** (term): the error kind caused by an unknown
name mode, negative candidate count, invalid abbreviation choice,
long form with zero abbreviation, or a query of an inadmissible type.

**cannot describe** (term): the error kind caused by no eligible names,
no exact match when exact-only is selected, or no reachable eligible
candidate without id fallback; its data distinguishes these causes and
whether reachable lightweight tags were excluded by the name mode,
or a blob query having no starting commit or no reachable occurrence.

## Blame inputs and selection

**REQ-blame-inputs** (structural, refines REQ-config-core): Blame MUST accept
a starting commit and tree path, an object source, shallow and
promised-history settings, resolved line and attribution options,
attribute and function-pattern values, revision exclusions, optional
ignored ids, and cancellation without requiring a worktree.

**REQ-blame-options** (structural): Typed blame options MUST offer line
selectors (line-number intervals, regex anchors, diff-driver function
selectors and relative line offsets), diff algorithm selection,
ignore-all-whitespace mode, whole-file rename following, intra-file move
detection and score threshold, cross-file copy search scopes and score
threshold, first-parent restriction, a committer-time `since` cutoff,
reverse attribution endpoints and an ignored-revisions set.

**REQ-blame-defaults** (behavior): Default blame MUST select every line,
myers, significant whitespace, whole-file rename following, no move or
copy detection, all parents, no `since` cutoff, no ignored revisions and
backward attribution.

**REQ-blame-start-content** (behavior): Blame MUST obtain the starting
path through object-view path lookup and split its blob into diff lines,
retaining original bytes and incomplete final-line status.

**REQ-blame-path-error** (behavior): A missing starting path or a directory
or submodule there MUST fail as blame path unavailable with commit,
path and observed kind, without entering a submodule repository.

**REQ-blame-ranges** (behavior): Typed line-selector resolution MUST
support 1-based line-number endpoints, omitted start/end defaults,
forward and start-reset POSIX BRE regular-expression anchors, signed
relative line-count end offsets, and forward and start-reset diff-driver
function-header selectors against the starting file, using the
[POSIX engine](../contracts/regex.md) in BRE in the supplied locale (`C`
by default) and the supplied diff driver's function recognizer, with
subsequent selectors continuing after the previous range unless
start-reset is selected, under native Git's clipping and refusal rules.

**REQ-blame-selection-union** (invariant): Resolved overlapping or repeated
ranges MUST select their union, with each selected line attributed
exactly once and no unselected line emitted on successful completion.

**REQ-blame-coordinates** (behavior): Structured blame ranges MUST report
zero-based original and final line coordinates and line counts,
including reverse blame's starting-file coordinates.

**REQ-blame-exclusions** (behavior): Excluded ancestry and shallow cuts
MUST stop further passing at their boundary commits while retaining
those commits as possible owners, using exact exclusion and reporting
promised cuts under the graph and walk contracts.

**REQ-blame-since** (behavior): A `since` cutoff MUST stop backward blame
from passing beyond a commit whose graph committer time is below the
cutoff (marking that commit and its excluded ancestry as boundaries while
keeping the cut commit as an owner where ordinary walk time pruning would
drop it), and prune time-cut commits and their ancestry from reverse
blame's child discovery (while first-parent reverse blame retains the full
first-parent child chain and marks commits in that time-cut ancestry as
boundaries).

**REQ-blame-revision-list** (behavior): Parent-override list parsing MUST
decode commit-and-parents lines into a commit-to-parents override map
(with later records replacing earlier records for the same commit)
composable with an overridden-parent object view (`REQ-walk-grafts`),
replacing stored parent links during attribution without opening a named
host file inside blame.

## Attribution

**REQ-blame-line-seam** (structural): Passing blame between two contents
MUST use the line-algorithm seam and its complete-answer validation,
with the blame comparison profile and whitespace identities supplied
explicitly rather than rendered patch bytes parsed back into edits.

**REQ-blame-pass** (behavior): Backward attribution MUST reproduce git's
parent-order passing: find same-path parent origins before renamed
origins, transfer the whole range set on an equal blob, avoid duplicate
parent blobs, pass unchanged lines, then ignored-revision matches,
then enabled moves and copies, leaving remaining lines at the commit.

**REQ-blame-renames** (behavior): Whole-file following MUST use
comparison's native rename pairing with blame's source/destination
selection, carrying each selected parent's old path and blob into the
next line comparison rather than looking up the final path in that
parent.

**REQ-blame-first-parent** (behavior): First-parent blame MUST restrict
parent-origin discovery and attribution to the first stored parent,
including rename, move and copy passes against that parent.

**REQ-blame-move-score** (behavior): Move detection MUST score candidate
final-file spans by their Unicode letter and digit count, accepting
spans whose score is at least the supplied threshold (default 20) and
selecting the highest-scoring non-overlapping moved blocks
deterministically.

**REQ-blame-copy-strength** (behavior): Copy detection MUST imply move
detection and offer three typed copy-search scopes: modified parent
files only, modified parent files plus unmodified parent files when the
blamed file has no same-path origin in that parent (having been created
or renamed there), and all files in the parent tree at every commit.

**REQ-blame-copy-score** (behavior): Copy detection MUST use the same
alphanumeric score with default threshold 40, selecting the
highest-scoring candidate parent file block deterministically
independently of whole-file rename similarity.

**REQ-blame-ignore** (behavior): Ignored revisions MUST first pass
ordinary unchanged lines and then align remaining changed lines through
an optional ignored-line matcher (defaulting to monotonic normalized
n-gram similarity alignment with high-confidence nearest-line fallback),
preserving reassigned lines as ignored and lines not assignable to a
parent as unblamable at the ignored commit rather than dropping them or
inventing a parent attribution.

**REQ-blame-reverse** (behavior): Reverse blame MUST attribute each
selected line of the supplied start commit to its last surviving
revision toward the supplied end, using git's reverse child order,
rename following and first-parent restrictions, rather than reversing
the output of ordinary blame.

**REQ-blame-boundaries** (behavior): Structured range flags MUST
distinguish parentless root commits from excluded-history, shallow and
time-cutoff boundary commits, always retaining the full attributed
commit id.

**REQ-blame-stream** (behavior): Blame MUST yield structured attribution
ranges incrementally as commits resolve, retaining group boundaries,
origin commit and path, previous commit/path provenance and
root/boundary/ignored/unblamable flags without buffering the entire
file's attribution before the first yield.

**REQ-blame-native** (behavior): For unambiguous attribution under
equivalent admitted history and typed options, attributed ranges MUST
agree with the pinned Git oracle in commit id, original path,
coordinates, group boundaries, previous provenance and boundary flags,
while non-wire heuristic tie-breaking in diff alignment, move/copy
selection, ignored-revision fuzzy matching and incremental stream order
may differ per REQ-conformance-nonwire-heuristics.

> A caller-supplied diff algorithm promises valid attribution through
> its line matches, not Git-identical ownership. Structured attribution
> records carry raw commit ids, paths, line coordinates and ignored or
> unblamable flags directly without terminal formatting, date/identity
> rendering or line-mark prefixes.

**REQ-blame-uncommitted** (behavior): Worktree blame composition MUST
place supplied file-tree content, converted inbound for comparison,
in front of the recorded starting history as a synthetic uncommitted
origin, retaining that origin distinctly from a stored commit id.

**REQ-blame-config** (behavior, refines REQ-config-core): Compatibility
translation MUST translate `blame.ignoreRevsFile` and applicable
semantic diff algorithm and rename settings into pure typed blame
options, with explicit typed options overriding configuration and
display-only `blame.*` presentation keys ignored.

**REQ-blame-ignore-files** (behavior): Compatibility translation MUST read supplied
ignore-file sources in configured then explicit order using Git's
skip-list grammar, clear earlier file-derived ids on an empty filename,
and resolve explicit ignored revisions without treating a failed read
or invalid id as an empty ignored set.

## Describe names

**REQ-describe-inputs** (structural, refines REQ-config-core): Describe MUST take
a supplied commit or blob object value, an object reader
(with optional object prefix resolver for unique abbreviation), an
explicit starting commit for blob discovery, caller-selected
reference view or inventory, typed reference-match scope (annotated tags
only, all tags, or all references under `refs/`), include and exclude
glob patterns, candidate limit, first-parent toggle, always-long-format
toggle, exact-match-only toggle, abbreviated-id fallback toggle,
resolved abbreviation length, optional worktree dirty/broken inspection
options, shallow and promised-history settings and cancellation as pure
typed values.

**REQ-describe-names** (behavior): Name selection MUST default to annotated
tags under `refs/tags/`, offer all tags and all references under
`refs/`, exclude the root references outside `refs/` such as `HEAD`
from enumeration, and peel through tag
objects to identify commit candidates without treating a lightweight
tag reference as an annotated tag object.

**REQ-describe-patterns** (behavior): Included and excluded patterns MUST
use case-sensitive wildmatch without pathname mode on names stripped
of `refs/tags/`, or `refs/heads/` and `refs/remotes/` in all-reference
mode, requiring any include when includes exist and no exclude match,
with other reference namespaces excluded when patterns are supplied
unless custom reference namespaces are explicitly enabled (in which
case other `refs/*` namespaces match on names stripped of `refs/`).

**REQ-describe-same-commit** (behavior): Multiple names for one peeled commit
MUST select annotated over lightweight over other references, then
newest tagger date between annotated names, retaining the first in
unsigned-byte reference order on equal dates or other equal priority.

**REQ-describe-display-name** (behavior): An annotated candidate MUST retain
both its reference spelling and embedded tag name, render the latter
with `tags/` in all-reference mode, and report a mismatch as data;
other names render without `refs/tags/` or, in all mode, `refs/`.

**REQ-describe-exact** (behavior): An eligible name on the queried commit
MUST win before walking, with distance zero; absent that name, exact
mode, equivalent to candidate limit zero, fails as cannot describe
even when id fallback was requested.

## Describe search

**REQ-describe-candidates** (behavior): Search MUST default to ten candidates
and admit any non-negative candidate limit, with zero selecting
exact-match-only mode and compatibility integer translation clamping
negative values to zero.

**REQ-describe-walk** (behavior): Discovery MUST traverse reachable commits
from the queried commit in descending graph committer-time order (breaking
ties by insertion order and following only the first parent when first-parent
mode is selected), expanding parents in stored order and propagating
candidate-ancestry marks through unbounded bitsets.

**REQ-describe-depth** (behavior): Each discovered eligible candidate MUST
compute its exact commit distance as the number of commits reachable from
the queried commit under the active parent-selection mode outside that
candidate's own reachable ancestry, retaining its discovery ordinal as the
tie-breaker.

**REQ-describe-search-stop** (behavior): Candidate discovery MUST stop
admitting new candidates once the candidate limit or reachable eligible-name
count is reached, or once the remaining discovery frontier is empty and the
current commit already lies within every discovered candidate's ancestry.

**REQ-describe-winner** (behavior): Search MUST choose the discovered
candidate with the least exact commit distance, breaking equal-distance ties
by discovery ordinal.

**REQ-describe-depth-finish** (behavior): Distance completion MUST finish
exploring any remaining frontier commits outside the intersection of
discovered candidates' ancestries under the same parent-selection mode as
discovery (honoring first-parent mode consistently), stopping once every
remaining frontier commit lies within every discovered candidate's ancestry.

**REQ-describe-search-data** (behavior): A structured description result MUST
report discovered candidates with their exact distances and discovery order,
the selected commit distance, visited-commit count and any candidate-limit
stopping commit as typed fields without emitting diagnostic text, agreeing
with the pinned Git oracle on unambiguous queries while permitting exact
distance, unbounded candidate limits and consistent first-parent completion
under REQ-conformance-nonwire-heuristics.

> Distance is the exact number of reachable commits in tag..query under the
> active parent-selection mode, not the shortest parent-edge path.
> Tagger date ranks names on one commit, not candidates on different
> commits. A nearer lightweight tag can beat a farther annotated one.

**REQ-describe-fallback** (behavior): Search finding no eligible reachable
candidate MUST return the queried commit's unique abbreviation alone
when fallback is enabled, otherwise cannot describe with its reason.

**REQ-describe-abbreviation** (behavior): Abbreviation MUST use supplied
`core.abbrev` resolution and the object prefix resolver with the native
unique-length rules used by patch rendering, extending for collisions,
while explicit zero suppresses an ordinary named result's suffix.

**REQ-describe-render** (wire): Alongside structured reference, tag, commit
distance, full-id and abbreviated-id fields, Describe MUST compute the
canonical identifier string: the display name alone for an exact match
unless always-long format or tag-name mismatch applies, otherwise
`<name>-<distance>-g<abbreviation>` when a nonzero abbreviation length
is selected (using the queried commit id for a nonexact match and an
annotated tag's immediate target id for its exact-match long suffix, as
Git does for nested tags), or `<abbreviation>` alone on id-only
fallback.

**REQ-describe-config** (behavior, refines REQ-config-core): Compatibility translation
MUST obtain abbreviation defaults from `core.abbrev`, not a
`describe.abbrev` setting, with explicit values taking precedence.

**REQ-describe-worktree** (behavior): Worktree-aware Describe composition MUST
describe the supplied current commit, record dirty and broken booleans
on the structured description result, and append the supplied dirty
suffix when tracked index or file state is dirty or the supplied broken
suffix when status inquiry fails and broken handling is enabled,
retaining the status failure as structured data rather than suppressing
errors from Describe itself; default suffixes are `-dirty` and
`-broken`.

**REQ-describe-worktree-read-only** (invariant): Worktree-aware Describe
composition MUST leave the index and its fingerprints unchanged, using
status without the index refresh native describe can perform.

**REQ-describe-unsupported** (behavior): Blob description MUST compose the
blob discovery rule below, rather than apply the ordinary nearest-ancestor
search directly to blob queries, and reject combining dirty or broken
worktree inspection with a blob query as invalid describe options.

**REQ-describe-blob** (behavior): Blob description MUST walk the supplied
starting commit's history in Git's reversed default commit order and
search trees with objects visited in commit order, choose the first
encountered occurrence of that blob with its first tree-walk path,
describe that commit with the selected Describe options, return both the
structured commit description and introducing path, and format the
canonical blob identifier as `<commit-identifier>:<path>`, failing as
cannot describe if no occurrence is found.

**REQ-describe-blob-head** (behavior): Compatibility blob description MUST
resolve `HEAD` as its explicit search tip when none was supplied,
refusing an unborn `HEAD` as cannot describe, without searching every
reference or choosing the blob's latest path after a rename.

> Blob discovery visits commits in reversed default walk order and tree
> entries in commit order; it reports the first encounter in that
> traversal order, not a timestamp-independent origin proof.

## Endings and guarantees

**REQ-blame-read-only** (invariant): Blame MUST change no repository,
index or file-tree state and perform no implicit fetch or cache write.

**REQ-describe-read-only** (invariant): Describe MUST change no repository
state and consult no reference outside its supplied view or inventory.

**REQ-blame-endings** (behavior): Beginning or stepping blame MUST end in
a range, successful end, invalid blame options, blame path unavailable,
outside root, cancelled, or an error of required object, graph, rule,
conversion, comparison or line-algorithm operations, each only with
its defined cause and original dependency data.

**REQ-describe-endings** (behavior): Describe MUST end in a description,
invalid describe options, cannot describe, cancelled, or an error of
required reference, object, graph, walk, tree search, peeling or prefix
lookup, each only with its defined cause and original dependency data.

**REQ-blame-precedence** (behavior): Blame MUST reject initially invalid
options, paths and absent or uninitialized supplied commit values first,
then already-raised cancellation before reads, retaining range-resolution
failures requiring file content until that content has been read.

**REQ-describe-precedence** (behavior): Describe MUST reject invalid options and
absent or uninitialized supplied commit or blob values first,
then already-raised cancellation before dependency reads.

**REQ-blame-terminal** (invariant): A failed or completed blame stream
MUST retain its terminal ending without later ranges, with partial
ranges never presented as a complete attribution.

**REQ-blame-release** (behavior): Ending or releasing blame MUST release
owned streams and per-call resources, with use after release misuse.

**REQ-describe-release** (behavior): Every describe ending MUST release its
owned streams and search resources.

**REQ-blame-live** (behavior): Blame MUST complete when its options and
selected path are valid, required reads and algorithms succeed on
finite inputs and cancellation remains unraised, with empty content
successfully producing no ranges.

**REQ-describe-live** (behavior): Describe MUST succeed when options are
valid, dependencies succeed, an eligible result or fallback exists and
cancellation remains unraised.

**REQ-blame-finite** (behavior): Each blame request MUST end for finite
history and content when dependencies answer or cancellation stops it.

**REQ-describe-finite** (behavior): Describe MUST end for finite history and
name inventories when dependencies answer or cancellation stops it.

> These are read-only operations; changing-state guarantees do not
> apply. A promised cut remains reported alongside any answer, never
> silently certifies complete repository history. The ordinary oracle
> excludes missing promised data and inherits the graph's
> qualifications.
> Blame oracles compare structured attribution across intra-file moves,
> all three copy-search scopes, whitespace-ignoring comparison,
> line-range and function selectors, ignored revisions, reverse
> attribution and first-parent walks over edits, renames, merges and
> incomplete final lines, while permitting heuristic tie-breaking and
> incremental stream-order differences per REQ-conformance-nonwire-heuristics.
> Describe oracles vary equal lightweight names, annotated priority,
> equal and unequal tagger dates, merge distances, candidate exhaustion,
> glob patterns, abbreviation lengths, id fallback and exact-match mode,
> comparing canonical identifiers on unambiguous queries while permitting
> clean exact-distance and first-parent search accounting per
> REQ-conformance-nonwire-heuristics.
