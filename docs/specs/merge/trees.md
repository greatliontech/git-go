# Merging trees

The Tier 1 Git tree-merge engine (`merge` — tree merges, commit merges, and
stateless single-step cherry-pick, revert, and rebase-step operations)
implements native Git's ort behavior directly over Tier 1 domain capabilities
(object readers, trees, and commits) without requiring a staging index, live
worktree, sequencer state files, or an object store parameter. It composes
store-free [tree comparison](../trees/compare.md), optional 3-way text
[content merging](content.md) (`merge/text`),
[object views](../object/views.md), and copy-on-write
[tree building](../object/builders.md) to return an unpersisted merged or
partial tree (whose new subtrees and any merged blobs are bound in memory for
subsequent persistence to an object persister) alongside index-free structured
conflict descriptors — without mandating `<<<<<<<`/`=======`/`>>>>>>>` conflict
markers inside merged blobs unless `merge/text` marker rendering is explicitly
opted into. Commit merging resolves recursive virtual merge bases via
store-free merge-base computation.

[Store membership and metadata](../object/store.md) govern persisting the
resulting unpersisted tree graph into an object persister.
Configuration-key translation lives in Tier 3 `config/repo`, and external
`git-merge-<name>` subprocess adapters live over Tier 3 `host`.

## Terminology

**tree merge** (term): the store-free, index-free ort composition
combining a base tree (or absent for an empty tree), ours and
theirs into an unpersisted merged or partial tree together with
index-free structured conflict descriptors, settlement records and
structured notice data (with text conflict-marker blob rendering opt-in via
`merge/text` and persistence explicit via an object persister).

**tree merge conflict** (term): an index-free structured conflict descriptor
recording an unresolved relationship at a path, carrying its typed conflict
classification (`both_modified`, `modify_delete`, `add_add`,
`directory_file` or `metadata`), canonical path (plus any rename source or
relocated path provenance), and present `base`, `ours` and `theirs` side
entries with mode and object id (corresponding to index stages
one, two and three when later projected into a staging index). Missing sides
are absent rather than entries holding a zero id.

**invalid merge tree** (term): the error kind caused by a refusing
tree-builder entry check on a rebuilt result level, including duplicate
names, inadmissible names or modes, absent ids and file/directory
clashes, other than a refusal caused by a resolver's invalid answer.

**merge strategy function** (term): a supplied named function combining
ordered bases, ours and other heads, with their trees and explicit
index/worktree context when needed, returning a clean merged result,
conflict report with tentative content, or a not-handled answer.

**merge strategy failed** (term): the error kind caused by failure to
invoke or complete a selected strategy function or program, or every
selected strategy declining the merge, carrying the strategy names,
original failure or exit status, diagnostics and attempted outcomes.

## Inputs and successful results

**REQ-merge-tree-analysis-entry** (structural): Git tree merging (tree merges,
commit merges, and stateless single-step cherry-pick, revert and rebase-step
operations) MUST be a pure in-memory operation over object-reader, tree and
commit capabilities and plain-value resolved ort options, returning an
unpersisted merged or partial tree (with new subtrees and any merged blobs
bound in memory) and index-free structured conflict descriptors without
requiring a staging index, live worktree, `.git` sequencer state files, object
persister or object store.

**REQ-merge-tree-effect-scope** (invariant): Tree merging MUST keep in-memory
analysis and result-tree construction completely separate from store
persistence; callers that wish to persist the resulting tree graph invoke
object persistence explicitly.

**REQ-merge-tree-inputs** (structural, refines REQ-config-core): Tree merging MUST
accept the three root trees (or commit roots for commit merging), plain-value
typed options (whose uninitialized defaults mean literal off/`false`/`0`
without tri-state option pointers, paired with explicit default option
constructors) for rename and directory-rename detection, content configuration,
optional `merge/text` conflict-marker presentation, attribute answers, optional
submodule object/reference readers, path resolver, labels, inner flag, depth,
subtree adjustment, renormalization inputs and cancellation as values, without
taking a persister or consulting `git config` key names.

**REQ-merge-tree-source** (structural, refines REQ-object-source-typed-acquisition): Tree merging
MUST accept tree and commit values backed by any object reader satisfying the
source contract.

**REQ-merge-tree-empty-base** (behavior): An absent base tree MUST act as
an empty tree without any object read.

**REQ-merge-tree-results** (behavior): Every successful two-sided merge MUST
return an unpersisted merged or partial result tree and its object id,
clean or conflicted status, all unresolved index-free structured conflict
descriptors, settlements and structured conflict/notice records, including a
result tree when conflicts remain.

**REQ-merge-tree-conflict-descriptors** (structural): Tree and commit merges
MUST return index-free structured conflict descriptors alongside the
merged/partial tree, carrying the canonical path (and any rename
source or relocated-path provenance), present `base`, `ours` and `theirs`
(object id, mode) tuples (omitting absent sides rather than
populating zero ids), and one of the following conflict classifications:

- `both_modified`: `base`, `ours` and `theirs` are present and both sides
  modified content incompatibly against `base`.
- `modify_delete`: `base` is present and one side modified the entry while
  the other side deleted it (including unresolved rename/delete modifications).
- `add_add`: `base` is absent and both `ours` and `theirs` added incompatible
  entries of compatible entry kind at the path.
