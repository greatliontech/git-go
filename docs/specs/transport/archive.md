# Remote archives

Remote archive requests an archive stream rather than fetching objects.
It composes [carriers](carriers.md) with
[archive generation](../porcelain/archive.md), using the repository,
served view and approval authority of [serving fetches](upload.md).
The host routes and authenticates; the library does not listen.
[Operations](../contracts/operations.md) governs lifetime and endings.

## Terms and inputs

**remote archive request** (term): pure typed remote-archive options
specifying a destination, archive-generation or format-listing mode,
tree-ish and optional path selection, optional format, optional
output-filename format hint, prefix, compression level, modification
time, worktree-attributes choice and optional remote service program
(or explicit ordered wire arguments at the wire codec seam), together
with explicit carrier, policy, bound and output values.

**archive service record** (term): one request's arguments, approval,
resolved tree and originating commit when admitted, selected format,
archive byte count, progress and terminal outcome, with no assertion
that the client retained or extracted the stream.

**invalid remote archive request** (term): the error kind whose cause
is an unrepresentable wire argument, invalid bound, forbidden remote
option, unknown option or invalid archive argument combination.

**remote archive failed** (term): the error kind whose cause is a
peer's NACK, ERR or fatal band-3 reply, retaining the peer's redacted
reason independently of framing or carrier failure.

## Client and carriers

**REQ-remote-archive-client-inputs** (structural): The client MUST take its remote
archive request, offered protocol version, carrier set, URL and scheme
policies, credential and
peer checks, finite wire, argument, output-byte and idle bounds,
cancellation, optional event sink and supplied byte destination or
owned output stream, without requiring a local repository.

**REQ-remote-archive-connect** (behavior): Remote archive MUST select the
git-upload-archive service over SSH, git TCP, local or file paths,
in-process or an explicitly supplied connect carrier, with local paths
using library serving and ext expanding `%s` to upload-archive and
`%S` to git-upload-archive under ordinary program permission.

**REQ-remote-archive-program** (behavior): Remote archive requests MUST keep the
destination, caller-supplied output destination (and optional
output-filename format hint) and remote service program (defaulting to
`git-upload-archive`) as local carrier and client options without sending
any of those three values as wire `argument` packets to the server (retaining
SSH command quoting and caller output ownership), while over smart HTTP a
non-default remote service program (corresponding to the unsupported helper
`servpath` option) is reported as event and result data and the standard
`<base>/git-upload-archive` endpoint is used unchanged.

**REQ-remote-archive-version** (wire): The upload-archive exchange MUST contain no
version or capability advertisement, while stream-carrier offers
retain version 1 and downgrade only version 2 to 0, sending version=1
as Git TCP extras or SSH GIT_PROTOCOL and passing its equivalent to
local in-process serving, with archive servers accepting and ignoring
these extras and HTTP Git-Protocol parameters without changing the
argument or sideband grammar.

**REQ-remote-archive-http-connect** (wire): Smart HTTP archive MUST discover
git-upload-pack with a version-2 offer, select stateless-connect only
on a v2 response, omit that discovery advertisement from the archive
stream and POST the argument packets and flush to git-upload-archive
with application/x-git-upload-archive-request and matching result media
type, carrying Git-Protocol: version=2 on the HTTP exchange without
introducing a v2 archive command or response-end inside the HTTP body.

**REQ-remote-archive-http-refusal** (behavior): Archive over static HTTP(S) or
FTP(S), or smart HTTP discovery below v2, MUST fail as carrier failure
naming unavailable upload-archive connection support, without treating
repository files as archive bytes or falling back to fetching and
locally generating an archive.

**REQ-remote-archive-helper-connect** (wire): A helper advertising stateless-connect
under a v2 transport selection MUST receive
`stateless-connect SP git-upload-archive LF`, with connect's reply
forms, no advertisement after the successful blank line, and one
archive exchange, consuming the helper's response-end after the
terminal archive flush as an outer carrier boundary rather than an
archive packet, with fallback reported as carrier failure.

> Native Git reports "can't connect to subservice git-upload-archive"
> against a static HTTP repository, after discovery. Its HTTP remote helper
> also contains a stateless-connect route when upload-pack discovery
> advertises v2; a static-server refusal does not establish that every
> HTTP server refuses archive. Explicit connect carriers retain their
> supplied connection semantics.

