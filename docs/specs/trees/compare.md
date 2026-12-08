# Comparing trees

A tree comparison (materialized or streaming) operates directly on tree domain
objects (either root may be absent for an empty tree) without requiring a
separate object store parameter, navigating child subtrees lazily through tree
entries and using synchronous target object-id equality to skip identical
subtrees in $O(1)$ without child I/O. Its ids use
[object identity](../object/identity.md); its paths use
[tree paths](../worktree/filesystem.md). Path selection is specified in
[pathspecs](pathspec.md). [Patches](patches.md) give tree and content
differences a patch representation.

This document specifies the supplied Git comparison and detection
profiles and [movement interpretation](detection.md). Structural tree
comparison matches the pinned Git oracle's `diff-tree` output exactly,
while heuristic rename, copy, and rewrite-breaking passes satisfy the
domain scoring, tie-breaking, and limit contracts below.

## Terminology

**tree comparison** (term): the operation given old and new tree roots
(either root may be absent for an empty tree), options and a cancellation
signal that yields tree differences.

**tree difference** (term): a path and its old and new sides, each
either absent or a mode value and object id, together with a typed
difference status; a rename or copy additionally has distinct old and
new paths and a similarity score in the Git scheme, with underlying
entry and detection provenance retained when known and explicitly
unavailable when not supplied.

**invalid comparison options** (term): the error kind caused by an
unknown comparison shape or detection mode, a score outside 0..60000,
a negative diff rename limit, a basename factor outside 0..100, or merge
source restrictions combined with copy detection or rewrite breaking;
also a required copy-source inventory not supplied to the stage, an
unknown status value in a status filter, more than one content search
kind, a regular expression flag with the changed-line search, a
whole-set search with the object search, a negative depth bound or a
depth bound with a wildcard pathspec, or an absent rotation path under
the strict choice; also a supplied detection answer with unknown
occurrences, conflicting consumption or invalid score data, or a
negative detection bound.

**difference status** (term): the typed status classification of a tree
difference after detection: added (`A`), deleted (`D`), modified (`M`),
type-changed (`T`), renamed (`R`), copied (`C`), broken modification
carrying a retained rewrite score (`B`), unmerged (`U`), and unknown
(`X`) for a pair without a change.

**content search** (term): a selection over detected differences by
occurrence counts of a needle, by changed lines matching an
expression, or by object ids, with an optional whole-set choice.

**rename score** (term): an integer from 0 through 60000 estimating
shared content; 60000 denotes an exact match, and a similarity
percentage is the score multiplied by 100 and divided by 60000,
rounded down.

## Successful comparison

**REQ-tree-compare-profile-scope** (structural): Git-specific mode normalization,
entry pairing, path admission, scoring passes, candidate caps and output
order in this document MUST apply to the supplied Git comparison profile.

**REQ-tree-compare-typed-source** (structural): The Git comparison profile MUST
accept tree domain objects and typed entry sources directly,
selecting its pairing and equality rules before comparison rather than
requiring callers to serialize trees or reconstruct native pairing from
an already-filtered literal comparison result.

**REQ-tree-compare-provenance** (invariant): A computed Git tree difference MUST
retain the original entry names and supplied modes behind its interpreted
sides, including multiple differences derived from one file/directory
replacement.

**REQ-tree-compare-source** (structural, refines REQ-object-source-typed-acquisition): A tree
comparison MUST accept tree values backed by any object source
meeting the source contract.

**REQ-tree-compare-input-values** (invariant): A tree comparison MUST depend
only on its supplied roots, source answers, options, pathspec,
attribute answers, optional copy-source inventory, orderfile contents
and explicitly supplied policies and cancellation signal, never on
process configuration or environment.

**REQ-tree-compare-no-tree** (behavior): An absent root tree
MUST act as an empty tree without any object read.

> An absent tree root is an explicit empty tree. A present tree
> entry holding the zero ID is distinct from an absent side.

**REQ-tree-compare-side** (behavior): Each present side MUST contain the
entry's object id and its interpreted mode: `100644`, `100755`,
`120000`, `040000` or `160000` for regular file, executable file,
symbolic link, directory or submodule respectively, using the entry
kind defined by REQ-object-view-tree-mode.

**REQ-tree-compare-added** (behavior): An entry present only on the new side
MUST yield an added difference.

**REQ-tree-compare-deleted** (behavior): An entry present only on the old side
MUST yield a deleted difference.

