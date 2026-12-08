# Transport protocol

This contract defines the bytes exchanged with native Git, in both
client and server roles. [Carriers](carriers.md) convey them without
deciding what objects or references a peer may access. Selecting
objects, authorising requests, publishing received objects and changing
references belong to the operations above this layer.

[Operations](../contracts/operations.md) govern cancellation, events
and ownership. Ids follow [object identity](../object/identity.md),
reference values follow [references](../references/store.md), and pack
bytes follow [object packs](../object/packs.md) and
[pack writing](../object/pack-writing.md).

## Terminology

**conversation** (term): an exchange of bytes with a peer's service,
either one continuous bidirectional stream or discrete request and
response rounds, with an initial advertisement and an explicit end
for each response in the round-based kind.

**protocol version** (term): 0, the original pack protocol; 1, that
protocol with an opening version line; or 2, the command protocol.

**service** (term): upload-pack, which carries listings and fetches,
or receive-pack, which carries push commands, packs and reports.

**service request** (term): the service name, repository address and
extra parameters conveyed before an advertisement, encoded by a carrier
as a daemon request, an SSH command or an HTTP request.

**pkt-line** (term): four ASCII hexadecimal length bytes followed by
the stated binary payload, the length including its own four bytes,
or one of the three four-byte control packets.

**flush** (term): the control packet `0000`, ending the phase or message
the enclosing grammar names; distinct from an empty data packet.

**delim** (term): the control packet `0001`, separating v2 sections.

**response-end** (term): the control packet `0002`, marking completion
of a stateless response at a round-based conversation boundary.

**capability list** (term): the peer's advertised or selected protocol
features, as names with optional values, preserving repeated values
where the feature allows them.

**sideband** (term): multiplexing by a leading binary byte in a data
packet: 1 for data, 2 for progress, 3 for a fatal remote message.

**wire limits** (term): explicit finite nonnegative caller values for
packet counts per phase, total input bytes per operation, capability
count and bytes, negotiation rounds and idle duration; a zero count or
byte bound permits none, and zero idle duration permits no waiting.

**protocol error** (term): the error kind whose cause is malformed or
unexpected protocol input or output, an unsupported selected protocol
form, a premature ordinary end, or exhaustion of a wire limit.

**remote error** (term): the error kind whose cause is an `ERR ` packet
or a sideband-3 message received from the peer.

> `P(text)` below means one data pkt-line. `SP`, `LF` and `NUL` mean
> bytes 32, 10 and 0. `oid` is a full hexadecimal id in the negotiated
> format, `zero` its null id, and `ref` a wire reference name. Literal
> command names are case-sensitive. Repetition means zero or more
> unless a minimum is stated. These notations describe bytes, not APIs.

## Framing

**REQ-protocol-codec-seam** (structural, refines REQ-architecture-codecs): Standalone
pkt-line framing and sideband multiplexing and demultiplexing (with zero
object-domain or transport dependency) and transport protocol
message parsers and encoders MUST be directly callable over byte streams
and explicit values without requiring an open repository, object store,
OS socket, or external carrier conversation.

**REQ-protocol-memory-conversation** (structural, refines REQ-protocol-codec-seam): The
protocol layer MUST provide an in-memory duplex conversation capability
connecting client and server endpoints over in-process byte streams in
both continuous bidirectional and stateless round-based modes without
opening OS files, network sockets, or subprocesses.

**REQ-protocol-packet-length** (wire): A data pkt-line MUST have a length
from 4 through 65520 inclusive, denoting exactly that length minus
four payload bytes.

**REQ-protocol-packet-hex** (wire): A pkt-line reader MUST accept either case
of hexadecimal digits in its four-byte length field.

**REQ-protocol-packet-write** (wire): A pkt-line writer MUST emit four
lowercase hexadecimal length digits, or the exact control spelling.

**REQ-protocol-controls** (wire): A reader MUST distinguish flush, delim,
response-end and the zero-byte payload of `0004`.

**REQ-protocol-packet-invalid** (behavior): A reader encountering non-hex
length bytes, length 3, length above 65520, or an incomplete length or
payload MUST fail with protocol error without reading another packet.

**REQ-protocol-text-lf** (wire): Text packet parsing MUST remove at most one
terminal LF and accept its absence, except in certificate content
whose signature covers the required LF bytes.