- `directory_file`: one side retains a surviving directory subtree at a path
  where the other side retains a surviving non-directory entry (regular file,
  symbolic link or gitlink), recording the colliding non-directory side tuple(s)
  at that canonical path (with relocated-path provenance when native ORT
  relocation is opted into) without manufacturing a `0040000` directory stage
  tuple or subsuming independent descendant leaf conflicts beneath that
  directory path.
- `metadata`: mode or entry-kind disagreements without compatible content
  merge, including unresolved `0100644` versus `0100755` executable-mode
  conflicts, symbolic-link target conflicts, and distinct non-directory entry
  types among regular file, symbolic link and gitlink.

**REQ-merge-tree-conflict-marker-opt-in** (behavior): Tree and commit merges
MUST NOT mandate rendering `<<<<<<<`/`=======`/`>>>>>>>` conflict markers or
`~<branch>` relocated paths into the returned outer tree: when native
ORT conflict presentation is not opted into (the uninitialized default), the
returned partial tree materializes cleanly resolved leaf entries and
the directory subtrees needed to contain them (including a surviving directory
on a `directory_file` collision when it retains cleanly resolved descendants,
while omitting rebuilt directories left with zero entries under
REQ-merge-tree-build) and omits all unresolved outer leaf conflict entries
(including the colliding non-directory entry of `directory_file`, so clean leaf
paths in the returned tree and unresolved conflict paths remain disjoint while
inner recursive virtual-base folds still materialize ORT tentative entries
internally under REQ-merge-tree-virtual-base and REQ-merge-tree-inner-conflicts);
when native ORT conflict presentation is opted into, the outer tree
materializes conflicted regular-file marker blobs via `merge/text`, retained
modified-side entries on `modify_delete`, unresolved `ours` entries on `favor:
none` symlink conflicts, and unique `~<branch>` relocated paths on
`directory_file` and distinct-mode collisions.

**REQ-merge-tree-stage-data** (behavior): Conflict data MUST retain native
higher-stage path, mode and id tuples (`base`, `ours`, `theirs`), together
with the relationships between their paths and the conflict kinds, without
manufacturing absent stage entries or inferring kinds from stage counts alone.

**REQ-merge-tree-clean** (behavior): A result MUST be clean exactly when all
its outer conflicts have been resolved, including directory conflicts
that produce no higher-stage file tuples.

**REQ-merge-tree-record-objects** (behavior): The returned merged tree
MUST bind every newly constructed subtree and merged blob in memory so
that a subsequent caller invocation of object persistence on that result tree
persists the complete new object subgraph and reports every persisted
object (with id, kind and whether newly written or already held).

**REQ-merge-tree-build** (behavior): Result composition MUST build modified
directories copy-on-write level by level while reusing unchanged subtrees
without rebuilding them; only rebuilt trees and newly created blobs are bound
in memory as unpersisted objects on the returned tree (ready for
optional caller persistence) before the result root is returned.

- A directory matching identically in all three trees is copied unchanged,
  preserving its existing entries (including any already-present empty subtree).
- A file matching on both sides is copied unchanged; if one side matches the
  base, the other side's entry or absence is used (subject to rename and
  directory-rename resolution when enabled).
- A directory whose contents are identical on both sides or unchanged on one
  side may be copied whole whenever rename detection and directory-rename
  inference cannot affect entries inside it; otherwise merging descends into
  it and rebuilds only directories whose surviving entries changed.
- A rebuilt non-root directory left with no surviving entries is omitted; a
  copied subtree keeps every entry it had, an empty tree included.

> Whole-directory copying skips reading untouched subtrees whenever no active
> change, rename detection, or directory-rename tracking requires inspecting
> their contents. When a directory is descended into and rebuilt, any non-root
> rebuilt directory left with zero entries is omitted, whereas a copied
> subtree preserves its existing entries as-is.

**REQ-merge-tree-compose-before-add** (invariant): A merge invocation MUST
compose and validate all its result and intermediate trees and blobs
purely in memory without writing to any persistent object store,
including virtual-base folds, with intermediate objects available to
subsequent merge reads through their bound in-memory object reader.

**REQ-merge-tree-no-publication** (invariant): A
merge MUST NOT update a reference, write the caller's live index or
worktree, record operation state, or write an implicit persistent cache.

**REQ-merge-tree-side-state** (behavior): Entry comparison MUST use interpreted
entry modes and exact ids from object views, with equal sides, a side
equal to base, one-sided additions and deletions resolved as ort does
before requesting a content merge.

**REQ-merge-tree-promisor-prefetch** (behavior): Before reading regular-file
blobs for non-trivial content merges, tree merging MUST batch-prefetch any
missing promised side blobs up front via promisor batch prefetching when the
backing object reader supports promisor batching, rather than issuing serial
single-blob fetches per conflicted or modified path.

**REQ-merge-tree-content** (behavior): A required regular-file content merge
MUST use the tree profile from content merging (including an empty base byte
sequence for `add_add`), binding cleanly merged bytes as an unpersisted blob
in the returned tree, synthesizing `<<<<<<<`/`=======`/`>>>>>>>`
marker blobs on unresolved text conflicts only when `merge/text`
conflict-marker presentation is opted into under
REQ-merge-tree-conflict-marker-opt-in, and preserving unresolved path, content
or mode conflicts in structured conflict descriptors beside content results.

