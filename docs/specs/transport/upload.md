# Serving fetches

The host supplies narrow object and reference capabilities (object reading
and reference reading/scanning, or a pre-built served view, with optional
peeled-reference scanning, shallow-boundary, commit-graph, bitmap, and
stored-entry pack capabilities discovered via domain capability unwrapping
or supplied explicitly, without requiring an assembled repository, whose
object and reference views satisfy them) together with the part of
that state a client may read. Serving implements upload-pack
over a [conversation](protocol.md);
[carriers](carriers.md) own connections, routing and authentication. The
service does not infer authority from a repository path or require an
assembled repository.

[Remote archive](archive.md) serves git-upload-archive beside this
service, with the same repository, served view, id policy, approval
and explicit bounds. It produces an archive rather than a fetch pack.

[Operations](../contracts/operations.md) govern ownership, events and
cancellation. Object selection uses
[object walks](../revisions/objects.md) and
[commit-graph data](../revisions/commit-graph.md); output uses
[pack writing](../object/pack-writing.md). Wire grammar, versions,
capability selection and response sections belong to the protocol.

Membership evidence separates authorization from the
method and resources used to establish reachability. Proof policy changes
available work, not the served view's object authority.

## Terminology

**served view** (term): a host-supplied set of reference names and
values over one repository, and the objects reachable from those
values, following object links with the repository's shallow boundary
and promised cuts. It is distinct from a worktree's reference view.

**id policy** (term): one of three object-authority levels: within the
view, the default; tips of the view only for wants and object-info;
or anything in the store. Other object routes use view reachability
at both view-restricted levels. A tip is the resolved object id of a
reference in the served view, before tag peeling.

**native upload authority** (term): an explicitly selected Git compatibility
profile for upload-pack object access, with a supplied complete reference
inventory, advertisement/hiding rules, object source, protocol version,
conversation kind and resolved native want permissions. It is distinct from
the three id-policy levels and does not certify served-view isolation.

**request approval** (term): a host function taking a parsed serving
request and cancellation signal, returning approval or denial with a
client-visible reason.

**pack provider** (term): a host-replaceable producer of the selected
pack, given the approved request, selected object set, receiver-has
set, source, writer options and cancellation signal.

**object-reachability accelerator** (term): a supplied index that can
establish object reachability from a supplied set of roots, including
tree and blob membership, rather than only commit ancestry. The served
view's reference values are one such root set.

**fetch record** (term): the immutable record of one serving call:
its version and request, references actually listed, requested and
resolved wants, common objects, selected and sent object ids, byte
counts, boundary response, approval, host content assertions and their
verification results, and terminal outcome.

**outside view** (term): the error kind whose cause is that a required
client-supplied object or name is not admitted by the supplied served
view and id policy, established by the policy restriction, absence or
complete non-membership evidence rather than by unavailable proof work.

**request denied** (term): the error kind whose cause is denial by the
request-approval function, or by a host authorization function another
serving specification names in its place; its data carries the request
and reason.

**serving function failed** (term): the error kind whose cause is a
supplied serving function failing to produce its declared answer, or
supplied pack or bundle content violating its host assertion; its data
identifies the function or offer and preserves the original failure or
observed violation.

**invalid serving policy** (term): the error kind whose cause is an
unknown policy value, negative bound, inconsistent supplied formats,
an offered feature without its required provider or verification
content, or a like-git setting whose meaning cannot be represented by
the supplied serving permissions.

## Inputs and lifetime

**REQ-upload-pack-inputs** (structural): Serving MUST accept narrow
object-reading and reference-reading/scanning capabilities (or an
explicit served view) directly without requiring an assembled
repository (whose object and reference views satisfy
them), taking
the conversation and service request, id policy, feature offers, finite
wire and request limits, approval function, pack provider, optional
shallow boundary, graph and object-reachability accelerators, membership
proof policy, bounds and optional provider, writer options,
content-verification option, cancellation signal and optional event sink
as pure typed values with plain scalar toggles and bounds
(REQ-architecture-plain-options) paired with explicit default-options
constructors.

