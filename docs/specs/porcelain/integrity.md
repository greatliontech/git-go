# Integrity checking and derived-data repair

Semantic integrity checking (`policy/fsck`, with `fsck.*` severity and
`skipList` translation in `config/repo`) is a pure OS-free diagnostic
composition under [error and cancellation conventions](../contracts/operations.md),
reading the actual object source (reader and scanner capabilities) without
replacement-object substitution and reporting findings as data. Lost-and-found
materialization and physical derived-data repair (`porcelain/maintenance`) are
separate requests under [porcelain compositions](compositions.md).
The pinned Git oracle is the reference for native finding types, not diagnostic prose
or process exit codes.

## Values

**REQ-integrity-storage-capabilities** (structural): Semantic integrity checking
MUST be available over object sources and references without physical
pack inventory, with explicitly requested physical-copy, pack-index or
sidecar checks requiring their declared capabilities and reporting
capability unavailable when absent rather than silently claiming coverage.

**integrity finding** (term): a typed observation with a default and
effective severity, the object id, reference and view, index path or
file it concerns, and structured evidence such as an expected type,
actual type, source link, byte position or failed check; native object
checks use Git's fsck message ids, while native diagnostics lacking a
message id retain their diagnostic category separately.

**integrity report** (term): immutable findings together with the
requested scope, checked subjects, completed checks, excluded subjects
and dependency errors, distinguishing complete verification,
interrupted or damage-blocked checks and uncheckable absent optional
structures (a MIDX, commit-graph or bitmap that is not present);
an empty finding set alone does not mean the repository is sound.

**check scope** (term): explicit selections of object identity and
content checks, object connectivity, references and reference
history, the current index and other registered worktree indexes,
and pack-index and accelerator agreement with authoritative objects,
with local or supplied-alternate sources, reachability roots and
unreachable/dangling reporting choices.

**repair** (term): an explicit rebuild of selected derived
pack indexes, MIDX, commit-graphs or bitmaps from authoritative kept
forms, never a rewrite of damaged objects, promisor marks,
ages, recorded entry checksums, references, histories or index entries.

**REQ-integrity-inputs** (structural): Checking MUST take the repository or
explicit readable parts, source set, scope, roots, shallow and
promised boundaries, strictness, severity overrides, skip-id set,
object-name choice and cancellation as values.

**REQ-integrity-default-scope** (behavior): The ready-made full check MUST
select every scope category, local and supplied alternate objects,
history roots and dangling reporting, with strictness, object naming
and all-unreachable reporting disabled unless selected.

**REQ-integrity-composition** (invariant, refines REQ-porcelain-composition): Checking
and repair MUST retain the parsing, authority, publication and
exclusion contracts of their dependencies, without inventing another
storage format or weakening a dependency's admission rules.

**REQ-integrity-readonly** (invariant): Checking
MUST change no object, root, age, reference, log, file, index,
fingerprint, accelerator, configuration or lock file, including when
it finds damage.

**REQ-integrity-no-fetch** (invariant): Checking MUST perform no fetch,
including a promised-object fetch selected by a repository's ordinary
like-git read policy.

**REQ-integrity-provenance** (behavior): A report MUST retain the source and
scope of each finding, distinguishing a checked sound object from an
unchecked, excluded, promised-absent or undecodable one.

## Identity and object content

**REQ-integrity-enumeration** (behavior): Full object scope MUST enumerate
the selected object store through the object scanner and check
every yielded object id, without using reachability as permission to
omit unreferenced held objects.

**REQ-integrity-identity** (behavior): Identity checking MUST read each object
through a hash- and length-verifying object-reader stream
to EOF, retaining size, framing and digest-mismatch failures.

**REQ-integrity-identity-findings** (behavior): A verifying read failure MUST
be recorded with its source error and id, using the native `hash
mismatch` category only when an actual digest disagreement is
established, rather than labelling every corrupt read a hash mismatch.

**REQ-integrity-raw-check** (behavior): Raw object validation MUST check an
object's raw declared kind and payload bytes against the active object-policy
rule set and severity policy without round-tripping the object through a
canonicalizing builder.

**REQ-integrity-raw-checks** (behavior): Full content checking
MUST apply raw object validation (under REQ-object-builder-raw-check through
REQ-object-builder-check-data) to each object's original declared kind and raw
content bytes using the supplied severity policy, sharing the same
`policy/objpolicy` rules used by object-admission validation decorators.

