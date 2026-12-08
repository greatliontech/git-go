# Transport clients

Transport peers (composing format reporting, reference reading, reference
scanning, fetching, and pushing — opened over remote endpoints, in-memory
byte-stream dialers connecting in-process client and server endpoints, or
local wrappers over narrow object and reference capabilities) execute
repository-free reference listing, protocol-v2 batch object-info queries,
fetching, and wire-native compare-and-swap pushing over
[carriers](carriers.md) and the [protocol](protocol.md). They accept
narrow `object` and `reference` capabilities directly without requiring
an assembled repository, and return structured data without
mapping or changing local references. [Remotes](remotes.md) and
`porcelain/clone` supply higher-level reference mapping and repository
workflows, `config/remote` translates `.gitconfig` remote stanzas, and
[credentials](credentials.md) governs authentication and redaction.

[Helper transfers](helpers.md) supply the command-based alternative
when a remote helper does not hand over a protocol conversation.
Helper fetches retain the shallow and promisor contracts; their control
records and physical receipt follow helpers instead of the
conversation's pack and protocol framing.

[Static transports](static.md) open a directory view over a remote
file tree and use the locally executed static transfer provider for fetch;
WebDAV supplies
the static push composition. [Remote archive](archive.md) instead
delivers archive bytes and is not a fetch into an object store.

[Operations](../contracts/operations.md) governs lifetime and endings.
Fetch uses [pack receipt](../object/packs.md),
[shallow history](../object/shallow.md)
and [promised objects](../object/promised.md).
Push selection uses [object walks](../revisions/objects.md) and
[pack writing](../object/pack-writing.md).

## Terminology

**list request** (term): a destination and service, offered version,
optional reference prefixes, and requests for symbolic targets, peeled
ids and unborn references, ordered server options, with carrier and
protocol inputs.

**list result** (term): repository recognition, the selected service,
version and object format, advertised reference values, symbolic
targets, peeled ids, shallow declarations, capabilities and agent.
Recognition is established repository, established absence, or unknown
beside an error; an empty listing is not absence of a repository.

**object-info request** (term): a destination (or open version-2
`upload-pack` conversation), ordered full object ids, requested metadata
attributes (`size` and optional `type`), ordered server options, and
carrier and protocol inputs.

**object-info result** (term): the selected object format and, for each
requested id in request order, either its availability with unsigned
64-bit byte size and optional object kind or an explicit unavailable
marker.

**fetch request** (term): pure typed client transfer options with plain
scalar toggles and bounds (uninitialized default values meaning literal disabled or unset,
paired with an explicit default-options constructor) specifying
a destination, wants by full object id or wire reference name, receiving
object persistence capability (object persistence and/or optional
pack publication over an object reader), ordered named local tips, current
shallow boundary, optional absolute or relative depth, shallow-since
timestamp, shallow-exclude revisions or unshallow boundary removal,
update-shallow permission, typed object filter, tag-following choice,
negotiation algorithm, unconditional negotiation tips, ordered server
options, promisor provenance and quarantine-promotion choice, together
with shallow-remote refusal, refetch and receiving object-check choices.

**fetch result** (term): requested and resolved wants, ids obtained,
ids already held, remote listing, shallow change, promisor provenance,
pack receipt records, per-want shallow refusals, publication outcome
and, when requested, an unpromoted quarantine store with its publication
inputs. Obtained ids are the distinct received entry ids, not external
bases read during receipt; publication identifies its admitted subset.

**push request** (term): pure typed client push options with plain scalar
toggles specifying a destination, narrow object-reader capability,
shallow boundary and ordered per-reference compare-and-swap commands,
each with a wire reference name, an optional explicit expected remote id
(or expected absence) and a new id or deletion, plus atomicity, ordered
push options, pack options, optional common-object negotiation with
the same remote's upload-pack service and negotiation inputs, and an
optional push-certificate signer (mandatory or `if-asked`) with signing
identity, optional pushee override, and signing time. Omitted expectation
differs from an explicit expectation of absence.

**push result** (term): the listing and sent commands, unpack status,
per-command accepted or rejected reports and remote reasons, report-v2
destination metadata, and each command's known or uncertain outcome
when the exchange does not complete, plus optional negotiation's
confirmed common ids and failure data.

**transport capability missing** (term): the error kind whose cause
is that the remote's selected transport lacks a feature needed to carry
the requested client semantics; its data names the feature, version,
service and advertised capabilities.

**expectation mismatch** (term): the error kind whose cause is that
an expected remote value differs from the listing used to construct a
push or the locked reference observation used to apply a DAV push,
with absence compared as a value.

**invalid client request** (term): the error kind whose cause is an
unknown algorithm or option, negative bound, contradictory depth
forms, invalid wire name, absent wanted id, repeated push destination,
unrepresentable certificate field, server option or push option, or
incompatible client request values.

**shallow update refused** (term): the error kind whose cause is a
wanted history requiring new roots from a shallow remote without
update-shallow permission or an explicit depth request authorizing the
boundary change, including time and exclusion forms; its data names
the wanted id and required roots.

**fetch incomplete** (term): the error kind whose cause is that a
completed exchange leaves a requested object unavailable through the
receiving store or quarantine, or lacks a required wanted-name resolution.

