# Fast-import and fast-export streams

These operations consume and produce Git's interchange stream without
running Git. [Helpers](helpers.md) compose them for remote transfers.
Objects use [builders](../object/builders.md) and
[object stores](../object/store.md); reference effects use
[repository batches](../repository/assembly.md).
Signing and verification use the
[signature seam](../object/signatures.md).
[Operations](../contracts/operations.md) governs every ending.

## Terms and inputs

**fast-import stream** (term): an ordered byte stream of object,
reference, query and control records in Git's fast-import grammar.

**stream mark** (term): a positive decimal integer identifying an
object within an import or export, written with a leading colon;
distinct from an object's storage marks such as keep or promisor.

**invalid import stream** (term): the error kind whose cause is an
invalid command, field, ordering, unresolved mark, wrong object type,
missing required terminator, exceeded stream bound or content refused
by the selected import signing policy.

**invalid export request** (term): the error kind whose cause is an
unknown export mode, invalid selection or marks input, or content
refused by the selected signature, encoding or filtered-tag policy.

**REQ-fast-import-inputs** (structural): Import MUST take a repository or narrow
object source, writable object store and reference store/batch capabilities (or
a writable object store with in-memory reference values), an input stream,
optional query reply sink, marks inputs and outputs, date mode,
supplied clock, independent commit and tag signing modes, supplied
verifier and signer, signing key selection, paired submodule-rewrite
marks inputs, reference expectations, force choice, publication choice,
finite command, line, data, object, mark and total-byte bounds,
cancellation and event sink, without ambient configuration or
filesystem access.

**REQ-fast-import-codec-seam** (structural, refines REQ-architecture-codecs): Fast-import
stream parsing and fast-export record encoding MUST be directly
callable over byte streams and explicit values without requiring an
open repository or persistent store.

**REQ-fast-import-export-inputs** (structural): Export MUST take an object
source, ordered selected reference values and exclusions,
refspec mappings, marks, signature and encoding modes, filtered-tag
mode, full-tree, original-id, no-data, fake-missing-tagger and
reference-excluded-parents choices, anonymization with ordered mapping
seeds, rename/copy detection inputs, progress interval, output sink,
finite bounds, cancellation and event sink as values.

## Stream grammar

**REQ-fast-import-framing** (wire): Control records MUST be case-sensitive
ASCII words separated by exactly one SP and terminated by LF,
preserving binary data separately, ignoring comment lines beginning
`#` outside data, and admitting optional blank separators only after
commit, reset, alias, checkpoint, progress and data records.

**REQ-fast-import-data** (wire): A data record MUST be `data SP count LF`
followed by exactly count bytes and an optional LF, or
`data SP <<delimiter LF` followed by lines through an exact
`delimiter LF` line, excluding that delimiter and retaining every
preceding LF, with optional LF after the delimiter and decimal
nonnegative count, including zero.

**REQ-fast-import-marks** (wire): A mark declaration MUST be
`mark SP :number LF`, number greater than zero, replacing an earlier
binding of that number, with references resolved only after binding
and the object type checked for the position using it.

**REQ-fast-import-original** (wire): An `original-oid SP bytes LF` record MUST
be retained as provenance without making those bytes the new object's
identity or requiring them to be a Git id.

**REQ-fast-import-blob** (wire): A blob command MUST consist of `blob LF`,
optional mark, optional original-oid and one data record, building a
blob from exactly the data bytes.

**REQ-fast-import-commit** (wire): A commit command MUST consist in order of
`commit SP ref LF`, optional mark, optional original-oid, optional
author, required committer, optional gpgsig records, optional
`encoding SP name LF`, message data, optional `from SP commitish LF`,
zero or more `merge SP commitish LF`, then ordered file commands and
queries, ending at the next top-level command or optional blank line.