**REQ-protocol-text-write** (wire): Text packet writing MUST append one LF
except for push-option packets, which preserve their specified content
without adding a content byte.

**REQ-protocol-binary** (invariant): Binary payloads MUST be preserved byte
for byte, including NUL, CR and LF, without text decoding or trimming.

**REQ-protocol-framing-state** (behavior): A control packet or text record
in a state where the grammar does not admit it MUST fail with protocol
error, including unknown response section headers and malformed ids.

**REQ-protocol-writer-valid** (invariant): A writer MUST emit only records
admitted in its current protocol state and negotiated feature set.

> The payload ceiling is 65516, not 65520. The latter includes the
> four-byte length. Git's common protocol document and packet writer
> agree; older sideband prose counting 65519 data bytes does not.
> A framing decoder accepts `0004`; a command grammar can reject its
> empty content. Empty push options are a use of that data packet.

## Versions, features and ids

**REQ-protocol-versions** (structural): Both roles MUST support versions 0,
1 and 2 for upload-pack and versions 0 and 1 for receive-pack.

**REQ-protocol-version-choice** (behavior): A client MUST take its offered
version as a value, offering version 0 for receive-pack when that value
is 2, and using the version the peer's opening actually selects.

**REQ-protocol-version-open** (wire): A server MUST select the greatest
recognised version offered by the client's extra parameters, default
to version 0 when none is recognised, and reduce a selected version 2
to version 0 for receive-pack, opening with `P(version 2)` or
`P(version 1)` for those versions and no version line for version 0.

> With `version=1:version=2`, upload-pack selects 2 and receive-pack
> selects 0, not 1. Parameter order does not change the choice.

**REQ-protocol-extra-unknown** (behavior): Unrecognised extra-parameter keys
in a service request MUST be ignored rather than selected as features.

**REQ-protocol-version-invalid** (behavior): A client receiving an opening
version other than 0, 1 or 2, or version 2 for receive-pack, MUST fail
with protocol error.

**REQ-protocol-capability-selection** (invariant): A client MUST select only
features the server advertised, using the values admitted by that
feature rather than echoing an informational server value as its own.

**REQ-protocol-capability-server** (behavior): A server receiving an unknown
or unadvertised selected feature MUST fail with protocol error.

**REQ-protocol-capability-unknown** (behavior): A client MUST retain unknown
advertised feature names and values as data without enabling them.

**REQ-protocol-capability-honour** (invariant): A negotiated feature MUST
retain its wire meaning throughout the request that selected it.

**REQ-protocol-format** (wire): Id fields MUST use the selected
`object-format=sha1` or `object-format=sha256`, defaulting to sha1 when
absent; the first advertised format determines v0/v1 advertised ids,
and a client's selection names one advertised format.

**REQ-protocol-id-spelling** (wire): Id writers MUST use lowercase full
hexadecimal ids, with readers accepting either case and exactly 40
digits for sha1 or 64 for sha256.

**REQ-protocol-format-refusal** (behavior): Using a known-format id where
the conversation accepts the other hash format MUST fail with format
mismatch, carrying the offered and required formats.

**REQ-protocol-format-unknown** (behavior): An unknown object-format name
selected for communication MUST fail with protocol error before any
id or pack is interpreted under it.

**REQ-protocol-agent-session** (wire): `agent` and `session-id` values MUST
be nonempty printable ASCII without whitespace, interpreted only as
informational data and never as evidence that a feature is available.

## Version 0 and 1 advertisements

**REQ-protocol-advertisement** (wire): A nonempty v0/v1 advertisement MUST
consist of `P(oid SP ref NUL capabilities)` first, followed by
`P(oid SP ref)` records, then any `P(shallow SP oid)` records, then
flush, with the optional version-1 line preceding it all.

**REQ-protocol-v1-capabilities** (wire): The first advertisement's
capabilities MUST be space-separated tokens, each a name optionally
followed by `=` and a non-space value, appearing after exactly one NUL
and nowhere in subsequent reference records.

**REQ-protocol-empty-advertisement** (wire): An advertisement with no
references MUST use `P(zero SP capabilities^{} NUL capabilities)`
before its shallow records and flush, with the sentinel returned as
capabilities rather than as a reference.