**shallow remote refused** (term): the error kind whose cause is that
a fetch asked to refuse shallow remotes received shallow declarations
from its peer; its data carries the declared ids.

> The file-tree error called capability missing has a file-tree-only
> cause. Transport capability missing is distinct. Neither an unknown
> capability advertisement nor an empty repository causes this error.

## Inputs and listing

**REQ-transport-client-static-dispatch** (behavior): Static selection MUST use
REQ-static-transport-open through REQ-static-transport-result for listing and fetch and
REQ-static-transport-push-inputs through REQ-static-transport-push-result for DAV push, retaining
client result, quarantine/ingestion, expectation, error and release contracts while
replacing peer negotiation, wire-name wants, pack-only transfer and
native capability gates with that composition's file-based rules.

**REQ-transport-client-static-result** (behavior): Static client results MUST name
static fetch or DAV push as the selected mode, leave peer protocol
version and native capabilities absent, and preserve actual pack
receipts without inventing receipts for loose objects or unpack
statuses for DAV updates, admitting unadvertised ids under
REQ-static-transport-id-wants rather than applying REQ-transport-client-fetch-id's wire gates.

**REQ-transport-client-helper-dispatch** (behavior): Client selection through a
helper MUST use REQ-transport-helper-select, compose helper fetch, push, import or
export when selected, preserve their result and error data, and keep
local fetch reference application in remotes' ordinary composition
rather than the client, with helper-private push and import reference
effects governed by the helper composition.

**REQ-transport-client-helper-delivery** (behavior): A request for unpromoted
quarantine delivery MUST be offered for conversations, helper fetch and
helper import, returning an unpromoted quarantine store with its shallow and promisor
publication inputs, with verified helper quarantine bytes remaining
private until promoted to the main object store.

**REQ-transport-client-helper-result** (behavior): Helper client results MUST name
the selected helper command mode, represent unknown listed values
explicitly, and leave native protocol version, unpack status and
pack receipts absent where that exchange did not supply them.

**REQ-transport-client-inputs** (structural): Transport client operations
(reference listing, object-info queries, fetching, pushing, remote dialing,
in-memory dialing, and local peers over narrow object and reference
capabilities using in-process object-graph walks without pkt-line wire
serialization) MUST accept narrow object, reference, pack-publication, and
shallow capabilities directly without requiring an assembled repository
(whose object and reference views satisfy them), taking pure typed request
options with plain scalar fields (REQ-architecture-plain-options) paired
with explicit default-options constructors, carrier set, URL and scheme
policies, credential and server checks, finite carrier bounds and wire
limits, cancellation signal and optional event sink as values, with zero
ambient configuration or environment reads (`config/remote` and `host`
translating configuration keys and ambient host inputs into those typed
options).

**REQ-transport-client-invalid** (behavior): A request meeting an invalid client
request cause MUST fail with that kind during local preflight, naming
the invalid field and value, subject to REQ-transport-client-precedence.

**REQ-transport-client-server-options** (behavior, refines REQ-protocol-v2-options): List,
object-info and fetch with nonempty server options MUST convey them in
order on v2 commands when server-option is advertised, failing with
transport capability missing before the command otherwise, with NUL or
LF in an option refused as invalid client request before contact.

**REQ-transport-client-no-repository** (structural): Client operations MUST
require no assembled repository or local reference store, with listing and
object-info queries requiring no local object store and fetch and push
requiring only the narrow object, pack-publication, shallow, and graph
capabilities their requests name.

**REQ-transport-client-list-refs** (structural, refines REQ-transport-client-no-repository): The
client package MUST expose repository-free reference listing directly over a
destination and carrier set or an open protocol conversation, returning
the remote's advertised references, symbolic targets, peeled tag targets,
shallow boundary ids, and protocol capabilities without instantiating an
assembled repository or local storage.

**REQ-transport-client-memory-dialer** (structural, refines REQ-protocol-memory-conversation): The
client package MUST provide an in-memory transport dialer and duplex
carrier capability connecting reference-listing, object-info, fetch, push,
and `git-upload-archive` conversations directly to in-process upload-pack,
receive-pack, and upload-archive service handlers in both continuous
bidirectional and stateless round-based modes without OS sockets, temporary
files, or subprocesses.

**REQ-transport-client-object-info** (behavior, refines REQ-protocol-v2-info-args): Batch
object-info requests for `size` (and optional `type`) MUST require a
version-2 `upload-pack` session advertising `object-info` with every
requested attribute (treating valueless `object-info` as offering `size`
per REQ-protocol-v2-info-legacy), failing with transport capability
missing before issuing the command when version 2 or a requested
attribute is unadvertised rather than falling back to fetching object
payloads.

**REQ-transport-client-object-info-batch** (behavior, refines REQ-protocol-v2-info-parse): A
valid object-info call MUST return an empty result without sending an
`object-info` command when no ids are requested, issue one protocol-v2
`object-info` command for non-empty full id batches, return per-id byte
sizes, optional object kinds, and explicit unavailable markers in request
order (usable directly as `object/promisor`'s batch size resolver
without hydrating blobs), and change no local objects, references, or
configuration.

**REQ-transport-client-list** (behavior): A successful list MUST return the remote's
advertised data for the requested service, preserving unknown
capabilities without enabling them and preserving symbolic and peeled
information separately from reference values.

