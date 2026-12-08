# Replacement references

Replacement is an explicit object-reader
decorator over [object sources](../object/source.md), never a rewrite of
an object store. Reference changes (`refs/replace/<id>`) compose
[repository batches](../repository/assembly.md) and
[references](../references/store.md).
[Operations](../contracts/operations.md) and
[porcelain](compositions.md) govern their guarantees and endings.
The native baseline is the pinned Git oracle.

## Values and boundary

**replacement reference** (term): a direct reference `refs/replace/<id>`
whose suffix identifies the original object and whose value names the
replacing object in the same repository hash format.

**replacing source** (term): an opt-in adapter over an object source
and an immutable replacement mapping, yielding selected-object content
for a requested original id with both ids retained as provenance.

**graft** (term): a replacement commit constructed from an original
commit with an explicitly supplied ordered parent list, then published
and installed as a replacement reference.

**replacement type mismatch** (term): the error kind caused by a
replacement edge whose held original and target have different object
types, carrying both ids and observed types.

**replacement chain refused** (term): the error kind caused by a
lookup visiting an id twice or needing five replacement edges,
or creation naming the same original and target id, carrying the
requested id and traversed chain or proposed self edge.

**invalid replacement** (term): the error kind caused by an entry
selected as a replacement having a noncanonical full-id suffix, a
symbolic or broken value, or a duplicate original id in supplied data.

**REQ-replace-inputs** (structural): Operations MUST take the
base source, replacement values or reference view, hash format,
resolved operands and options, cancellation and optional event sink
explicitly, with changing compositions also taking the repository (or
narrow object store and reference store/batch
capabilities) when needed and dependency wait bounds.

**REQ-replace-store** (invariant): Unwrapped source reads, verifying reads,
store writes and publication checks MUST retain their original
object-id and stored-content rules without consulting replacements.

**REQ-replace-opt-in** (invariant): Replacement interpretation MUST occur
only through a caller-selected replacing source, never because a
store happens to have `refs/replace/` references.

**REQ-replace-map** (behavior): Adapter construction MUST capture its
replacement values through the reference listing's stated consistency
or supplied values, retaining the captured immutable mapping for its
lifetime rather than rereading references halfway through a chain.

**REQ-replace-name** (wire): Replacement creation MUST use `refs/replace/`
followed by the original non-absent id's complete lowercase hexadecimal
text, 40 bytes for SHA-1 or 64 for SHA-256, with a direct non-absent
target value encoded by the reference layout.

**REQ-replace-invalid** (behavior): Adapter construction MUST fail as
invalid replacement when any selected mapping entry violates that
entry's name or value rules, preserving the offending reference data.

> REQ-object-source-header and REQ-object-source-content apply: the wrapper
> keeps the selected Y's stored form under requested X for reading.
> That form is intentionally unsound under X. A verifying source above
> the wrapper detects this as corrupt, just as for any unsound form;
> verification below it instead checks the unwrapped form under Y.

## Lookup

**REQ-replace-chain** (behavior): Lookup MUST repeatedly follow the captured
mapping until an id has no replacement, admitting at most four edges
and failing as replacement chain refused on a repeated id or a fifth
edge, including a self replacement.

**REQ-replace-type-read** (behavior): A replaced lookup in the replacement reader
MUST read the original and replacement objects through the unwrapped
object reader for every traversed replacement edge and fail as
replacement type mismatch when their object kinds differ before returning
the replacement object.

**REQ-replace-read** (behavior): A successful object read or
existence check on the replacement decorator MUST return the
final selected object's view (its kind, size and payload
reader) or presence from the underlying store, retaining requested and
selected object ids as provenance.

**REQ-replace-stream** (invariant): The object payload reader returned by
a replaced read MUST stream directly from the selected replacement object in
the underlying object reader for its entire lifetime, retaining its
termination, cancellation, close and error behavior without performing a
second replacement lookup.

**REQ-replace-enumeration** (behavior): When the underlying store implements
prefix resolution or object scanning, the
replacement decorator MUST delegate prefix resolution and scanning directly to the
unwrapped store, without inventing held originals from `refs/replace/`
suffixes or hiding replacement targets.

**REQ-replace-no-write** (invariant): Adapter construction, lookup and
listing MUST alter no object, reference, age, accelerator or cache.