**REQ-integrity-metadata-context** (behavior): For each non-symlink `.gitmodules` or
`.gitattributes` tree entry encountered during content checking, checking MUST
record its target id as requiring contextual content checking without claiming
blob content checks have run until those blobs are evaluated.

**REQ-integrity-context-checks** (behavior): Full content checking MUST compose
contextual metadata checks (REQ-integrity-metadata-context) over the selected
reachable object set and its object reader, retaining tree-entry provenance
and the supplied severity policy for `.gitmodules`, `.gitattributes`,
`.gitignore` and `.mailmap` using the submodule declaration and attribute rules
contracts (`gitmodulesBlob`, `gitmodulesMissing`, `gitmodulesLarge`,
`gitmodulesParse`, `gitmodulesName`, `gitmodulesPath`, `gitmodulesUpdate`,
`gitmodulesUrl`, `gitattributesBlob`, `gitattributesMissing`,
`gitattributesLarge`, `gitattributesLineLength`), with absent promised metadata
classified under REQ-integrity-promised rather than as a missing-object integrity
error.

**REQ-integrity-physical** (behavior): Full directory object checking MUST
invoke brick-level physical verification across the directory store bricks
(`stores/object/loose`, `stores/object/pack`, `stores/object/midx`, and
composite `gitdir` object stores, composing REQ-object-directory-physical-verify,
REQ-object-directory-physical-pack, REQ-object-directory-physical-loose and
REQ-object-directory-physical-sidecars), checking each stored
copy independently rather than allowing one intact duplicate to certify
another, with reconstructed object bytes also passed to raw object validation.

**REQ-integrity-view-checks** (behavior): Link extraction MUST compose
[object views and links](../object/views.md), retaining malformed as evidence
when complete link parsing fails, without treating uninterpretable
optional identity fields as unreadable links.

**REQ-integrity-check-mapping** (behavior): Local content findings MUST use
the builder fsck table's native ids and conditions, with the following
grouping identifying the rules applied rather than replacing their
byte-level definitions.

| Rules | Native finding ids |
|---|---|
| Raw stored type | unknownType |
| Tree framing | badTree, emptyName |
| Tree names | fullPathname, hasDot, hasDotdot, hasDotgit |
| Tree names and ids | largePathname, nullSha1 |
| Mode spelling/value | zeroPaddedFilemode, badFilemode |
| Tree order and uniqueness | duplicateEntries, treeNotSorted |
| Metadata links | gitmodulesSymlink, gitattributesSymlink |
| Metadata links | gitignoreSymlink, mailmapSymlink |
| Header envelope | nulInHeader, unterminatedHeader |
| Commit links | missingTree, badTreeSha1, badParentSha1 |
| Commit identities | missingAuthor, multipleAuthors |
| Commit identities | missingCommitter |
| Identity name | missingNameBeforeEmail, missingSpaceBeforeEmail |
| Identity delimiters | badName, missingEmail, badEmail |
| Identity date | missingSpaceBeforeDate, badDate, zeroPaddedDate |
| Identity date | badDateOverflow, badTimezone |
| Commit body | nulInCommit |
| Tag target | missingObject, badObjectSha1 |
| Tag type | missingTypeEntry, missingType, badType |
| Tag name | missingTagEntry, missingTag, badTagName |
| Tag identity | missingTaggerEntry |
| Tag extra headers | badGpgsig, badHeaderContinuation |
| Tag extra headers | extraHeaderEntry when elevated |

> A missing target object is the native `missing` diagnostic, not
> missingObject: missingObject means a tag lacks its object header.
> Similarly, missingTree concerns the initial commit header, not
> absence of the tree named by a valid header. The sha1 suffixes are
> native message names under both hash formats.
> Builder-only input errors such as duplicateParent, reservedHeader,
> unencodableName and signatureBoundary are not raw fsck findings.
> Reconstructing an object through a builder would canonicalize away
> precisely the byte defects the check needs to inspect.

## Connectivity and roots

**REQ-integrity-closure** (behavior): Full connectivity scope MUST check every
link of every held object enumerated in scope against the selected
sources with the expected object type, using removal's reachability
relation and the link reader, including links from unreachable objects.