**REQ-transport-client-list-prefix** (behavior): Listing MUST return exactly the
advertised names matching the union of requested byte prefixes, or all
names when none were requested, using v2 ls-refs with ref-prefix when
offered and applying exact filtering to the reply locally.

**REQ-transport-client-list-options** (behavior): V2 listing MUST request symrefs,
peel and unborn according to its request and advertised ls-refs
features, reporting unavailable optional metadata as absent rather than
inventing it from a local repository.

**REQ-transport-client-recognition** (behavior): Repository recognition MUST report
established repository on a valid service advertisement and established
absence only when the carrier establishes no repository, preserving
unknown on authentication, routing, connection or malformed-response
failure rather than treating an HTTP 404 as proof of absence.

**REQ-transport-client-list-readonly** (invariant): Listing MUST change no local
objects, references, configuration or history.

## Fetch semantics

**REQ-transport-client-fetch-quarantine** (behavior): Fetch MUST receive all its packs
into one private quarantine staging overlay over the supplied store, or the explicitly
supplied quarantine store of a composing fetch, without promoting between
negotiation rounds or tag-backfill rounds.

**REQ-transport-client-fetch-receipt** (behavior): Every incoming pack MUST pass pack
receipt and ingestion under the caller's independently selected input-byte and
object-size limits, retaining its entry ids, types, external bases and
counts separately from the quarantine's staged set.

**REQ-transport-client-fetch-format** (behavior): Fetch and push MUST use the store
or source's storage hash format on the wire, failing with format
mismatch before interpreting a pack in another format, without using
compatibility-id translation as an implicit wire conversion.

**REQ-transport-client-fetch-id** (behavior): Id wants MUST be sent only when
advertised as tips or admitted by the selected protocol's want
permissions: v0/v1 unadvertised ids require allow-tip-sha1-in-want or
allow-reachable-sha1-in-want, while v2 permits an id want subject to
the server's own policy, with lack of the wire permission reported as
transport capability missing before the fetch request is sent.

**REQ-transport-client-fetch-name** (behavior): An explicit name want MUST use v2
want-ref under ref-in-want and retain the response's name-to-id binding,
failing with transport capability missing when that form is unavailable
rather than silently changing it to a listing-time id want.

> Fetching an ordinary advertised branch in v0/v1 is an id want
> resolved from its listing, as the refspec composition does. Want-ref
> instead asks the server to resolve the name for that fetch request.
> Wire permission is not proof that the server will admit the object.

**REQ-transport-client-fetch-features** (behavior, refines REQ-protocol-feature-gates): A
request needing filter, shallow, deepen-since, deepen-not,
deepen-relative or another selected extension MUST fail with transport
capability missing before sending that fetch when its selected version
lacks the required feature.

**REQ-transport-client-fetch-no-widen** (invariant): A missing feature MUST NOT
cause an unfiltered, deeper or otherwise widened replacement fetch.

**REQ-transport-client-fetch-depth** (behavior): Fetch MUST convey the supplied
shallow boundary and depth forms using the protocol's version-specific
grammar, with absolute depth counting each wanted commit as one,
relative depth extending the existing boundary, and unshallow using
Git's infinite-depth value 2147483647.

**REQ-transport-client-fetch-boundary** (behavior): Fetch MUST compute its replacement
boundary from the observed boundary plus validated shallow additions
minus validated unshallow removals, preserving unrelated members and
the shallow contract's treatment of absent boundary members, admitting
remote roots only under REQ-transport-client-fetch-update-shallow.

**REQ-transport-client-fetch-update-shallow** (behavior): Without an explicit depth
request, fetch from a shallow remote MUST admit new remote roots only
with update-shallow permission, otherwise recording shallow update
refused for each affected want and excluding those roots from its
replacement boundary; additions permitted explicitly are restricted to
roots needed by the admitted wants, while a clone admits every root the
pack carries, as git's clone does.

**REQ-transport-client-fetch-shallow-publication** (invariant): Receipt containing
shallow-refused histories MUST publish only the received closure of
admitted wants under the permitted boundary and promisor inputs,
leaving objects exclusive to refused histories unpublished and
retaining receipt records separately from the promoted
object set.

> A mixed receipt can require promoting only the
> admitted subset. Only an owned receiving quarantine is discarded; a
> caller-supplied quarantine stays the caller's. Pack receipt remains whole
> and checked.
> An all-refused receipt has no objects to publish.

**REQ-transport-client-fetch-bounded** (behavior): A fetch changing the shallow
boundary MUST compose object promotion (via pack publication or individual
object persistence from the quarantine staging overlay) with shallow-boundary
update on the shallow-boundary store using
the observed boundary as its expectation and the computed boundary as
replacement.

**REQ-transport-client-fetch-reject-shallow** (behavior): A fetch refusing shallow
remotes MUST fail as shallow remote refused, before publication and
without changing the receiving store, when the peer's advertisement
carries shallow declarations or its shallow-info section declares
shallow commits, unless the request itself asked for a depth, time or
exclusion boundary.

**REQ-transport-client-fetch-refetch** (behavior): A refetch MUST negotiate with no
haves, selecting no algorithm-chosen or complete-tip have and sending
only explicitly supplied unconditional tips, treat every resolved want
as needing transfer even when held, and receive and publish the peer's
pack whole, with held duplicates admitted under the store's
existing-name rule and promisor marking as for any fetch from that
remote.

