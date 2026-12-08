# Remote-helper transfers

Remote helpers combine the [carrier control codecs](carriers.md)
with transfer operations. A connect handoff uses the ordinary
[clients](clients.md); command transfers have the contracts below.
[Remotes](remotes.md) supplies refspecs, classification and FETCH_HEAD
data. [Operations](../contracts/operations.md) governs lifetime,
errors and update summaries.

## Terminology

**remote helper** (term): a program named git-remote-name, invoked
with a remote name and address, that speaks Git's line-based helper
protocol and advertises its supported transfer or connection forms.

**helper capability set** (term): the ordered advertised helper
capabilities, their optional values and mandatory flags, retained
through that helper process's control exchange.

**helper fetch** (term): a transfer using fetch commands for a helper
to write into a private object quarantine over a supplied directory
store, followed by physical verification and unpromoted quarantine
delivery for ordinary fetch publication and reference application.

**helper push** (term): a transfer using push commands for a helper
to read objects from a supplied directory-backed repository and report
remote reference outcomes.

**helper import** (term): a transfer receiving a fast-import stream
from a helper for requested reference names and resolving their new
values through the helper's private-reference mapping.

**helper export** (term): a transfer sending a fast-export stream to
a helper, followed by its per-reference remote status report.

**helper failure** (term): the error kind whose cause is a helper's
error status, malformed or incomplete control exchange, failed start,
nonzero exit, unresolvable reported tip or exhausted helper bound,
carrying the helper, phase, offending record and partial outcomes.

## Selection, permission and bytes

**REQ-transport-helper-inputs** (structural): Helper transfer MUST take the selected
helper, repository when required, remote and refspec values, observed
local references, carrier policies and program inputs, explicit
finite control and physical-verification bounds, cancellation and
event sink, without ambient configuration or a global helper registry.

**REQ-transport-helper-permission** (behavior): Every helper invocation MUST apply
REQ-carrier-helper-permission, REQ-carrier-helper-invoke and
REQ-carrier-helper-inputs, obtaining program permission before execution
and retaining URL origins, scheme admission and credential redaction.

**REQ-transport-helper-select** (behavior): Transfer selection MUST attempt the
carrier's connect or eligible stateless-connect first, then prefer
fetch over import for fetching and push over export for pushing when
no conversation was offered or connect returned fallback, failing as
transport capability missing if no advertised form carries the request.

**REQ-transport-helper-directory** (behavior): Fetch and push commands MUST require
a supplied repository whose object store states directory capability,
reachable as an alternate beneath the helper quarantine, with the
program working directory identifying that repository and GIT_DIR
identifying its private Git-readable view under REQ-transport-helper-quarantine-view,
refusing other stores as transport capability missing naming directory
before sending a changing command.