**REQ-integrity-links** (behavior): A missing nonexempt target or wrong-type
target MUST produce native `broken link` or `wrong object type in
link` finding data with source id, target id and expected and observed
type, with missing targets also identifiable by the `missing`
diagnostic category.

**REQ-integrity-boundaries** (behavior): Connectivity checking MUST retain
shallow and promised absence exemptions from their owning contracts,
checking a held target's type even behind a boundary and excluding
gitlinks, which name objects in another repository, from local links.

**REQ-integrity-promised** (behavior): An observed absent promised target
MUST produce a distinct `promised` observation with its id and
provenance, rather than a missing-object integrity error or a fetch.

**REQ-integrity-connectivity-only** (behavior): Connectivity-only mode MUST
check reachable links and target presence/type without identity
checking any object or applying local or contextual semantic checks,
with REQ-integrity-identity and REQ-integrity-physical inapplicable in this mode,
omitting packed-source MIDX and bitmap verification and reading
unreachable nonblob links only when needed to classify
dangling objects, with the omitted checks named in the report.

**REQ-integrity-roots** (behavior): Native-style reachability selection MUST
use supplied object tips when present, otherwise reference tips and
all registered worktree HEADs and indexes, adding history ids when
history-root selection is enabled without explicit tips and index
roots with explicit cache selection, retaining absent history ids as
sentinels rather than missing objects.

**REQ-integrity-unreachable** (behavior): Unreachable reporting MUST identify
held objects outside the selected roots' closure, without treating
their mere unreachability as damage or as permission to collect them.

**REQ-integrity-native-empty-roots** (behavior): Like-git translation with no
usable reference or explicit object roots MUST suppress all-unreachable
reporting and return the native no-default-references notice as data,
retaining dangling reporting and any selected index checks.

**REQ-integrity-dangling** (behavior): Dangling reporting MUST identify
unreachable held objects with no incoming link from any held object
in the checked graph, including incoming links from other unreachable
objects, with unreachable reporting taking precedence over duplicate
dangling presentation for the same object as in native fsck.

**REQ-integrity-name-objects** (behavior): Requested object names MUST be
returned as reachability provenance data alongside ids, using root
reference or history position, parent steps and tree path components
where known, without substituting a name for the object's identity.

> Divergence: full checking diagnoses links on unreferenced objects.
> Probe: storing a raw well-formed commit naming an absent tree leaves
> native full fsck exiting zero with only a dangling-commit notice until
> a reference names that commit, at which point native fsck reports a
> broken link and missing tree. Connectivity-only mode intentionally has
> the narrower reachable scope.
>
> Divergence: promised absence is visible structured data here. Probe:
> packing that commit with a `.promisor` marker and configuring a
> promisor remote causes native full fsck to report nothing and exit
> zero without fetching, whereas a marker without configured promisor
> support does not enable that native exemption: native `fsck` disables
> lazy fetch and, only when a promisor remote is configured, builds its
> promisor-exempt set from objects stored in `.promisor`-marked packs
> together with their direct outgoing tree, commit and tag target links.

## References, history and indexes

**REQ-integrity-references** (behavior): Reference scope MUST compose
REQ-reference-verify through REQ-reference-verify-observation, passing supplied
strictness and per-id overrides through REQ-reference-verify's shared
severity-policy input,
with the selected layout's REQ-reference-files-verify-scope through
REQ-reference-files-verify-packed or REQ-reftable-verify and REQ-reftable-verify-damage,
then listing and resolution in
every selected view for target presence and HEAD and branch commit
type under REQ-reference-batch-commit, retaining raw findings independently
of whether ordinary reads accept the bytes.

**REQ-integrity-unborn** (behavior): An admitted unborn symbolic reference
MUST remain an unborn observation rather than a missing-object
finding, without exempting a malformed symbolic value or a missing
object named by a direct reference.

**REQ-integrity-history** (behavior): History scope MUST read retained
histories under REQ-reference-history-read and the layout's decoding rules,
checking each non-absent old and new id for object presence without
assuming every historical id is a commit, and retaining corruption
instead of silently dropping undecodable lines.

**REQ-integrity-indexes** (behavior): Index scope MUST read selected index
snapshots through their stores, including registered unavailable
worktrees' administrative indexes, check each local object-bearing
entry against its mode's expected type and retain layout checksum,
order and extension errors without refreshing fingerprints.