**REQ-upload-pack-features** (structural): Feature offers MUST independently
select shallow requests, filter forms and their bounds, ref-in-want,
object-info attributes, bundle-uri, packfile-uris and wait-for-done,
with supplied bundle or pack-location data for offered URI features,
and, under uniform-view authority, v0/v1 want permissions derived from id policy: neither
allow-tip-sha1-in-want nor allow-reachable-sha1-in-want at tips-only,
allow-reachable-sha1-in-want at within-view, and both at
anything-in-store.

**REQ-upload-pack-call** (behavior): A call MUST serve one advertisement,
listing, information command, bundle command, continuous v0/v1 fetch,
or independently complete negotiation round, returning at that
operation's protocol boundary rather than accepting another request.

**REQ-upload-pack-stateless** (invariant): A round-based or v2 call MUST depend
on no previous serving call's negotiation, approval or connection
affinity, deriving its answer from this request and its supplied view.

**REQ-upload-pack-view-value** (invariant): Each call MUST use the supplied
reference values consistently for listing, resolution, reachability
and approval, without enlarging that set when references move.

**REQ-upload-pack-readonly** (invariant): Serving MUST change no repository
objects, references, history, shallow boundary, marks, ages, mapping
table, configuration or accelerators.

**REQ-upload-pack-no-fetch** (invariant): Serving MUST disable fetch-on-miss
for every source, graph, filter, provider and walk it composes,
regardless of the repository's ordinary promised-object settings.

**REQ-upload-pack-format** (behavior): Serving MUST offer and accept only the
repository's storage hash format on the wire, refusing a selection
of the compatibility format with format mismatch even when its source
can translate reads.

> Translation remains available to explicit local callers. It neither
> changes the wire format nor writes pairs while serving. A host
> constructs each call's view; an HTTP advertisement grants no authority
> to a later round whose host supplies a different view.

## Authority across every route

**REQ-upload-pack-policy-level** (behavior): Wanted and object-info ids MUST be
admitted exactly when held and reachable from the served view at
within-view level, held tips at tips-only level, or held by the
repository source at anything-in-store level, subject to the
membership proof contract rather than to availability of a particular index.

**REQ-upload-pack-policy-routes** (invariant): The same id policy MUST govern
wants, object-info ids, haves, shallow declarations, deepen-not
resolutions and sparse-filter blob arguments in every version and
conversation kind, with tips-only restricting only wants and
object-info to tips: all other routes admit held objects reachable
from the view at either view-restricted level, or held objects at
anything-in-store level, subject to the object-membership rules.

**REQ-upload-pack-names** (invariant): Name resolution for wants, deepen-not
and sparse-filter expressions MUST see only the served view, including
every symbolic hop and nested expression, with no fallback to hidden
references, reference history, an index or a host path.

**REQ-upload-pack-sparse-forms** (behavior): Sparse-filter expressions MUST
use only the supplied view's names, storage-format ids, ancestry,
peeling and tree paths, checking the resolved blob against id policy
before reading its patterns.

**REQ-upload-pack-commit-membership** (behavior): Commit membership in the
view MUST use graph-only reachability, without reading commit
messages, identities or signatures to decide access.

**REQ-upload-pack-object-membership** (behavior): At either view-restricted
level, a fetch's client-named non-tip tree or blob otherwise eligible
under its route's policy MUST use the selected membership proof policy,
admitting established membership from authoritative traversal or corresponding
indexed evidence and retaining inconclusive proof as membership unavailable
for required ids, never as established non-membership.

**REQ-upload-pack-tag-membership** (behavior): At either view-restricted level,
a fetch's client-named non-tip annotated tag otherwise eligible under
its route's policy MUST be admitted only when reached by following
tag links from a tip of the served view, without treating the
visibility of its peeled target as proof of the tag's membership.

