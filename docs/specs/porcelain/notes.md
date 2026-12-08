# Object notes

Pure notes-tree encoding, hexadecimal fanout layout, untouched-subtree
rebuilding on write, non-note entry retention, and keyed three-way notes
merging live in Tier 1 (`object/notes`, consumed directly by bare-store callers
and `transport/fastimport`), while reference selection (`core.notesRef`,
`notes.rewrite.*`), commit/ref workflows, and conflicted `.git/NOTES_MERGE_*`
worktree lifecycle live in Tier 3 (`porcelain/notes`). Notes operations
compose [operations](../contracts/operations.md),
[object views](../object/views.md) (trees, blobs, and commits),
[builders](../object/builders.md),
[stores](../object/store.md) (object persistence),
[repository batches](../repository/assembly.md),
[references](../references/store.md),
[ancestry](../revisions/ancestry.md), [tree merging](../merge/trees.md)
and [content merging](../merge/content.md), with conflicted worktree merges
using [operation state](../merge/worktree.md) and its
[native projection](../merge/state-files.md).
Common porcelain admission and result rules are [porcelain](compositions.md)'s.
The native baseline is the pinned Git oracle.

## Values and selection

**notes reference** (term): the selected reference holding an
annotation tree or its commit history, ordinarily refs/notes/commits.

**notes tree** (term): a tree interpreted as annotated-object ids
mapped to note blobs through hexadecimal fanout paths, together with
all entries not interpreted as notes.

**note** (term): arbitrary blob bytes attached to an object id, without
altering that object; an empty blob differs from absence.

**notes merge** (term): a three-way merge keyed by annotated object
id for notes and by path for non-note entries, with conflict data and
a result independent of the input trees' fanout layouts.

**notes merge strategy** (term): manual, ours, theirs, union or
cat_sort_uniq, selecting the resolver for a note changed differently
on both sides, rather than a whole-tree merge strategy.

**REQ-notes-inputs** (structural): Notes operations MUST receive their
object source, selected references, repository (or narrow object store
and reference store/batch capabilities) where changing,
worktree `.git/NOTES_MERGE_*` state files and `.git/NOTES_MERGE_WORKTREE`
resolution-file tree for installed merges,
target object inputs, caller-supplied message inputs, identities and times,
merge inputs, resolved configuration, finite waits and cancellation
as explicit values rather than reading ambient state.

**REQ-notes-composition** (invariant, refines REQ-porcelain-composition): Notes
porcelain MUST compose this document's own notes-format rules with
the object, reference and merge contracts, introducing no further
storage or safety mechanism; the notes-tree format is owned here
under the settled requirement for git's storage exactly, rather than
borrowed from the generic tree format.

**REQ-notes-reference** (behavior): Compatibility selection MUST use an
explicit notes-reference option before supplied `GIT_NOTES_REF` before
`core.notesRef` before `refs/notes/commits`, expanding an explicit name
beginning `notes/` with `refs/` and any other non-`refs/notes/` spelling
with `refs/notes/`, while configuration and environment values are full
reference names.

**REQ-notes-write-scope** (behavior): Changing notes MUST refuse a
selected reference outside refs/notes/ as porcelain precondition
failed, without applying that restriction to read-only inspection.

**REQ-notes-read-root** (behavior): Reading a notes reference MUST use
its resolved tree or commit's tree, with absence giving an empty
notes tree, retaining source type and decoding errors rather than
treating a broken reference or unreadable tree as empty.

**REQ-notes-write-parent** (behavior): An ordinary edit MUST use the
observed notes commit as its sole parent, or no parent for an absent
reference, with merge parents governed by REQ-notes-merge-message and a
direct tree target refused as unexpected object type when a commit
parent is required.

## Interpreting and rebuilding trees

**REQ-notes-decode** (behavior): Note interpretation MUST recognize a
regular-file entry whose name completes the full hexadecimal object
id after zero or more two-hex-digit directory components, descending
only through two-hex-digit tree entries, admitting either hex case
on read and retaining every other entry as a non-note with its path,
mode and id.