**REQ-transport-client-fetch-filter** (behavior): A filtered fetch MUST retain the
filter and supplied promisor identity as provenance and publish the
received objects with the promisor mark, without treating omitted
objects as ordinary complete history.

**REQ-transport-client-fetch-promisor** (behavior): A fetch explicitly made from a
promisor MUST preserve that provenance and promisor marking even when
the request deliberately obtains particular promised ids unfiltered.

**REQ-transport-client-fetch-filter-auto** (behavior): A filter spelled `auto` MUST
resolve, after the capability exchange, to the `combine:` of the
accepted promisor remotes' advertised filters that parse, skipping an
unparsable one with a notice, to no filter when none remains, never to
`auto` again, with the request retaining the spelling `auto` for the
composition's configuration and the resolved filter used on the wire.

**REQ-transport-client-fetch-object-check** (behavior): A fetch selecting the
receiving object check MUST apply the raw object check of
REQ-object-builder-raw-check, with the supplied severity overrides and skip set,
to every object the received packs represent, together with the
contextual metadata check composed as REQ-receive-pack-metadata-checker composes
it for pushes, before publication, failing the fetch and discarding an
owned quarantine on a refusing finding, with a promisor fetch exempting
only links into promised absence.

**REQ-transport-client-fetch-tags** (behavior): Requested protocol tag following MUST
select include-tag where its version supports it, otherwise omit that
optimization and report tags actually received for explicit backfill
into the same receiving quarantine, without treating its absence as
transport capability missing or claiming every eligible tag arrived.

**REQ-transport-client-fetch-complete** (behavior): Fetch MUST establish that every
resolved wanted id not shallow-refused is readable through its
quarantine and underlying store union before successful return, failing with fetch
incomplete for an unavailable wanted id, without demanding content
deliberately omitted behind a filter or shallow boundary.

**REQ-transport-client-fetch-publish** (behavior): Unless unpromoted delivery was
requested, fetch MUST promote its quarantine into the receiving object
store after pack receipt and the protocol's terminal response — using
the pack-publication capability when available and either keep-pack mode
is enabled or the received pack's entry count is at or above the
unpack-limit threshold (where a threshold of zero promotes every non-empty
pack via pack publication), and falling back to individual object
persistence otherwise — returning success only
after publication completes under its own durability contract.

**REQ-transport-client-fetch-unpublished** (behavior): Unpromoted delivery MUST
return ownership of the unpromoted quarantine store and its boundary and
promisor publication inputs, leaving the store's objects, marks and
boundary unchanged by the fetch until the caller promotes it.

**REQ-transport-client-fetch-guarantee** (invariant): Ordinary fetch publication MUST
give atomic over the newly published pack/objects, retaining
outcome unknown after a possibly effective switch; a boundary-changing
fetch executes in ordered phases or atomically over object promotion
(pack publication or individual object persistence) and shallow-boundary
store update, reporting its intermediate state on failure.

**REQ-transport-client-fetch-failure** (behavior): A fetch failing before publication
MUST discard a quarantine it owns, leaving no received objects published,
while a failure in a caller-supplied quarantine retains earlier successful
receipts for that caller to inspect or discard.

**REQ-transport-client-fetch-no-refs** (invariant): Fetch MUST change no reference,
history entry, FETCH_HEAD file, configuration or worktree.

> A depth fetch changes the whole receiving store's boundary, even if
> the store already holds parents beyond it. A snapshot without that
> effect is explicit composition: tree:0 fetch of commit history, then
> deliberate retrieval of its tree and blobs as promised objects, or a
> depth fetch into a separate store. No fallback chooses either for a
> caller. Two-phase object promotion and shallow-boundary update cannot
> promise rollback after the first step.

## Bundle bootstrap

**bundle bootstrap** (term): optional acquisition from a supplied
bundle URI or server bundle list before the ordinary remote fetch,
returning published object receipts, bundle tips, notices and proposed
configuration edits without itself writing references or configuration.

**REQ-transport-client-bundle-bootstrap** (structural): Bootstrap MUST take a URI or
protocol bundle list, receiving store, supplied URI byte reader,
carrier bounds, URL and scheme policies, optional saved creation token,
finite nesting and aggregate download bounds, cancellation and event
sink, composing bundle validation, prerequisite checks, pack receipt
and pack publication before the ordinary fetch.

**REQ-transport-client-bundle-list** (wire): List reading MUST accept native Git
configuration-format lists with bundle.version=1, bundle.mode=all or
any, optional bundle.heuristic=creationToken, and per-id
bundle.<id>.uri and unsigned 64-bit creationToken values, resolve
relative URIs against the containing list's URI, retain unknown keys,
and report an unusable or unknown-version list as skipped bootstrap
data without interpreting unknown fields as locations.

**REQ-transport-client-bundle-modes** (behavior): Without creationToken, bootstrap
MUST attempt every entry for all mode and stop downloading alternatives
after the first successful download for any mode, allowing nested
lists, then apply downloaded bundles whose prerequisites are held,
repeating prerequisite-deferred bundles while progress occurs and
returning unresolved prerequisites as notices before ordinary fetch.