**REQ-protocol-advertisement-order** (wire): Upload-pack advertisements MUST
put a resolvable HEAD first when present, then references in unsigned
byte name order, with each annotated tag immediately followed by
`P(peeled-oid SP ref^{})`.

**REQ-protocol-push-advertisement** (wire): Receive-pack advertisements MUST
carry reference tips without tag-peeling records, treating Git's
`P(oid SP .have)` records as extra advertised object ids rather than
as references.

**REQ-protocol-wire-ref** (wire): Wire reference names MUST be HEAD or valid
`refs/` names under the reference-name contract, except for the
explicit advertisement sentinels and peeling suffixes above.

**REQ-protocol-symref** (wire): Each `symref=<name>:<target>` advertisement
MUST preserve both names as symbolic-reference data beside the
advertised resolved id, with repeated symref tokens naming separate
symbolic references.

> Advertising `.have` is an input to serving policy, not permission
> granted by this document to expose objects beyond a served view.

## Version 0 and 1 fetch

**REQ-protocol-wants** (wire): A nonempty fetch request MUST start with
`P(want SP oid [SP capabilities])`, followed by further
`P(want SP oid)` packets, shallow declarations, depth records, an
optional filter record and flush, with features only on the first want.

**REQ-protocol-fetch-abandon** (wire): A client requesting no pack MUST end
its v0/v1 request with flush in place of a want list.

**REQ-protocol-depth-forms** (wire): Depth records MUST use
`shallow SP oid`, `deepen SP positive-decimal`,
`deepen-since SP decimal-timestamp` or `deepen-not SP revision`,
with repeated shallow and deepen-not records admitted, deepen mutually
exclusive with deepen-since or deepen-not, and deepen-relative selected
as a capability rather than a v0/v1 argument.

**REQ-protocol-fetch-features** (wire): V0/v1 fetch feature selection MUST
use the following feature names for their corresponding wire forms:
`shallow`, `deepen-since`, `deepen-not`, `deepen-relative`, `filter`,
`thin-pack`, `ofs-delta`, `no-progress`, `include-tag`, `multi_ack`,
`multi_ack_detailed`, `side-band`, `side-band-64k` and `no-done`.

**REQ-protocol-feature-exclusions** (behavior): Selecting both sideband
modes, or no-done without both multi_ack_detailed and a round-based
conversation MUST fail with protocol error.

**REQ-protocol-ack-precedence** (wire): Selection of multi_ack_detailed MUST
take precedence over multi_ack when both are present.

**REQ-protocol-feature-gates** (behavior): A request written to the wire
using a shallow, depth, filter or push extension without its advertised
and, where required, selected feature MUST fail with protocol error;
a client that wants an extension the server did not advertise does not
write the request, and ends as the clients specification says.

**REQ-protocol-filter-record** (wire): A filter request MUST carry one
`P(filter SP filter-spec)` using the object walk's filter spelling,
emitting scaled integers as decimal counts and accepting Git's
`k`, `m` and `g` suffixes as powers of 1024.

**REQ-protocol-want-permissions** (wire): The features
`allow-tip-sha1-in-want` and `allow-reachable-sha1-in-want` MUST be
represented independently of the hash format, preserving their
advertised permission for unadvertised tips and reachable ids.

**REQ-protocol-shallow-reply** (wire): A depth response MUST precede have
negotiation as zero or more `P(shallow SP oid)` or
`P(unshallow SP oid)` packets followed by flush, with unshallow ids
restricted to ones declared shallow by the client.

**REQ-protocol-haves** (wire): Have negotiation MUST consist of batches of
`P(have SP oid)` followed by flush for another round or `P(done)`
for completion, including a done packet with no haves.

**REQ-protocol-ack-single** (wire): Without multi-ack, negotiation MUST
encode its first common id as `P(ACK SP oid)`, remain silent on later
haves and flushes after that ACK, and otherwise answer each flush and
done with `P(NAK)` until a common id has been acknowledged.

**REQ-protocol-ack-multi** (wire): With multi_ack, negotiation MUST encode
intermediate acknowledgments as `P(ACK SP oid SP continue)`, end a
flushed have batch with `P(NAK)`, and answer done with a final
`P(ACK SP oid)` for the last common id or `P(NAK)` if none is common.