**REQ-fast-import-identity** (wire): Author, committer and tagger records MUST
use `role SP [name SP]<email> SP date LF`, with neither name nor email
containing NUL, LF, `<` or `>`, default author equal to committer,
and raw dates as decimal epoch seconds, SP, signed four-digit HHMM
offset, defaulting to raw, with raw-permissive, rfc2822 and now modes
following Git's date parser and now using the supplied clock.

**REQ-fast-import-signature** (wire): A gpgsig record MUST be
`gpgsig SP algorithm SP format LF` followed by signature data,
algorithm sha1 or sha256 and format openpgp, x509, ssh or unknown,
at most one signature per algorithm, preserved under the chosen
signature policy without implying successful verification.

**REQ-fast-import-parents** (behavior): Commit construction MUST initialise
the tree and first parent from explicit from, otherwise from the
branch's current in-stream commit when present, otherwise empty with
no parent, append merge parents in order without using their trees,
and resolve commitish as an earlier mark, an in-stream branch, or a
supplied revision expression, with a null id denoting no parent.

**REQ-fast-import-modify** (wire): File modification MUST use
`M SP mode SP dataref SP path LF`, with dataref a full id, bound mark
or inline followed by data, modes 100644 or 644, 100755 or 755, 120000,
160000 or 040000, requiring blobs or trees for their respective modes
and allowing inline only for blob content, accepting a gitlink id
without looking up its target and checking commit type only for an
already-known object, with an empty tree at a non-root path removing
that path instead of preserving an empty directory.

**REQ-fast-import-paths** (wire): Paths MUST use slash-separated canonical
components without NUL, empty interior components, dot or dot-dot,
leading or trailing slash, with empty path denoting the tree root,
and use literal remainder bytes or enclosing double quotes with
Git C escapes `\a \b \t \n \v \f \r \\ \"` and three octal digits,
quoting an initial double quote or LF and a copy/rename source with SP.

**REQ-fast-import-file-commands** (behavior): Import MUST apply `D SP path LF`
as recursive deletion, missing paths harmless; `C SP source SP dest LF`
as immediate recursive copy replacing dest; `R SP source SP dest LF`
as detaching the source entry, removing its old path, then installing
the detached entry at dest; and `deleteall LF` as an empty tree,
requiring a present source for C and R and pruning empty directories.

**REQ-fast-import-notes** (wire): Notes modification MUST use
`N SP dataref SP commitish LF`, with blob dataref or inline and data,
updating that commit's note in the active notes tree, a null dataref
deleting it, following [notes](../porcelain/notes.md) tree encoding.

**REQ-fast-import-tag** (wire): Tag construction MUST accept `tag SP name LF`,
optional mark, required `from SP target LF`, optional original-oid,
optional tagger and required message data, prefix the reference with
refs/tags/, and preserve the actual target type and message bytes
subject to the selected signing policy.

**REQ-fast-import-reset** (wire): Reset MUST accept `reset SP ref LF` and
optional `from SP target LF`, set the in-stream reference to target,
clear only the in-stream branch when from is absent without changing
the stored reference, and schedule deletion of the stored reference
when from is the full null id, also dropping any pending tag of that
name, without creating an object.

**REQ-fast-import-alias** (wire): Alias MUST accept `alias LF`, required mark,
then `to SP commitish LF`, binding that mark without a new object.

**REQ-fast-import-query-mark** (wire): `get-mark SP :number LF` MUST answer
the bound full lowercase object id followed by LF on the reply sink,
with an unbound mark failing as invalid import stream.

**REQ-fast-import-query-blob** (wire): `cat-blob SP dataref LF` MUST answer
`oid SP blob SP size LF`, exactly size content bytes and LF, or
`hex-oid SP missing LF` for absent content, using the resolved full
hexadecimal id rather than the mark spelling, querying the quarantine/in-stream objects over
the supplied source without promoting to the main store, with wrong type an invalid
import stream.

**REQ-fast-import-query-tree** (wire): `ls SP dataref SP path LF`, or
`ls SP quoted-path LF` within a commit, MUST answer
`mode SP type SP oid TAB quoted-path LF` or `missing SP quoted-path LF`,
using six octal mode digits, Git's conditional path quoting and the
named tree or current in-stream tree respectively.