**REQ-merge-tree-modify-delete** (behavior): An unresolved modify/delete
conflict MUST record a `modify_delete` structured conflict descriptor with
the base and modified side entries, retaining the base version in an inner
virtual-base tree regardless of merge favor and, in an outer result tree,
retaining the modified side when native ORT conflict presentation is opted into
or omitting the unresolved path when it is not.

**REQ-merge-tree-types** (behavior): Symbolic links, type changes, executable
mode changes and file/directory collisions MUST never pass non-regular
contents through a text driver, recording structured `metadata` or
`directory_file` conflict descriptors under REQ-merge-tree-conflict-descriptors
and either omitting unresolved outer non-directory collision entries from the
partial tree when native ORT conflict presentation is disabled or
applying ort's outer choices (including unique relocated paths and branch-label
suffixes) when native ORT conflict presentation is opted into.

**REQ-merge-tree-symlink-favor** (behavior): An outer symbolic-link content
conflict MUST resolve to ours cleanly for favor ours or theirs cleanly for favor
theirs (recording the favored settlement), and for favor none remain unresolved
in its structured conflict descriptor (taking ours in the outer tree
when native ORT conflict presentation is opted into and omitting the unresolved
path otherwise), independently of the region resolver.

**REQ-merge-tree-submodules** (behavior): Submodule merging MUST use only the
provided submodule graph, reference and availability information,
reproducing ort's ancestor fast-forward, unresolved and
possible-resolution answers, including its search from all submodule
refs, without fetching, checking out or entering a host submodule.

**REQ-merge-tree-labels** (behavior): Content labels MUST follow ort's base and
branch labeling, appending `:<side-path>` to all three labels when
their paths differ, with caller-provided branch spellings retained.

> Labels affect blob and tree ids. Direct tree calls supply base and
> branch labels explicitly. Commit assembly uses the same revision
> spellings and unique base abbreviation as its native oracle, or
> `empty tree` and `merged common ancestors` where applicable.

## Renames and directories

**REQ-merge-tree-renames** (behavior): Rename detection MUST run the comparison
stage in merge configuration independently for each side against base, supplying
each side's unmatched deleted sources, newly added targets, removed-directory
context, and any warm-cache rename hints, with no copy detection and no rewrite
breaking.

**REQ-merge-tree-detection-policy** (structural): Tree merging
MUST admit independently supplied detection and directory-inference
policies with their evidence, while the staged ort profile selects the
Git merge detection policy and its native directory rules explicitly.

**REQ-merge-tree-rename-defaults** (behavior): Tree-merge options MUST follow
plain-value semantics where uninitialized options leave rename detection off
(`false`), similarity threshold `0` (meaning minimum score `0` when rename
detection is explicitly enabled rather than silently substituting `30000`) and
rename limit `0`, while explicit default ort option constructors supply rename
detection enabled, similarity score `30000` and rename limit `7000`, rejecting
negative scores or limits as invalid merge options.

**REQ-merge-tree-no-renames** (behavior): Disabled rename detection MUST leave
delete/add pairs unpaired and disable inferred directory renames.

**REQ-merge-tree-limit** (behavior): Exhaustive rename detection skipped by
the comparison limit MUST preserve its early pairs and return a
structured rename-limit notice carrying the observed counts and needed
rename limit without writing to standard streams.

**REQ-merge-tree-rename-cases** (behavior): Rename/rename to different targets,
two sources renamed to one target, rename/add, and rename/delete MUST produce
the required result paths, content premerges, higher stages, and structured
conflict and notice classifications for the detected pairs, including clean
collisions that resolve through ordinary three-way content merging.

**REQ-merge-tree-directory-votes** (behavior): Directory rename inference MUST
use file-rename evidence under strict majority rules: an old directory still
present on the renaming side is not wholly renamed, a unique highest destination
count wins, tied highest destinations remain an unclear split, and blockers,
collisions, and opposing renames retain their distinct conflict outcomes.

**REQ-merge-tree-directory-policy** (behavior): Directory rename policy MUST
offer `false` (the uninitialized default: leave other-side additions at their
original paths), `true` (relocate unambiguous eligible additions cleanly) and
`conflict` (supplied by explicit default ort option constructors: relocate
them while reporting the suggested-location conflict for caller confirmation).

**REQ-merge-tree-directory-native** (behavior): Directory rename handling MUST
handle eligible moves and exceptions — including nested directories, partial
moves, split counts, files obstructing destinations and directories renamed
on both sides — for the selected policy, matching native Git's directory-rename
outcomes on unambiguous file-rename evidence.

## Structured conflict and notice records

**REQ-merge-tree-messages** (behavior): Each structured merge notice or
conflict record MUST carry its ordered associated paths or branch names
and its typed classification with the canonical machine-readable short
type from REQ-merge-tree-message-types below, without generating human-readable
English prose headings or explanations or writing to standard streams
(with `<<<<<<<`/`=======`/`>>>>>>>` blob conflict markers governed by explicit
`merge/text` opt-in under REQ-merge-tree-conflict-marker-opt-in and
[content merging](content.md)).