## Argument and response bytes

**REQ-remote-archive-packets** (wire): Archive framing MUST use
REQ-protocol-packet-length, REQ-protocol-packet-hex, REQ-protocol-packet-write,
REQ-protocol-packet-invalid and REQ-protocol-controls, additionally rejecting
empty data `0004`, delim and response-end inside the archive exchange
as protocol error.

**REQ-remote-archive-arguments** (wire): A client MUST encode its typed archive
request into ordered `git-upload-archive` pkt-lines containing
`argument SP <token> LF` followed by flush — emitting `--format=<format>`,
`--prefix=<prefix>`, `--mtime=<time>`, nonnegative decimal `-<level>`
compression level, `-v` when progress reporting is requested,
`--worktree-attributes` when enabled, `--list` for format listing, or
`<tree-ish>` followed (when paths are supplied) by `--` and each `<path>`
— without shell quoting or splitting spaces within a `<token>`,
forbidding NUL and preserving embedded LF separately from the final
framing LF.

**REQ-remote-archive-format-hint** (wire): When an output-filename format hint
identifies a recognised archive format, the client MUST prepend
`argument --format=<format> LF` before any explicit format wire argument
so an explicit format option overrides the hint, with no injected packet
when no format is inferred from the hint and `tar` as the server's
default format.

**REQ-remote-archive-argument-bounds** (behavior): Parsing MUST accept at most the
supplied argument count, capped at 64 wire arguments in like-git
assembly, and bound each argument and aggregate request before
allocation, with 65506 argument bytes the maximum when the packet
contains the nine-byte prefix and trailing LF, failing excess as
protocol error with the observed count or length.

**REQ-remote-archive-argument-read** (wire): The server MUST read only packets
beginning exactly `argument ` through the first flush, remove one
optional final LF from each packet and preserve the remaining value,
reject NUL and invalid records as protocol error and consume no bytes
beyond that request boundary.

**REQ-remote-archive-ack** (wire): The server MUST begin an accepted conversation
with `0008ACK` followed by LF and `0000`, before archive output,
indicating readiness to process arguments rather than authorization
or successful generation, with later request failures using sideband.

**REQ-remote-archive-nack** (wire): Failure to start the archive service MUST send
one `NACK SP message LF` pkt-line when writable, without ACK or an
archive body, retaining the local service failure and the client's
remote archive failed outcome.

**REQ-remote-archive-client-ack** (wire): A client MUST require ACK with an
optional final LF then flush before sideband, map `NACK SP message`
or `ERR SP message` to remote archive failed, and fail every other
initial packet or a missing flush as protocol error.

**REQ-remote-archive-sideband** (wire): After ACK and flush, data MUST use
sideband-64k under REQ-protocol-band-size and REQ-protocol-band-invalid, with
band 1 carrying archive bytes, band 2 progress and diagnostics, and
band 3 terminating as remote archive failed under REQ-remote-archive-client-events.

**REQ-remote-archive-terminal** (wire): Successful output MUST end with a flush
after all band-1 bytes, with band 3 terminal failure rather than
successful completion and EOF before the terminal flush a protocol
error, retaining a carrier or service-exit failure even after flush.

**REQ-remote-archive-client-events** (behavior): Client demultiplexing MUST deliver
band 1 only to the supplied output, bands 2 and 3 as ordered redacted
events and fatal or ERR text also in the terminal error, rejecting an
unknown or missing band as protocol error without corrupting output.

> A request for tar and main is exactly
> `001aargument --format=tar\n0012argument main\n0000`, where \n
> denotes one LF byte. The success prefix is `0008ACK\n0000`.
> Git admits 64 received arguments despite its overflow diagnostic
> saying "Too many options (>63)". ACK can precede argument parsing;
> receiving it is no promise that a requested object is accessible.

## Serving and authority

**REQ-remote-archive-server-inputs** (structural): Serving MUST take the same
repository, served view, id policy, request approval, finite request
and wire bounds, membership bounds and optional provider, cancellation and events as upload-pack, plus archive
format offers, resolved archive inputs and argument-syntax policy,
with no ambient config, host-path or worktree access during generation.