**REQ-fast-import-query-order** (invariant): Query replies MUST finish before
processing the next command, with cat-blob and ls admitted between
file commands and cat-blob additionally before inline data, preserving
the enclosing command state and keeping progress on the event sink.

**REQ-fast-import-features** (wire): Initial `feature SP name[=value] LF`
records MUST support done, get-mark, cat-blob, ls, notes, alias, force,
date-format, import-marks, import-marks-if-exists, export-marks,
relative-marks, no-relative-marks, rewrite-submodules-from and
rewrite-submodules-to with their corresponding input semantics,
rejecting unknown required features as invalid import stream before
publication.

**REQ-fast-import-submodule-rewrite** (behavior): Submodule rewriting MUST
accept paired `rewrite-submodules-from=name:file` and
`rewrite-submodules-to=name:file` inputs or features, with name an
arbitrary colon-free label pairing source export marks with destination
import marks, match source gitlink ids to marks and replace them by
the corresponding destination ids across all supplied pairs, reject a
source mark with no matching destination mark, retain
unmapped same-format ids, and refuse unpaired inputs or an unmapped id
of another hash format as invalid import stream, resolving files only
through caller authority.

**REQ-fast-import-options** (wire): Initial
`option SP git SP name[=value] LF` records MUST interpret signed-commits
and signed-tags as semantic signing-mode choices and Git's tuning
options for depth,
active-branches, big-file-threshold, max-pack-size, export-pack-edges,
quiet and stats, with supplied options overriding stream suggestions,
`option SP other-text LF` ignored when other-text does not begin
`git SP`, invalid git options refused,
and no option weakening caller bounds or granting an output path.

**REQ-fast-import-signing** (behavior): Import signing modes MUST support
verbatim by default for commits and tags, preserving signatures; abort,
refusing signed input; warn-verbatim, preserving with a warning;
warn-strip, removing with a warning; strip, removing silently;
strip-if-invalid, verifying reconstructed object bytes and stripping
invalid signatures with a warning; sign-if-invalid[=keyid], verifying
and replacing invalid signatures with the supplied signer and key or
resolved default key, with a warning; and abort-if-invalid, refusing
unverifiable signed input, leaving valid signatures and unsigned input
unchanged in conditional modes, with ignore a synonym for verbatim and
warn for warn-verbatim and warnings delivered as events.

**REQ-fast-import-marks-files** (wire): Marks interchange MUST use
`:number SP full-oid LF` records in the supplied hash format,
later imported bindings winning, import-marks-if-exists ignoring only
absence, relative-marks resolving under info/fast-import in like-git
assembly, and every named input or output resolved by the caller's
file access rather than an unrestricted path from the stream.

**REQ-fast-import-unpack-limit** (behavior, refines REQ-config-core): Like-git
translation MUST resolve `fastimport.unpackLimit`, else
`transfer.unpackLimit`, else 100, into a pure typed representation option
for the object count at or below
which git stores an import's objects loose via individual object persistence,
reporting it as a resolved value while quarantine staging promotion
(via pack ingestion or individual object persistence) decides the stored form.

> Git loosens a pack of at most the limit's objects and keeps a larger
> one as a pack; the directory store lists one pack per publication,
> a single unmarked object aside, whatever the count. The stored form
> of a small import is the listed divergence; the objects and
> references are the same.

**REQ-fast-import-marks-feature** (behavior): Import MUST admit at most one
stream import-marks or import-marks-if-exists feature, with explicit
marks input overriding it, and publish exported marks by whole-file
replacement only after the objects they name are durable.

## Consumption and production

**REQ-fast-import-consume** (behavior): Import MUST construct blobs, trees,
commits and tags through builders into a private quarantine staging overlay
per publication interval, retain pending references separately, and run
object link, identity, collision and durability checks when promoting via
pack ingestion or individual object persistence before any
reference or repository batch installs a pending reference.