**REQ-merge-tree-message-types** (wire): Canonical short types MUST be exactly
the following native Git machine-readable strings, preserving spaces and punctuation.

- `Auto-merging`
- `CONFLICT (contents)`
- `CONFLICT (binary)`
- `CONFLICT (file/directory)`
- `CONFLICT (distinct modes)`
- `CONFLICT (modify/delete)`
- `CONFLICT (rename/rename)`
- `CONFLICT (rename involved in collision)`
- `CONFLICT (rename/delete)`
- `CONFLICT (directory rename suggested)`
- `Path updated due to directory rename`
- `Directory rename skipped since directory was renamed on both sides`
- `CONFLICT (file in way of directory rename)`
- `CONFLICT(directory rename collision)`
- `CONFLICT(directory rename unclear split)`
- `Fast forwarding submodule`
- `CONFLICT (submodule)`
- `CONFLICT (submodule with possible resolution)`
- `CONFLICT (submodule not initialized)`
- `CONFLICT (submodule history not available)`
- `CONFLICT (submodule may have rewinds)`
- `CONFLICT (submodule lacks merge base)`
- `ERROR (submodule corrupt)`
- `ERROR (three-way content merge failed)`
- `ERROR (object write failed)`
- `ERROR (object read failed)`
- `ERROR (object is not a blob)`

**REQ-merge-tree-conflict-kinds** (behavior): Conflict relationships MUST
use the native short types above with the following derivation
rules, retaining stage presence and rename relationships as structured
fields rather than human-readable prose headings or invented add/add or
rename/add types; independently triggered native records remain separate
and ordered, including several types concerning one path.

- `CONFLICT (contents)`: after trivial entry resolution, both sides
  have non-directory entries of the same interpreted type and their
  content or mode merge remains unclean. Stage-one absence distinguishes
  two-sided additions within structured conflict data, while gitlink mode
  also triggers the submodule conflict classification below. A same-type
  regular/executable mode disagreement unresolved against the base is
  included even when blob merging is clean.
- `CONFLICT (binary)`: a regular-file low-level merge returns a binary
  conflict, including a rename premerge. Ordinary entry processing
  also emits `CONFLICT (contents)` if that merge remains unclean.
- `CONFLICT (file/directory)`: a directory survives composition at a
  path where a non-directory survives on at least one side (relocating
  that non-directory in the outer tree when native ORT conflict
  presentation is opted into, and omitting that colliding non-directory
  entry from the outer tree while retaining any surviving directory
  with cleanly resolved descendants otherwise). No such conflict
  remains when the directory composes to nothing or the file is deleted
  on both sides.
- `CONFLICT (distinct modes)`: after trivial resolution, both sides
  have non-directory entries of different interpreted types, among
  regular file, symbolic link and gitlink. Outer merging relocates
  one or both entries when native ORT conflict presentation is opted
  into (and omits the unresolved outer path otherwise); inner merging
  instead retains the base.
- `CONFLICT (modify/delete)`: stage one and exactly one side remain,
  with that side changed against the base and the other deleted, after
  the renormalization deletion rule. For rename/delete, this message
  is additional only when the retained content id differs from base
  and renormalization has not equated them.
- `CONFLICT (rename/rename)`: the same base source is detected as
  renamed to different destinations on the two sides, regardless of
  whether its content premerge is clean. A rename to the same target
  on both sides instead undergoes ordinary entry merging there.
- `CONFLICT (rename involved in collision)`: a detected rename's
  destination is occupied on the other side, its source survives on
  that side, and the source-versus-renamed content premerge is
  unclean. When the surviving source's regular-file kind differs from
  the renamed entry, treat the occupied destination as the other
  rename side rather than this collision. Rename/add and two-to-one
  renames with clean premerges emit no collision message; their
  destination still goes through ordinary entry merging and can emit
  `CONFLICT (contents)`.
- `CONFLICT (rename/delete)`: a detected rename's source is deleted
  on the other side, whether or not that side also occupies the
  destination. Any destination collision is then processed as
  add/add; other triggered messages accompany this one.
- `CONFLICT (directory rename suggested)`: under conflict policy, an
  eligible addition or rename destination is moved by the other
  side's inferred directory rename, requiring caller confirmation.
- `CONFLICT (file in way of directory rename)`: an existing file or
  directory on the side whose paths would move blocks their implicit
  destination; those moves are skipped.
- `CONFLICT(directory rename collision)`: no such existing blocker
  exists, but two or more paths on one side would map to the same
  implicit destination; those moves are skipped.
- `CONFLICT(directory rename unclear split)`: eligible file-rename
  evidence for an old directory has a positive greatest destination
  count tied between destinations, so no unique directory move exists.
- Submodule-specific types arise for differing gitlinks after trivial
  id resolution, in this order: `CONFLICT (submodule not initialized)`
  when no submodule source is available; `CONFLICT (submodule lacks
  merge base)` when no base gitlink exists; `CONFLICT (submodule
  history not available)` when a required commit is unavailable;
  `CONFLICT (submodule may have rewinds)` when the base is not an
  ancestor of both sides. Otherwise ancestry between sides resolves
  by fast-forward. With neither side ancestral to the other, outer
  merging searches merges reachable from the supplied submodule refs
  that contain both sides, removes candidates containing another
  candidate, and emits `CONFLICT (submodule)` for none or
  `CONFLICT (submodule with possible resolution)` for one or more.
  Inner merging skips this search and keeps the base fallback.
  Ordinary entry processing also emits `CONFLICT (contents)` for an
  unclean submodule merge. A graph-read failure instead follows the
  source error contract and the native submodule error diagnostic.