**REQ-remote-archive-server-call** (behavior): One call MUST serve one bounded
argument request and its archive or format-list response, returning an
archive service record and closing its request-owned generation state
without accepting another request on that call.

**REQ-remote-archive-approval** (behavior): Serving MUST submit the parsed argument
request once to request approval after bounded grammar validation and
before revision resolution, object reads, path selection or generation,
returning request denied for denial and its permitted client reason.

**REQ-remote-archive-view** (invariant): All archive name and expression resolution
MUST use only the supplied served view under REQ-upload-pack-view-value and
REQ-upload-pack-names, with client-named and derived objects governed by the
same id policy as other non-want routes under REQ-upload-pack-policy-routes,
using reachability at both view-restricted levels and store presence
at anything-in-store, with exact proof under the shared membership contract
and inconclusive required proof retained as membership unavailable before
the affected content is emitted.

**REQ-remote-archive-authority** (behavior): Serving MUST check every selected
object against that authority before emitting its bytes, including
objects selected through ref:path, ancestry, tag peeling, attributes
and substitutions, and pass only the served reference inventory to
archive formatting under REQ-archive-reference-scope.

**REQ-remote-archive-unavailable** (invariant): Absent and inadmissible objects or
names MUST produce the same client-visible failure for the same request
spelling under REQ-upload-pack-unavailable, with inconclusive membership using that
same unavailable response, retaining outside view and membership unavailable only as
caller-visible error data and exposing internal dependency failures
only through a generic client failure under REQ-upload-pack-internal-client.

**REQ-remote-archive-like-git-policy** (behavior): Like-git translation MUST take
uploadarchive.allowUnreachable, false by default, as a syntax and id
policy input: false admits only a view-resolved ref or ref:path and
uses within-view authority; true admits revision expressions and
selects anything-in-store unless the host supplied a stricter policy,
with name lookup still confined to the served view.

**REQ-remote-archive-syntax** (behavior): A tree-ish outside the selected ref-only
syntax MUST fail as invalid remote archive request before archive
generation, while an absent or outside-view resolution uses the
indistinguishable unavailable response, without a raw id bypassing
authority merely because its object is locally present.

**REQ-remote-archive-options** (wire): Server `git-upload-archive` wire-argument
decoding MUST translate wire `argument` packets (`--format=<fmt>` or
`--format` + `<fmt>` and `--no-format`, `--prefix=<prefix>` or
`--prefix` + `<prefix>` and `--no-prefix`, `--mtime=<time>` or
`--mtime` + `<time>`, nonnegative decimal `-<level>`,
`-v`/`--verbose`/`--no-verbose`,
`--worktree-attributes`/`--no-worktree-attributes`,
`-l`/`--list`/`--no-list`, `<tree-ish>`, and `--` followed by
`<path>...`) into typed archive generation options (with per-format
compression-level admissibility enforced by the selected archiver),
refuse wire packets for `--remote`, `--exec`, `-o`/`--output`,
`--add-file` or `--add-virtual-file` (and unknown option flags) as
invalid remote archive request, and never open a host path or execute a
command named by those forbidden wire packets.

**REQ-remote-archive-generate** (behavior): Approved generation MUST use
REQ-archive-inputs through REQ-archive-live with resolved tree, originating
commit, supplied clock-derived tree-only time, allowed attribute and
conversion inputs and archive options under the explicitly selected archive
profile, retaining default path safety and command-filter refusal for default
export and the native entry/filter route only when that profile was selected,
with serving authority, forbidden request options and program permission
unchanged by format selection.

**REQ-remote-archive-formats** (behavior): Like-git format offers MUST include tar,
zip, tar.gz and tgz, translate `tar.<format>.remote` into the remote
format allowlist and archive settings into generator inputs, refusing
a nonoffered format as invalid archive options without substituting
another or running an unapproved format command.

**REQ-remote-archive-list** (wire): A remote format-list request MUST send
`argument --list LF` and flush to the server, require no tree-ish and
return offered remote format names each followed by LF on band 1
(decoded by the client as structured format-name values), with ACK,
flush, sideband and terminal flush as for archive output and extra wire
operands refused as invalid remote archive request.