**REQ-tree-compare-modified** (behavior): Entries paired at one path with the
same interpreted type and different ids or interpreted modes MUST
yield a modified difference, regular and executable files counting
as one type for this classification.

**REQ-tree-compare-type** (behavior): Entries paired at one path with different
interpreted types MUST yield a type-changed difference, except for
directory/non-directory replacements handled by REQ-tree-compare-replacement.

**REQ-tree-compare-unchanged** (behavior): Entries with equal ids and equal
interpreted modes MUST yield no difference.

> Regular to executable is a mode modification (`M`), not `T`, despite
> the two entry kinds. Stored `100664` and `100644` compare equal.

**REQ-tree-compare-files-shape** (behavior): The files-only recursive shape
MUST expand changed directories and yield only non-directory entries,
as `git diff-tree -r --raw` does.

**REQ-tree-compare-top-shape** (behavior): The top-level shape MUST compare
only root entries, including directories, without reading descendants,
as `git diff-tree --raw` without `-r` does.

**REQ-tree-compare-directories-shape** (behavior): The recursive shape listing
directories MUST yield changed directory entries before their changed
descendants, as `git diff-tree -r -t --raw` does.

**REQ-tree-compare-replacement** (behavior): A directory/non-directory
replacement MUST be represented as separate deletion and addition,
expanding the directory side and retaining its own entry according to
the selected shape, never as one type-changed difference.

**REQ-tree-compare-order** (behavior): For canonically ordered input trees,
differences before detection MUST follow git's tree traversal order:
unsigned-byte name comparison with a directory name compared as if
suffixed by `/`, descending into a directory at its position.

**REQ-tree-compare-noncanonical-order** (behavior): For trees with duplicate
names or noncanonical stored order, comparison MUST pair entries by
a two-cursor merge in stored order: compare the current entries with
git's directory-suffixed name comparison, advance both on equality or
only the lesser otherwise, and drain either remaining sequence,
without sorting or deduplicating entries, subject to pathspec selection
and any selector-declared early sibling stop under REQ-pathspec-tree-early-stop.

**REQ-tree-compare-equal-subtrees** (invariant): A tree comparison MUST NOT
read entries of either root when both supplied root trees are
absent or have equal object ids, or resolve a child directory entry's target
object when its synchronous target object ids and directory modes are equal on
both sides.

**REQ-tree-compare-raw-reads** (invariant): Comparison without content-based
detection MUST NOT read non-tree objects or follow submodule ids.

**REQ-tree-compare-path-selection** (behavior): A comparison with a pathspec
MUST select stored entries by pathspec tree-entry interest for its
shape before rewrite, rename and copy detection, so a source outside
that selection cannot pair with an included destination; top-level
uses nonrecursive interest, both expanded shapes recursive interest,
and only the directory-listing shapes retain interesting directory
rows, including leading directories that do not directly match.

## Detection inputs and results

**REQ-tree-compare-selection-provider** (structural): Direct comparison stages
MUST admit supplied selection predicates over difference data, occurrence
matchers for count comparison and line predicates for changed-line
selection.

**REQ-tree-compare-selection-adapter** (structural): Git pickaxe syntax MUST
translate to those stages with an
explicit matching provider, exact compatibility selecting native-libc.

**REQ-tree-compare-selection-failure** (behavior): Stages MUST preserve predicate
errors and cancellation without requiring a regex provider for a directly
supplied predicate.

**REQ-tree-compare-selection-capability** (behavior): A boolean-only provider MUST
be refused as
capability unavailable for occurrence counting, which requires range capability.

**REQ-tree-compare-detection-default** (behavior): Detection MUST default to
off at this level, independently of `diff.renames`.

**REQ-tree-compare-stage** (structural): Rename and copy detection MUST be
available as a stage over comparison data with the original side
entries needed by the selected copy strength supplied as data.

**REQ-tree-compare-custom-detection** (structural): Comparison composition MUST
admit the detection-policy seam independently of the supplied Git scorer
and pairer, retaining its evidence without claiming Git-identical pairings
for an alternative policy.

**REQ-tree-compare-copy-inventory** (structural): Harder copy detection MUST
accept a complete inventory of selected old-side entries for the
comparison shape: root entries including directories for top-level,
expanded non-directories for files-only, and expanded entries including
directories for recursive directory listing, including entries within
identical subtrees only in expanded shapes, without comparison reading
identical subtrees to rediscover them.