**REQ-integrity-index-exemptions** (behavior): Index checking MUST preserve
gitlink and intent-to-add semantics from the index contract, without
requiring gitlink commits in the superproject or treating intent to
add as proposed file content.

## Pack-index and accelerator agreement

**REQ-integrity-pack-index** (behavior): Full pack-index checking MUST compare
exposed kept forms and pack-index locations with object reads
and REQ-object-directory-physical-verify, composing REQ-object-directory-midx-verify and
REQ-object-directory-midx-verify-reverse for MIDX agreement, preserving the
distinction between corrupt metadata and an absent object without
treating optional lookup fallback as successful verification.

**REQ-integrity-midx-selection** (behavior): Like-git MIDX verification MUST
run for each selected directory source when full packed checking is
enabled and core.multiPackIndex is true, with connectivity-only
omitting this check and each disabled or absent selection recorded.

**REQ-integrity-commit-graph** (behavior): Graph checking MUST compose
REQ-commit-graph-verify through REQ-commit-graph-verify-bloom against authoritative
objects, including chain bases, parent order, tree ids, committer
times, generations and changed-path false negatives.

**REQ-integrity-graph-selection** (behavior): Like-git graph verification
MUST apply the resolved core.commitGraph gate to every selected
directory source, verifying each source's graph or chain when enabled
and recording exclusion when disabled, rather than verifying only the
first graph that ordinary accelerated lookup would use.

**REQ-integrity-bitmaps** (behavior): Bitmap checking MUST compose
REQ-bitmap-verify and REQ-bitmap-verify-sets, reporting association, checksum,
type-partition and reachability disagreements under the target's
validated position mapping.

**REQ-integrity-accelerator-report** (behavior): An accelerator finding MUST
retain its dependency's file and record evidence as a typed category,
without inventing a native fsck message id for a diagnostic Git does
not identify through its fsck message table.

> Inherited divergence: graph verification recomputes generations and
> Bloom membership, and bitmap verification compares complete sets.
> Native graph verification does not prove Bloom membership and uses
> weaker generation checks; an all-zero Bloom filter with a valid
> trailer passes native verification. Physical checking additionally
> retains the directory verifier's exhaustive-copy and sidecar checks.

## Native type and severity vocabulary

**REQ-integrity-severity** (behavior): Findings MUST preserve their native
default classification and separately expose effective severity,
using the complete native Git finding vocabulary below without equating
severity with the operation's success or failure.

The two fatal classifications are `nulInHeader` and
`unterminatedHeader`; Git reports them as errors and refuses severity
demotion. Other defaults are:

| Default | Native ids |
|---|---|
| error | badHeaderContinuation, badDate, badDateOverflow |
| error | badEmail, badGpgsig, badHeadTarget, badName |
| error | badObjectSha1, badPackedRefEntry, badPackedRefHeader |
| error | badParentSha1, badReferentName, badRefContent |
| error | badRefFiletype, badRefName, badRefOid, badTimezone |
| error | badTree, badTreeSha1, badType, duplicateEntries |
| error | gitattributesBlob, gitattributesLarge |
| error | gitattributesLineLength, gitattributesMissing |
| error | gitmodulesBlob, gitmodulesLarge, gitmodulesMissing |
| error | gitmodulesName, gitmodulesPath, gitmodulesSymlink |
| error | gitmodulesUpdate, gitmodulesUrl |
| error | missingAuthor, missingCommitter, missingEmail |
| error | missingNameBeforeEmail, missingObject |
| error | missingSpaceBeforeDate, missingSpaceBeforeEmail |
| error | missingTag, missingTagEntry, missingTree |
| error | missingType, missingTypeEntry, multipleAuthors |
| error | packedRefEntryNotTerminated, packedRefUnsorted |
| error | treeNotSorted, unknownType, zeroPaddedDate |
| warning | badReftableTableName, emptyName, fullPathname |
| warning | hasDot, hasDotdot, hasDotgit, largePathname |
| warning | nullSha1, nulInCommit, zeroPaddedFilemode |
| info | badFilemode, badTagName, emptyPackedRefsFile |
| info | gitattributesSymlink, gitignoreSymlink, gitmodulesParse |
| info | mailmapSymlink, missingTaggerEntry, refMissingNewline |
| info | symlinkRef, symrefTargetIsNotARef, trailingRefContent |
| ignore | extraHeaderEntry |