**REQ-notes-duplicates** (behavior): Duplicate annotations reached in
native load order MUST combine with the notes concatenation rule,
retaining read failures instead of silently discarding unreadable
content.

**REQ-notes-layout** (behavior): Rebuilding a notes tree MUST emit valid Git
notes tree paths using lowercase hexadecimal names and regular mode 100644 for
rewritten note entries, selecting fanout depth via the active fanout policy
while reusing untouched unloaded fanout subtrees and preserving non-note
entries before passing rebuilt levels to the ordinary tree builder.

**REQ-notes-fanout** (behavior): Default fanout selection MUST choose a
nonnegative fanout depth strictly below the object-id byte width that stays flat
(`0`) for fewer than 256 notes whenever no untouched subtrees are preserved,
advances by one two-hex-digit directory level per factor of 256 (`1` at
256..65535 notes, `2` at 65536..16777215 notes, etc.), preserves existing
untouched subtree depth only while untouched subtrees remain and at least 16
loaded notes and untouched subtrees exist in total, collapses back toward `0`
when collections shrink below that floor, and delegates to an explicit
caller-supplied fanout policy when configured.

**REQ-notes-fanout-path** (behavior): A note emitted with fanout f MUST
use f leading two-digit directory components and its remaining
hexadecimal suffix, giving 2/38 then 2/2/36 for SHA-1 and 2/62 then
2/2/60 for SHA-256, never consuming the whole id as directories.

**REQ-notes-subtree-reuse** (behavior): Lazy notes operations and tree
rebuilding MUST retain untouched unloaded fanout subtrees at the selected
fanout depth without reading their entries whenever neither a loaded note nor a
non-note collides with that subtree's prefix, unpacking only subtrees whose
prefix is accessed, modified, merged with changes, or incompatible with the
selected fanout depth.

> Default fanout scales cleanly by note count (`< 256` flat `0/40` or `0/64`,
> `256..65535` depth 1 `2/38` or `2/62`, `65536+` depth 2 `2/2/36` or `2/2/60`),
> preserves untouched lazy subtrees without reading them when their depth
> matches the active policy, and allows callers to supply a custom fanout policy.
> Probe: one and two notes write flat paths; 300 independently hashed
> objects write 2/38 paths.

**REQ-notes-nonnotes** (behavior): An ordinary edit MUST preserve
non-note entries through tree building, including opaque non-fanout
subtrees, with a generated note taking precedence at an identical
path as native writing does and builder admission failures retaining
invalid object rather than constructing an invalid tree.

**REQ-notes-key-identity** (invariant): Moving a note between fanout paths
MUST leave its annotated-object identity unchanged, never creating
two merge keys for the same object solely because layouts differ.

## Inspection and edits

**REQ-notes-inspection** (behavior): Read operations MUST return exact note
blob bytes or absent-note data for a target object, ordered (note id,
annotated object id) records in ascending annotated-id order (or the single
requested pair), and the resolved full notes reference name, all without
writes.

**REQ-notes-operands** (behavior): Adding, appending, reading and
single-target removal MUST default an omitted target object to resolved
`HEAD`, listing without a target object returns all annotations, and
single-pair copying defaults an omitted destination to `HEAD`, resolving
annotated objects without requiring them to be commits.

**REQ-notes-message-input** (behavior): Message preparation MUST consume
ordered caller-supplied message items consisting of literal byte sequences
or existing blob object-id references, rejecting non-blobs for reuse,
with no interactive editor invocation, implicit file reads or
standard-input reads.

**REQ-notes-separator** (behavior): Message concatenation MUST insert
the selected separator before a new item when accumulated bytes are
nonempty, default LF, with explicit separator omission inserting nothing
and a nonempty custom separator gaining LF unless it already ends in LF.