**REQ-upload-pack-have** (behavior): An absent or inadmissible have MUST be
treated as unavailable, contributing neither an acknowledgment nor
common-object or external-base authority, with inconclusive membership
likewise conferring no authority and retained separately in the host record.

**REQ-upload-pack-shallow-declaration** (behavior): In either serving operation,
a shallow declaration MUST be ignored when its id is absent,
inadmissible or its required membership proof is inconclusive, admitted as a boundary only when it names a commit, and
otherwise refused as protocol error, with a received push entry
counting as present and admitted, and held ids admitted by reachability
from the view at both view-restricted levels or by presence at
anything-in-store level.

**REQ-upload-pack-required-id** (behavior): An inadmissible want, deepen-not
resolution or sparse-filter blob MUST fail the request before pack
production, carrying outside view to the caller when that is the
established cause.

**REQ-upload-pack-unavailable** (wire): Client-visible answers for an absent
object or name and one outside policy MUST be identical for the same
request spelling, using the protocol's unavailable object-info row
or an unavailable-request failure, or ignoring an unavailable have or
shallow declaration, never revealing existence, type, size or a hidden
reference name.

**REQ-upload-pack-info** (behavior): An approved object-info command MUST return
the offered requested attributes (`size` and/or `type`) for admitted held
ids and unavailable rows for absent, inadmissible or
membership-inconclusive ids, resolving object kind and byte size through
header-only metadata lookup on the object reader without inflating or
streaming full blob payloads when the store exposes header metadata,
keeping fetch-on-miss disabled, and preserving request order and the
distinct proof dispositions in the host record.

**REQ-upload-pack-derived-objects** (invariant): At either view-restricted
level, objects selected through an admitted tip, traversal or tag
following MUST remain within the served view's reachable object set.

**REQ-upload-pack-tag** (behavior): Include-tag MUST add only annotated tag
objects in the served view whose peeled targets are selected for
delivery, retaining the same restriction at anything-in-store level.

**REQ-upload-pack-bases** (invariant, refines REQ-pack-write-base-allowed): A copied or
newly generated delta MUST use a base in the output or, when thin
output is selected, in the authorised receiver-has set derived from
admitted haves and their client-held reachable closure, respecting the
client's shallow cuts.

**REQ-upload-pack-base-fallback** (behavior, refines REQ-pack-write-base-allowed): A
stored delta whose base fails that rule MUST be re-encoded through
the pack writer rather than copied, omitted or accompanied by an
extra hidden base.

> Tips-only restricts wants and object-info ids. Haves, shallow ids,
> deepen-not resolutions and sparse-filter blobs use view reachability,
> as do objects derived from admitted tips. A common ancestor need not
> still be a tip for an incremental fetch to use it. Admitting an id
> does not establish that the client has it; only negotiation supplies
> receiver bases.

## Advertisements and approval

**REQ-upload-pack-advertise** (behavior): Advertisement and ls-refs MUST list
only served references, with the protocol's ordering, symbolic and
peeled information, never advertising a symbolic target outside the
served names.

**REQ-upload-pack-ls-refs** (behavior): Ls-refs MUST honour symrefs, peel,
unborn and the union of requested ref-prefixes within the view, with
no prefix restriction when no prefix was requested.

**REQ-upload-pack-peeled-scanner** (behavior, refines REQ-upload-pack-ls-refs): When
emitting peeled tag targets in v0/v1 advertisements or v2 `ls-refs` with
`peel`, serving MUST discover and use an optional pre-recorded
peeled-reference scanning capability (including via reference capability
unwrapping) when available so pre-recorded peeled target ids
are emitted and entries certified non-peeling skip object-reader
lookups without opening tag objects, falling back to peeling through
the object reader when pre-recorded peel traits are absent.

**REQ-upload-pack-capabilities** (invariant): Advertised capabilities MUST
describe exactly the enabled features and permitted formats, without
offering an operation its policy or provider cannot perform.