**REQ-protocol-ack-detailed** (wire): With multi_ack_detailed, negotiation
MUST use `P(ACK SP oid SP common)` for common ids and
`P(ACK SP oid SP ready)` for readiness, otherwise following the
multi-ack batch and final-ACK framing.

**REQ-protocol-no-done** (wire): A negotiated no-done response MUST permit
the final ACK and pack after a ready acknowledgment without waiting
for a further client done packet.

**REQ-protocol-v1-pack** (wire): Fetch pack delivery MUST be a raw pack
stream after negotiation when no sideband is selected, or sideband
data packets terminated by flush when either sideband is selected.

> Choosing common objects and when negotiation is ready belongs to the
> fetch roles. These rules describe the forms of their answers, not
> an alternative negotiation algorithm or authorisation policy.

## Version 2 commands

**REQ-protocol-v2-advertisement** (wire): A v2 advertisement MUST be
`P(version 2)`, followed by one `P(key[=value])` per capability and
flush, where keys contain ASCII letters, digits, hyphen or underscore
and values contain printable ASCII with no NUL or LF.

**REQ-protocol-v2-request** (wire): A v2 command request MUST consist of
one `P(command=name)`, selected capability packets, delim, command
argument packets and flush; a lone flush instead ends command use.

**REQ-protocol-v2-dispatch** (behavior): A server MUST finish reading a
complete bounded v2 request before responding to that command.

**REQ-protocol-v2-stateless** (invariant): Each v2 request MUST carry all
negotiation state it needs, without depending on an earlier request
having reached the same server instance, even on a continuous stream.

**REQ-protocol-v2-options** (wire): A selected `server-option` MUST appear
as a repeatable `P(server-option=value)` capability packet, preserving
order and excluding NUL and LF from the value.

**REQ-protocol-v2-ls-args** (wire): The ls-refs argument grammar MUST admit
`symrefs`, `peel`, repeated `ref-prefix SP prefix`, and `unborn` when
the server advertised `ls-refs=unborn`, each in one packet.

**REQ-protocol-v2-ls-reply** (wire): An ls-refs response MUST contain
`P(oid SP ref [SP symref-target:target] [SP peeled:oid])` records
and flush, replacing oid with `unborn` for an unborn HEAD requested
with that feature, with no peeled id for an unborn record.

**REQ-protocol-v2-ls-prefix** (behavior): Parsing an ls-refs response MUST
accept extra references outside requested prefixes, leaving exact
prefix filtering to the listing operation.

**REQ-protocol-v2-fetch-args** (wire): The base fetch argument grammar MUST
admit repeated `want SP oid` and `have SP oid`, and the flags `done`,
`thin-pack`, `no-progress`, `include-tag` and `ofs-delta`.

**REQ-protocol-v2-fetch-extensions** (wire): The fetch argument grammar MUST
admit the following forms only under the named advertised fetch
feature, preserving their values for the serving operation:
- `shallow`: repeated `shallow SP oid`, `deepen SP positive-decimal`,
  `deepen-relative`, `deepen-since SP decimal-timestamp`, and repeated
  `deepen-not SP revision`, with the v0/v1 depth exclusions;
- `filter`: one `filter SP filter-spec`;
- `ref-in-want`: `want-ref SP ref`, once per requested name;
- `sideband-all`: the flag `sideband-all`;
- `packfile-uris`: one `packfile-uris SP protocols`, with protocols
  a comma-separated list drawn from `http` and `https`;
- `wait-for-done`: the flag `wait-for-done`.

**REQ-protocol-v2-fetch-sections** (wire): A fetch response writer MUST emit
either an acknowledgments section followed by flush, or the following
ordered sections separated by delim and ended by flush: optional
acknowledgments, optional shallow-info, optional wanted-refs, optional
packfile-uris, then packfile, each introduced by `P(section-name)`.

**REQ-protocol-v2-fetch-section-read** (wire): A fetch response reader MUST
accept those forms with shallow-info and wanted-refs in either order,
each at most once, preserving every other section-order constraint.

> Native Git upload-pack emits wanted-refs before shallow-info when
> both are present, as a fetch with want-ref and deepen demonstrates.
> Its protocol document and client expect shallow-info first. Writers
> use the documented order; readers accept both interoperable forms.

**REQ-protocol-v2-acks** (wire): An acknowledgments section MUST carry
either `P(NAK)` or `P(ACK SP oid)` records, never both, optionally
followed by `P(ready)`; ready alone also suffices when sending a pack.