> The short type strings above are `merge-tree`'s machine-readable
> NUL-delimited classification tokens, not stdout English prose notices.
> Error classification tokens accompany typed operation failures rather
> than successful conflict results, and rename-limit notices are
> separate structured result fields rather than members of that list. A
> rename onto a path the other side added can yield only
> `CONFLICT (contents)` with stages two and three; collision kinds
> follow the premerge state, not merely the fact that two paths now
> share a destination.

## Finding and merging bases

**REQ-merge-tree-commits** (structural): Merging two commits MUST accept the
ancestry inputs and find every merge base through the ancestry contract,
retaining its shallow-boundary and omitted-promised-commit reports.

**REQ-merge-tree-base-abbrev** (structural): Commit merging MUST accept a
resolved abbreviation length for each real base commit used as a
content label, from four through the hash format's full width,
without discovering abbreviation lengths inside the core merge.

**REQ-merge-tree-base-label** (behavior): Each commit-based merge, including an
inner merge, MUST label a sole real base with its lowercase object-id
prefix of the supplied length, no base as `empty tree`, and a base
formed from several ancestors as `merged common ancestors`.

**REQ-merge-tree-abbrev-config** (behavior, refines REQ-config-core): compatibility
assembly MUST resolve each base's unique abbreviation length from
`core.abbrev` and the supplied prefix-resolver inventory by the
same native auto, numeric and false/full rules as patch abbreviation,
passing the resolved integer length to the core merge.

**REQ-merge-tree-base-order** (behavior): Multiple merge bases MUST be folded
in the reverse of the complete ancestry result order, including reversal
of equal-time ties, matching ort's reversal of its discovered list.

**REQ-merge-tree-virtual-base** (behavior): Each fold MUST recursively merge
the accumulated virtual commit with the next base using their own
merge bases, keeping the previous accumulator and next base as virtual
parents in that order and using the resulting tree as the next base.

**REQ-merge-tree-virtual-graph** (structural): Each virtual commit MUST be an
in-memory commit value exposing its merged tree, previous accumulator then
next-input commit parents, and committer and author times zero without
requiring an underlying object store or synthetic ID overlay, so ancestry's
merge-base computation and ordering apply unchanged to later folds.

> Virtual commits are per-merge in-memory commit values, not
> stored commit objects. Their merged tree and parent commit
> capabilities are bound directly in memory. Merge-base order depends on
> dates and insertion order.
> Real commit requests retain the underlying object source's contract.
> Base-label abbreviations affect inner marker bytes and thus outer
> tree ids; matching only branch labels does not establish identity.

**REQ-merge-tree-inner-conflicts** (behavior): Inner conflicts MUST contribute
their tentative trees to the virtual base without making the final
result conflicted solely on that account, retaining inner settlements
and provenance separately from outer native messages and stages.

**REQ-merge-tree-inner-context** (behavior): Each inner merge MUST increment
depth, label its sides `Temporary merge branch 1` and
`Temporary merge branch 2`, disable directory-rename detection and
merge favor, decline ready-made ours/theirs resolvers, retain the
base's entry or absence for type and symbolic-link conflicts, and
apply the binary-base and recursive-driver rules of content merging.

**REQ-merge-tree-marker-depth** (behavior): Effective marker width MUST be
the path's configured width plus twice the recursion depth, with one
additional character for ort's rename-collision content premerges and
rename/rename one-to-two content merges.

> Ordinary inner markers at depth one are nine characters with the
> default seven, not eight. The extra one in rename premerges is
> independent of the two-per-depth virtual-base rule; a one-to-two
> rename conflict at depth zero uses eight-character markers.

**REQ-merge-tree-unrelated** (behavior): Commit merging with no common base
MUST use no tree as its base, with no unrelated-history refusal at
this core level.

## Path resolver

**REQ-merge-tree-resolver** (structural): A path resolver MUST receive one
connected group's list of conflicts with their kinds, paths and side
stages, complete affected-path set, tentative entries, inner flag and
depth and return decline or a complete settlement assigning a mode
and id or absence to each affected path.

**REQ-merge-tree-resolver-default** (behavior): The default path resolver MUST
decline every conflict, preserving native tentative entries and status.

**REQ-merge-tree-resolver-order** (behavior): Path resolution MUST process
connected groups of conflicts sharing affected paths as one request,
in unsigned-byte order of each group's least path, after native tree
merging and before result-tree construction.

**REQ-merge-tree-resolver-footprint** (behavior): A resolver's affected-path
set MUST include all original and tentative relocated leaf paths
participating in its conflicts, including implicated descendants of
directory conflicts, with directory names supplied separately as
context rather than assignable leaf entries.

**REQ-merge-tree-resolver-containment** (invariant): A settlement MUST affect
only its supplied path set, without introducing another path, editing
another conflict, altering source objects or choosing publication,
references, worktree state, driver selection or merge bases.