**REQ-tree-compare-source-order** (behavior): Detection's source inventory MUST
interleave unchanged sources with deleted and modified sources in the
native tree walk's emission order for the selected shape and pathspec,
preserving this order through candidate registration rather than
appending unchanged entries after differences.

> Ordinary differences cannot enumerate unchanged copy sources.
> Obtaining a complete inventory is a separate tree listing; its reads
> are not comparison reads. This distinction preserves the unchanged
> subtree contract while making `-C -C` expressible without guessing
> that an unavailable source does not exist.

**REQ-tree-compare-pair-data** (behavior): A detected rename or copy MUST
carry its source's old path and side, destination's new path and side,
and the unrounded rename score.

**REQ-tree-compare-copy-strength** (behavior): Ordinary copy detection MUST
consider deleted entries and old sides of modified entries as sources,
while harder detection additionally considers unchanged old entries,
as `-C` and `-C -C` or `--find-copies-harder` respectively do.

**REQ-tree-compare-pair-consumption** (invariant): Pairing MUST consume a
destination at most once, with source reuse allowed only for copies
or the source's retained same-path modification.

**REQ-tree-compare-result-classification** (behavior): Detection MUST classify
source reuse as git does: a retained source gives copies; for a deleted
source used by several destinations, all but its last output pairing
are copies and its last is a rename.

**REQ-tree-compare-detection-order** (behavior): The stage MUST preserve git's
output positions, replacing paired additions at their destination
positions, removing consumed deletions and retaining unrelated
differences in order.

**REQ-tree-compare-order-stage** (behavior): An optional ordering stage after
detection MUST stably rank differences by the first matching pattern
in the supplied orderfile contents, unmatched differences last, using
the destination path for renames and copies and the sole path for
other differences; orderfile patterns are nonempty LF-separated lines
not beginning with `#`, matched by case-sensitive wildmatch without
the pathname flag against the path or any ancestor obtained by
removing trailing components.

**REQ-tree-compare-order-values** (structural): Ordering and status selection
MUST accept directly constructed rank and change-kind selections, with
supplied stable rank keys available without orderfile patterns or status
letter strings and equal ranks retaining the incoming order.

> Ordering's oracle is `git diff-tree --raw -O<orderfile>` with the
> same shapes and detection options. The stage takes the contents as
> data; reading a host orderfile belongs to its caller.

## Scores and passes

**REQ-tree-compare-threshold** (behavior): Default Git detection options MUST
supply a similarity minimum of 30000, while an explicit minimum of zero
means literal zero (`-M0%`), a score equal to the minimum is accepted, and
a minimum of 60000 requests only the exact pass.

> `-M<n>` and `-C<n>` use the same minimum. Porcelain translates native
> percentages or fractions to scores: `-M5` is 50%, `-M05` is 5%, and
> `--find-renames=50%` is `-M50%`.

**REQ-tree-compare-pass-order** (behavior): Detection MUST select exact pairs
first, basename pairs second when eligible, and remaining similarity
pairs last, without replacing an earlier accepted pair with a later
higher-scoring one.

**REQ-tree-compare-exact** (behavior): The exact pass MUST pair identical ids
with score 60000, permitting regular/executable mode differences but
requiring equal interpreted modes when either side is not regular or
executable.

**REQ-tree-compare-exact-ties** (behavior): Exact alternatives MUST search
eligible identical-id sources in source registration order, ranking an
unused source by one point and an equal basename by one point, retaining
the first highest rank and stopping once rank two is reached.

**REQ-tree-compare-empty-sources** (behavior): Empty-blob sources and
destinations MUST be eligible by default in diff configuration and
excluded when the caller enables empty-blob exclusion
(`--no-rename-empty`), or whenever merge configuration is used.

**REQ-tree-compare-basename-enabled** (behavior): The basename pass MUST run
only when copies are off, the minimum is below 60000 and no rewrite
pair was registered as broken during candidate registration,
irrespective of whether breaking was asked for or produced a pair
whose empty source was excluded by empty-blob exclusion (`--no-rename-empty`).

**REQ-tree-compare-basename-minimum** (behavior): The basename minimum MUST
be computed in exact integer arithmetic as `T + floor(F * (60000 - T) / 100)`,
where `T` is the similarity minimum (with negative values defaulting to
30000 and 0 meaning literal zero) and `F` is the supplied integer factor
in `0..100`, defaulting to 50.