**REQ-protocol-v2-ready-pack** (wire): A fetch response containing a pack
without a client done MUST contain a ready acknowledgment unless the
request had wants and no haves; a ready acknowledgment requires a pack
in that same response.

**REQ-protocol-v2-no-haves-read** (wire): A reader MUST accept a pack-bearing
response without acknowledgments to a request with wants and no haves,
except for wait-for-done without done.

**REQ-protocol-v2-no-haves-write** (wire): A client sending a v2 fetch with
no haves MUST include done.

**REQ-protocol-v2-no-haves-serve** (wire): A server receiving a v2 fetch with
wants and no haves MUST respond as though done was sent, except for
wait-for-done without done.

**REQ-protocol-v2-done** (wire): A response to a nonempty fetch containing
done MUST omit acknowledgments and proceed to the pack-bearing
response form.

**REQ-protocol-v2-wait** (wire): A response to wait-for-done without done
MUST consist of an acknowledgments section with ACK records for common
haves or NAK when there are none, followed by flush, with neither ready
nor a packfile section, even when the request contains no haves.

**REQ-protocol-v2-wait-write** (behavior): A client with no haves to send
for wait-for-done MUST end negotiation locally without sending that
request.

**REQ-protocol-v2-empty-write** (wire): A client MUST NOT send a v2 fetch
with neither wants nor wait-for-done.

**REQ-protocol-v2-empty-serve** (behavior): A server receiving a v2 fetch
with neither wants nor wait-for-done MUST fail with protocol error
after sending `P(ERR SP empty fetch request)`, without sending a pack.

> Wants include both want and want-ref. Empty here means neither wants
> nor wait-for-done, regardless of have or done packets. The empty
> request refusal precedes the done rule. Wait-for-done without done
> precedes the no-haves shortcut; an empty common set yields NAK.

**REQ-protocol-v2-shallow** (wire): Shallow-info MUST contain only
`P(shallow SP oid)` and `P(unshallow SP oid)` records under the
shallow feature, with unshallow ids declared shallow in the request.

**REQ-protocol-v2-wanted** (wire): Wanted-refs MUST contain one
`P(oid SP ref)` per want-ref name and no unsolicited name, only in
a response that also contains a packfile.

**REQ-protocol-v2-uris** (wire): Packfile-uris MUST contain
`P(pack-checksum SP URI)` records only when requested, with full
hexadecimal checksums in the negotiated hash format and URI schemes
among the ones requested.

**REQ-protocol-v2-pack** (wire): Packfile section bytes MUST use sideband
with the side-band-64k size bound, independently of any v0/v1
sideband capability.

**REQ-protocol-v2-sideband-all** (wire): With sideband-all selected, every
response data packet MUST carry its band byte, including section
headers, with flush and delim remaining unwrapped control packets.

**REQ-protocol-v2-info-args** (wire): An object-info request MUST encode
requested attributes as `P(size)` or `P(type)` and requested full ids
as repeated `P(oid SP <id>)`, where `oid` is the literal keyword and
`<id>` a full hexadecimal id, using advertised attributes.

**REQ-protocol-v2-info-legacy** (wire): An object-info advertisement without
an attribute value MUST be interpreted as offering size, with unknown
advertised attributes ignored for feature selection.

**REQ-protocol-v2-info-reply** (wire): An object-info response MUST echo its
attributes, size before type when both are present, followed by one
`P(oid [SP values])` per requested id and flush, with decimal sizes
and object-type names in echoed attribute order, or `P(oid SP)` for
an unavailable id; no ids yields flush alone.

**REQ-protocol-v2-info-parse** (behavior, refines REQ-protocol-v2-info-reply): An
object-info response reader MUST verify that echoed attribute headers
contain only requested attributes in canonical `size` then `type` order,
parse each `size` field as an unsigned 64-bit decimal byte count and each
`type` field as a recognized object kind name, preserve `P(oid SP)` as an
explicit per-id unavailable entry, and fail with protocol error on
unrequested echoed attributes, missing or duplicate requested ids,
unsolicited ids, or malformed attribute values.

**REQ-protocol-v2-bundle-args** (wire): A bundle-uri request MUST carry no
arguments and treat unknown advertised bundle-uri feature values as
informational rather than prerequisites for issuing the command.