**REQ-merge-tree-resolver-validation** (behavior): An answer MUST be checked
against the complete proposed result state before accepting any of
its entries, using the tree builder at every affected level for names,
modes, same-format non-absent ids and duplicates, plus admitted leaf
paths and file/directory clash checks against reused subtrees.

**REQ-merge-tree-resolver-targets** (behavior): Every present answer id MUST
be checked as held in the in-memory unpersisted object set or the
merge's object source with the type its mode requires, except gitlink
ids, which retain their external submodule-commit meaning and are
checked in a provided submodule source when one is available.

**REQ-merge-tree-resolver-invalid** (behavior): A structurally invalid answer
or missing or wrongly typed required target MUST fail as invalid seam
answer with resolver role carrying the group, path, answer and violated
check, while a failed target read for another cause retains its source
kind.

**REQ-merge-tree-resolver-report** (behavior): Every accepted settlement MUST
be returned with the original conflicts, replacement entries and
resolver identity, removing only those conflicts from unresolved data
and retaining their diagnostic provenance as settled.

> Callbacks return values and receive no mutation capability from the
> merge. This contains their answers, not arbitrary side effects of
> caller code that independently holds another capability.

## Compositions and strategy values

**REQ-merge-tree-stateless-steps** (structural): Tier 1 `merge` MUST expose
stateless single-step cherry-pick, revert and rebase-step operations
directly over object-reader, commit and tree capabilities
with zero staging-index, worktree, `.git/rebase-merge` or `.git/sequencer`
state-file I/O, returning structured conflict descriptors and the
merged/partial tree (plus the prepared or fast-forward-reused
commit when commit-preparation inputs are supplied and the step is
clean) so server-side PR rebase and database-backed state machines compose
single steps directly while multi-step sequencer execution layers state
persistence on top.

**REQ-merge-tree-pick-inputs** (behavior): Cherry-pick and single-pick rebase
step tree composition MUST merge the chosen parent tree as base, current tree
as ours and picked commit tree as theirs, with an empty base for a root
commit.

**REQ-merge-tree-revert-inputs** (behavior): Revert composition MUST merge the
reverted commit tree as base, current tree as ours and its chosen
parent tree as theirs, with an empty theirs tree for a root commit.

**REQ-merge-tree-strategies** (structural): Strategy values MUST offer ort,
resolve, octopus and ours, with recursive naming ort and subtree
represented by ort's adjustment option, and caller-supplied named merge
strategy functions, with like-git custom names selecting the program
adapter below rather than an unknown-strategy refusal.

**REQ-merge-tree-custom-inputs** (structural): A custom strategy MUST receive
ordered base and head ids with their trees, ours, ordered strategy
options, object access, cancellation and any supplied index/worktree
context, returning merged entries, unresolved stages and file content
as result data, subject to the ordinary tree merge's path, object,
builder and seam-answer checks before persistence.

**REQ-merge-tree-custom-program** (wire): External `git-merge-<name>` subprocess
execution MUST run `git-merge-<name>` from the supplied executable search
path under program permission using Git's external-strategy subprocess
argv wire format (ordered `--<option>` tokens followed by
`<base>... -- <head> <remote>...`, with native commit-id or empty-tree
spellings for bases and remotes and the supplied head spelling) in the
supplied repository and index/worktree context; the program edits that
index and files, and the adapter rereads them to obtain result entries,
conflict stages and content rather than interpreting stdout as a tree.

**REQ-merge-tree-custom-context** (invariant): A custom-strategy adapter MUST
materialize any required index/worktree in private operation-owned
scratch from the supplied candidate context, retaining
REQ-merge-tree-no-publication for the caller's repository and importing result
objects into private artifacts before the composition's explicit staging
point; a worktree composition installs
that result under its installation, overwrite and recovery guarantees,
with every owned program joined and scratch removed before return,
the strategy seeing no untracked file of the live worktree,
cleanup failure reported as storage failure with retained paths.

> Running a custom strategy in private scratch differs from git, which
> runs `git-merge-<name>` in the live worktree: `git-merge-one-file`'s
> "untracked … is overwritten" check conflicts there, where here the
> strategy sees no untracked file and the worktree composition refuses
> the overwrite afterwards — a different ending for the same state; a
> listed divergence.

**REQ-merge-tree-custom-status** (behavior): Strategy status MUST mean clean
for zero, conflicted for one and not handled for other exit statuses,
with caller functions returning those same alternatives without program
permission, denied program permission ending as program refused,
invocation failure as merge strategy failed, and malformed result data
as invalid seam answer rather than an accepted clean or conflict result.

**REQ-merge-tree-strategy-attempts** (behavior): An ordered strategy list MUST
try each strategy against the same initial context until one returns
clean, otherwise select the conflicted result with the fewest native
unmerged-entry plus candidate-versus-`HEAD` (or candidate worktree when
a custom strategy context is supplied) difference counts, later attempts
winning ties, or fail as merge strategy failed if none handled the
merge, restoring the initial context between attempts and reporting each
attempt without installing a declined result.

**REQ-merge-tree-resolve** (behavior): Resolve MUST combine exactly two heads
with at least one base by native aggressive multi-base read-tree's
per-path decisions, without rename detection or ort virtual-base
folding, accepting multiple bases and using read-tree's ambiguous-base
handling, declining no base or additional heads as not handled within a
strategy list and as invalid merge options when it is the only strategy
requested.