> With the default minimum (30000) and factor (50), the basename minimum
> is 45000 (75%). For `F=29` and `T=6000`, exact integer arithmetic yields
> `6000 + floor(29 * 54000 / 100) = 21660`.

**REQ-tree-compare-basename-pairs** (behavior): In diff configuration the
basename pass MUST consider, in source order, only basenames unique
among remaining sources and among remaining destinations, accepting
their pair when it reaches the basename minimum.

**REQ-tree-compare-similarity-types** (behavior): Inexact pairing MUST consider
only regular and executable files; symbolic links, directories and
submodules have only exact matches.

**REQ-tree-compare-score-chunks** (behavior): Content scoring MUST use a
hashed chunk spectrum where chunks end at LF or 64 counted bytes,
whichever comes first, with a final short chunk included; text omits CR
directly before LF, while binary content counts it.

**REQ-tree-compare-score-window** (behavior): The content window contributing
to a spectrum MUST cover the entire blob content without truncating lengths
at 32 bits, while the score denominator retains the full object sizes.

**REQ-tree-compare-score-binary** (behavior): The text/binary classification
for scoring MUST use the supplied per-path diff attribute or driver
classification when present, otherwise a NUL in the first 8000 bytes
means binary; absent attribute rules select that built-in test.

**REQ-tree-compare-attribute-failure** (behavior): Supplied attribute rules
failing to answer a binary-classification request MUST fail detection
with attribute rules unavailable, carrying the path and underlying
cause rather than falling back to the built-in test.

**REQ-tree-compare-chunk-hash** (behavior): Each chunk MUST map
deterministically to a 64-bit hash key derived solely from its counted
bytes, so identical chunks always map to the same spectrum entry.

**REQ-tree-compare-spectrum-count** (behavior): Each spectrum entry MUST
count the total counted bytes of all chunks sharing its hash key,
aggregating collisions by summing byte counts rather than comparing raw
chunk bytes after hashing.

**REQ-tree-compare-shared-count** (behavior): `src_copied` MUST be the sum,
over spectrum entries, of the smaller source and destination byte counts.

**REQ-tree-compare-added-count** (behavior): `literal_added` MUST be the sum,
over spectrum entries, of the positive destination-minus-source byte counts.

**REQ-tree-compare-score-value** (behavior): An inexact rename score MUST be
`floor(src_copied * 60000 / max(old_size, new_size))`, or zero for an
empty destination, with sizes measured in original content bytes.

> `literal_added` contributes to rewrite breaking, not directly to the
> rename numerator. CRLF omission does not reduce the denominator.

**REQ-tree-compare-similarity-rank** (behavior): Similarity selection MUST
evaluate all eligible source-destination pairs whose score reaches the
similarity minimum and rank candidates by descending score, then
equal-basename preference (`1` over `0`), then destination input order,
then source input order.

**REQ-tree-compare-similarity-ties** (behavior): Ranked similarity candidates
MUST be assigned greedily in that total order, first assigning unused
sources for renames and then, when copy detection is enabled, allowing
source reuse for remaining unpaired destinations.

> Source and destination input order is the comparison's native order,
> not a secondary lexicographic sort.

## Rewrite breaking

**REQ-tree-compare-break-defaults** (behavior): Rewrite breaking MUST default
to off, with default break options supplying break score 30000 and retained
rewrite score minimum 36000 (`-B50%/60%`) while explicit zero scores mean
literal zero (`-B0%/0%`).

**REQ-tree-compare-break-eligibility** (behavior): Breaking MUST apply only
to same-path pairs whose sides both represent blobs, breaking a
regular/non-regular transition outright with deletion score `60000`,
leaving equal ids intact, and otherwise considering only nonempty sources
for which the larger content size is at least 400 bytes.

**REQ-tree-compare-break-decision** (behavior): An eligible content pair MUST
break when its deletion score exceeds the break minimum or its total
edit score reaches that minimum, using these clamped byte and score
quantities:
`copied = min(src_copied, source_size)`,
`added = min(literal_added, max(0, new_size - copied))`,
`removed = source_size - copied`,
deletion score `floor(60000 * removed / source_size)`,
and edit score `floor(60000 * (removed + added) / max_size)`.