> Divergence: Native Git does not check object kinds on replacement reads
> and forced creation bypasses its kind check, allowing a commit to be
> replaced by a blob. Both creation and reading refuse mismatched kinds
> here, retaining the same-kind invariant. A missing original also fails
> its required object read here; native lookup can read a target without
> the original being held.
>
> Probe: A->B->C->D->E reads E; adding E->F fails with depth exceeded:
> native replacement lookup allows five loop iterations, including the
> final no-replacement check, so at most four edges can be traversed.
>
> Divergence: selected malformed names fail construction rather than
> being ignored with a warning or partially parsed. Native
> replacement-ref registration parses the hex prefix of the last
> slash-separated path component without requiring the hex digits to
> consume that entire component; creation here always emits the
> canonical name above.

## History, integrity and transport

**REQ-replace-history** (behavior): Replacement-aware history MUST
compose the replacement overlay over the same replacing source
for commit traversal, ancestry, merge bases and merge inputs, retaining held
requested ids as vertices and REQ-revision-walk-cycle for walked parent cycles.

**REQ-replace-accelerator** (invariant): Replacement-aware history MUST
bypass commit-graph data,
generations, Bloom filters and bitmaps for a replaced commit or any
commit whose ancestry contains a replacement, retaining accelerators
only where the overlay establishes their answers remain valid.

**REQ-replace-graph-write** (behavior): Explicit repository commit-graph
writing MUST use the unwrapped object store under the graph writer's
ordinary rules, without writing replacement-derived data under
original ids or refusing merely because replacement refs exist.

**REQ-replace-roots** (invariant): Removal and connectivity MUST use the
unwrapped store and ordinary repository roots: a replacement's value
roots its target, while its name's original-id suffix adds no root.

**REQ-replace-kept-original** (behavior): Removal of an original MUST follow
[object removal](../object/removal.md), including REQ-object-removal-removes,
without additional retention from replacement interpretation.

**REQ-replace-transport** (invariant): Fetch and push of replacements MUST
use ordinary explicit refspec mapping, with served packs and their
connectivity selected from unwrapped objects under
REQ-upload-pack-walk and REQ-upload-pack-pack in [upload](../transport/upload.md), never
substituting bytes under a transmitted original id.

**REQ-replace-disable** (behavior): Compatibility translation MUST map an
explicit replacement-disabled option, supplied `GIT_NO_REPLACE_OBJECTS`
presence and `core.useReplaceRefs=false` to use of the unwrapped
object reader, without changing a process-global switch or the stored
references.

> Divergence: the core adapter is opt-in; native ordinary history reads
> use replacements by default, whereas integrity checks, pruning, pack
> indexing, object unpacking, upload-pack and pack-objects use the
> unwrapped store.
>
> Native commit-graph read admission disables graph acceleration when an
> active replacement map is enabled, while explicit reachable
> commit-graph writing disables replacements first and still writes a
> graph when replacement refs exist. Existence of the reference alone is
> not a blanket writer refusal. Unreachable object analysis without
> reflogs reports original A unreachable when only `refs/replace/A`
> points to B and no other root reaches A.
>
> Divergence: for A with child B, replace A by A' whose parent is B.
> Native history traversal exits after B and A in default order or emits
> no commits in topological or date order without looping; a walk meeting
> B->A->B here fails as graph cycle, naming that cycle rather than
> silently truncating it. Native commit-graph compatibility disables the
> whole accelerator under replacements; this overlay retains its
> unaffected portion.

## Reference compositions

**REQ-replace-create** (behavior): Creation with distinct ids MUST check both
unwrapped objects through the object reader for equal object kind,
then install the replacement in one repository batch, expecting absence by
default or the observed reference value when force overwrite was selected.

**REQ-replace-create-self** (behavior): Creation with equal original and
target ids MUST fail as replacement chain refused before a batch,
carrying that self edge even when force overwrite was selected.

> Divergence: native self-replacement creation succeeds and later reads
> fail with depth exceeded. Creation here refuses that unusable edge.

**REQ-replace-force** (invariant): Force overwrite MUST authorize replacing an
existing reference only, without bypassing type, target durability,
expectation or name checks.

**REQ-replace-delete** (behavior): Deletion MUST resolve every requested
original id and submit its named replacement deletion with the observed
value expectation through one repository batch, preserving object
content and reporting missing references under the batch contract.

**REQ-replace-list** (behavior): Listing MUST enumerate `refs/replace/` in
reference order and match its suffix against the supplied native
case-sensitive wildcard pattern, default `*`, returning structured
replacement records carrying reference name, original and target
object ids, and, when unwrapped kind inspection is requested, both
unwrapped object-kind values.