**REQ-upload-pack-approval** (behavior): Every parsed request MUST be submitted
once to request approval before object-info reads, negotiation graph
work, shallow computation, object walking or pack-provider work,
after bounded parsing and local grammar validation.

**REQ-upload-pack-approval-data** (behavior): Approval MUST receive the version,
command, supplied wants and names, filter, shallow and depth values,
capabilities, ordered server options and current-round haves, with
later v0/v1 have batches remaining subject to policy and limits.

**REQ-upload-pack-denial** (behavior): Denial MUST end the call as request
denied without pack work, conveying the supplied reason through a
legal protocol failure when the conversation remains writable.

**REQ-upload-pack-bundles** (behavior): An approved bundle-uri command MUST
return the host-supplied bundle list without opening any location,
subject to the content assertion and verification rules below.

## Negotiation and selection

**REQ-upload-pack-common** (behavior): Negotiation MUST compute common history
from admitted haves using graph data and the client and server shallow
boundaries, deduplicating repeated admitted `have` records in first-seen
order without parent/child arrival-order suppression.

**REQ-upload-pack-ready** (behavior): Readiness MUST hold when at least one
common object is known and every wanted history path reaches a known common
object (or its ancestors within the oldest-have cutoff) under the
negotiation graph, using graph data only.

**REQ-upload-pack-ack-modes** (behavior): V0/v1 negotiation MUST emit
protocol-valid single, multi_ack or multi_ack_detailed responses for
admitted haves, emitting the protocol's ACK/NAK forms, tracking the last
common id and completing on done or negotiated no-done.

**REQ-upload-pack-ack-private** (invariant): Git's readiness shortcut MUST NOT
acknowledge an inadmissible have merely because earlier haves made
the request ready.

**REQ-upload-pack-v2-negotiation** (behavior): V2 negotiation MUST return the
protocol's acknowledgments-only response until ready or done,
treating a request with wants and no haves as done, except that
wait-for-done without done always receives acknowledgments only,
including NAK when there are no common haves.

**REQ-upload-pack-v2-ready** (behavior): A pack-bearing v2 response MUST omit
acknowledgments on done or its no-haves equivalent, and otherwise
include ready, subject to the protocol's empty-request refusal and
wait-for-done rule.

**REQ-upload-pack-depth** (behavior): Shallow computation MUST match native
Git's depth, deepen-relative, deepen-since and repeated deepen-not
semantics for the same admitted inputs, with absolute depth counting
a wanted commit as one and relative depth extending client boundaries.

**REQ-upload-pack-boundary-reply** (behavior): A depth response MUST identify
the exact set of new boundary commits as shallow and previously declared
client boundaries passed by deepening as unshallow in deterministic order,
without removing a boundary imposed by the server's own history.

**REQ-upload-pack-shallow-local** (invariant): Negotiation's client boundary
and computed replacement MUST be request-local values, never a change
to the repository's recorded shallow boundary.

**REQ-upload-pack-depth-empty** (behavior): A depth selection excluding every
wanted commit MUST fail with protocol error before pack production,
rather than claim to have supplied the requested history.

**REQ-upload-pack-walk** (behavior): Pack selection MUST use the object walk
over wanted roots minus negotiated common history, with ordinary
lower-bound object exclusion, exact commit exclusion, the requested
filter and computed depth boundary, without filtering explicit roots
unless the native serving request does so.

**REQ-upload-pack-promised-cuts** (behavior): A promised cut needed to satisfy
an unfiltered requested history or object MUST fail serving as
promised, rather than treating a walk's reported cut as proof that
the client received complete history.

**REQ-upload-pack-pack** (behavior): The default pack provider MUST feed the
selected object set and authorised receiver-has set to pack writing,
with stored-entry reuse allowed, thin output only when selected and
ofs-delta only when selected, preserving the writer's checks.

**REQ-upload-pack-provider** (invariant): A replacement pack provider MUST meet
the same object-set, format, base, filter, depth and completion
contracts as the default, including when it returns cached output.