**REQ-merge-tree-resolve-content** (behavior): Resolve MUST first settle
aggressive trivial path cases, then apply merge-one-file's per-path
rules to remaining stages: text three-way merging through the content
merge's merge-file profile, differing add/add content still conflicted
even if text merges cleanly, differing side modes conflicted, and
unresolved symbolic-link, gitlink and modify/delete cases retained as
conflicts, with no attribute-selected ort file driver substituted.
Marker labels are the temporary unpack-file names passed to merge-file
for ours, base and theirs, as git-merge-one-file supplies them, retained
as explicit label inputs rather than replaced by branch names.

**REQ-merge-tree-resolve-options** (behavior): Resolve given any ort-specific
strategy option MUST decline as not handled within a strategy list and
fail as invalid merge options when it is the only strategy requested,
matching native resolve's refusal of strategy-specific options rather
than silently applying ort options.

**REQ-merge-tree-resolve-result** (behavior): Resolve MUST return the native
resolved entries, remaining higher stages and available conflicted
content as tree-merge data, retaining ours for an unresolved path
without merged content, with builder safety, persistence and
resolver containment governed by the ordinary tree-merge contract.

**REQ-merge-tree-ours** (behavior): Ours strategy MUST return the supplied
ours tree unchanged and clean, without inspecting other roots' content
or creating parents or commits; their recording is the caller's job.

**REQ-merge-tree-octopus** (behavior): Octopus mode MUST fold supplied heads
in caller order by finding all merge bases of each next head against
the accumulated result's history, folding those bases into a virtual
base by the same recursive ort rules, then merging the accumulated
tree as ours with that head as theirs.

**REQ-merge-tree-octopus-history** (behavior): Octopus history MUST start at
ours and, after each clean pair, use a virtual commit with the pair's
result tree and parents previous accumulator then merged head, using
the same zero-time graph overlay as virtual-base composition.

**REQ-merge-tree-octopus-conflict** (behavior): A conflicted octopus pair MUST
stop further folding and return that pair's tree, conflicts and
unattempted-head data, with a conflict on the last head returned as
data beside the complete result tree rather than left for a worktree
hand resolution.

**REQ-merge-tree-octopus-empty** (behavior): Octopus with no additional heads
MUST return ours cleanly with an empty outcome summary.

**REQ-merge-tree-subtree** (behavior): Subtree adjustment MUST shift theirs
and base to match ours using automatic tree-similarity alignment or supplied
prefix addition/removal before the ordinary three-tree merge.

**REQ-merge-tree-renormalize** (behavior): Enabled renormalization MUST apply
the provided comparison-only virtual checkout/check-in conversion to
each content-merge input as defined by
[content conversions](../worktree/filters.md), propagating its typed
errors and using its converted bytes for merging.

**REQ-merge-tree-renormalize-delete** (behavior): A modify/delete candidate
whose surviving side has the base's mode and equals the base after
renormalization MUST resolve as a clean deletion unless a rename path
conflict remains, in which case that path conflict remains unresolved
without an additional modify/delete message.

> Native tree-merge tooling supports subtree shifting on ort merges,
> whereas ours and octopus are multi-head compositions without a
> single-call native tree-merge byte-identity oracle. Native octopus
> detects no renames, feeds all bases to aggressive multi-base tree
> reading, and merges content with Myers and the alphanumeric zeal
> level; this ort-folding octopus mode has no blanket native
> byte-identity promise. Both stop when a conflict precedes the last
> head; native octopus leaves last-head conflicts for worktree hand
> resolution, whereas this mode returns the conflicted tree and
> structured conflict data. Native resolve corresponds to aggressive
> multi-base tree reading followed by per-file three-way content merge,
> accepting multiple bases directly rather than folding virtual bases.

## Configuration translation

**REQ-merge-tree-config-renames** (behavior, refines REQ-config-core): Core Tier 1
tree merging MUST accept plain-value typed options for rename detection and
limits without `.gitconfig` key names, while Tier 3 `config/repo`
compatibility translation maps `merge.renameLimit` over `diff.renameLimit`,
and `merge.renames` over `diff.renames`, to those typed merge detection
options using native accepted values and defaults, with copy-like true values
enabling renames only and explicit merge options taking precedence.

**REQ-merge-tree-config-directory** (behavior): Core Tier 1 tree merging MUST
accept a plain-value typed directory-rename policy, while Tier 3
`config/repo` compatibility translation maps `merge.directoryRenames` boolean
values or case-insensitive `conflict` to the three directory policies,
retaining the native `conflict` default when unset or set to an unknown string
as native Git does.

**REQ-merge-tree-config-content** (behavior): Core Tier 1 tree merging MUST
accept plain-value typed renormalization and content-merge options, while Tier
3 `config/repo` compatibility translation maps `merge.renormalize` and
content merging's configuration keys into those typed values without enabling
unpermitted programs implicitly.