**REQ-tree-compare-break-pairing** (behavior): Broken halves MUST participate
as deletion and addition candidates, with a source whose deletion
score is below the retained rewrite minimum treated as already used
by its same-path entry during rename selection.

**REQ-tree-compare-break-rejoin** (behavior): Broken halves not paired
elsewhere MUST rejoin as their same-path difference, carrying their
deletion score only when it reaches the retained rewrite minimum.

> This yields native `M100` for an unpaired complete rewrite rather
> than an enduring delete/add pair. The break and retained rewrite
> thresholds are distinct; the latter defaults to 60%, not the older
> 80% described in some historical Git documentation.

## Limits, merge configuration and reads

**REQ-tree-compare-limit-defaults** (behavior): The rename limit MUST default
to 1000 in diff configuration, where zero means unlimited, and 7000
in merge configuration, where every supplied value of zero or less
also selects 7000.

**REQ-tree-compare-limit** (behavior): After the early passes and native source
culling, the exhaustive pass MUST be skipped when a positive limit
`L` has `sources * destinations > L * L`, except for the harder-copy
fallback in REQ-tree-compare-limit-harder.

**REQ-tree-compare-limit-harder** (behavior): When harder copies exceed the
limit but removing unchanged sources fits it, detection MUST run the
exhaustive pass without unchanged sources, preserving earlier exact
pairs, as git's degradation from `-C -C` to `-C` does.

**REQ-tree-compare-limit-report** (behavior): A completed detection result
MUST report whether exhaustive detection was skipped or harder copies
were degraded, with the source and destination counts and git's
suggested limit `max(sources, destinations)` when exceeded.

> Exceeding the limit is a result fact, not an error or a warning
> printed by the library. Git prints a warning and retains early pairs.

**REQ-tree-compare-merge-config** (behavior): Merge configuration MUST apply
the same detection stage with merge's supplied relevant-source set,
removed-directory relevance map and known-pair evidence, using directory
rename majority voting to disambiguate non-unique basenames and cull
location-only sources once their removed ancestor directories have a
strict majority destination, with merge's nonpositive-limit default and
exclusion of empty blobs.

> Whole-directory rename decisions belong to merge. Relevant sources
> are not a prefilter of the exact pass: native extended detection
> applies relevance and directory evidence at its later culling and
> basename steps. Diff's pairs need not equal merge's pairs.

**REQ-tree-compare-size-first** (invariant): For an inexact candidate pair
whose content has not already been needed, detection MUST obtain
both blob sizes before opening either blob's content stream.

**REQ-tree-compare-content-scope** (invariant): Detection MUST read blob
content only for an eligible, size-admissible inexact candidate in a
pass that runs, or for an eligible rewrite-breaking comparison;
an inexact candidate is size-admissible exactly when
`max_size * (60000 - minimum) >= abs(old_size - new_size) * 60000`,
using the applicable pass's minimum.

> An id-only exact pass needs no blob reads. A blob rejected in one
> pairing can still be read for another eligible pairing. Source read
> failures remain failures here, rather than a similarity of zero.

## Selecting differences

Selection stages run over detected differences and keep comparison
order among the differences they retain, matching `git diff-tree -r`
with the corresponding selection options.

**REQ-tree-compare-selection-order** (behavior): After rewrite breaking, rename
and copy detection and the rejoining of broken halves, the stages MUST
run in the order content search, orderfile ordering, rotation, status
assignment and status filter, each over the previous stage's output.

**REQ-tree-compare-status** (behavior): Status assignment MUST classify each
retained difference with its typed difference status: renamed (`R`) and
copied (`C`) for detection pairs, added (`A`) and deleted (`D`) for
one-sided differences, type-changed (`T`) for a type change, modified
(`M`) for a same-path pair with different ids or modes, broken (`B`) in
place of modified (`M`) when matching a status filter on a same-path
modification carrying a retained rewrite score, unmerged (`U`) for an
unmerged pair, and unknown (`X`) for a pair whose sides are equal.

**REQ-tree-compare-status-filter** (behavior): A typed status filter MUST
retain a difference exactly when its filter status matches the configured
included and excluded status sets—requiring membership in the included set
and absence from the excluded set when the included set is nonempty, or
absence from the excluded set across all valid statuses when the included
set is empty and the excluded set is nonempty—while validation refuses any
unknown status value in either set as invalid comparison options.