**REQ-integrity-strict** (behavior): Strict checking MUST promote native
warning defaults to effective error while leaving informational
defaults informational, with explicit per-id overrides taking
precedence, as Git's severity selection does.

**REQ-integrity-overrides** (behavior): Compatibility translation MUST accept
`fsck.<msg-id>` values `error`, `warn` or `ignore` for known native ids,
reject unknown ids or invalid values as invalid configuration, and
refuse demotion of the two fatal classifications, also accepting
`fsck.largePathname=<type>:<N>` with a native signed-size integer N,
passing severity and N through the severity policy's pathname
byte limit under REQ-object-builder-raw-policy in [builders](../object/builders.md)
and retaining its configuration origin.

**REQ-integrity-skips** (behavior): The supplied skip set MUST suppress local
object-check diagnostics for its ids without skipping identity reads,
connectivity, reference targets or index targets, retaining the skip
selection as report data rather than presenting it as checked content.

**REQ-integrity-skip-config** (behavior, refines REQ-config-core): Compatibility
translation MUST read `fsck.skipList` only through permitted supplied
path-authorized file access into a same-format full-id set, allowing comments,
blank lines, surrounding whitespace, duplicates and arbitrary order,
and reject a malformed entry as invalid configuration with origin.

**REQ-integrity-severity-is-not-validity** (invariant): Severity overrides
and skip selections MUST NOT make malformed content parseable, make
an absent object held or authorize repair of authoritative content.

**REQ-integrity-config-isolation** (invariant): Integrity checking MUST use
only its supplied fsck settings, without inheriting receive.fsck.* or
fetch.fsck.* as fallback policy.

> Error severity is report data here; a completed check with findings
> is successful examination, not a failed attempt to examine.

### Finding producers

**REQ-integrity-type-producers** (behavior): Repository-wide integrity checking and
object-policy validation MUST produce every native finding id below when the
named object-policy rule or brick-level physical verifier establishes that
condition in selected scope under the shared severity policy, applying
skip ids only under REQ-integrity-skips and retaining non-message-id diagnostics as
separate typed categories.

| Producer | Native ids or category |
|---|---|
| Raw object validation (`REQ-object-builder-raw-check`) | Every id in REQ-integrity-check-mapping |
| Raw header/type inspection during object validation | unknownType, exact type bytes |
| Contextual metadata rules (`REQ-integrity-context-checks`) | gitmodulesBlob, gitmodulesMissing |
| Contextual metadata rules (`REQ-integrity-context-checks`) | gitmodulesLarge, gitmodulesParse |
| Contextual metadata rules (`REQ-integrity-context-checks`) | gitmodulesName, gitmodulesPath |
| Contextual metadata rules (`REQ-integrity-context-checks`) | gitmodulesUpdate, gitmodulesUrl |
| Contextual metadata rules (`REQ-integrity-context-checks`) | gitattributesBlob, gitattributesMissing |
| Contextual metadata rules (`REQ-integrity-context-checks`) | gitattributesLarge, gitattributesLineLength |
| `fsck` reference rules (`REQ-reference-verify-common`) | badRefOid, badHeadTarget |
| `fsck` reference rules (`REQ-reference-verify-common`) | badReferentName, symrefTargetIsNotARef |
| Files reference physical verification (`REQ-reference-files-verify-loose`) | badRefFiletype, badRefName, badRefContent |
| Files reference physical verification (`REQ-reference-files-verify-loose`) | symlinkRef, refMissingNewline |
| Files reference physical verification (`REQ-reference-files-verify-loose`) | trailingRefContent |
| Files reference physical verification (`REQ-reference-files-verify-packed`) | badRefFiletype, emptyPackedRefsFile |
| Files reference physical verification (`REQ-reference-files-verify-packed`) | badPackedRefHeader, badPackedRefEntry |
| Files reference physical verification (`REQ-reference-files-verify-packed`) | packedRefEntryNotTerminated |
| Files reference physical verification (`REQ-reference-files-verify-packed`) | badRefName, packedRefUnsorted |
| Reftable verification (`REQ-reftable-verify`) | badReftableTableName and common value checks |
| Brick-level physical verification (loose, pack, MIDX, composite directory) | hash mismatch; source errors |
| Link reader and reachability | broken link, missing, wrong type |
| Root classification | unreachable, dangling, promised |
| Index and history readers | Layout damage and target diagnostics |
| MIDX, graph and bitmap verifiers | File/entry disagreement categories |