**REQ-transport-client-bundle-token** (behavior): Creation-token bootstrap MUST
consider bundles in decreasing token order above the supplied saved
token, attempt older bundles when newer prerequisites are unavailable,
and after a successful application retry pending newer bundles,
requiring bundle payloads rather than nested lists in that mode,
returning a new maximum applied token only when that traversal
completes successfully, with no download when all tokens are old.

**REQ-transport-client-bundle-policy** (invariant): Every indirect bundle URI and
redirect MUST pass REQ-carrier-policy and scheme admission before contact,
retaining credential redaction and caller bounds, with cancellation,
URL refusal, exhausted bounds and receiver storage/publication failures
remaining failures rather than triggers for an unapproved fallback.

**REQ-transport-client-bundle-fallback** (behavior): Unavailable remote bundle bytes,
unusable lists, invalid bundles or unsatisfied prerequisites MUST be
reported as bootstrap notices while proceeding to ordinary remote
fetch with successfully installed bundles retained, never treating a
bootstrap as proof that the remote's requested objects are complete.

**REQ-transport-client-bundle-advertised** (behavior): Like-git clients (compatibility translation of `transfer.bundleURI` into typed client options) MUST request
the v2 bundle-uri command only when `transfer.bundleURI` is enabled and
the server advertises it, use its list under the same bootstrap rules,
and otherwise continue ordinary fetch without a capability error,
with an explicit clone URI taking precedence over server discovery.

**REQ-transport-client-bundle-result** (behavior): Bootstrap MUST return each
download and receipt outcome, applied bundle heads, and any proposed creation
token for a successful creation-token source (whether explicit or
server-advertised), additionally returning the redacted explicit bundle URI when
an explicit creation-token URI succeeded, leaving any configuration or
reference publication to the composing caller and exposing those heads as
negotiation tips.

**REQ-transport-client-bundle-fetch** (behavior): Like-git fetch composition (compatibility translation of `fetch.bundleURI` and `fetch.bundleCreationToken` into typed
bootstrap options) MUST
first bootstrap from a configured `fetch.bundleURI` with its saved
`fetch.bundleCreationToken` when present, once per multi-remote fetch
operation and not again for each remote that operation visits, apply
proposed token edits through configuration editing and
bundle tips through repository batches into refs/bundles/ with history
message `fetched bundle`, then use the installed tips in negotiation,
retaining REQ-transport-client-bundle-fallback notices and completed effects when
remote fetch later fails, without making core fetch write configuration
or references under REQ-transport-client-fetch-no-refs.

**REQ-transport-client-bundle-fetch-guarantee** (invariant): Fetch composition with
bundle bootstrap MUST execute in ordered phases over bundle pack publications,
repository batches, atomic configuration edits and ordinary remote
fetch application, retaining each dependency's guarantee and error
kind and reporting applied, failed and unattempted steps without
rolling back successfully installed bundles after later failure.

**REQ-transport-client-bundle-guarantee** (invariant): Bootstrap followed by fetch
MUST execute in ordered phases over each validated bundle's atomic pack
publication and the ordinary fetch's own guarantee, with completed
publications retained after later failure and no reference or
configuration changes in this client operation.

**REQ-transport-client-bundle-endings** (behavior): Bootstrap MUST finish for finite
inputs within its bounds when dependencies answer, succeed with its
complete receipt and notice data when admitted attempts finish without
cancellation, or return invalid client request for invalid local
options, cancelled or the required carrier, policy, receipt, source or
store error outside the explicit fallback cases, closing every owned
stream and retaining partial publication data under REQ-transport-client-error-data.

> Bootstrap is opportunistic; the subsequent ordinary fetch establishes
> completeness. Native nested-list depth is bounded at four; like-git
> supplies that bound along with explicit aggregate byte/count bounds.

## Promisor remote acceptance

**promisor acceptance** (term): the client's decision, for each
promisor remote a version-2 server advertises under
REQ-protocol-v2-promisor-advertise, whether to accept it, together with the
configuration edits that decision proposes.

**REQ-transport-client-promisor-inputs** (structural): Acceptance MUST take the
advertised records, the configured remotes with their url, promisor,
partialclonefilter and token values, the acceptance policy, the URL
allow list, the checked and stored field lists and the event sink as
values, writing no configuration itself and returning proposed edits.

**REQ-transport-client-promisor-policy** (behavior): Like-git translation MUST take
the acceptance policy from `promisor.acceptFromServer` compared
case-insensitively: none, the default, also for an empty value; all;
knownName; knownUrl; and an unknown value as none with a notice; the
checked fields from `promisor.checkFields` and the stored fields from
`promisor.storeFields`, each a comma- or space-separated list admitting
partialCloneFilter and token case-insensitively and dropping another
name with a notice, producing typed promisor-acceptance options for the
core client.

**REQ-transport-client-promisor-url-list** (behavior): In compatibility translation, each
`promisor.acceptFromServerUrl` entry MUST be read as `[name=]pattern`,
dropped with a notice when the
name is not a valid remote name or the pattern holds a control byte or
fails URL normalisation, and matched against the normalised advertised
URL by equal scheme and port and by wildmatch of host and of path
separately, so `*` crosses neither boundary, with the user and
password components ignored.