**REQ-upload-pack-pack-uris** (invariant): Pack locations supplied for a
selected packfile-uris response MUST cover only the authorised
selected objects together with the inline pack, under the requested
schemes, without exposing additional objects from a shared cache.

**REQ-upload-pack-content-assertion** (invariant): Every host offer of a
replacement or cached pack, pack URI or bundle MUST assert that its
contents contain only objects admitted by this request's id policy
and derived-object rule, with fetch packs confined to the selected
object set, and with the assertion and offered content's identity in
the fetch record.

**REQ-upload-pack-content-verification** (behavior): Serving MUST honour a
plain boolean content-verification option (false when uninitialized) that when
enabled buffers the supplied content and checks every object represented
in each offered pack, including a bundle's pack, against this request's
id policy, derived-object rule and, for fetch packs, selected object set
before emitting those buffered bytes or advertising its location, ending
as serving function failed on a violation.

**REQ-upload-pack-verification-input** (structural): A host selecting content
verification MUST supply readable contents for each offered pack or
bundle, with each supplied bundle's prerequisites and their required
reachable history held by the repository source, verification using
the buffered contents rather than opening a URI, and its outcome
recorded separately from the host assertion.

**REQ-upload-pack-progress** (behavior): Serving MUST deliver pack progress as
events, forwarding only host-selected events on band 2 when the
protocol permits and no-progress is not selected.

## Limits and endings

**REQ-upload-pack-limits** (structural): Serving MUST take finite limits on
want records, have records, negotiation rounds, request bytes and idle
duration, counting repeated records as well as distinct ids.

**REQ-upload-pack-round-accounting** (behavior): Serving MUST count negotiation
rounds within a call, with the host responsible for carrying and
enforcing the aggregate count across stateless serving calls.

**REQ-upload-pack-limit-stop** (behavior): Exceeding a serving limit MUST end
the call with protocol error naming the bound and observed amount for the
wire and request limits above, with membership work instead retaining its
distinct proof-bound outcome under the membership contract,
telling the client through a legal failure when writable, with wire
accounting and read-ahead bounded by the protocol contract.

**REQ-upload-pack-record** (behavior): Every ending MUST return a fetch record
distinguishing requested, selected and completely emitted objects,
partial pack bytes and completed transfer, and provider-asserted
contents from verified contents, without asserting that the client
installed any object, retaining membership dispositions, proof policy and
consumed membership budget independently of authorization decisions.

**REQ-upload-pack-success** (behavior): A successful call MUST have delivered
its requested advertisement, command response, negotiation response
or complete pack-bearing response through its required terminator,
with no repository mutation.

**REQ-upload-pack-errors** (behavior): A serving call that ends MUST end in
success, protocol error, request denied, outside view, membership unavailable, invalid serving
policy, serving function failed, format mismatch, cancelled, carrier
failure, program refused, invalid configuration, or a kind from a
required reference, source, graph, expression, walk or writer call,
each only when its stated cause is present.

**REQ-upload-pack-error-data** (behavior): A failure MUST retain its distinct
kind, service phase, version, relevant supplied id or name, approval
reason, bound or original dependency failure, alongside the record.

**REQ-upload-pack-internal-client** (behavior): Internal dependency or provider
failure MUST expose its full cause only to the caller and a generic
failure to the client, without object, path or storage details beyond
what the client was already authorised to receive.

**REQ-upload-pack-precedence** (behavior): Locally detectable format mismatch
MUST precede invalid serving policy, which precedes already raised
cancellation, all before conversation use or callback invocation.

**REQ-upload-pack-live** (behavior): Serving MUST succeed when supplied inputs
and peer bytes are valid, requested objects and names are admitted and
every required membership proof is established under the selected proof policy,
approval accepts, limits hold, dependencies and providers complete
successfully, the conversation accepts the complete response and
cancellation remains unraised.