**REQ-transport-helper-quarantine** (invariant): Every fetch or push helper
invocation MUST use a transfer-owned initially empty object directory
in the
[Git quarantine environment](receive.md#terminology), with direct Git
reference writes refused and reference effects accepted only through
the transfer's reports and repository batches, while an import or
export invocation runs in the repository's ordinary environment, the
library taking objects and reference values only from the stream.

**REQ-transport-helper-quarantine-view** (structural): The helper's repository view
MUST be a private Git-readable directory carrying the supplied local
reference values, HEAD, hash format and resolved repository settings,
with GIT_DIR and GIT_COMMON_DIR naming that private view, the real
object store reachable through the quarantine environment, and both
GIT_SHALLOW_FILE and Git's default shared shallow path naming the
same private copy of the observed shallow boundary, absent when empty,
with helper-visible marks paths backed by the caller's explicitly
supplied persistent marks authority under REQ-transport-helper-marks-authority, and
the settings flattened against the real Git directory so that includes,
conditional includes and worktree configuration resolve as they do
there rather than against the view.

**REQ-transport-helper-quarantine-settings** (behavior): After the helper exits, the
transfer MUST apply the configuration changes the helper wrote into the
view's local configuration file, compared against that file's copied
content so that a removal of a key the file never defined is no change,
to the repository's local configuration as one configuration write,
whatever the transfer's outcome except a dry run, which returns them as
data without applying them, returning them as helper configuration
changes, and discard every other file the helper left in the view with
the view itself.

> Git lets a helper keep state anywhere under the Git directory. A
> helper's configuration writes are the one channel the library carries
> back; other private files are lost with the view, a listed difference.

**REQ-transport-helper-quarantine-shallow** (behavior): After the helper exits, the
transfer MUST read the private shallow file using the shallow-file parser
(`object/shallow`),
validate its proposed change under REQ-transport-client-fetch-boundary and
REQ-transport-client-fetch-update-shallow with the request's update-shallow permission
and depth inputs, retain per-want refusals and the admitted publication
subset under REQ-transport-client-fetch-shallow-publication, and apply a change by
composing object promotion (via pack ingestion or individual object
persistence from the quarantine staging overlay) with shallow-boundary
update on the shallow-boundary store using the observed
real boundary as expectation.

**REQ-transport-helper-quarantine-promisor** (behavior): Helper receipt MUST retain
each quarantine pack's .promisor mark and supplied from-promisor
provenance in its publication inputs under
REQ-transport-client-fetch-filter and REQ-transport-client-fetch-promisor, without publishing keep
marks; reported lock paths remain data, their marks die with the
quarantine and quarantine ownership and pins protect the source bytes.

**REQ-transport-helper-capabilities** (wire): Capabilities, options, list, fetch and
push records MUST use REQ-carrier-helper-lines through
REQ-carrier-helper-option-reply, with import-marks and export-marks values
being file paths, refspec repeatable, unknown optional capabilities
retained without selection and unknown mandatory capabilities refused.

**REQ-transport-helper-list** (wire): Listing MUST preserve full-id, unknown `?`,
symbolic `@target`, space-separated attributes including unchanged,
and colon-key metadata through the blank line, resolve symbolic tips
against that listing without inventing missing ids, and negotiate
object-format before interpreting ids, defaulting to sha1.

**REQ-transport-helper-list-unknown** (behavior): A selected unknown fetch tip MUST
be sent as the storage format's null id in its fetch command, then fail
as fetch incomplete when the completed fetch leaves that wanted tip
unresolved, without inferring an id from newly written objects; import
instead resolves its private mapping, while export uses a checked
private mapping as an incremental-history base without asserting that
base is a known current remote value or satisfies an explicit lease.

**REQ-transport-helper-options** (behavior): Requested depth, deepen-since,
deepen-not, deepen-relative, followtags, dry-run, servpath, cloning,
update-shallow, pushcert, push-option, from-promisor, no-dependents,
atomic, object-format, filter, refetch, family and force semantics MUST
be translated to the carrier's option records, refusing required
unsupported or invalid
options before the affected command, while unsupported verbosity,
progress and optional tag-following optimizations remain notices,
with dry-run sent only for push, never for fetch.

**REQ-transport-helper-connectivity** (invariant): A connectivity-ok reply after
accepted check-connectivity MUST remain evidence in the result rather
than replace the library's physical verification or closure checks.

**REQ-transport-helper-codec-errors** (behavior): A composed helper transfer MUST
wrap a carrier codec's malformed helper control or bound failure as
helper failure with its original cause, preserving format mismatch,
policy refusal, cancellation and storage failures as their own kinds.

## Fetch and publication

**REQ-transport-helper-fetch-order** (behavior): Helper fetch MUST list and map
remote tips through the supplied fetch refspecs, apply fetch-wide
protection, send the selected nonempty fetch batch into quarantine,
finish any tag backfill without publication, close and join the helper,
then verify physical receipt before offering the quarantine to the caller.

**REQ-transport-helper-fetch-dry** (behavior): A helper dry-run fetch MUST receive
into quarantine, perform ordinary receipt, backfill and classification
with the objects available through its quarantine over the main store, then
discard the quarantine under REQ-remote-fetch-dry, returning the
complete plan without a helper dry-run option or repository changes.

**REQ-transport-helper-fetch-mode** (behavior): Helper fetch MUST offer delayed
application by returning the unpromoted quarantine and final fetch
plan, with immediate application composing the same ordinary remotes
publication and per-destination batches, or its atomic batch selection.

**REQ-transport-helper-quarantine-delivery** (behavior): Verified fetch receipt MUST
deliver an unpromoted quarantine over the real store given exactly the
quarantine's objects, each verified quarantine pack and loose object
checked against held objects for equal-id byte identity,
excluding alternate objects from the received set and
retaining quarantine lifetime until promoted or discarded, with any
shallow-refused subset handled by the client publication rules
before delivery.

**REQ-transport-helper-receipt-verify** (behavior): Fetch receipt MUST verify every
quarantine pack and loose form independently using physical pack
verification, pack ingestion, and loose-file verification, including pack
and index trailers, available CRCs, delta decoding, reconstructed
identity, index associations and complete loose decoding, with an
unavailable or damaged required check preventing quarantine delivery,
with absent optional sidecars and a version-1 index's lack of CRCs
retained as such rather than treated as damaged required checks.

**REQ-transport-helper-receipt-closure** (behavior): Publication MUST use the
object store's typed link, equal-id collision and durability checks when
promoting from the quarantine staging overlay via pack ingestion or
individual object persistence,
with only admitted shallow and promised exemptions, while fetched-tip
availability before delivery follows REQ-transport-client-fetch-complete and reference
application follows remotes' repository batches and FETCH_HEAD data.

**REQ-transport-helper-fetch-guarantee** (invariant): Helper fetch MUST refuse
before any mutation of real store membership and references until publication,
then provide the quarantine promotion's atomic or multi-step guarantee over object
promotion (via pack ingestion or individual object persistence) and
shallow-boundary store update, followed by the reference batches' own guarantees under
REQ-remote-apply-guarantee, preserving published and uncertain effects.

**REQ-transport-helper-quarantine-release** (behavior): Failure or cancellation
before publication MUST discard the owned quarantine,
leaving real store membership, boundary and references unchanged by the
transfer, retaining cleanup failures and private residue as data;
successful unpromoted delivery instead transfers that cleanup duty
to the returned quarantine handle, with push quarantines always discarded and
no local push object effects published.

> This is an environment for cooperating programs, not a sandbox. A
> helper that ignores it, and an import or export helper's own Git
> processes in the ordinary environment, can write objects and
> references outside the transfer. Those writes are ordinary
> store contents; they can satisfy closure like
> any held object.
> Native helpers have no quarantine, and native receive-pack quarantine
> has the same exposure to a program that ignores its environment.
> GIT_SHALLOW_FILE alone redirects Git's reads, not its default shallow
> lock and replacement path; both paths therefore belong to the private
> repository view. Publication promotes into the real store.

## Push

**REQ-transport-helper-push-plan** (behavior): Helper push MUST obtain list for-push,
compute changes with remotes' refspec, force, deletion and lease rules,
compare explicit expectations before any changing command, and use
stable full source ids for nondeletions so a moving local branch
cannot change the value selected by the plan.

**REQ-transport-helper-push-objects** (behavior): Push preparation MUST compute and
check the required local closure under the client object-selection
rules, provide the helper directory access to it, and let the helper
encode and transfer objects rather than append a library pack to
the line-oriented push batch.

**REQ-transport-helper-push-expect** (behavior): A helper push requiring an expected
remote value MUST obtain accepted `option SP cas SP ref:oid LF`
for that expectation before its batch, otherwise fail as transport
capability missing instead of claiming a listing-time check protects
against a later remote writer.

**REQ-transport-helper-push-send** (wire): Push MUST send ordered
`push SP [+]source:destination LF` lines and one blank line, empty
source for deletion, carrying force only where authorized, with
required dry-run, atomic, signing and ordered push-option exchanges
accepted before the batch.

**REQ-transport-helper-push-report** (behavior): Push MUST translate the helper's
ok/error records and associated actual-destination options into the
client push result, preserve multiple destination reports, fail
missing or unassociated statuses as helper failure, and mark unknown
every command whose remote result was not established before failure.

**REQ-transport-helper-push-messages** (behavior): Decoded push status messages MUST
map `no match` to no matching update, `up to date` to unchanged,
`non-fast forward`, `already exists`, `fetch first`, `needs force`,
`stale info` and `remote ref updated since checkout` to rejected
outcomes with those distinct reasons, `forced update` on ok to accepted
with forced-update evidence, and `expecting report` to pending until
the required report arrives, retaining other messages as remote text
beside the ok acceptance or error rejection and failing a report still
pending at the terminating blank line as helper failure.

**REQ-transport-helper-private-update** (behavior): After confirmed successful push,
composition MUST map each actual-destination report's refname and
new-oid through the first matching advertised refspec, default absent
fields to the command's destination and new value, and make one private
update per report in a repository batch with its observed expectation
and message `update by helper`, using one command update when no reports
exist and skipping unmapped names, absent advertised mappings,
no-private-update and dry-run, with tracking under remotes separately.

**REQ-transport-helper-push-guarantee** (invariant): Helper push MUST advance in
ordered phases across remote transfer and local private/tracking batches,
retaining remote atomic-option evidence without promising local rollback or
automatically replaying a possibly effective command.

## Import, export and auxiliary downloads

**REQ-transport-helper-import-command** (wire): Import MUST send one or more
`import SP name LF` records then a blank line, consume one
[fast-import stream](fast-import.md) through its required done,
and resolve each requested name from the resulting first-matching
private-refspec destination, with absent mappings meaning `*:*` and
symbolic listed tips sending their target names, not the symbolic name.

**REQ-transport-helper-import-quarantine** (behavior): Helper import MUST use the
library's own fast-import consumer in unpromoted mode, stage objects
and pending reference changes until the complete helper exchange
succeeds, then
return ownership of the unpromoted quarantine and pending changes when
unpromoted delivery was requested, otherwise compose object
publication and repository batches, returning mapped tip values,
object receipts and FETCH_HEAD data to the fetch caller.

> The quarantine environment does not apply to import or export
> helpers: such a helper runs its own Git processes against the remote
> repository it mirrors and keeps private marks under the Git directory,
> both of which an inherited quarantine would break; the stream itself
> never bypasses quarantine validation, since the library stream consumer
> constructs its objects through the staging store directly.

**REQ-transport-helper-import-scope** (invariant): An import stream MUST be admitted
to change any reference under ordinary repository target and protection
checks and REQ-fast-import-reference-checks, with private mappings used to
resolve requested names rather than to restrict stream destinations.

**REQ-transport-helper-bidi** (wire): Bidi-import MUST finish writing the entire
import command batch and its blank line before forwarding query
responses to helper stdin, route get-mark, cat-blob and ls responses
there while consuming the stream, and serialize further helper
commands after done so responses cannot mix with command records.

**REQ-transport-helper-export-command** (wire): Export MUST require at least one
advertised refspec, exclude the resolved private history for each
mapped reference that exists, export an unmapped reference without a
private-history exclusion, send `export LF`
followed by the producer's feature-done stream ending `done LF`, then
read the ordinary helper push-status batch through its blank line.

**REQ-transport-helper-export-options** (behavior): Helper export MUST use
signed-tags=verbatim when advertised and warn-strip otherwise, load
import-marks before producing incremental history, and publish
export-marks only after successful helper reports, with failures
retaining previous marks and any known remote effects separately.

**REQ-transport-helper-marks-authority** (invariant): Helper marks paths and stream
file features MUST be resolved through explicit caller file authority,
with no path from an advertisement granting access by itself and
marks changes recorded separately from reference changes.

**REQ-transport-helper-get** (wire): An advertised get operation MUST send
`get SP uri SP path LF` with fields excluding NUL and LF and uri
excluding SP, path occupying the remainder including spaces,
accept the helper's completed blank-line response, and use
only a caller-owned download path after URL and scheme approval,
retaining path.temp as explicit partial-download continuation data when supplied.

## Endings and conformance

**REQ-transport-helper-success** (behavior): Success MUST return the complete
listing, selected capabilities, object verification or stream receipt,
per-reference outcomes, marks and helper configuration changes and
FETCH_HEAD data where applicable, with no implicit worktree edit and
no configuration edit beyond REQ-transport-helper-quarantine-settings.

**REQ-transport-helper-outcomes** (behavior): Helper operations MUST end only in
success, helper failure, transport capability missing, cancelled,
or a required carrier, policy, credential, source, verification,
refspec, client, import/export, object-store, removal, file or repository
batch error, carrying phase, helper, path or reference, exit status,
failed check, partial results and uncertain effects as applicable.

**REQ-transport-helper-precedence** (behavior): Preflight MUST reject known format
mismatch first, invalid local command or refspec values next, missing
required local directory capability next and already raised
cancellation next, before program invocation, with later discovered
capability and listing failures preceding changing commands.

**REQ-transport-helper-live** (behavior): A helper operation MUST finish for finite
input within bounds when dependencies answer, and succeed when its
requested capabilities exist, policies admit it, helper replies and
exit are successful, verification and composed operations succeed,
and cancellation stays unraised.

**REQ-transport-helper-release** (behavior): Every ending MUST close and join the
helper and owned streams, discard unreturned fetch and import quarantines
and release their private repository views, retain
cleanup failures and known effects, and leave no owned activity after
return, with returned quarantines owning their remaining private storage
and without closing the caller's repository.

**REQ-transport-helper-native** (wire): Transfers MUST interoperate with native Git
remote helpers, comparing fetch/push reference results and decoded
objects, including git-remote-testgit import/export, a fetch/push-only
helper, both hash formats, marks, symbolic and unknown listed tips,
forced updates, deletion and partial remote rejection.

> Physical verification and library closure checking are stricter than
> trusting connectivity-ok. Required options, explicit file authority
> and bound enforcement retain their governing contracts. Git's
> export-only helper listing uses list rather than list for-push.