**REQ-fast-import-checkpoint** (behavior): `checkpoint LF` MUST end a
publication interval by promoting or persisting its staged objects from the
quarantine staging overlay via pack ingestion or individual object
persistence, applying pending
references in one repository batch with observed-value expectations
and repository protection, then exporting marks, starting a fresh
interval while retaining branch and mark state for later commands.

**REQ-fast-import-unpublished** (behavior): Explicit unpromoted delivery MUST
retain checkpoints as stream events without publishing, return the
unpromoted objects, marks and pending reference changes at done, and leave
their eventual publication to the composing caller.

**REQ-fast-import-done** (behavior): `done LF`, or EOF at a complete command
boundary when done was not required, MUST complete the final interval,
with EOF before done an invalid import stream when feature done or
the caller requires it, and with no reading beyond done into the
enclosing helper's next control exchange.

**REQ-fast-import-progress** (behavior): `progress SP text LF` MUST deliver
the complete progress line as an event without changing objects,
references, marks or query framing.

**REQ-fast-import-reference-checks** (behavior): Application MUST refuse an
existing branch's non-fast-forward replacement unless force was
selected, retain repository target, name and checked-out checks, and
use the values observed for this interval as batch expectations.

**REQ-fast-import-produce** (behavior): Export MUST walk the selected history
minus exclusions, emit dependencies before use, assign distinct marks
above imported marks, emit blobs before their file references and
commits in parent-before-child order, with tree changes against the
first emitted parent or deleteall and the full tree when selected,
mapped reference names and resets for selected reference-only changes,
using Git's exact writer framing under REQ-fast-import-produce-framing.

**REQ-fast-import-produce-framing** (wire): The producer MUST emit only counted
`data SP count LF` records, one additional LF after blob and signature
data, commit message bytes immediately followed by the first parent or
file record without an added data LF, and one LF to end each commit
after its parent and file records; a root commit begins with
`reset SP ref LF`
immediately before commit, the first represented parent always has
`from SP mark-or-oid LF` even when it is the previous in-stream tip,
further represented parents use merge, tags end with one LF after their
data, and reference-only resets use `reset SP ref LF`,
`from SP target LF`, then a blank line, with deletions using the
format's full null id and paths quoted as Git's writer does, including
double quotes around paths containing SP.

**REQ-fast-import-export-policy** (behavior): Export MUST implement independent
signed-tags and signed-commits modes abort, verbatim, warn-verbatim,
strip and warn-strip with REQ-fast-import-signing's corresponding
non-verifying meanings, defaulting to abort for tags and strip for
commits and accepting ignore and warn as their respective synonyms;
tag-of-filtered-object abort by default, drop or rewrite to the
selected surviving ancestor; and reencode abort by default, yes for
UTF-8 conversion or no for preserving encoding and message bytes,
with warnings delivered as events and failed conversions reported.

**REQ-fast-import-export-selection** (behavior): Export MUST implement no-data
by omitting blobs and using original full blob ids in file commands,
subject to selected anonymization;
fake-missing-tagger by supplying `tagger Unspecified Tagger
<unspecified-tagger> 0 +0000 LF` when absent; and
reference-excluded-parents by retaining excluded parents as full ids
rather than dropping those edges, with such streams depending on the
receiving source for omitted objects and parent order retained.

**REQ-fast-import-export-detection** (behavior): Export rename and copy choices
MUST use the selected diff detection rules and thresholds to emit R
and C records, ordering changed paths depth-first with descendants
before ancestors and renames after other uses of the same source,
emitting M after a copy/rename when content or mode differs and using
M instead when an earlier emitted change has invalidated its source.

**REQ-fast-import-anonymize** (behavior): Anonymization MUST be selectable
through an optional anonymizer seam that preserves history edges, tree shape,
modes, identity timestamps and timezones, and the first matching `refs/heads/`,
`refs/tags/`, `refs/remotes/` or `refs/` prefix while deterministically
replacing path components, reference components and identities consistently
across an export run so original sensitive tokens are not emitted unless
explicitly seeded, rejecting anonymizer outputs that would violate fast-import
stream syntax.