**REQ-notes-stripspace** (behavior): Unless explicitly disabled, message
cleanup MUST remove trailing ASCII whitespace, collapse blank-line
runs, remove leading and trailing blank lines and terminate nonempty
final lines with LF after each literal-bytes message item over the whole
accumulated message, leaving reused blob items uncleaned unless cleanup
is explicitly enabled for them.

**REQ-notes-add** (behavior): Adding a note MUST refuse an existing note as
porcelain precondition failed unless force overwrite is selected, and
otherwise install the prepared note bytes.

**REQ-notes-append** (behavior): Appending to a note MUST retain the
existing note bytes, insert the selected separator when both old and
prepared new content are nonempty and append the prepared bytes,
creating a note when absent, without re-cleaning the existing note bytes.

**REQ-notes-empty** (behavior): Prepared empty content MUST remove the
annotation unless allow-empty is selected, which stores an empty
blob, with absent removal leaving the reference unchanged.

**REQ-notes-copy** (behavior): Single-pair copying MUST install the source
note id at the destination without deleting the source, refusing a
missing source note or occupied destination as porcelain precondition
failed unless force overwrite permits replacement of the destination.

**REQ-notes-copy-input** (behavior): Batch copying MUST accept an ordered
list of typed (source, destination) object-id or revision pairs, resolve every
operand before publication, apply pairs in input order and commit once
per selected reference, returning occupied-destination refusals and
applied edits as structured per-pair outcomes even when another pair is
refused, with an unresolvable operand failing the operation without any
commit.

**REQ-notes-copy-missing** (behavior): Batch copying a missing source note
MUST succeed without an edit when the destination also lacks a note,
retain the occupied-destination refusal without force overwrite, and
remove an existing destination note when force overwrite is selected.

**REQ-notes-remove** (behavior): Removing notes MUST delete annotations for
the supplied target objects in input order, report missing notes as
porcelain precondition failed unless ignore-missing is selected, and
publish successful removals together with structured per-target results.

**REQ-notes-prune** (behavior): Pruning notes MUST query existence of every
annotated object through the supplied object source and remove only
notes whose objects are reported absent, keeping held unreachable
objects and promised objects absent without authorized fetch, with
dry-run mode returning the selected annotated object ids without writes.

> Native notes pruning checks object existence (despite user-facing
> documentation calling pruned targets "unreachable") with packed-object
> recheck and lazy promisor-fetch enabled; here fetch requires explicit
> authorization under the source contract, because a promised absence
> without fetch is not evidence that the annotated object was deleted.

**REQ-notes-rewrite** (behavior): Rewrite copying MUST apply supplied
old/new pairs across notes.rewriteRef's expanded refs/notes/ names
when notes.rewrite.<command> is enabled, default true, using
notes.rewriteMode default concatenate or overwrite, ignore or
cat_sort_uniq, with supplied GIT_NOTES_REWRITE_REF and
GIT_NOTES_REWRITE_MODE overriding the corresponding configuration.

**REQ-notes-rewrite-commits** (behavior): Finishing rewrite copying MUST
make one commit per selected dirty rewrite reference after all pairs,
keying configuration selection by the rewriting command and message
selection by the invoking operation, retaining the no-change rule
for a reference on which no note action marked dirty.

**REQ-notes-rewrite-empty** (behavior): Rewrite with no selected
references or with rewriting disabled MUST succeed unchanged, and
a missing source note contributes no edit rather than failing the
rewrite of the annotated commit.

## Publication and history

**REQ-notes-publish** (behavior): An effective edit MUST compose blob
and tree building, commit building and durable object
persistence before a repository batch moving the selected notes
reference with its observed value or absence as expectation.

**REQ-notes-messages** (wire): Edit commits MUST use exactly
`Notes added by 'git notes C'` plus LF for C equal to `add`, `append` or
`copy`, or `Notes removed by 'git notes C'` plus LF for removal caused
by `add`, `append`, `remove` or `prune`, with history message `notes: `
followed by that text without its final LF.