> On an intact store populated only by successful library writes,
> malformed-link states cannot have been admitted: badTree framing,
> emptyName, missingTree, badTreeSha1, nonhex or malformed positional
> parent lines, missingObject, badObjectSha1, missingTypeEntry,
> missingType, unknown declared tag type, missingTagEntry and
> missingTag, where their condition violates the link grammar. A final
> truncated parent-looking line is not a positional parent under that
> grammar, so badParentSha1 is not excluded categorically. Likewise
> nulInHeader can concern an optional header after readable links.
>
> Store admission does not exclude missingAuthor, badTimezone,
> zeroPaddedFilemode, badFilemode, unsafe names, duplicate tree entries,
> nulInCommit or missingTaggerEntry. Builder output is stricter, but
> raw writes admit arbitrary readable bytes. Missing links, wrong-type
> links and hash mismatch cannot arise through successful publication
> in intact cooperating storage; native writes, storage damage and
> already incomplete input repositories can expose them. No native
> finding id is universally impossible for an external directory.

## Lost-found files

**REQ-integrity-lost-found** (behavior): Explicit lost-found writing MUST
run a full object and connectivity check with history roots disabled,
then, only after that examination completes successfully, write every
verified dangling object selected by REQ-integrity-dangling, independently of
diagnostic presentation choices, taking the repository file tree and
cancellation as explicit inputs and retaining the
check's findings in its result.

**REQ-integrity-lost-found-bytes** (wire): Lost-found output MUST use the
repository common directory's `lost-found/commit/<id>` for commits and
`lost-found/other/<id>` for blobs, trees and tags, with the full
lowercase id as filename, exact content bytes for blobs and the full
id followed by LF for every other type, without object-name aliases,
including when invoked from a linked worktree.

**REQ-integrity-lost-found-guarantee** (invariant): Lost-found writing MUST
proceed file by file in unsigned id order, each replaced
atomically by durable temporary-sibling rename under
REQ-filesystem-publish-bytes, leaving existing unselected files untouched and
reporting completed, uncertain and unattempted paths on every stop.

**REQ-integrity-lost-found-authority** (invariant): Lost-found files MUST
remain ordinary auxiliary files, unlisted by the object store and
absent from collection roots, with no object, reference or age change
and no promise that their named objects remain held after checking.

**REQ-integrity-lost-found-endings** (behavior): Lost-found writing MUST
succeed with its integrity report and file update results when full
checking and all selected reads and publications succeed, otherwise
retain the check, source or file-tree error and completed prefix,
check cancellation before reads, stop between files on cancellation
and finish an active rename's durability or report outcome unknown.

> Native writes blobs verbatim and trees, commits and tags as id text.
> Native unreachable reporting runs before lost-found writing;
> this explicit export keeps artifact writing separate from read-only
> reporting. This operation completes checking before writing and
> replaces each file durably, whereas native fsck writes while reporting
> dangling objects.

## Repair

**REQ-integrity-repair-inputs** (structural): Repair MUST take the selected
derived structures, authoritative source and pack inventory, output layout,
writer options, finite wait bounds and cancellation,
separately from a check request or a previous report.

**REQ-integrity-repair-authority** (invariant): Repair MUST preserve every
authoritative stored object and recorded entry checksum, without
adopting unlisted forms, refreshing ages or recovering damaged object
content from another repository.

**REQ-integrity-repair-compose** (behavior): Repair MUST rebuild pack-index
locations, directory MIDX through REQ-object-directory-midx-write,
graph data through the commit-graph writer and bitmap data through
the bitmap writer, using authoritative kept objects rather than the
suspect accelerator as authority for its own replacement.

**REQ-integrity-repair-hold** (behavior): Repair MUST compose an exclusive
REQ-object-removal-maint-hold from before its first authoritative read through
last durable publication, supplying that hold under
REQ-object-directory-midx-hold, REQ-object-removal-graph-hold-input and
REQ-bitmap-inputs without nested acquisition, retaining writer locks and
REQ-object-removal-maint-hold-use through REQ-object-removal-maint-hold-live on every ending.