**REQ-merge-tree-strategy-options** (behavior): Core Tier 1 tree merging MUST
accept plain-value typed merge-tree options — merge favor (`none` as the uninitialized default,
`ours` or `theirs`, independent of path-resolver selection), line-whitespace
comparison flags (`ignore-space-change`, `ignore-all-space`,
`ignore-space-at-eol`, `ignore-cr-at-eol`), renormalization toggle,
rename-detection toggle and similarity threshold, subtree automatic shift or
explicit path prefix, and diff algorithm (Myers, Minimal, Patience or
Histogram) — while Tier 3 `config/repo` compatibility translation parses
`.gitconfig` (`branch.<name>.mergeOptions`) and sequencer `strategy_opts`
tokens (`ours`, `theirs`, `ignore-space-change`,
`ignore-all-space`, `ignore-space-at-eol`, `ignore-cr-at-eol`,
`renormalize`, `no-renormalize`, `no-renames`, `find-renames[=<n>]`,
`rename-threshold=<n>`, `subtree[=<path>]`, `patience`, `histogram`,
`diff-algorithm=<name>`) in order into those typed options for ort and
its aliases, retaining each strategy's option admission rather than
silently applying ort options to resolve.

## How operations end

**REQ-merge-tree-guarantee** (invariant, refines REQ-operations-guarantee-named): Tree
merging MUST be a pure read-only operation over the supplied object
source, with argument, composition and rebuilt-level admission checks
refused before returning any merged tree.

**REQ-merge-tree-input-check** (behavior): Before returning a merged tree, an
ort merge MUST restrict tree-builder
admission checks to rebuilt levels, validating each and failing a
refusing entry check as invalid merge tree with its path and check,
except that a resolver-caused refusal is invalid seam answer, without
descending into trivially reused subtrees solely for admission
validation.

**REQ-merge-tree-failed-adds** (behavior): Failure or cancellation during
tree merging MUST leave the supplied object source unchanged and return
no partial merged tree as complete.

**REQ-merge-tree-outcomes** (behavior): A merge MUST end in its specified
result, invalid merge options, invalid merge tree, unexpected object
type, invalid seam answer, merge strategy failed, program refused,
storage failure for adapter context access or cleanup, cancelled, or an
error permitted
by a required comparison, content merge, conversion, ancestry, object
view, tree builder or source read, each only with
its defined cause.

**REQ-merge-tree-read-errors** (behavior): Required reads MUST retain their
source error kind and object id on failure, with wrong types reported
as unexpected object type for tree, graph and direct content-merge
reads, carrying expected and actual types, and unreadable link syntax
retaining malformed.

**REQ-merge-tree-live** (behavior): Merging MUST succeed, cleanly or conflicted,
when options and required trees are admitted, required source, graph,
attribute and conversion requests succeed, seams return valid bounded
answers, builders succeed and cancellation
stays unraised.

**REQ-merge-tree-finite** (behavior): Merging MUST finish for finite trees and
histories when every required source and supplied-function request
ends and selected programs answer or cancellation stops them.

**REQ-merge-tree-precedence** (behavior): Merging MUST reject initially
detectable invalid options, format-mismatched tree or commit inputs and
zero/invalid object-id inputs, then already-raised cancellation, before object
reads; a selected driver's missing command follows content merging's
selection-time check.

**REQ-merge-tree-cancel** (behavior): Cancellation observed during merging
MUST stop before its next non-cleanup read or seam request,
without returning a partial merged tree.

**REQ-merge-tree-release** (behavior): Every ending MUST close merge-opened
content streams and release per-call resources while leaving caller-owned
stores under their own lifecycle contracts.

## Interoperation

**REQ-merge-tree-native** (behavior): For canonical input trees whose rebuilt
levels are builder-admitted, matching source and submodule graph and
ref availability, native resolved options (with `merge/text` conflict-marker
presentation and native ort relocation opted into), permitted successful
drivers, adequate result bounds and default path resolver, tree merging
MUST match native Git merge-tree in clean status, higher-stage tuples,
ordered native message types and associated paths at default merge verbosity,
and result tree id on clean merges and unambiguous conflicts, while conflicted
text-blob marker boundaries and non-wire rename similarity tie-breaking follow
the content-merge and comparison contracts.

> Native conformance compares ort tree and commit merges against the
> pinned Git oracle's machine-readable `merge-tree` output with commit-graph
> acceleration disabled, matching base trees or commits, unrelated-history
> admission, typed merge options, attribute answers, label spellings,
> submodule availability and default merge verbosity (`merge.verbosity=2`,
> since verbosity at least five exposes inner virtual-base records that
> this API retains separately as inner provenance), comparing clean/conflicted
> status, higher-stage tuples, NUL-delimited machine conflict-type
> classifications (rather than English explanation text), and the resulting
> tree id on clean merges and unambiguous conflicts.
>
> Deliberate differences include result data instead of stderr notices,
> explicit persistence, path resolver extensions, strict path
> building and command containment. Native merge-tree admits protected
> HFS and NTFS `.git` spellings, including `GIT~1`, and `.gitmodules`
> symbolic links on this platform; the tree builder refuses them on a
> rebuilt level. Empty-tree survival depends on copying versus
> rebuilding: an empty-tree entry matching in all three trees or an
> empty tree inside a copied subtree survives, even within a rebuilt
> ancestor; a non-root directory rebuilt to zero surviving entries is
> omitted.
> These restrictions do not
> redefine malformed object syntax or object views.