**REQ-notes-rewrite-messages** (wire): Rewrite commits MUST use
`Notes added by 'git commit --amend'` for amend,
`Notes added by 'git rebase'` for rebase, or
`Notes added by 'git notes copy'` for explicit rewrite-copy operations, each with
one final LF and a history message of `notes: ` plus that text
without its final LF.

**REQ-notes-nochange** (behavior): Commit selection MUST follow native's
dirty decision: a successful add-note action requests a commit even
when its blob id equals the old id, while a remove action marks dirty
only when a note existed, with no commit when no action marked dirty
and repository-batch history suppression only for unchanged ref ids.

**REQ-notes-guarantee** (invariant): Changing notes MUST execute in ordered phases
over object publication and repository batches, each retaining its
own guarantee, with preconditions and prepared tree validation before
publication and published unreachable objects reported on a failed
reference update, without a whole-command atomicity promise, with
installed notes-merge transitions instead retaining
REQ-merge-worktree-notes-guarantee's recoverable subject and recovery record.

## Merging

**REQ-notes-merge-config** (behavior): Merge strategy selection MUST use
explicit strategy before notes.<local-name>.mergeStrategy before
notes.mergeStrategy before manual, rejecting unknown values as
invalid porcelain options or invalid configuration by their origin.

**REQ-notes-base** (behavior): Merge MUST compose ordered merge bases,
using the first base when several exist and reporting that choice,
or an empty notes tree when none exists, retaining ancestry boundary
reports instead of synthesizing an ort recursive base for notes.

**REQ-notes-trivial-merge** (behavior): Merge MUST return local when
remote is absent or ancestral, remote when local is absent or
ancestral, and porcelain precondition failed when both are absent,
moving the selected reference only for a changed completed result.

**REQ-notes-keyed-merge** (behavior): A nontrivial merge MUST resolve
each annotated id by equal-side and side-equals-base rules before
invoking its notes strategy, with absence representing deletion and
fanout spelling irrelevant to equality.

**REQ-notes-ours-theirs** (behavior): Ours and theirs MUST resolve only
conflicting note entries to that side's blob or absence, retaining
nonconflicting changes from both sides.

**REQ-notes-concatenate** (behavior): Union and rewrite concatenate MUST
keep ours when theirs is absent or empty, take theirs when ours is
absent or empty, otherwise remove one final LF from ours if present
and concatenate ours, two LF bytes and theirs verbatim.

**REQ-notes-sort-uniq** (behavior): The `cat_sort_uniq` strategy MUST split each side's
bytes up to its first NUL at LF, remove empty lines, sort nonempty
lines by unsigned bytes, deduplicate equal lines and append LF to
each retained line, matching native's string-based resolver.

**REQ-notes-manual** (behavior): Manual MUST install the notes-merge
operation of REQ-merge-worktree-notes-record for nontrivial note conflicts and
return those conflicts as data even when content merge renders cleanly,
composing content merge for two present notes with empty base for
add/add and notes-reference labels, or retaining the surviving bytes
for modify/delete, with side ids and presence reported separately
alongside the installed operation state.

**REQ-notes-other-merge** (behavior): Non-note entries MUST undergo a
path-keyed tree merge of their base, local and remote projections,
with its clean entries, conflicts and settlements retained beside
note conflicts before the final fanout rebuild, a conflicted path's
tentative entry in the partial tree being the local side's, as
REQ-merge-state-notes-nonnotes states.

> Native nontrivial notes merge keeps local non-note entries and drops
> remote-only changes; the path merge deliberately retains those
> changes or reports conflicts. Adding `README` only to the remote
> notes history while local changes a note and merging retains `README`
> here where native drops it. Non-note conflicts remain path-keyed data
> in the operation frame; finalizing a worktree notes merge from
> `.git/NOTES_MERGE_WORKTREE` accepts the partial tree's tentative
> non-note entries just as it accepts unchanged note markers, whereas
> in-process completion accepts explicit path resolutions before
> rebuilding.