**REQ-tree-compare-status-filter-all** (behavior): A status filter with
all-or-none mode enabled MUST retain every difference when at least one
difference matches its status sets and none otherwise.

**REQ-tree-compare-search-inputs** (structural): A content search MUST take one
of a needle with a fixed or regular-expression choice, a changed-line
expression, or a set of object ids, together with the whole-set
choice, a case-folding choice, the force-text choice and the enabled
text conversions, refusing more than one kind, a regular-expression
choice with the changed-line kind, and the whole-set choice with the
object kind as invalid comparison options.

**REQ-tree-compare-search-content** (behavior): A content search MUST read each
present side after its enabled text conversion, skip an unmerged pair,
and skip a same-path pair with equal ids and equal modes unless the
two sides select different text conversions.

**REQ-tree-compare-search-occurrences** (behavior): The needle search MUST
retain a difference exactly when the number of non-overlapping
occurrences of the needle differs between the old and new content, an
absent side counting zero, occurrences counted left to right with each
next search starting after the previous match's end, counting on the
new side stopping once it exceeds the old count, and binary content
searched like text.

**REQ-tree-compare-search-needle** (behavior): A fixed needle MUST match bytes
exactly, or with ASCII case folding when case folding is selected,
except that a needle holding a byte of 0x80 or above with case folding
is matched as a quoted BRE in case-insensitive newline mode; a regular
expression needle compiles through the [POSIX engine](../contracts/regex.md)
as ERE in newline mode with optional case
folding, an empty match advancing one byte, and a match after the
first not treated as a line start.

**REQ-tree-compare-search-lines** (behavior): The changed-line search MUST
compute the line difference of the two sides with the comparison's
context, inter-hunk context and no whitespace flags, and retain the
difference exactly when a removed or added line's bytes after its
indicator match the expression compiled as ERE in newline mode with
optional case folding.

**REQ-tree-compare-search-binary** (behavior): The changed-line search MUST skip
a pair with a side that lines.md classifies binary unless force-text
is selected or that side has an enabled text conversion, while the
needle search never skips for binary content.

**REQ-tree-compare-search-object** (behavior): The object search MUST retain a
difference exactly when a present side's id is in the supplied set,
with the comparison shape listing directory rows so that tree ids are
searched.

**REQ-tree-compare-search-all** (behavior): Under the whole-set choice a search
MUST retain every difference when any difference matches and none
otherwise.

**REQ-tree-compare-rotation** (behavior): Rotation MUST find the first
difference whose new path equals the supplied path, or under the
non-strict choice whose new path is greater in unsigned-byte order,
and move the differences before it to the end, or drop them under the
skip choice, leaving the sequence unchanged when no difference
qualifies and failing as invalid comparison options under the strict
choice.

**REQ-tree-compare-relative-selection** (behavior): A relative prefix MUST drop,
as each entry is compared, every difference whose full path does not
begin with the prefix bytes, before detection can pair it, so that
renames into the prefix from outside it appear as additions.

**REQ-tree-compare-depth** (behavior): A supplied depth bound MUST descend at
most that many directory levels below each pathspec item's matched entry, or
below the root when no pathspec is given, unbounded when unset, refusing a
negative bound or a wildcard pathspec as invalid comparison options and
applying only to tree-to-tree comparison.

> With `foo/bar/baz`, `--max-depth=0 -- foo` yields `foo`,
> `--max-depth=1 -- foo` yields `foo/bar` and `--max-depth=1 --
> foo/bar` yields `foo/bar/baz`, as `git diff-tree` does.

## How operations end

**REQ-tree-compare-success** (behavior): A comparison that completes MUST have
yielded the complete ordered differences and its final detection report,
including an empty result for equal trees.

**REQ-tree-compare-outcomes** (behavior): Running comparison or the detection or
selection stages MUST end in success, invalid comparison options,
detection limit exceeded, malformed, unexpected
object type, outside root, attribute rules unavailable, invalid pattern,
cancelled, an error from a required source read,
an error of a selected text conversion, an error permitted by pathspec
matching, or a caller callback error, each only when its defined cause
is present.

**REQ-tree-compare-read-failure** (behavior): A required object read that fails
MUST fail the comparison with that error's kind and object-id data.

**REQ-tree-compare-malformed** (behavior, refines REQ-object-view-tree-stream): A tree
whose entries fail reading MUST fail comparison as malformed without
yielding differences derived from any entry of that malformed tree.