**REQ-protocol-v2-bundle-reply** (wire): A bundle-uri response MUST consist
of `P(key=value)` records and flush, splitting at the first `=` and
preserving bundle-namespace keys and values without contacting a URI.

**REQ-protocol-v2-bundle-unknown** (behavior): Bundle-list interpretation
MUST ignore a list whose `bundle.version` is not 1 and retain unknown
keys without treating them as locations to contact.

**REQ-protocol-v2-promisor-advertise** (wire): A `promisor-remote`
capability value MUST consist of one or more `;`-separated remote
records, each a `,`-separated list of `field=value` pairs beginning
`name=` then `url=`, optionally followed by `partialCloneFilter=` and
`token=` in any order with each field at most once, every name and
value percent-encoding `,`, `;`, `%` and each byte outside 33 through
126, with a reader ignoring unknown fields, skipping a pair without
`=` and discarding a record whose decoded name or url is absent or
empty.

**REQ-protocol-v2-promisor-reply** (wire): A client accepting advertised
promisor remotes MUST send one `P(promisor-remote=names)` capability
packet before its first command, names being the accepted advertised
names percent-encoded as above and `;`-separated, sending no such
packet when it accepts none, with a server failing a bare
`promisor-remote` selection as protocol error and retaining an
accepted name it did not advertise as a notice.

> Bundle selection, fallback and downloads belong to client operations.
> The framing result carries `bundle.version`, `bundle.mode`,
> `bundle.heuristic`, and per-id `uri` and `creationToken` values.
> Unknown command arguments are protocol errors, unlike unknown
> advertised capabilities. Object-info supports `type` alongside
> `size`; the command is advertised only when enabled by serving policy.
> The promisor-remote capability exists in version 2 only; which
> advertised remotes a client accepts, and what a server omits once a
> remote is accepted, belong to the client and serving operations.

## Receive-pack requests and reports

**REQ-protocol-push-commands** (wire): An unsigned push MUST consist of
optional `P(shallow SP oid)` records, a first
`P(old SP new SP ref NUL capabilities)`, further
`P(old SP new SP ref)` records, and flush; a lone flush is an empty
push with no pack.

**REQ-protocol-push-capability-space** (wire): A push request reader MUST
accept an optional leading SP in the capability list after NUL,
including in a push-cert opening packet.

**REQ-protocol-push-null** (wire): Push commands MUST use zero for the old
id of a creation or the new id of a deletion, with at least one of old
and new nonzero.

**REQ-protocol-push-options** (wire): When push-options is selected, its
ordered values MUST follow the command flush as one packet each and
a further flush, excluding NUL and LF and preserving empty options.

**REQ-protocol-push-pack** (wire): A push MUST send an unframed pack after
commands and options exactly when at least one command has a nonzero
new id, including an empty pack when no new objects are needed.

**REQ-protocol-push-features** (wire): Push wire options MUST preserve
`report-status`, `report-status-v2`, `quiet`, `atomic`, `push-options`,
`side-band-64k` and `ofs-delta` selections, treating `delete-refs` as
advertised permission to send deletions and `no-thin` as refusal of
external delta bases in the uploaded pack.

**REQ-protocol-certificate-nonce-wire** (wire): An advertised
`push-cert=<nonce>` value MUST consist of 1 through 255 ASCII bytes drawn
exclusively from `0`-`9`, `A`-`Z`, `a`-`z`, `-`, `.`, `/`, `+`, `=` and
`_`, failing with protocol error when empty, longer, or containing any
other byte.

**REQ-protocol-certificate-envelope** (wire): A certified push MUST replace
the unsigned command list with `P(push-cert NUL capabilities [LF])`
(accepting either presence or absence of one terminal LF on the opening
packet while preserving exact LF bytes across all certificate-content
packets), certificate-content packets, `P(push-cert-end LF)` and flush,
only after advertisement of a valid `push-cert=<nonce>`.

**REQ-protocol-certificate-content** (wire): Certificate content MUST carry
`certificate version 0.1 LF`, `pusher SP ident LF`, an optional
`pushee SP URL LF`, `nonce SP nonce LF`, zero or more ordered
`push-option SP option LF` headers, a blank LF line, one or more
`<old> SP <new> SP <ref> LF` command lines, and detached-signature armor
lines with LF recognized by the open
[signature format](../object/signatures.md) boundary (including OpenPGP,
`SSHSIG`, X.509, or custom formats rather than assuming OpenPGP-only
armor), preserving the exact signed bytes through the final command LF
and the detached signature bytes separately without normalisation.