**REQ-upload-pack-release** (behavior): Every ending MUST release request-owned
walks, pack streams and activity, closing the conversation when this
was its final exchange and never taking ownership of the repository.

## Like-git translation and conformance

**REQ-upload-pack-native-authority-inputs** (structural): Native upload authority
MUST be directly constructible from resolved values without configuration
files or a Git directory, leaving the default served-view policy unchanged.

**REQ-upload-pack-native-authority** (behavior): A serving call explicitly selecting
native upload authority MUST apply native Git's per-route admission for its
version, conversation kind and resolved permissions instead of the uniform
served-view admission rules, preserving the distinction between hidden
advertisement names and allowed object access rather than rejecting a native
policy solely because the three id-policy levels cannot express it.

**REQ-upload-pack-native-authority-capabilities** (wire): Native upload authority
MUST derive v0/v1 allow-tip-sha1-in-want and allow-reachable-sha1-in-want
advertisements independently from its resolved native permissions as native
Git does, including allow-tip-only and the implications of allow-any,
without deriving these bits from a uniform-view id-policy level.

**REQ-upload-pack-native-authority-scope** (invariant): Native authority MUST replace
only object-access and name-visibility decisions and their capability
advertisement, retaining bounded parsing,
explicit proof-work bounds, source failures, no-fetch-on-miss, read-only
serving, host approval, ownership and truthful effect reporting; a caller
requiring both that profile and a stronger view boundary receives invalid
serving policy before contact when their decisions conflict.

**REQ-upload-pack-native-authority-record** (behavior): Native-authority results MUST
identify the selected profile, effective native permissions and actual
object-access decisions without labeling hidden-object access as proof of
membership in the advertised view.

**REQ-upload-pack-native-authority-evidence** (behavior): Conformance MUST exercise
ordinary v0/v1 tips, allow-tip and allow-reachable permissions over hidden
references, allow-any, stateless v0/v1 and v2 explicit object wants, and
hidden-name want-ref requests and each native capability combination against
the pinned Git oracle, separately from
strict-view membership tests and with the selected authority recorded.

**REQ-upload-pack-like-git** (behavior): Like-git assembly MUST translate
`uploadpack.hideRefs` and `transfer.hideRefs` into the advertised view,
and `uploadpack.*` feature, timeout, keepAlive and pack settings,
`uploadpackfilter.*`, `transfer.advertiseObjectInfo`, `lsrefs.unborn` and
`transfer.advertiseSID` into pure typed policy, feature and provider options
for upload-pack serving without core configuration reads, retaining the host's aggregate bounds.

**REQ-upload-pack-like-git-id** (behavior): Like-git assembly retaining the uniform
served-view authority contract MUST select
anything-in-store for v2 and `uploadpack.allowAnySHA1InWant`, tips-only for ordinary
v0/v1, and within-view for stateless v0/v1 or
`uploadpack.allowReachableSHA1InWant` when the reference permissions are expressible
by that view, refusing an unrepresentable hidden-tip or hidden-history
permission as invalid serving policy rather than widening access.

**REQ-upload-pack-pack-hook** (behavior): A like-git `uploadpack.packObjectsHook`
translated by `config/*` and `host` MUST be selected only from
protected configuration and run only under host program permission,
supplying a pack provider with the same serving contract.

**REQ-upload-pack-namespace** (behavior): Like-git assembly given a nonempty
`GIT_NAMESPACE` from `host` MUST derive the served view from
the references under the prefix formed by `refs/namespaces/<c>/` for
each nonempty slash-separated component `<c>` of the namespace in
order, with `HEAD` the reference `HEAD` under that prefix, advertising
and resolving names with the prefix removed, prefixing a want-ref name
before lookup, matching hideRefs patterns against the stripped name
unless the pattern begins `^`, and refusing a namespace whose prefix
without its final slash is not a valid reference name as invalid
serving policy before any listing.