**REQ-replace-graft** (behavior): Grafting MUST read the original commit without
replacement, splice its positional parent lines in the original bytes
with one `parent <full-id>` and LF per supplied peeled commit in caller
order, retaining duplicate parents, and submit the result through
REQ-replace-publish-content.

**REQ-replace-graft-fields** (behavior): Grafting MUST preserve every byte
outside the spliced parent region except `gpgsig` and `gpgsig-sha256`
headers and their space-led continuation lines, which are removed,
refusing as porcelain precondition failed when a retained mergetag
no longer names a supplied parent.

> Grafting with duplicate parents writes both parent lines, retains
> `encoding ISO-8859-1`, `x-custom foo` and its continuation byte for
> byte, and removes signature headers and their continuations.
> Divergence: with immediately adjacent `gpgsig` and `gpgsig-sha256`
> records, native commit-signature stripping retains the first signature;
> both invalidated signatures are removed here.

**REQ-replace-graft-equal** (behavior): A graft producing the original id
MUST fail as porcelain precondition failed for direct graft requests
and return unchanged for graft-file conversion.

**REQ-replace-convert** (behavior): Graft-file conversion MUST read supplied
`info/grafts` content as LF/CRLF lines, skip empty or whitespace-only
lines and lines starting with `#`, split other lines by space, tab,
LF and CR into an original and ordered parents, compose grafts in
file order, and remove
the input file through its supplied file tree only after all lines
complete successfully or unchanged.

**REQ-replace-edit** (behavior): Raw-payload replacement MUST take
caller-supplied replacement content bytes of the original object kind
through REQ-replace-publish-content, refusing unchanged content as porcelain
precondition failed without spawning an external editor.

**REQ-replace-publish-content** (behavior): Graft and raw-payload publication MUST
persist the exact resulting bytes by object kind, length and content through
object persistence into the object store, then compose
REQ-replace-create with the selected reference expectation, retaining link
checks without rebuilding fields.

**REQ-replace-options** (behavior): Replacement operations MUST reject
alternate replacement namespaces outside `refs/replace/` (such as
`GIT_REPLACE_REF_BASE`) as invalid porcelain options before changing state.

> Divergence: native edit mode spawns an interactive editor and parses
> pretty-printed tree text; this operation accepts raw replacement bytes
> directly. Native graft-file conversion continues after a failed line;
> this operation stops at the failed step and retains the input file.
> Native multi-delete continues after missing entries; the single batch
> here validates the whole request before any deletion.

## Guarantees and endings

**REQ-replace-ref-guarantee** (invariant): Creation and deletion MUST retain
the repository batch's atomic or per-reference guarantee over references.

**REQ-replace-build-guarantee** (invariant): Graft and edited replacement
MUST execute in ordered phases over object persistence and the reference batch,
retaining published objects when the batch fails.

**REQ-replace-convert-guarantee** (invariant): Conversion MUST execute in ordered phases
over each graft's expanded steps and final file removal, reporting
every completed, failed and unattempted line and retained input file.

**REQ-replace-success** (behavior): Success MUST return the
constructed adapter, selected object answer, complete listing or record,
including published ids and old/new replacement reference values.

**REQ-replace-outcomes** (behavior): Operations MUST end in their
specified result, invalid replacement, replacement type mismatch,
replacement chain refused, invalid porcelain options,
porcelain precondition failed, invalid configuration, cancelled,
or an error permitted by a
required source, reference, repository, revision, builder, store or
file-tree operation, preserving its cause and data.

**REQ-replace-precedence** (behavior): Operations MUST reject
initially invalid options, then invalid mapping values, then invalid,
unset, or mismatched-format supplied object-id values, then already-raised
cancellation before I/O, with required dependency checks retaining their
own precedence.

**REQ-replace-live** (behavior): Operations MUST succeed for valid
finite inputs when required objects and references are readable,
traversed chains fit the bound and have equal types, creation ids are
distinct, graft admission passes, dependency success conditions hold
and cancellation remains
unraised, including empty listings and unchanged conversion lines.

**REQ-replace-errors** (behavior): Failure MUST carry requested and selected
ids, the traversed edge or input line when relevant, dependency data,
completed effects and any unknown publication outcome.

**REQ-replace-finite** (behavior): Every request MUST end when its finite
dependency requests end, releasing owned streams and holds and
preserving each entered publication's cancellation guarantee.