**REQ-protocol-certificate-exclusivity** (behavior): Unsigned commands
beside a push certificate, certified `push-option` headers when
`push-options` was not negotiated, outer wire `push-options` when no
`push-option` headers were signed, or outer wire `push-options` failing
to match the certificate's `push-option` headers byte-for-byte in exact
count and order MUST fail with protocol error before admitting commands.

**REQ-protocol-report** (wire): A selected status report MUST start with
`P(unpack SP ok)` or `P(unpack SP reason)`, followed by
`P(ok SP ref)` or `P(ng SP ref SP reason)` records and flush,
preserving remote rejection reasons as result data.

**REQ-protocol-report-v2** (wire): Report-status-v2 MUST additionally admit
`P(option SP refname SP ref)`, `P(option SP old-oid SP oid)`,
`P(option SP new-oid SP oid)` and `P(option SP forced-update)`
after an ok record, binding each option to that record and preserving
multiple reported outcomes for a rewritten command.

**REQ-protocol-report-sideband** (wire): With push side-band-64k selected,
the status-report pkt-lines MUST be carried as bytes of band 1,
including their inner flush, with an outer flush ending sideband.

> Signature verification, nonce freshness, reference outcome matching
> and what atomic means to a push belong to the push operations. A
> well-formed `ng` or failed unpack report is successful parsing, not
> an ERR packet and not proof that a transport failed.

## Multiplexing and pack streams

**REQ-protocol-band-size** (wire): A sideband packet MUST have total length
at most 1000 for side-band or 65520 for side-band-64k, including the
four length bytes and one band byte, leaving at most 995 or 65515
data bytes respectively.

**REQ-protocol-band-demux** (behavior): Demultiplexing MUST concatenate
band-1 data in order, deliver band-2 bytes as progress events without
printing, and fail with remote error carrying band-3 bytes when read.

**REQ-protocol-band-invalid** (behavior): A sideband packet without a band
byte or with a byte other than 1, 2 or 3 MUST fail with protocol error.

**REQ-protocol-band-empty** (behavior): Empty band-1 and band-2 keepalive
packets MUST count against packet and byte limits without adding pack
bytes.

> Git's upload-pack and receive-pack keepalive is `0005\x01`: a
> band-1 packet with no data. Band-2 empty packets are also accepted.

**REQ-protocol-err** (behavior): An `ERR SP text` packet where a text packet
is expected MUST terminate the exchange with remote error carrying
the text, never interpreted as an ordinary record.

**REQ-protocol-pack-seam** (structural): The protocol MUST expose pack data
as a forward-only byte stream suitable for pack receipt, without
publishing objects or interpreting their links itself.

**REQ-protocol-pack-end** (invariant): Successful pack-stream completion
MUST require the enclosing protocol terminator as well as delivery of
all pack bytes, keeping a later fatal band distinct from pack success.

> For an unframed pack, the pack consumer identifies its trailer under
> the pack contract; protocol framing does not search for `PACK` or
> a checksum inside arbitrary binary data. Pack receipt errors keep
> their own kinds at the composing operation.

## Bounds and endings

**REQ-protocol-limit-values** (structural): Every wire limit and carrier
bound MUST be an explicit finite caller-supplied value, with no
unbounded default, and any pack stream passed to pack receipt carries
that receipt's independently chosen limits under
[object packs](../object/packs.md).

> Transport bounds govern framed bytes and carrier demands. Receipt
> limits govern pack input and reconstructed object sizes, with an
> omitted receipt limit unbounded as its own contract states. That
> omission never removes a transport bound on the enclosing exchange.

**REQ-protocol-limit-inputs** (structural): Every protocol operation MUST
take wire limits, a cancellation signal and an optional event sink
as inputs.

**REQ-protocol-limit-accounting** (invariant): Wire accounting MUST include
control packets, length fields, ignored features, progress, keepalives
and pack bytes, with phases reset only at grammar-defined boundaries
and total bytes and round counts never reset during an operation.