**REQ-tree-compare-expected-type** (behavior): A successful read yielding a
non-tree where a tree is required, or a non-blob where scoring needs
a blob, MUST fail comparison with unexpected object type.

**REQ-tree-compare-unusable-path** (behavior): An entry contributing to a
yielded difference or used as a detection candidate MUST fail
comparison with outside root if its name is empty, contains `/`, is
`.` or `..`, or otherwise fails to be one tree-path component,
without normalising the name into another path.

> Tree syntax accepts names such as `..` and `a/b`; comparison cannot
> return them as components. Native raw diff can print such names,
> but a stored name `a/b` is not two entries selected by `-- a`.
> This is a deliberate path-domain difference, not an expansion of
> malformed tree syntax. Unchanged entries not used as candidates
> are not subject to this check.

**REQ-tree-compare-failed-stream** (invariant): A comparison that fails or stops
early on a callback error MUST NOT later yield another difference or a
successful completion.

**REQ-tree-compare-release** (behavior): When a comparison completes, fails, or
stops on a callback error, it MUST close all internal streams it opened
during comparison.

**REQ-tree-compare-error-kinds** (behavior): Invalid comparison options and
unexpected object type MUST be distinguishable from one another and from
all inherited error kinds, including detection limit exceeded, malformed
and attribute rules unavailable.

> Earlier yielded differences remain data on failure, not a complete
> comparison.

## When success is owed

**REQ-tree-compare-live** (behavior): Comparison and detection MUST succeed
when options and supplied paths are valid, all required reads and
attribute requests succeed with the expected types and decodable
content, required capabilities are present, selected depth and detection
bounds admit the required work, required supplied functions return valid answers, and
cancellation stays unraised; absent or malformed objects
outside the permitted read set do not defeat this obligation.

**REQ-tree-compare-ends** (behavior): Each comparison or detection request
MUST end after finitely many steps when each required source and
attribute request ends and the supplied trees and inventories are
finite.

## Errors owed ahead of others

**REQ-tree-compare-options-first** (behavior): Invalid options or descriptors
knowable at admission MUST fail before reads or stream output, ahead of
initial cancellation, with dynamically discovered provider-answer
failures instead judged at their validation point before affected results
are yielded, not retroactively required to precede source access.

**REQ-tree-compare-format-first** (behavior, refines REQ-object-id-format-mismatch):
With valid options, two present root trees of different
hash formats MUST fail with format mismatch before cancellation or object reads.

**REQ-tree-compare-absent-first** (behavior, refines REQ-object-id-absent-lookup):
With valid options and no format mismatch, a present root tree
holding a zero or format-invalid object id MUST fail with invalid lookup
argument ahead of cancellation.

**REQ-tree-compare-cancel-first** (behavior): A comparison or stream request
begun with cancellation raised, after input failures owed ahead of it
are excluded, MUST fail as cancelled before reading any objects.

## Interoperation

**REQ-tree-compare-native** (behavior): For inputs whose selected entry names
are tree-path components, whose objects have the expected types,
whose tree entries decode and whose required reads succeed, structural
comparison shapes, modes, object ids, paths, ordering, rotation, status
filtering, pickaxe selection and exact-id pairings MUST equal the pinned
Git oracle's `diff-tree` results, while heuristic inexact rename, copy
and rewrite-breaking passes satisfy the scoring, threshold, consumption
and ordering contracts above.

> The oracle is `git diff-tree --raw --no-abbrev <old> <new>` with
> no recursion flags, `-r`, or `-r -t`, and the selected `-M`,
> `--find-renames=<n>`, `-C`, `--find-copies-harder`, `-B`,
> `--diff-filter`, `-S`, `-G`, `--find-object`, `--pickaxe-all`,
> `--pickaxe-regex`, `--rotate-to`, `--skip-to`, `--relative` and
> `--max-depth` options.
> An empty tree represents no tree. `git diff --raw --no-abbrev`
> between tree ids is also usable with explicit rename options; no
> `--stat` output participates. Merge's oracle is the corresponding
> extended detection invoked with the same merge context, not an
> unrestricted diff.
>
> Borderline probes use equal-size 64-byte or LF-terminated chunks,
> change half, and bracket with `-M49%` and `-M51%`. Further probes
> vary repeated chunks, CRLF, binary classification, competing
> same-basename paths, tied ranks, and actual versus merely requested
> rewrite breaking.