**REQ-integrity-repair-guarantee** (invariant): Repair MUST proceed in ordered
phases across structures under REQ-object-directory-midx-sidecars,
REQ-commit-graph-write-guarantee and REQ-bitmap-write-guarantee, retaining graph
single-to-split conversion's two atomic steps and ordered MIDX
cleanup under REQ-object-directory-midx-cleanup, with replacement durable before
retirement of any old file.

**REQ-integrity-repair-success** (behavior): Successful repair MUST return
the structures and covered objects rebuilt, files written,
superseded, removed and retained, and each dependency's update summary,
without claiming that unrelated findings have been repaired.

**REQ-integrity-repair-damage** (behavior): Repair finding corrupt source
forms MUST retain the rebuild operation's corrupt ending and
unchanged subject, rather than infer
missing authoritative data from remaining readable packs.

## Options, results and endings

**REQ-integrity-options** (structural): Typed integrity-check options MUST
offer explicit controls for alternate-source inclusion, full
object/physical/metadata verification versus connectivity-only mode,
strict warning-to-error severity promotion, reference verification and
roots, reflog-history verification and roots, index verification and
cache roots, and structured report collections for dangling objects,
unreachable objects, reachability path/name provenance, examined
annotated-tag target records and parentless root-commit records, with
none of those observation toggles changing reachability roots or
promoting benign observations to damage.

**REQ-integrity-excluded-options** (behavior): Read-only integrity checking
MUST leave `lost-found/` unwritten unless the explicit check-then-write
lost-found operation of REQ-integrity-lost-found is invoked and reject
contradictory scope combinations during option admission as invalid
porcelain options before storage reads.

**REQ-integrity-success** (behavior): A completed check MUST return its
integrity report, including all obtained findings, with a clean
classification only when every applicable requested check completed
without damage or skipped content, distinguishing absent optional
MIDX, graph or bitmap structures from damage-blocked or interrupted
examination and keeping promised absence explicit.

**REQ-integrity-partial** (behavior): A check interrupted by an operational
read failure or cancellation MUST return its error with the partial
report and remaining scope, retaining already established findings
without claiming that the unexamined portion is sound.

**REQ-integrity-data-damage** (behavior): Established data damage MUST be
retained as findings while independent checks continue, recording a
dependent check blocked by that damage as incomplete coverage data,
but propagating an operational read failure under REQ-integrity-partial
with the partial report rather than treating it as damage alone.

**REQ-integrity-concurrent** (behavior): Checking MUST retain each source,
reference and index read's concurrency guarantees, recording observed
absence or replacement with that provenance rather than asserting an
atomic whole-repository snapshot.

**REQ-integrity-endings** (behavior): Checking or repair MUST end only in its
specified report or repair result, invalid porcelain options,
invalid configuration, cancelled, or an error permitted by a required
object source, raw or contextual checker, link reader, reference,
index, pack-index, maintenance lock hold, graph, bitmap,
repository or file-tree operation, preserving its cause and data.

**REQ-integrity-precedence** (behavior): Checking and repair MUST apply
REQ-porcelain-precedence before reads, retaining dependency input-error
precedence before rebuild publication.

**REQ-integrity-live** (behavior): Checking MUST return its specified report
when inputs are admitted, finite selected data can be examined and
dependencies and storage answer without operational failure and
cancellation stays unraised, with damage and its blocked dependent
checks reported as data rather than a false clean result.

**REQ-integrity-repair-live** (behavior): Repair MUST return its specified
result when inputs are valid, authoritative
inputs meet the selected writers' success conditions, their locks and
maintenance lock holds remain valid, storage and durability succeed and
cancellation remains unraised.

**REQ-integrity-finite** (behavior): Each operation MUST finish for finite
inputs when every dependency answers and required records stop being
replaced, or cancellation is raised, releasing its streams and
finishing only work needed by its active publication guarantee.

**REQ-integrity-oracle** (behavior, refines REQ-conformance-compare-data): Native
comparisons MUST compare finding type, concerned id or path and
severity for the same source and scope,
not translated wording, output order, exit status or incidental object
names, accounting separately for the stated stronger checks and
explicitly excluded scope.