**REQ-upload-pack-promisor-advertise** (behavior): Like-git serving MUST
advertise the promisor-remote capability exactly when
`promisor.advertise` is true and at least one configured promisor
remote, a remote with `remote.<name>.promisor` true or
`remote.<name>.partialclonefilter` set, has a nonempty
`remote.<name>.url`, listing those remotes in configuration order with
name and url and, for each field named by `promisor.sendFields`, the
nonempty value of `remote.<name>.<field>`, admitting the field names
partialCloneFilter and token case-insensitively and dropping another
name with a notice.

**REQ-upload-pack-promisor-accepted** (behavior, refines REQ-upload-pack-promised-cuts):
When the client's reply accepts at least one advertised promisor
remote, pack selection MUST omit an object the repository does not
hold behind a promised cut instead of failing as promised, as
`--missing=allow-promisor` does, leaving every other authority and
completion rule in force.

**REQ-upload-pack-native** (wire): On identical admitted views, requests,
features and sound objects under anything-in-store policy, serving
MUST match native Git upload-pack's advertisements, acknowledgments,
shallow lines and decoded pack object sets, except for the explicit
differences here and in the governing contracts, with agent and
SID values compared as supplied informational values rather
than requiring Git's product name or trace identity.

> Oracles are upload-pack for v0/v1 and GIT_PROTOCOL=version=2,
> including stateless-rpc, plus local-path fetch with packet tracing.
> Compare object sets after decoding, not compression bytes or progress
> chunking. Exact commit exclusion inherits the graph walk's difference
> from native timestamp heuristics; ordinary object exclusion does not
> promise exact subtraction of every common tree and blob.
>
> Deliberate differences: view-wide authority applies to every route;
> v2 native Git accepts a hidden commit by id. Exact membership accepts
> corresponding indexed evidence or bounded authoritative traversal;
> indexed-only proof is a separate resource policy. Haves outside authority
> are never acknowledged, even by Git's readiness shortcut. Aggregate
> limits and idle bounds are explicit. Internal errors are redacted.
> Stored-entry checks, absent promised history and object-walk
> differences retain their respective contracts.
>
> The three id-policy levels cannot exactly express Git's independent
> permission for hidden tips while withholding their advertisement.
> Uniform-view translation refuses that combination rather than approximating
> it; explicitly selected native upload authority supplies the exact route.
> Ordinary v0/v1 uses tips-only for wants and object-info, while haves,
> shallow declarations and deepen-not resolutions use view reachability
> so negotiation can reuse history no longer named by a reference tip.
> Stateless v0/v1 uses within-view here for every object type; Git's
> reachability check there covers commits only and can serve a hidden
> tree or blob. Protocol response-section order and wait-for-done
> behavior govern where the pinned Git implementation differs; a
> no-have fetch receiving a pack without ready is not a difference.
> A v2 fetch with neither wants nor wait-for-done receives
> `ERR empty fetch request` here; Git's stateless upload-pack answers
> `P(command=fetch), delim, flush` with zero bytes and exit 0.
>
> A namespace `foo/bar` stores its references under
> `refs/namespaces/foo/refs/namespaces/bar/`, so nested namespaces
> compose as git's documentation says; `GIT_NAMESPACE=x..y` is refused
> as git's "bad git namespace path" is. A client that accepts an
> advertised promisor remote has agreed that objects it can fetch there
> may be omitted; without acceptance the complete-history rule holds.
>
> Host assertions about cached packs and URI content are trusted by
> default, not verified by the library. The optional content check
> checks every represented object against request policy and selection,
> under the same membership evidence and aggregate proof bounds as
> client-named objects. Bundle objects are derived from admitted
> bundle heads; their prerequisites and required history are held for
> verification. Anything-in-store permits selected objects outside the
> view; neither assertion nor verification narrows that permission.
> A URI's future bytes remain the host's responsibility; verifying
> supplied contents does not verify a remote location's later reply.
> A stateless serving call cannot enforce a conversation-wide round
> limit without host accounting across calls.