**REQ-transport-client-promisor-unknown** (behavior): An advertised remote whose
name is not configured MUST be accepted when a URL entry matches,
proposing `remote.<local>.url` unless a remote `<local>` with that URL
exists, `remote.<local>.promisor=true` and
`remote.<local>.advertisedAs=<advertised name>`, where `<local>` is derived
through the caller-supplied local-name generator (or the built-in generator
using the entry's explicit name or a sanitized slug of the normalized URL
with bounded collision suffixing), dropping the remote with a notice when no
unique valid local name can be allocated; otherwise accepted under policy all
when its checked fields match some configured remote; otherwise rejected.

**REQ-transport-client-promisor-known** (behavior): An advertised remote whose name
is configured MUST be accepted when its URL equals the configured URL
and a URL entry matches, or under policy all, or under knownName, or
under knownUrl with an equal URL, each only when its checked fields
match, with a differing URL under knownUrl or the URL list rejected
with a notice and policy none rejecting.

**REQ-transport-client-promisor-fields** (behavior): A checked field MUST match only
when the server advertised it and its value equals the compared
remote's `remote.<name>.<field>` byte for byte, with the comparison
against that one remote for a known name and against any configured
remote under policy all for an unknown name, and any missing or
differing checked field rejecting the advertised remote.

**REQ-transport-client-promisor-store** (behavior): For an accepted remote
configured before the exchange, each stored field whose advertised
value differs from the configured one MUST yield a proposed
`remote.<name>.<field>` edit with a notice, a partialCloneFilter only
when it parses as an object filter and a token only when it holds no
control byte, with nothing proposed for a remote not so configured.

**REQ-transport-client-promisor-effects** (behavior): Acceptance MUST reply with the
accepted advertised names under REQ-protocol-v2-promisor-reply, mark the
accepted remotes, under their local names, as the ones tried first by
promised-object retrieval, and expose their advertised filters to the
`auto` resolution, with the proposed edits returned for the composing
operation to apply before pack receipt.

> Acceptance writes nothing itself; the composition applies the
> proposed edits, since the server omits objects on the strength of
> the reply. Name and URL comparisons are byte-exact; local remote name
> generation and collision bounds are pluggable heuristics governed by
> REQ-conformance-nonwire-heuristics.

## Prefetch composition

**REQ-transport-client-prefetch** (structural): Prefetch MUST take the repository (or
narrow object store and reference store/batch
capabilities), ordered remote definitions and fetch refspecs,
skipFetchAll settings, client dependencies, cancellation and event
sink, composing the remote fetch mapping and application in
[remotes](remotes.md), with raw fetch retaining REQ-transport-client-fetch-no-refs
rather than acquiring reference writes.