> Malformed identity lines that lack a valid name, email or timestamp fall back
> to a syntactically valid synthetic identity and zero timestamp so the
> exported stream remains importable.

**REQ-fast-import-anonymize-content** (behavior): Anonymization MUST replace
emitted blob contents, commit messages, tag messages and non-mark object
identifiers (gitlink ids, no-data blob ids and referenced excluded-parent ids)
with deterministic synthetic substitutes preserving object-id format validity
and consistent mapping across an export run, without claiming preserved
signatures or original-oid records conceal their original data.

**REQ-fast-import-anonymize-seeds** (behavior): Ordered anonymization seed
entries MUST map a non-empty source token to a non-empty replacement token (or
to the source token itself when no distinct replacement is specified), reject
any empty source or empty explicit replacement token as invalid export request
(with colon-delimited text adapters splitting at the first colon as `from:to`
while structured seed values admit arbitrary non-empty `from` tokens including
colons), let the last seed for a token win, and consult seeds before default
generated path-component, reference-component, identity, tag-message and
object-id mappings, without applying a whole-path seed across slash token
boundaries.

**REQ-fast-import-export-marks-input** (behavior): Export MUST accept
import-marks-if-exists as a marks input ignoring absence, reject its
combination with import-marks as invalid export request before output,
and retain errors for unreadable or invalid present marks files.

**REQ-fast-import-export-marks** (behavior): Export MUST omit objects already
represented by imported revision marks, export revision marks rather
than blob marks, include tag marks when mark-tags is selected, leave
marks output unchanged when no new object was marked, and return
marks as data for publication by the composing operation.

**REQ-fast-import-export-metadata** (behavior): Export MUST preserve author,
committer, times, parent order, modes and selected message encoding
except for the explicitly selected anonymization transformations,
emit original-oid when requested, apply signed-commits modes with
strip as default, and emit feature done and terminal done when asked.

## Endings and conformance

**REQ-fast-import-guarantee** (invariant): Import MUST execute in ordered phases over
intervals and their object publication, reference batch and marks
replacement, each retaining its own guarantee, discard an owned active
unpromoted quarantine on failure and retain completed intervals and
objects published before a failed reference batch in its result,
leaving a borrowed store with earlier successful work
and any completed import additions reported to its caller.

**REQ-fast-import-success** (behavior): Success MUST return imported object
ids, marks and per-reference outcomes or the completed output count
and export marks, identifying every completed checkpoint and every
owned unpromoted value returned to the caller.

**REQ-fast-import-outcomes** (behavior): These operations MUST end only in
success, invalid import stream, invalid export request, cancelled,
or an error of a required stream, source, expression, walk, builder,
object-store, repository batch, signature, encoding or file operation,
carrying command, byte position, field, mark or id, bound and partial
effects.

**REQ-fast-import-precedence** (behavior): Local preflight MUST reject
known format mismatch first, invalid supplied options
next and already raised cancellation next, before input consumption
or output, with malformed streaming input rejected when encountered.

**REQ-fast-import-live** (behavior): An operation MUST finish for finite input
within bounds when dependencies answer, and succeed when its grammar,
selection and policy checks hold, required objects and marks resolve,
dependencies succeed and cancellation remains unraised, closing owned
streams and discarding owned quarantines on every ending except quarantines
whose ownership is transferred by unpromoted delivery, without
closing borrowed streams or stores.

**REQ-fast-import-native** (wire): Streams MUST interoperate with native Git
fast-import and fast-export, comparing reference values and decoded
objects for equal selections and semantic options, with marks compared
by their object bindings rather than assuming identical numbering.

> Quarantine isolation, checked reference expectations, bounded input,
> explicit file authority and checkpoint guarantees are library rules.
> Git can keep objects and independently update other references after
> a reference failure. Checkpoints deliberately retain completed work;
> neither a checkpoint nor end-of-stream makes the whole import atomic.