**REQ-remote-archive-readonly** (invariant): Serving MUST retain REQ-upload-pack-readonly
and REQ-upload-pack-no-fetch through generation and every attribute, expression,
conversion and substitution dependency, without an archive request
changing repository state or fetching missing promised objects.

## Adapters

**REQ-remote-archive-adapters** (behavior, refines REQ-carrier-git-adapter): The SSH,
git TCP and in-process server
adapters MUST dispatch git-upload-archive beside upload-pack to this
serving function, preserving host routing, authentication, repository
and view selection, service enablement and all bounds.

**REQ-remote-archive-http-adapter** (wire): The HTTP adapter MUST offer enabled
archive service at `POST <base>/git-upload-archive` using the archive
request and result media types and the same argument, ACK and
sideband body, with no archive discovery advertisement, and like-git
`http.uploadarchive` honouring its explicit boolean when set, otherwise
enabling service exactly when the host supplies a nonempty authenticated
identity, the counterpart of `REMOTE_USER`, independently of upload-pack
enablement.

**REQ-remote-archive-daemon** (wire, refines REQ-carrier-git-request): Git TCP
archive opening MUST send
`git-upload-archive SP path NUL host=hostname[:port] NUL` in one
pkt-line with version extras selected under REQ-remote-archive-version and encoded
under REQ-carrier-git-request.

**REQ-remote-archive-daemon-enable** (behavior, refines REQ-carrier-git-adapter-services):
Git TCP archive serving MUST apply the daemon adapter's upload-archive
enablement and daemon.uploadarch override rules, ignoring accepted
protocol-version extras rather than selecting a pack protocol.

## Endings and conformance

**REQ-remote-archive-success** (behavior): Success MUST mean the complete archive
or format listing passed its terminal flush and successful carrier
completion, returning byte counts and the service record for serving,
without implying archive extraction or local object installation.

**REQ-remote-archive-guarantee** (invariant): Remote archive MUST leave repository
state unchanged and preserve the selected archive generator's admission and
publication/interruption guarantee, default export's preflight-refusal
checks then entry-by-entry output or the native profile's preflight then streaming
generation, with client delivery retaining
the emitted byte prefix on failure and no promise of atomic output-file
publication or validity of an interrupted archive.

**REQ-remote-archive-outcomes** (behavior): Client and server calls MUST end only
in success, invalid remote archive request, remote archive failed,
protocol error, carrier failure, cancelled, or a required carrier,
credential, URL-policy, serving-policy, membership, approval, source, expression,
archive or output error, each only for its stated cause.

**REQ-remote-archive-error-data** (behavior): Failure MUST retain phase, redacted
destination, argument position or offending packet, relevant admitted
name or id, approval reason, exhausted bound, emitted byte count and
partial record including membership dispositions and consumed proof work,
preserving a supplied output failure as storage failure
and never claiming partial output is a complete archive.

**REQ-remote-archive-precedence** (behavior): Local preflight MUST reject known
format mismatch first, invalid supplied request or serving policy next,
then already raised cancellation before contact, callbacks or output,
with later malformed wire input failing at its bounded parse position.

**REQ-remote-archive-live** (behavior): A call MUST finish for finite input when
dependencies answer within bounds, and succeed when arguments and
features are valid, authority and approval admit them, required objects
exist, generation and output succeed, the complete protocol ending
arrives and cancellation remains unraised.

**REQ-remote-archive-release** (behavior): Every ending or output-stream release
MUST close and join owned conversations, source streams, generation and
program activity, retain borrowed repository and output ownership and
produce no more archive bytes after failure, completion or release.

**REQ-remote-archive-native** (wire): The exchange MUST interoperate with native
Git archive and upload-archive with byte-identical argument framing,
ACK and flush bytes, equivalent sideband content independent of packet
chunking, and archive bytes equal to local archive for the same admitted
tree-ish and resolved generator inputs under its compression contract.

> Oracles are local and ext remote archive with packet tracing, scripted
> upload-archive requests, remote format listing, forbidden wire options, 64 and 65
> arguments, and unreachable ids with allowUnreachable off and on.
> Native false also refuses a reachable raw id or main^; true removes
> that syntax restriction. The library's served-view restriction still
> governs every name, substitution and object route. Other deliberate
> differences are explicit bounds, preflight before output creation,
> no implicit host-file access and the porcelain archive's own rules.