**REQ-transport-client-prefetch-mapping** (behavior): Prefetch MUST retain negative
refspecs, discard positive refspecs without destinations and those
whose sources begin refs/tags/, rewrite each remaining destination D
to refs/prefetch/ followed by D with its leading refs/ removed when
present, and force those mappings; ordinary remote R branch mappings
therefore become refs/prefetch/remotes/R/*, with custom destinations
following the same rule rather than a fixed remote-name template.

**REQ-transport-client-prefetch-effects** (behavior): Prefetch MUST fetch every
non-skipped remote in supplied order with rewritten mappings and
pruning in that mapped namespace, no tag following or tag backfill,
no FETCH_HEAD publication and no submodule recursion, preserving
ordinary local branches, remote-tracking references and worktrees,
with remote.skipFetchAll=true reporting that remote skipped.

**REQ-transport-client-prefetch-endings** (behavior): Prefetch MUST execute in ordered phases
over each remote's fetch application, retain that operation's object
publication and reference guarantees and errors, succeed when all
selected dependencies succeed, and otherwise report completed,
failed, uncertain and unattempted remotes and steps, checking initial
cancellation before contact and stopping under each active step's
guarantee without starting background work.

## Have negotiation

**REQ-transport-client-negotiation-seeds** (behavior): Negotiation MUST use only
held commits reachable from the caller's named or unconditional tips,
peeling tip tags as needed, with supplied tip order retained, shallow
parents cut and absent promised commits reported as cuts rather than
advertised haves.

**REQ-transport-client-negotiation-include** (behavior): Unconditional tips MUST be
deduplicated and sent as haves in addition to negotiator-selected haves —
before negotiator traversal in continuous v0/v1 exchanges and alongside
replayed common commits in stateless and v2 rounds — without counting toward
the unproductive-have cutoff.

**REQ-transport-client-negotiation-graph** (invariant): Choosing haves MUST use only
graph data after tip peeling, with private traversal state and no
commit message, identity or signature reads or implicit fetch-on-miss.

**REQ-transport-client-consecutive** (behavior): Consecutive negotiation MUST
traverse local commit history in descending committer-time priority order
with deterministic tie-breaking, emitting each commit at most once (except
for stateless common-state replay), suppressing acknowledged commits and
their common ancestry, and suppressing ancestors of already-held advertised
common tips.

**REQ-transport-client-skipping** (behavior): Skipping negotiation MUST traverse
local commit history in descending committer-time priority order using an
exponentially growing skip stride along ancestor chains, emitting non-common
commits whenever their skip countdown reaches zero or no unpopped parent can
be queued, so divergent histories locate common bases in logarithmic rounds.

**REQ-transport-client-skipping-merge** (behavior): Skipping negotiation MUST
merge skip state across shared ancestors without losing reachability under
clock skew, suppress acknowledged and advertised-common ancestry, and stop
when no non-common queued commits remain.

**REQ-transport-client-noop** (behavior): Noop negotiation MUST select no haves of
its own and complete negotiation with done for a nonempty fetch,
without suppressing explicitly supplied unconditional tips.

**REQ-transport-client-have-rhythm** (behavior): V0/v1 negotiation MUST flush
`have` batches on a bounded deterministic schedule — growing per-round batch
sizes on stateless exchanges and flushing bounded windows on continuous
streams — while preserving wire-valid pkt-line framing and avoiding
full-duplex stream deadlocks.

**REQ-transport-client-have-v2** (behavior): V2 negotiation MUST grow its
per-round new-have allowance across rounds on a bounded deterministic
schedule and repeat acknowledged common ids and all request state required
by the protocol in each subsequent round.

**REQ-transport-client-have-stop** (behavior): Negotiation MUST support a finite
caller-configurable cap on consecutive unproductive `have` offers (resetting
on useful acknowledgments and taking effect uniformly across protocol
versions only after at least one common acknowledgment has occurred), with
exhaustion, server readiness and negotiated no-done terminating according to
the protocol independently of that heuristic.

**REQ-transport-client-have-acks** (behavior): ACK processing MUST accept only
protocol-valid acknowledgments of haves supplied by this negotiation,
preserving the selected single, multi or detailed acknowledgment mode
and failing unexpected ids or transitions as protocol error.

**REQ-transport-client-empty-fetch** (behavior): A fetch with no remaining wants and
no required boundary change MUST return an empty transfer result after
any required listing, ending command use without an empty v2 fetch.

## Push

**REQ-transport-client-push-list** (behavior): Push MUST obtain the receive-pack
listing used for its commands and fill each omitted expectation from
that listing, using absence for an unlisted name.

**REQ-transport-client-push-expect** (behavior): Push MUST compare every explicit
expectation with that listing before sending any push command, option,
certificate or pack and before unchanged classification, failing the
request as expectation mismatch with each conflicting name and its
expected and observed values, even when its new value equals the
listing or the explicit expectation.

**REQ-transport-client-push-command** (wire): Each sent change MUST carry its
expected old id or null for absence and its requested new id or null
for deletion, retaining that expectation through the exchange without
retrying a rejected command with a new old id.

**REQ-transport-client-push-cas** (behavior, refines REQ-transport-client-push-command): Programmatic
push MUST accept explicit typed per-reference compare-and-swap commands
(wire reference name, explicit expected remote id or expected absence or
omitted expectation filled from the `receive-pack` advertisement, and
target id or deletion), `atomic`, ordered `push-options`, and optional
`push-cert` signing directly over a narrow object reader in a single
`receive-pack` session without requiring refspec strings, a local
reference store, or a separate `ls-refs` pre-check.

**REQ-transport-client-push-noop** (behavior): After all expectation checks pass, a
change whose listed and new values are equal MUST be reported unchanged
without a command, with an empty effective push ending by the
protocol's flush-only form.

**REQ-transport-client-push-features** (behavior, refines REQ-protocol-feature-gates): A
nonempty push requesting atomic, push options, deletion or mandatory
certification MUST fail with transport capability missing before any
command is sent when atomic, push-options, delete-refs or a
`push-cert=<nonce>` advertisement respectively is absent, while `if-asked`
certification signs when `push-cert=<nonce>` is advertised, sends an
unsigned command list when `push-cert` is unadvertised, and refuses a
malformed advertised nonce as protocol error under
REQ-protocol-certificate-nonce-wire.

**REQ-transport-client-push-report-feature** (behavior): A nonempty push MUST select
report-status-v2 when offered, otherwise report-status, refusing as
transport capability missing when neither can provide its per-command
result rather than inferring remote acceptance from a closed stream.

**REQ-transport-client-push-pack** (behavior): Push MUST produce the closure of its
nondeleted new values minus the remote's advertised held objects and
confirmed negotiated common objects using the object walk and pack
writer, using only locally held confirmed closures as exclusions or
external bases and sending thin output only when allowed by the remote
and selected by the caller.

**REQ-transport-client-push-negotiate** (behavior): Requested common-object
negotiation MUST use upload-pack's v2 wait-for-done exchange without
wants or pack receipt, retaining only validated common ACKs as pack
exclusions and otherwise proceeding from the receive-pack listing
after a negotiation failure as Git does, with that failure retained
as result data and cancellation still ending the push.

**REQ-transport-client-push-missing** (behavior): A missing promised object needed
for the pushed closure MUST fail as promised, never treating a reported
walk cut as proof of a complete push pack or implicitly fetching it
during this read-only client operation.

**REQ-transport-client-push-certificate** (behavior): Certified push MUST
validate the advertised `push-cert=<nonce>` under
REQ-protocol-certificate-nonce-wire, assemble the exact LF-terminated
`certificate version 0.1` payload (`pusher`, optional secret-free
`pushee`, advertised `nonce`, ordered `push-option` headers, blank LF
line, and `<old> <new> <ref>` command lines), and sign those exact bytes
through the algorithm-agnostic
[signature signer](../object/signatures.md) seam (supporting OpenPGP,
`SSHSIG` including OpenSSH user certificates, X.509, or custom signers
without hardcoding OpenPGP) without altering signed bytes.

**REQ-transport-client-push-certified-options** (invariant): A certified push
MUST keep outer wire `push-options` and signed `push-option` certificate
headers identical in exact count, order and bytes — selecting
`push-options` in the opening `push-cert` capability list when one or more
options are supplied and omitting both `push-option` headers and outer
`push-options` packets when zero options are supplied.

**REQ-transport-client-push-report** (behavior): Push MUST parse unpack and all
per-command reports through their required terminators, associating
each report with a sent command and retaining report-status-v2's
multiple actual-destination outcomes without collapsing them into the
original command's name.

**REQ-transport-client-push-report-valid** (behavior): An unknown command status,
missing command report, conflicting duplicate outcome or v2 option
without its preceding ok MUST fail as protocol error without erasing
any outcomes already established by valid reports.

**REQ-transport-client-push-rejected** (behavior): A completed push report containing
failed unpack or rejected commands MUST return push rejected with the
push result and remote reasons, preserving accepted commands of a
non-atomic push as accepted.

**REQ-transport-client-push-uncertain** (behavior): Failure after commands may have
reached the remote MUST retain unknown for every command whose result
was not established, alongside the actual carrier, protocol or
cancellation failure, without replaying the push automatically.

**REQ-transport-client-push-local** (invariant): Push MUST change no local object,
reference, history, shallow boundary, configuration or worktree;
remote application has the server's guarantee rather than a local
atomic or rollback promise.

> Non-fast-forward refusal is a rule of remotes, not this client.
> Wire atomicity requests whole-command acceptance; it does not upgrade
> the server's reference layout or prove an outcome after a lost report.

## Endings and conformance

**REQ-transport-client-events** (behavior): Client progress, band-2
messages, fatal band-3 messages and ERR text MUST be delivered as
ordered structured events carrying raw credential-redacted message bytes
without terminal control-sequence filtering or `remote: ` prefix
munging, with fatal causes also retained in the terminal error.

**REQ-transport-client-outcomes** (behavior): Client operations that end MUST end in
their stated result, transport capability missing, expectation
mismatch, invalid client request, fetch incomplete, shallow remote
refused, push rejected, cancelled, or a kind of a required protocol,
carrier, credential, static transport, file-tree, source, graph, walk,
signature, receipt, object-store or shallow-store operation, each only
for its stated cause.

**REQ-transport-client-error-data** (behavior): Failures MUST carry the phase,
service, version when known, relevant name or id, feature or expectation
data and dependency cause with the partial result and publication state,
under the credential contract's redaction rules.

**REQ-transport-client-precedence** (behavior): Client preflight MUST reject a
known format mismatch first,
then malformed local request or filter values, then already raised
cancellation, before carrier use or callbacks, preserving the more
specific invalid object filter kind for filter syntax.

**REQ-transport-client-live** (behavior): A client MUST succeed when inputs are
valid, requested features exist, explicit expectations match, all
required dependencies succeed, the peer supplies the complete requested
result with every push command accepted, limits hold and cancellation
remains unraised; shallow-refused wants are reported per want rather
than making otherwise successful receipt fail, and established
repository absence is a successful list answer instead of a successful
object-info, fetch or push.

**REQ-transport-client-release** (behavior): Every ending MUST close and join owned
conversations, streams and activity, discarding private quarantines except
those returned unpromoted by explicit unpromoted delivery or supplied by
the caller, without closing the caller's store or shared HTTP client.

**REQ-transport-client-native** (wire): Client requests MUST interoperate with native
Git upload-pack and receive-pack in every defined version and
conversation kind, negotiating valid common bases and transferring identical
decoded object sets, except for the governing contracts' explicit
differences (with non-wire negotiation order, batch sizing and cutoff
heuristics governed by REQ-conformance-nonwire-heuristics).

> The oracle exercises native upload-pack, receive-pack and http-backend in
> the conformance contract's oracle environment
> (REQ-conformance-env-accelerators). Consecutive, skipping and custom
> negotiators are verified for protocol validity, common-base discovery and
> decoded object-set parity across v0/v1 and v2; noop emits no algorithm
> haves unless unconditional tips were supplied.
>
> Deliberate differences: an unsupported filter fails here; Git warns
> "filtering not recognized by server, ignoring" and fetches unfiltered.
> Unpromoted quarantine delivery and atomic pack publication are library
> guarantees; native fetch installs objects before its final outcome.
> The client requires a status-report capability, where Git can send
> without one. Invalid report associations fail here rather than Git's
> warning-and-continue behavior. The strict capability and expectation
> checks never silently retry a different request. Bounds, redaction,
> shallow publication and object integrity retain their own contracts.
> A missing delete-refs capability fails the whole nonempty push here;
> Git rejects only deletions and continues with the other commands.
> Explicit expectation checks precede unchanged classification here;
> Git can classify an equal listed/new value unchanged before checking
> a stale lease.
> Shallow-refused received history remains unpublished here; Git can
> keep those objects without adding their roots to its shallow file.
> A refusing receiving object check leaves the quarantine unpromoted
> here; git's fetch has already written the objects it checked, as its
> transfer.fsckObjects documentation says. Structured sideband and
> progress events carry raw redacted message bytes without terminal
> `remote: ` prefixes, clear-to-end-of-line sequences, control-character
> masking or keyword colouring.