**REQ-protocol-limit-stop** (behavior): Establishing a wire-limit violation
MUST fail with protocol error before another packet is read, consuming
at most one byte beyond a total byte bound and refusing a declared
oversized packet before its payload is read.

**REQ-protocol-limit-idle** (behavior): A pending protocol read or write
without byte progress for its given idle duration MUST stop with
protocol error identifying the idle limit, unless cancellation or an
underlying carrier failure has already ended that demand.

**REQ-protocol-error-data** (behavior): Protocol errors MUST carry service,
version when known, phase, direction, byte offset and the offending
field or control, plus the bound and observed count for a limit error,
with retained peer bytes bounded by the supplied limits.

**REQ-protocol-success** (behavior): A successful protocol operation MUST
yield the decoded records or emitted-byte count of its requested phase,
with any pack stream explicitly owned by the caller until completion
or release, and with no repository state changed by this layer.

**REQ-protocol-outcomes** (behavior): A protocol operation or pack-stream
request that ends MUST end in success, protocol error, remote error,
format mismatch, cancelled, or the carrier failure reported by its
conversation, each only when that kind's cause is present.

**REQ-protocol-live** (behavior): A protocol operation MUST succeed when
its values and peer bytes satisfy the selected grammar and limits,
its conversation answers without failure, required consumers return,
and cancellation remains unraised through its required terminator.

**REQ-protocol-input-first** (behavior): Invalid locally supplied framing
or a known id-format mismatch MUST be refused before any bytes are
sent, ahead of cancellation, as protocol error or format mismatch
respectively, with format mismatch first if both apply.

**REQ-protocol-cancel** (behavior): A protocol operation with valid local
inputs, begun with its signal raised, MUST fail with cancelled before
using the conversation.

**REQ-protocol-terminal** (invariant): A failed or released exchange MUST
never later report successful completion or reuse its unread suffix
as the start of another request.

**REQ-protocol-release** (behavior): Completing, failing or releasing a
conversation's last owned stream MUST end its owned activity and
release its carrier resources before returning.

> Bytes already sent cannot be retracted; no wire failure asserts that
> a peer changed nothing. Push outcome uncertainty is decided above
> this layer. Cancellation follows the operations contract at every
> read, write and wait, including reads of a yielded pack stream.

## Conformance

**REQ-protocol-native** (wire): For the forms defined here, conversations
MUST interoperate with native Git upload-pack, receive-pack, fetch and
push in both roles, under both hash formats and both conversation
kinds, except for the explicit differences below.

> Conformance includes captured advertisements, v2 ls-refs and fetch
> through `upload-pack --stateless-rpc`, ACK modes, receive-pack
> reports, and truncated or malformed packet input. Pack bytes are
> checked independently through Git's pack reader.
>
> Deliberate differences: explicit aggregate and idle bounds; rejection
> of commands beside a push certificate; and rejection of malformed
> bundle-uri records instead of Git's optional discard. A v2 command
> stream truncated before its terminal packet is an error here even
> where Git's gentle EOF handling exits successfully. The payload
> ceiling is the documented format ceiling even where a Git reader's
> larger buffer happens to admit a longer packet.
>
> Unknown or unadvertised selected features are refused here; Git's
> v0 server ignores them. Both sideband modes selected together are
> refused here; Git selects side-band-64k. A no-done selection without
> multi_ack_detailed is refused here; Git accepts it. The reader's
> acceptance of either shallow-info/wanted-refs order additionally
> covers the server/client discrepancy described above.
>
> A wait-for-done request without done always receives acknowledgments
> here, including NAK and flush when there are no common haves. Git's
> server can instead send a pack after negotiation exhausts unrelated
> haves. Reproduction: in a client with an unrelated root at
> refs/heads/lone, run `git -c protocol.version=2 fetch
> --negotiate-only --negotiation-tip=refs/heads/lone <remote>`.
> Git's client fails with "expected 'acknowledgments', received
> 'packfile'" when its next request has no haves. The writer here ends
> that negotiation locally instead of sending the no-have request.
>
> A fetch with neither wants nor wait-for-done receives an ERR packet
> here. Git's upload-pack --stateless-rpc with GIT_PROTOCOL=version=2
> answers `P(command=fetch), delim, flush` with zero bytes and exit 0.
> A request with wants, no haves and no done receives a pack without
> acknowledgments in Git; accepting that response is not a difference.