**REQ-notes-merge-result** (behavior): A conflicted merge, including one
with only non-note conflicts, MUST install notes-merge state and return
its partial mapping, unresolved entries, proposed message, ordered
parents and observed reference expectations as data beside the
installed state without moving the notes reference, accepting explicit
replacement entries from an in-process resolver for continuation
through that operation rather than treating discarded data as abort.

**REQ-notes-merge-controls** (behavior): Worktree notes-merge finalize and
abort operations MUST compose REQ-merge-worktree-notes-conclude and
REQ-merge-worktree-notes-abandon respectively, using the selected operation state
and native projection even when native git started the merge.

**REQ-notes-merge-message** (wire): A nontrivial completed merge MUST
build a commit with local then remote parents and message exactly
`Merged notes from R into L` without final LF, using full resolved
reference spellings R and L, with history message `notes: ` plus
the trimmed subject line only;
manual completion retains native `\n\nConflicts:\n` and tab-prefixed
full annotated-id lines, each LF-terminated, when they were prepared.

**REQ-notes-complete** (behavior): Completion MUST compose the operation's
resolved-entry input, notes-tree rebuild, publication and recorded
reference transition, using `.git/NOTES_MERGE_WORKTREE` resolution-file
contents when finalizing a worktree notes merge, including deletion by a
removed file and literal acceptance of remaining marker bytes and
tentative non-note entries, while an in-process completion supplies a
replacement or explicit absence for every note and non-note conflict and
retains state when that supplied resolution set is incomplete.

## Endings and conformance

**REQ-notes-record** (behavior): Every ending MUST report reference and
object effects, changed and refused annotated ids, missing-note data,
non-note changes, conflicts, persisted objects and completed
publication steps, with immutable inspection and merge values.

**REQ-notes-outcomes** (behavior, refines REQ-porcelain-outcomes): Notes MUST
specialize common endings as complete, unchanged, absent-note, dry-run
or stopped-conflict data, retaining errors of the named required
dependencies, including operation state for installed merges; incomplete
supplied resolution sets use the common precondition ending.

**REQ-notes-precedence** (behavior, refines REQ-porcelain-precedence): Notes MUST
apply common admission with reference scope and copy-input resolution
before publication, and operation readiness and overlap before merge
installation, retaining each dependency's own input precedence.

**REQ-notes-live** (behavior, refines REQ-porcelain-live): Notes MUST return its
specified result under common success conditions for its selected
read, edit, rewrite, publication, merge and operation-state steps,
including absent-note inspection and stopped conflicts as success.

**REQ-notes-cancel** (behavior, refines REQ-porcelain-cancel): Notes MUST retain
completed object and reference effects and any installed merge record
in the common cancellation report.

**REQ-notes-finite** (behavior, refines REQ-operations-ends): Notes requests MUST
finish for finite
trees, histories and input lists when required dependency requests
finish, releasing owned streams on every end.

**REQ-notes-oracle** (behavior): Completed operations on native-admitted
trees with matching identities, dates, input order and options MUST
interoperate bidirectionally with the pinned Git oracle, matching note bytes,
(note id, annotated object id) listings, preserved non-note entries, merge strategies,
parent structure, reflog subjects, and history messages, except non-note
merging, explicit fetch policy, internal fanout layout choices, and inherited
admission/publication differences.

> Oracles fix author and committer to Probe <probe@example.test> at
> 1700000000 +0000, verify bidirectional cross-read and listing/content parity
> across add/append/remove after one, two and 300 annotations, and compare all
> five merge strategies, commit messages, reflog subjects, and parent graphs.
> Add's message ends in LF; ordinary notes merge's message does not.
> For z/LF/a/LF against b/LF/a/LF, union yields
> z/LF/a/LF/LF/b/LF/a/LF and `cat_sort_uniq` yields a/LF/b/LF/z/LF.
> NUL truncation in `cat_sort_uniq` and manual conflict installation
> even when low-level content merge renders cleanly follow native notes
> merging; note blobs themselves remain arbitrary bytes.
