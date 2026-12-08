# LFS transfer clients and servers

The [payload contract](pointers.md) defines identity, availability,
opt-in pointer validation, filters, retention and edit reservations. This
document defines symmetric client and server transfer and lock protocols
(`lfs/http`, `lfs/ssh`) and standalone custom-transfer-agent
IPC (`lfs/agent`) over narrow `lfs` payload and lock store capabilities
without requiring an assembled repository, with `.gitconfig`
and `.lfsconfig` translation separated into `config/lfs` and store-agnostic
payload replication and multi-adapter transfer workflows separated into
`porcelain/lfs`. It composes
[carriers](../transport/carriers.md),
[credentials](../transport/credentials.md),
[push verdicts](../transport/receive.md) and
[operations](../contracts/operations.md).

## Terminology

**LFS endpoint** (term): the resolved base URL of a repository's LFS
API, selected from supplied configuration or derived from its remote,
carrying its original provenance through discovery and redirects.

**LFS batch request** (term): an upload or download operation with an
ordered set of payload digest/size pairs, offered transfer adapters,
optional reference name and payload hash algorithm.

**LFS batch response** (term): the selected transfer adapter and one
answer per requested payload, containing actions or a per-object error.

**LFS action** (term): an upload, download or verify instruction with
an href, optional header map and relative or absolute expiry, or its
pure-SSH equivalent carrying an id and token.

**transfer adapter** (term): the selected mechanism for exchanging
payload bytes: basic over HTTP, tus upload, pure SSH, local-file
transfer, or a named custom transfer mechanism.

**LFS transfer agent** (term): a program exchanging line-delimited
JSON control messages with the library and payload bytes through
files, either selected by batch negotiation or used without batch
discovery as a standalone agent.

**LFS agent failed** (term): the error kind whose cause is an agent's
reported initialization or item error, failure to start, unsuccessful
exit before normal termination, or incomplete or malformed control
exchange, carrying its name, phase, safe message and error code or exit
status when present; a nonzero exit after terminate is a result finding.

**LFS HTTP authentication function** (term): a supplied or ready-made
function performing one destination-bound authentication conversation
over the caller's single-exchange HTTP facility, credentials and
challenges, returning an authenticated response or a credential or
carrier error.

**LFS server functions** (term): batch, download, upload, verify and
lock operations over host-routed requests, a principal, host-supplied
authorization, repository identity, payload store and lock store.

**resolvable-pointer verdict** (term): a push verdict checking the
new objects of each command for pointers whose payloads are both held
and available to the receiving repository, retaining those payloads
through the reference update.

**LFS endpoint unavailable** (term): the error kind whose cause is
endpoint discovery finding no usable endpoint, a required unsupported
adapter, HTTP authentication scheme or SSH version, or malformed or
inconsistent LFS protocol data other than agent control failures.

**LFS batch rejected** (term): the error kind whose cause is a peer
rejecting an LFS API or action request by status or per-object error
after applicable authentication and retry handling, carrying the
status, safe bounded response body and parsed error fields.

**LFS limit exceeded** (term): the error kind whose cause is a peer
message, payload, batch, header, page count or pending exchange
exceeding a supplied LFS byte, count or duration limit.

## Inputs and discovery

**REQ-lfs-transfer-inputs** (structural): Clients (`lfs/http`, `lfs/ssh`,
`lfs/agent`) MUST accept narrow `lfs` payload and lock store
capabilities directly without requiring an assembled
repository, receiving an endpoint or resolved discovery
inputs, adapter set, caller HTTP client, SSH facilities, URL and scheme
policies, credentials, peer checks, time, finite limits and plain-scalar
options (REQ-architecture-plain-options, paired with explicit
default-options constructors), cancellation and optional event sink as
values, plus selected authentication functions, agent programs, program
permission and filesystem staging authority when their forms need them.

**REQ-lfs-transfer-http-client** (structural, refines REQ-carrier-http-client): HTTP
LFS exchanges MUST use the caller-supplied HTTP client as single
exchanges, with redirects followed explicitly under carrier policy
rather than invisibly by that client.

**REQ-lfs-transfer-config** (behavior, refines REQ-config-core): Compatibility translation
MUST translate `lfs.*`, `filter.lfs.*` and related remote settings into pure
typed options for `lfs`, reading the selected root `.lfsconfig` as
configuration content with ordinary configuration overriding its same keys
and with no includes or program-valued settings executed from that content.

**REQ-lfs-transfer-config-source** (behavior): Default compatibility `.lfsconfig`
selection MUST use the worktree file, otherwise index, otherwise `HEAD`,
or only `HEAD` for a bare repository, without following a symbolic link,
while admitting an explicitly supplied tree-object or file-tree source.

**REQ-lfs-transfer-config-keys** (behavior): In-tree `.lfsconfig` translation
MUST split canonical configuration keys at every dot and admit exactly
the following, applying the first matching case and reporting rejected
keys as ignored data without granting program or carrier permission:
- four-part `lfs.extension.<name>.<property>` keys only for property
  `priority`, preserving the case-sensitive name;
- keys beginning `remote.` with any part count other than three, or
  with exactly three parts and final part `lfsurl`;
- other keys with more than two parts and final part `access`;
- lfs.url, lfs.pushurl, lfs.fetchinclude, lfs.fetchexclude,
  lfs.locksverify, lfs.gitprotocol, lfs.allowincompletepush and
  lfs.skipdownloaderrors.

**REQ-lfs-transfer-config-unsupported** (behavior): Compatibility translation MUST report
the resolved mapping of `lfs.<url>.access`, `lfs.storage`,
`lfs.extension.<name>.priority`, `lfs.gitprotocol`,
`lfs.allowincompletepush` and `lfs.skipdownloaderrors` to typed options for
authentication, payload-store root, extension order, endpoint derivation,
pre-push admission and smudge fallback respectively, using the rules here and
in [payloads and filters](pointers.md), without granting program,
filesystem, URL or credential permission merely by reading a setting.

**REQ-lfs-transfer-remote-selection** (behavior): compatibility download option
translation MUST use a supplied operation remote first, otherwise the current
branch's `branch.<name>.remote`, then `remote.lfsdefault`, then the
sole configured remote if exactly one exists, otherwise `origin`,
with detached `HEAD` contributing no branch setting and admitted
in-tree remote-selection keys participating in the resolved values.

**REQ-lfs-transfer-remote-count** (behavior): The configured-remote set used for
default selection MUST collect each distinct name between the first
and last dots of every admitted `remote.*` key, retaining intervening
dots and the empty name contributed by two-part keys such as
remote.pushdefault, remote.lfspushdefault and remote.lfsdefault,
without requiring a URL for a counted name.

**REQ-lfs-transfer-remote-count-failure** (behavior): With one non-origin remote
and a two-part remote setting, no operation remote, branch setting,
download-default override or global LFS endpoint, and no origin or
FETCH_HEAD endpoint, download discovery MUST fail as LFS endpoint
unavailable because the extra empty name defeats the sole-remote
fallback, rather than silently selecting the named remote.

**REQ-lfs-transfer-push-remote-selection** (behavior): compatibility upload option
translation MUST use a supplied push remote first, otherwise the current
branch's `branch.<name>.pushremote`, then `remote.lfspushdefault`, then
`remote.pushdefault`, then download's default remote selection,
including admitted in-tree selection values, without changing
endpoint-setting precedence.

**REQ-lfs-transfer-remote-autodetect** (behavior): compatibility filter-process
translation with true `lfs.remote.autodetect` MUST select, when creating
its delayed-download queue, the remote of the first remote-tracking
branch containing the request's treeish, or `HEAD` if absent, in Git's
remote-branch listing order, retaining the normal choice if none is
found or any configured remote name contains a slash, and continuing
to apply the selected remote's `lfsurl` and the global endpoint settings.

**REQ-lfs-transfer-discover** (behavior): Download endpoint discovery for the
selected remote MUST prefer present lfs.url, then that remote's
lfsurl, then derivation from its remote URL, with upload preferring
lfs.pushurl, then lfs.url, then remote lfspushurl, then remote lfsurl,
then its selected push URL or remote URL.

**REQ-lfs-transfer-discovery-empty** (behavior): A selected but empty or invalid
endpoint setting MUST fail as LFS endpoint unavailable rather than
fall through to a lower-precedence destination.

**REQ-lfs-transfer-discovery-fallback** (behavior): Discovery lacking endpoint
inputs for the selected remote MUST try origin's endpoint rules if
that remote is not origin, then derive from the first FETCH_HEAD
record when origin has no endpoint inputs, failing as LFS endpoint
unavailable if neither supplies one, without replacing a valid endpoint
merely because contact fails or bypassing a malformed selected setting.

**REQ-lfs-transfer-fetch-head** (wire): Like-git FETCH_HEAD discovery MUST read
only the first line from a supplied FETCH_HEAD stream or Git directory (or use
a pre-resolved FETCH_HEAD remote URL when supplied directly), stripping its
terminal LF and then one trailing CR, accepting a final line without LF only
at EOF, and requiring the raw line including any LF to fit within 65536 bytes
with content before LF shorter than 65536 bytes, then accepting 40 through 64
lowercase hexadecimal digits, TAB, optional `not-for-merge`, TAB, optional
`tag ` or `branch `, a single-quoted name, ` of ` and a nonempty URL
consisting of ASCII letters, digits, slash, dot, hyphen, colon or underscore,
then derive its download endpoint with FETCH_HEAD provenance under ordinary
URL consent.

**REQ-lfs-transfer-fetch-head-failure** (behavior): An absent, unreadable,
over-limit or nonmatching first FETCH_HEAD record MUST leave discovery
without a fallback endpoint rather than scan later records, with a
configured origin URL taking precedence even during fetch or pull
smudging.

**REQ-lfs-transfer-url-rewrite** (behavior): Compatibility translation MUST apply the
longest matching `url.<base>.insteadOf` prefix rewrite to LFS endpoint
settings as well as remote URLs, retaining their original provenance
for URL policy under [remote translation](../transport/remotes.md).

**REQ-lfs-transfer-default-url** (wire): HTTP endpoint derivation MUST remove
one trailing slash from the path if present, append `.git` unless the
remaining path already ends in `.git`, and append `/info/lfs` to the
path, preserving authority, query and fragment without treating
percent-encoded data as another path delimiter.

**REQ-lfs-transfer-gitprotocol** (behavior, refines REQ-config-core): Compatibility translation MUST use `lfs.gitprotocol`, defaulting only an absent setting
to `https`, as the replacement scheme for any selected `git://` URL,
preserving the whole authority including its port and the path, query
and fragment, appending the ordinary LFS suffix only for derivation
from a remote URL and no suffix for `lfs.url`, `lfs.pushurl`, remote `lfsurl`
or remote `lfspushurl`, with an explicitly empty protocol producing
`//host[:port]/path` and failing as LFS endpoint unavailable when no
scheme is available for contact, under ordinary carrier and URL policy.

**REQ-lfs-transfer-gitprotocol-ssh** (behavior): SSH and scp-style remote
derivation MUST retain HTTPS as its hybrid fallback irrespective of
`lfs.gitprotocol`, with an authenticate reply's href taking precedence
under the existing SSH discovery rules.

**REQ-lfs-transfer-indirect-url** (invariant, refines REQ-carrier-policy): Every
discovered endpoint, SSH-returned href, action href and redirect MUST
pass URL policy with its origin before contact, preserving provenance
and applying scheme policy independently.

**REQ-lfs-transfer-ssh-auth** (wire): Hybrid SSH discovery in `lfs/ssh`
MUST invoke `git-lfs-authenticate` with the carrier-quoted repository path
and `upload` or `download`, interpreting its bounded successful stdout as
JSON with optional `href`, `header`, `expires_in` and `expires_at` fields.

**REQ-lfs-transfer-ssh-auth-endpoint** (behavior): A hybrid reply without href
MUST use the HTTPS endpoint derived from the SSH host and repository
path, while a supplied href replaces that base only after URL consent.

**REQ-lfs-transfer-ssh-forms** (structural, refines REQ-carrier-ssh-forms): Both LFS
SSH forms MUST admit in-process connections with caller host-key and
authentication checks and explicitly selected SSH programs under
program permission, preserving carrier quoting and option rejection.

**REQ-lfs-transfer-ssh-auth-expiry** (behavior): Hybrid authentication
headers MUST remain private, bound to the returned or derived endpoint and
operation, clamp effective lifetime by subtracting a configurable
nonnegative TTL safety margin from `expires_in` or `expires_at` (treating
tokens within that safety margin of current supplied time as expired
before starting an HTTP exchange), and be reacquired after expiry within
the supplied retry bound before another secret-bearing request.

**REQ-lfs-transfer-ssh-auth-coalesce** (behavior, refines REQ-lfs-transfer-ssh-auth-expiry): Concurrent
client callers acquiring or refreshing a `git-lfs-authenticate` token for
the same `(endpoint, operation)` MUST coalesce their in-flight SSH
authenticate exchange so concurrent transfer workers share a single fresh
unexpired token handshake rather than spawning redundant SSH sessions.

**REQ-lfs-transfer-ssh-auth-server** (structural, refines REQ-lfs-transfer-ssh-auth): `lfs/ssh`
MUST provide a symmetric server handler for `git-lfs-authenticate <repo>
download|upload` over resolved arguments and byte streams without
requiring an HTTP stack or an assembled repository, invoking
host authorization and token minting for the authenticated principal,
repository identity, and direction to emit compact JSON `{href, header,
expires_in, expires_at}`.

## HTTP batch wire

**REQ-lfs-transfer-batch-path** (wire): A batch request MUST be POST to the
endpoint with `/objects/batch` appended after trailing slash removal,
using Accept `application/vnd.git-lfs+json` and Content-Type
`application/vnd.git-lfs+json; charset=utf-8`.

**REQ-lfs-transfer-batch-json** (wire): Request JSON MUST encode operation as
`download` or `upload`, objects as an array of `{oid,size}`, transfers
as adapter-name strings, optional ref as `{name}`, and hash_algo as
`sha256`, emitting compact UTF-8 JSON in that field order without a
terminal LF and exact integer sizes rather than floating conversion.

**REQ-lfs-transfer-batch-read** (wire): Batch readers MUST accept arbitrary JSON
member order, unknown members, absent or null ref, absent transfers
meaning basic, and absent hash_algo meaning sha256, rejecting invalid
field types and duplicate known members, with an unsupported hash_algo
handled by the hash-algorithm mismatch rule below.

**REQ-lfs-transfer-hash-mismatch** (wire): Batch serving given an unsupported
hash_algo MUST return HTTP 200 with a per-object error code 409 for
each requested object and no actions before applying SHA-256 digest
validation; clients receiving a response hash_algo other than sha256
fail as LFS endpoint unavailable.

**REQ-lfs-transfer-batch-pairs** (wire): SHA-256 batch payload pairs MUST use 64
lowercase hexadecimal digest characters without the `sha256:` prefix
and a nonnegative signed-64-bit integer size, with conflicting sizes
for one digest rejected before transfer.

**REQ-lfs-transfer-adapter-selection** (behavior): Selection MUST choose only
an offered supported adapter, treating an omitted response transfer as
basic, and fail as LFS endpoint unavailable when no permitted common
adapter exists rather than invoke an unoffered program.

**REQ-lfs-transfer-batch-response** (wire): A successful HTTP batch response
MUST use status 200 and the LFS JSON media type, with optional transfer
and hash_algo and an objects array containing oid, size, optional
authenticated, and actions or error for each requested pair.

**REQ-lfs-transfer-batch-correspondence** (behavior): Client response validation
MUST match answers by digest and size independently of order, rejecting
unsolicited, missing, conflicting or repeated answers before accepting
any action from that response.

**REQ-lfs-transfer-action-wire** (wire): An HTTP action MUST contain href as a
URL string, optional header as string-to-string header fields,
expires_in as integer seconds from response receipt in the range
-2147483647 through 2147483647, or expires_at as an RFC 3339 timestamp,
with expires_in preferred when
both occur and absent expiry meaning no advertised expiry.

**REQ-lfs-transfer-action-expiry** (behavior): A client MUST re-batch an expired
action before starting it, counting re-batches against the supplied
finite retry bound, with expiry at or before current supplied time
counting as expired and overflow rejected as invalid protocol data.

**REQ-lfs-transfer-download-action** (wire): Every successful download object
answer MUST include a download action, otherwise an error with integer
code and string message, never an actionless claimed download success.

**REQ-lfs-transfer-upload-action** (wire): An upload answer MUST include upload
and optional verify actions when bytes are needed, or omit actions
only when the payload is already available to that repository.

**REQ-lfs-transfer-object-error** (behavior): A per-object error inside HTTP 200
MUST fail that item with its status and safe message while allowing
other valid items to proceed, with download 404 or 410 exposed as
payload missing and remaining refusals as LFS batch rejected.

**REQ-lfs-transfer-error-body** (wire): An API error body MUST contain message
and optional request_id and documentation_url, with no objects array
for a whole-batch rejection and documentation_url treated as data,
never automatically opened.

**REQ-lfs-transfer-status** (behavior): Clients MUST preserve rejection status
and bounded redacted body for 403, 404, 410, 413, 422, 429, 501, 507,
509 and other non-success replies, applying authentication handling
to 401 and transient retry handling before the final rejection.

> Status meanings are forbidden, repository not found, object gone,
> request too large, invalid request, rate limited, unsupported method,
> insufficient storage and bandwidth exceeded, respectively. A batch
> endpoint 404 does not establish that its repository does not exist.

## Credentials, basic transfer and retries

**REQ-lfs-transfer-challenge** (behavior, refines REQ-lfs-transfer-access-attempt): The
access-mode state rule MUST receive challenges in header-value order,
all LFS-Authenticate values followed by all WWW-Authenticate values,
passing that same ordered list to credential sources rather than
discarding WWW-Authenticate when LFS-Authenticate is present.

**REQ-lfs-transfer-access-setting** (behavior, refines REQ-config-core): Compatibility translation MUST resolve `lfs.<url>.access` by Git's URL matching for the
effective endpoint, case-fold the mode, map `private` to `basic`, and
select none for absent, empty or `none`, negotiate for `negotiate`,
and basic for every other nonempty value, including `ntlm` and unknown
values, passing the result as a typed option to HTTP authentication rather
than changing the credential source or granting permission to send secrets.

**REQ-lfs-transfer-access-attempt** (behavior): HTTP authentication MUST use one
destination-bound access-mode state, initially the resolved mode:
none sends no proactive credential, basic fills credentials before
the first request unless it already has admitted authentication, and
negotiate invokes the Negotiate conversation when a token provider is
supplied (or records an unconfigured provider as a source outcome);
after a 401, or after a local failure reported by the Negotiate token
provider recorded as a source outcome,
remove the attempted mode from the remaining none, negotiate, basic
preference order unless a credential declares multistage continuation,
select the first remaining mode named by either challenge header
case-insensitively, or basic if none matches or no response exists,
then retry only within
credential bounds and replay rules, preserving explicit action or SSH
authentication until rejected and applying source outcome reporting
without writing discovered modes into configuration.

**REQ-lfs-transfer-http-auth-seam** (structural): LFS MUST admit HTTP
authentication through the LFS HTTP authentication function seam,
supplying Basic under RFC 7617 ready-made over the credential facility,
supplying the RFC 4559 HTTP Negotiate exchange state machine over a
narrow caller-supplied SPNEGO token-provider capability seam (preserving
[REQ-lfs-dependencies](pointers.md) with zero third-party Kerberos
dependencies and zero host filesystem reads in Tier 1 `lfs/*`), and
accepting caller functions for other schemes.

**REQ-lfs-transfer-negotiate** (wire): When a Negotiate token provider is
supplied, the Negotiate authentication function MUST request SPNEGO
tokens (RFC 4178) from that provider for service principal `HTTP/<host>`
without the URL port, encode the token as padded standard base64 in
`Authorization: Negotiate <base64>`, and send it on the initial request
when negotiate is configured or on a replay after a 401 advertising
`WWW-Authenticate: Negotiate` selects that mode, under the access-mode
state rule and the same destination and replay checks on each exchange.

**REQ-lfs-transfer-negotiate-host** (behavior): Compatibility Negotiate
assembly in `config/lfs` and `host` MUST resolve the URL hostname to
addresses and reverse-resolve the first address, using the first
returned hostname with trailing dots removed for the service principal,
retaining the original hostname when a successful lookup returns no
entries, and preserving the original URL destination for credential
binding, with lookup failures retained as credential source failed
rather than silently choosing another host.

**REQ-lfs-transfer-negotiate-response** (behavior): The Negotiate
authentication function MUST leave a server's WWW-Authenticate response
token unprocessed, neither requiring nor verifying a
mutual-authentication token and making no claim of Kerberos server
verification, with HTTP status deciding acceptance and the caller's TLS
server check remaining independent and mandatory unless explicitly
overridden.

**REQ-lfs-transfer-negotiate-ending** (behavior): Negotiate MUST hand a local
failure reported by the token provider (such as an absent or empty
credential cache, invalid Kerberos configuration, or ticket/token
failure) or an unconfigured token provider to the access-mode state rule
as a recorded source outcome rather than ending the call, end as
credential refused for final authentication rejection, or as the
specific carrier, policy, bound or cancellation failure, releasing owned
conversation resources on every ending without starting a program.

**REQ-lfs-transfer-negotiate-like-git** (behavior): Compatibility Negotiate
host discovery in `host` and `config/lfs` MUST resolve the Kerberos
configuration path from `KRB5_CONFIG` when it exists, otherwise
`/etc/krb5.conf`, and the credential cache path from `KRB5CCNAME` only
when its value carries the `FILE:` prefix, otherwise `/tmp/krb5cc_<uid>`
for the process's numeric user id, supplying those resolved host inputs
with pre-authentication FAST disabled to a caller-supplied SPNEGO token
provider.

**REQ-lfs-transfer-http-auth-binding** (invariant): Each LFS HTTP authentication
function MUST preserve credential destination binding, cleartext
permission, peer checks, redaction, bounded challenge continuation and
source outcome reporting across every exchange, without sharing
conversation state across destinations or callers.

**REQ-lfs-transfer-http-auth-ending** (behavior): An unavailable selected HTTP
authentication function MUST fail as LFS endpoint unavailable naming
the scheme before its authenticated exchange, with function failure
preserving its credential or carrier cause and owned conversation
state released before return, with mode changes made only by the
access-mode state rule and no discovered access setting written into
configuration.

**REQ-lfs-transfer-action-credentials** (invariant, refines REQ-credential-origin): Action
authentication MUST bind to the action href's scheme, exact host and
effective port, treating supplied action headers as private credentials
for that destination rather than forwarding the batch credential.

**REQ-lfs-transfer-authenticated** (behavior): An authenticated true object
answer MUST suppress proactive credential lookup for its actions,
without bypassing explicit action headers, URL consent, cleartext
permission, expiry or destination checks.

**REQ-lfs-transfer-headers** (behavior): Action headers MUST pass HTTP field
validation before use, preserving valid supplied values while refusing
CR, LF, forbidden framing or host overrides as malformed protocol data.

**REQ-lfs-transfer-redirect-auth** (invariant): Redirected actions MUST reapply
URL and credential policy, dropping secret-bearing headers when the
destination tuple changes and retaining their repository binding.

**REQ-lfs-transfer-redaction** (invariant, refines REQ-credential-redact): LFS errors,
events, records and client-visible server failures MUST contain no
action tokens, authentication headers or secret URL components,
including secrets echoed by a peer or nested dependency errors.

**REQ-lfs-transfer-basic-get** (wire): Basic download MUST GET the action href
with its permitted headers, accept a complete status-200 raw payload
body or a validated status-206 suffix for a resumed download, and
verify the complete payload's exact size and SHA-256 before cache
publication, reporting a mismatch as payload corrupt.

**REQ-lfs-transfer-basic-resume** (behavior): Basic download MUST claim an
available retained incomplete file for its oid exclusively, hash its
existing bytes and resume when its length n satisfies
`0 < n < size - 1`, otherwise discard its contents and start at zero,
retaining interrupted received bytes for a later attempt in the
directory store's incomplete layout when retention succeeds and
starting at zero when no retained file can be claimed.

**REQ-lfs-transfer-basic-range** (wire): Resuming at n MUST send
`Range: bytes=<n>-<size-1>` with unsigned decimal offsets, append only
after status 206 with Content-Range containing `bytes `, one or more
ASCII decimal digits and `-` followed by any suffix, and check that
the parsed starting offset equals n, without requiring the advertised
end or total for acceptance,
while still verifying the final payload size and digest.

**REQ-lfs-transfer-basic-range-restart** (behavior): A resume response with
status 200 MUST discard the retained prefix and use that response as
the complete body from zero; status 416 or a 206 with absent, malformed
or wrong-start Content-Range, or any other non-error status, discards
the prefix and starts a new GET without Range, charging further
exchanges to the supplied retry and deadline bounds and preserving
ordinary failures for error statuses.

**REQ-lfs-transfer-basic-resume-guarantee** (invariant): Basic download MUST support
continuation over retained incomplete bytes, whose oid-named file is its
progress record, permitting a later call to complete or explicitly
abandon that file, with exclusive ownership while appending, no partial
payload visible as complete and the progress record removed after
verified publication or abandonment.

**REQ-lfs-transfer-basic-put** (wire): Basic upload MUST PUT exactly the payload
bytes to the action href with its permitted headers, using an action
Content-Type when supplied or application/octet-stream otherwise, and
the known Content-Length, accepting a completed 2xx response as
uploaded rather than as verified.

**REQ-lfs-transfer-basic-verify** (wire): After a successful upload with a verify
action, the client MUST POST compact JSON `{oid,size}` in that order
without terminal LF to its href with the action headers and LFS JSON
Accept and Content-Type, requiring status 200 for verified completion.

> A tus HEAD saying the bytes already exist is an already-uploaded
> answer, not a new successful upload triggering this verify exchange.

**REQ-lfs-transfer-verify-retry** (invariant): A failed verification after an
accepted upload MUST retain the uploaded item state and retry only
verification or discovery as needed, without pretending the remote
payload was rolled back.

**REQ-lfs-transfer-limits** (structural): Every exchange MUST take finite JSON,
header, record, object-count, payload-byte, page, retry, concurrency and
idle bounds, with zero byte and count limits admitting none and zero
retries permitting only the initial attempt.

**REQ-lfs-transfer-bound-read** (behavior): Reads MUST stop at the supplied
bound plus at most one byte needed to detect excess, bounding encoded
and decoded bodies independently and failing as LFS limit exceeded
without an allocation driven solely by a peer's declared size.

**REQ-lfs-transfer-size-admission** (behavior): Transfers MUST refuse a payload
size above the supplied payload bound before payload I/O as LFS limit
exceeded, subject first to the hash-domain rule in
[payload storage](pointers.md#payload-storage-and-availability).

**REQ-lfs-transfer-concurrency** (invariant): Active payload transfers MUST
never exceed the supplied concurrency value, with zero admitting no
nonempty transfer and cancellation preventing new work.

**REQ-lfs-transfer-retries** (behavior): Retry selection MUST retry only
replayable transient transport failures, 429, 500, 502, 503 and 504,
expired-action rediscovery or the specified rejected-range restart,
within the supplied per-item bound, using cancellable bounded backoff
and Retry-After without extending the caller's deadline or retry limit.

**REQ-lfs-transfer-retry-safety** (invariant): An unknown lock mutation outcome
MUST remain outcome unknown without blind replay, while payload PUT
replay uses identical verified bytes and a fresh admitted action when
required, never retrying corrupt content as a successful transfer.

**REQ-lfs-transfer-settings** (behavior, refines REQ-config-core): Compatibility translation MUST translate `lfs.concurrenttransfers` to a positive count
defaulting to eight, `lfs.transfer.maxretries` to a retry count defaulting
to eight for absent, noninteger or less-than-one settings, and
`lfs.tlstimeout` to TLS-handshake seconds defaulting to thirty, while
retaining independently supplied hard limits.

**REQ-lfs-transfer-retry-delay-setting** (behavior, refines REQ-config-core):
Compatibility translation MUST translate `lfs.transfer.maxretrydelay` into the
exponential-backoff ceiling in seconds, defaulting to ten for absent,
noninteger or negative values, with zero disabling backoff delays and
Retry-After overriding that ceiling but not caller hard limits.

**REQ-lfs-transfer-basic-only-setting** (behavior, refines REQ-config-core): Compatibility translation MUST translate true `lfs.basictransfersonly` into an offer of
only basic and no pure-SSH attempt, defaulting to false for absent or
invalid boolean values, without disabling a separately selected
standalone agent, which makes no batch offer.

**REQ-lfs-transfer-timeout-client** (invariant): Applying a resolved TLS timeout
MUST configure only the caller-authorized HTTP client construction or
per-call facility, never mutate a shared HTTP client's settings.

## Transfer adapters and agent programs

**REQ-lfs-transfer-adapters** (structural): The transfer layer MUST supply
basic HTTP (`lfs/http`), `tus` upload (`lfs/http`), hybrid and pure-SSH
(`lfs/ssh`), `lfs-standalone-file`, and custom-agent (`lfs/agent`)
adapters, translating configured external agents in `config/lfs` and
accepting caller-supplied adapters through the resolved typed adapter set.

**REQ-lfs-transfer-agent-package** (structural, refines REQ-architecture-codecs): `lfs/agent`
MUST be a standalone symmetric protocol package providing both the
caller-side custom-transfer-agent driver and the custom-transfer-agent
handler loop (`init`, `upload`, `download`, `progress`, `complete`,
`terminate` line-delimited JSON IPC over byte input and output streams) with
zero dependency on HTTP libraries, `lfs` payload or lock stores, or Git
`object` or `reference` stores so standalone `git-lfs-<name>` binaries
depend only on `lfs/agent` and the standard library.

**REQ-lfs-transfer-agent-server** (behavior, refines REQ-lfs-transfer-agent-package): The
`lfs/agent` server handler loop MUST require a single valid `init`
handshake (`{}` on acceptance or `{error}` ending the session) before
accepting item requests, dispatch each `upload` or `download` item to a
caller-supplied handler with a progress callback emitting `progress`
lines for the active `oid`, write one `complete` line carrying
`event="complete"` and the active `oid` (plus `path` on download success,
neither `path` nor `error` on upload success, or `{code, message}` `error`
on item failure) before reading the next request, and stop cleanly upon
receiving `{"event":"terminate"}` under the framing and bound rules of
REQ-lfs-transfer-agent-lines and REQ-lfs-transfer-agent-bounds.

**REQ-lfs-transfer-agent-config** (behavior, refines REQ-config-core): Compatibility translation MUST discover agents from `lfs.customtransfer.<name>.path`
only for nonempty names without dots, preserving name case and using
the same case-sensitive subsection's `.args`, `.concurrent` and
`.direction`, using shell expansion for args with path quoted as one
executable, defaulting concurrent to true and direction to both,
with case-insensitive download, upload or both selecting directions
and any other direction making the agent ineligible for either.

**REQ-lfs-transfer-agent-offer** (behavior): Batch offers MUST include each
configured agent's exact name for its eligible operation unless
basic-only is selected, with built-in basic, ssh and enabled tus
retaining their meanings on name collisions, and no agent started
until that name is selected or standalone mode requests it.

**REQ-lfs-transfer-agent-permission** (behavior,
refines REQ-host-program-refused): An LFS transfer agent MUST
receive program permission before each process start, failing as
program refused when withheld, with configuration from `.lfsconfig`
or an unoffered peer-selected name conferring no execution authority.

**REQ-lfs-transfer-agent-concurrency** (behavior): Agent scheduling MUST use one
process when concurrent is false and the resolved concurrency is
positive, and at most that concurrency otherwise, assigning at most
one unfinished item to each process and waiting for its complete reply
before sending its next item, with zero admitting no transfer and
cancellation preventing new starts and requests.

**REQ-lfs-transfer-agent-lines** (wire): Agent control messages MUST be single
UTF-8 JSON objects terminated by one LF on stdin and stdout, using
compact emitted JSON and exact decimal integers, escaping quote and
backslash, using `\b`, `\f`, `\n`, `\r`, `\t` for those controls and
lowercase `\u00xx` for other bytes below 0x20, emitting `<`, `>`, `&`,
U+2028 and U+2029 as `\u003c`, `\u003e`, `\u0026`, `\u2028` and
`\u2029`, leaving other valid UTF-8 unescaped, failing an item whose
path is not valid UTF-8 before any message names it, and accepting
literal or JSON-escaped equivalent characters, arbitrary reply member
order and unknown members within record and total-byte bounds, with
payload bytes only in files and bounded redacted stderr program-message
events.

> The tool replaces invalid UTF-8 in a path with U+FFFD, so the agent
> receives a path that names no file; refusing the item is a listed
> difference below.

**REQ-lfs-transfer-agent-bounds** (behavior): Agent communication MUST enforce
the supplied line, aggregate byte, message-count and idle limits on
stdout and stderr, fail exhausted bounds as LFS limit exceeded and
malformed, unexpected or prematurely ended messages as LFS agent
failed, then stop and join the process while retaining any uncertain
remote per-object result.

**REQ-lfs-transfer-agent-init** (wire): Each process MUST first receive keys in
order event=`init`, operation=`upload` or `download`, remote as the
selected remote name or literal address, concurrent as a boolean, and
concurrenttransfers as the resolved concurrency before any reduction
to one process, then answer with `{}` for success or an error object
before any item request.

**REQ-lfs-transfer-agent-request** (wire): An item request MUST contain keys in
order event=`upload` or `download`, oid as the lowercase SHA-256
without prefix, size as its integer byte count, path for uploads
only, and action as the matching batch action or null for standalone
mode, with no download destination path in the request.

**REQ-lfs-transfer-agent-action** (wire): A nonnull agent action MUST encode
href, optional header, expires_at and optional nonzero expires_in in
that order, using `0001-01-01T00:00:00Z` for absent absolute expiry,
with that sentinel denoting no advertised absolute expiry rather
than an expired action, header keys in lexical order, and verify
left with the library.

**REQ-lfs-transfer-agent-destination** (invariant): Before handing an action to
an agent, the library MUST apply expiry, destination consent and
secret-binding checks, treating a custom href as an opaque
adapter-specific address when it is not an HTTP URL, with its origin
retained for the caller's policy and no automatic HTTP credential
forwarding to that address.

**REQ-lfs-transfer-agent-upload-path** (behavior): Upload preparation MUST
supply an absolute path to verified complete bytes, using the
directory payload store's retained file when available and otherwise
staging the non-directory store's stream into an owned temporary
file, retaining the bytes and path until the agent finishes the item
or is joined after failure, without exposing a file still being
written or permitting collection to remove a borrowed payload.

**REQ-lfs-transfer-agent-progress** (wire): Progress replies MUST carry
event=`progress`, oid, bytesSoFar and bytesSinceLast, with the oid
matching the active item and the counts nonnegative byte integers,
delivered as progress data rather than completion or proof of bytes
stored, with zero or more such messages preceding completion.

**REQ-lfs-transfer-agent-complete** (wire): Completion replies MUST carry
event=`complete` and the active oid, plus path for successful download
or error for a failed item, with upload success containing neither a
required path nor an error, and duplicate or unmatched completion
failing as LFS agent failed rather than completing another item.

**REQ-lfs-transfer-agent-error** (wire): An agent error MUST be an `error`
member containing integer code and string message, with absent code
accepted as zero, initialization errors ending that process and item
errors failing just that item as LFS agent failed while allowing later
items on a healthy process.

**REQ-lfs-transfer-agent-download-path** (behavior): A successful download
completion MUST transfer ownership of its file to the library for
size and SHA-256 verification and atomic payload-store publication,
failing mismatch as payload corrupt, consuming the file through the
caller-supplied filesystem authority and removing owned staging on
every ending without treating an arbitrary returned path as authority
to open or delete a file outside that authority.

**REQ-lfs-transfer-agent-upload-complete** (behavior): Agent upload completion
MUST record peer acceptance before the library performs any supplied
HTTP verify action under the basic verify rules, retaining that
accepted state if verification fails and reporting outcome unknown
when a broken exchange leaves remote mutation uncertain.

**REQ-lfs-transfer-agent-terminate** (wire): Normal agent shutdown MUST send
exactly `{"event":"terminate"}` followed by LF, expect no reply,
close stdin and join the process within the supplied bound, retaining
a nonzero exit after terminate as a finding with agent name and exit
status in the result rather than failing completed transfers, with
cancellation or broken protocol terminating and joining owned activity
and preserving established per-object results before return.

**REQ-lfs-transfer-standalone-setting** (behavior, refines REQ-config-core): Compatibility translation MUST resolve `lfs.<url>.standalonetransferagent` against the
endpoint with Git's URL matching and unscoped
`lfs.standalonetransferagent` as fallback, otherwise selecting
`lfs-standalone-file` for a file endpoint, with a nonempty selected
name used directly and an unavailable adapter reported as LFS endpoint
unavailable rather than issuing an HTTP batch to another destination.

**REQ-lfs-transfer-standalone-exchange** (wire): Standalone transfer MUST perform
the same init, item, progress, complete and terminate exchanges with
action=null on every item and no batch API call or invented verify
action, leaving remote location and existence decisions to the agent
while retaining local verification, permission and lifetime rules.

**REQ-lfs-transfer-file-endpoint** (behavior): Discovery from a local-path or
file-URL remote MUST produce its file endpoint without appending
`.git/info/lfs`, resolving the path under the carrier's native-platform
file-URL rules before standalone-file selection.

**REQ-lfs-transfer-standalone-file** (behavior): `porcelain/lfs` MUST provide
both store-agnostic payload replication (copying or hard-linking verified
payload bytes between any narrow payload reader and payload writer when
file-tree capabilities and authority permit, falling back to verified streaming
copy when linking fails or is unavailable, and skipping writes when the
destination already holds the oid at the requested size) and the
`lfs-standalone-file` adapter over narrow `lfs` standalone-store capabilities
(paired with the ready-made standalone factory in `stores/lfs/fs` and
LFS-free `.git` directory resolution in `gitdir` so Tier 1 `lfs/*`,
`gitdir`, and `porcelain/lfs` stay free of cross-layer LFS/layout coupling
under REQ-lfs-boundary and REQ-lfs-dependencies and `config/lfs` stays confined to
option translation), resolving a local-path or
file-URL remote to its Git directory and LFS storage root, replicating payloads
in the requested direction over narrow read or write store capabilities, and
supplying both the agent wire form above and in-process use without a batch API
or a git-lfs subprocess.

**REQ-lfs-transfer-standalone-file-policy** (invariant): Local-file transfer
MUST apply carrier local-repository trust, file-scheme permission,
URL consent and file-tree confinement before remote access, preserve
atomic publication and collection protection in each holding, and
confer no shared-server availability merely by copying cache bytes.

**REQ-lfs-transfer-standalone-file-wire** (wire,
refines REQ-lfs-transfer-standalone-exchange): The supplied standalone-file
LFS transfer agent form MUST refine the generic agent exchange with
concurrent=false, completion keys emitted in order event, oid,
optional path, optional error, and errors emitted with only message
and no code, inheriting the generic init, framing, escaping, item and
termination rules.

## Tus offset-continuation uploads

**REQ-lfs-transfer-tus-setting** (behavior, refines REQ-config-core): Compatibility translation MUST offer `tus` for upload only when `lfs.tustransfers` is
true and basic-only is false, treating absent or invalid booleans as
false, using the batch upload action as an already-created tus 1.0.0
resource rather than issuing a creation POST.

**REQ-lfs-transfer-tus-head** (wire): A tus upload attempt MUST first HEAD the
upload href with its permitted action headers and the tus 1.0.0
protocol-version header (`1.0.0`), parse Upload-Offset as a nonnegative signed
64-bit decimal integer, fail missing or invalid offsets as LFS
endpoint unavailable, and treat an offset at least the payload size
as already uploaded without PATCH or verify.

**REQ-lfs-transfer-tus-patch** (wire): An offset below the payload size MUST
cause PATCH to the same href with permitted action headers, the tus 1.0.0
protocol-version header (`1.0.0`), `Upload-Offset` as that decimal offset,
`Content-Type: application/offset+octet-stream`, Content-Length equal
to size minus offset, and exactly the verified payload suffix starting
at that offset as its body, including the entire body for offset zero.

**REQ-lfs-transfer-tus-response** (wire): Tus PATCH completion MUST accept a
completed 2xx response, with 204 and Upload-Offset equal to the
resulting size being the tus 1.0.0 server form, then perform a supplied
verify action, without requiring that response offset or a
tus protocol-version header echo for client acceptance.

**REQ-lfs-transfer-tus-resume** (behavior): A retry after an interrupted tus
PATCH MUST repeat HEAD on an admitted unexpired action before sending
another suffix, never blindly replay a PATCH at an assumed offset,
with fresh batch discovery for an expired action and failures bounded
by the supplied retry and deadline rules.

**REQ-lfs-transfer-tus-guarantee** (invariant): Tus upload MUST support continuation
over the peer's partial resource, whose admitted action URL and
HEAD-reported offset are its progress record, permitting a later call
to complete with the same verified payload, while loss of a response
retains uncertainty and completed upload remains distinct from verify.

## Pure SSH transfers

**REQ-lfs-transfer-ssh-selection** (behavior): compatibility `lfs.sshtransfer`
translation MUST support `always`, `never` and `negotiate`, with `negotiate`
trying pure SSH before hybrid authentication and permitting fallback only
before any payload or lock mutation was attempted, unless basic-only is set.

**REQ-lfs-transfer-ssh-open** (wire): Pure SSH (`lfs/ssh`) MUST open
`git-lfs-transfer` with carrier-quoted path and `upload` or `download`,
reading a flushed capability list containing `version=1`, then sending a
flushed `version 1` command and requiring a successful status response.

**REQ-lfs-transfer-ssh-server** (structural, refines REQ-lfs-transfer-ssh-open): `lfs/ssh`
MUST provide symmetric client and server stream handlers for the pure
pkt-line Git LFS v3 transfer protocol (`git-lfs-transfer <repo>
upload|download` with `version=1` handshake, `batch`, `get-object`,
`put-object`, `verify-object`, `lock`, `list-lock`, `unlock` and `quit`
over pkt-line streams), accepting narrow `lfs` payload-store, lock-store,
authorization and action-minting capabilities directly without requiring
an HTTP stack or an assembled repository.

**REQ-lfs-transfer-ssh-packets** (wire): Pure SSH MUST use four-hex-digit
pkt-line lengths including their four-byte header, flush `0000`,
delimiter `0001`, LF-terminated control records and unmodified binary
data packets, with writers emitting at most 65520 total bytes and
65516 data bytes per packet and readers accepting at most those same
total and data limits, rejecting larger packets as malformed protocol
data under [protocol framing](../transport/protocol.md).

**REQ-lfs-transfer-ssh-status** (wire): SSH responses MUST begin with
`status <three-digit-code>` and optional `key=value` arguments,
followed by delimiter, data and flush when carrying a body, or flush
alone for a bodyless success, interpreting 2xx as success and 4xx/5xx
as corresponding API failures.

**REQ-lfs-transfer-ssh-batch** (wire): SSH batch MUST send `batch` and
arguments in order `transfer=ssh`, `hash-algo=sha256`, then supplied
`refname=<name>`, followed by
delimiter, one `<oid> <size>` record per object, then flush, receiving
one `<oid> <size> <action> [key=value ...]` row per action or noop
for an already available upload, under the same availability rules.

**REQ-lfs-transfer-ssh-action** (wire): SSH action records MUST preserve id,
token, expires-in and expires-at values for the selected payload and
repository, passing supplied id and token to subsequent commands and
handling expiry as for HTTP actions.

**REQ-lfs-transfer-ssh-get** (wire): Download MUST send a flushed
`get-object <oid>` command with action arguments, receiving status,
required size, delimiter, binary packets and flush, applying the same
size and digest verification as basic download.

**REQ-lfs-transfer-ssh-put** (wire): Upload MUST send `put-object <oid>`, size
and action arguments, delimiter, binary packets and flush, requiring
a successful status response before any requested verification.

**REQ-lfs-transfer-ssh-verify** (wire): Verification MUST send a flushed
`verify-object <oid>` command with size and action arguments and
require successful status, without treating verification as possession
proof or a way to grant availability.

**REQ-lfs-transfer-ssh-locks** (wire): An SSH exchange advertising locking MUST accept
flushed lock, list-lock and `unlock <id>` commands with the HTTP
fields translated to path, refname, id, cursor, limit and force
arguments, returning status 201 for creation and 200 for list/unlock.

**REQ-lfs-transfer-ssh-lock-records** (wire): SSH lock replies MUST carry id,
path, locked-at and ownername on creation or conflict; list replies
carry a delimiter then `lock <id>` declarations followed contiguously
by `path <id> <path>`, `locked-at <id> <time>`,
`ownername <id> <name>` and `owner <id> <ours-or-theirs>` records,
with owner required for upload verification and next-cursor among
status arguments for further pages, ending the body with flush.

**REQ-lfs-transfer-ssh-lock-permission** (behavior): SSH lock creation and unlock
MUST require an upload exchange, with list permitted for download and
upload and the same host lock authorization as HTTP.

**REQ-lfs-transfer-ssh-close** (wire): Normal completion MUST send a flushed
quit command and receive a flushed status 200 before clean connection
completion, treating premature EOF as carrier failure and cancellation
as permission to close without completing the handshake.

## Server functions and authorization

**REQ-lfs-transfer-server-inputs** (structural): HTTP, pure-SSH, and lock
server handlers (`lfs/http`, `lfs/ssh`) MUST accept narrow
`lfs` payload-store and lock-store capabilities directly without requiring
an assembled repository, taking an already routed and
authenticated principal, repository identity, operation authorization,
request, finite limits and plain-scalar options
(REQ-architecture-plain-options, paired with explicit default-options
constructors), time, cancellation and host action minter without opening
network listeners or inferring identity from a URL, repository path or
client-supplied ref.

**REQ-lfs-transfer-authorization** (behavior): Each server function MUST obtain
the host's authorization for its repository, principal, operation,
requested digest and size when applicable, and path and ref where
known, before existence-dependent lookup, with each requested payload
authorized separately, reporting denial as request denied and a
callback failure as serving function failed, without treating
repository-level approval as payload approval.

**REQ-lfs-transfer-minter** (structural): Action minting MUST receive the
repository identity, principal, operation, digest, size and expiry
bound, plus path and ref where known, and return host-controlled hrefs
and headers or SSH action data, or authorization refusal as request
denied, with callback failure as serving function failed and no
library-generated signing secret or implicit token format.

**REQ-lfs-transfer-action-binding** (invariant): A host-minted action's use MUST
remain bound to its repository identity, payload pair, operation and
expiry, with host validation supplied before the library serves bytes
and no reuse under a different repository path or recreated identity.

**REQ-lfs-transfer-server-batch** (behavior): Authorized batch serving MUST
return download actions only for held available payloads and upload
actions for every not-yet-available payload, including bytes held for
another repository, subject to per-payload authorization and action
minting acceptance, without granting availability during batch.

**REQ-lfs-transfer-server-duplicate** (invariant): Upload deduplication MUST
consume and hash every byte before recording new availability even
when shared storage already holds the digest and size.

**REQ-lfs-transfer-server-upload** (behavior): Upload serving MUST stream into
private payload staging, check exact size and SHA-256, then atomically
publish or reuse the payload with its availability, uploader and
pending-upload root before reporting success.

**REQ-lfs-transfer-upload-media-type** (wire): Upload serving MUST accept any
Content-Type or its absence for a basic upload, treating the body as
raw payload bytes rather than selecting a decoder by its media type.

**REQ-lfs-transfer-server-download** (behavior): Download serving MUST check
repository availability without ever obtaining a payload from another
repository merely because its hash is known, advertise byte-range support
(`Accept-Ranges: bytes`), stream and verify full-payload transfers for exact
size and SHA-256 digest in a single pass (or ahead of streaming when
pre-download verification is explicitly configured) without ever completing a
response cleanly after failed verification — returning an error status when
verification fails before response headers are committed and aborting the
stream mid-transfer so the client observes an incomplete body if corruption is
detected after headers are committed — and enforce the same repository
availability and stored-size checks on metadata-only `HEAD` requests and HTTP
byte-range `GET` requests (including suffix byte ranges) while serving only
the requested byte subrange without hashing unrequested bytes unless
pre-download full verification is explicitly configured.

**REQ-lfs-transfer-server-verify** (behavior): Verify serving MUST report success
only for a held, verified payload available to this repository with
the requested size, without creating an association from oid and size.

**REQ-lfs-transfer-server-missing** (wire): Missing and unavailable payloads
MUST produce identical 404 errors with message `Object does not exist`,
as per-object errors inside status 200 for batch download and as HTTP
404 with the same error body for direct download or verify, including
host authorization or action-minting denial for download or verify.

**REQ-lfs-transfer-server-errors** (wire): Server adapters MUST encode request
authorization or action-minting denial for payload upload as 403, a
principal not allowed to read the repository at all as 404 with the
same body as an absent repository for batch, download and verify,
malformed JSON or fields as 422, oversized requests as 413, unsupported
methods as 501 and internal dependency failures as generic 500,
preserving host-private causes and permitting host admission to supply
401, 404, 429, 507 or 509, with batch payload refusals represented as
per-object errors inside status 200 and lock refusals under the lock
API.

**REQ-lfs-transfer-upload-corrupt-status** (wire): A rejected upload whose body
has the wrong size or hash MUST receive 422 with a generic validation
message, distinct from corruption of stored content reported as 500.

**REQ-lfs-transfer-server-no-git-write** (invariant): LFS server functions MUST
write no Git object, reference, index, configuration or worktree file.

## Lock API

**REQ-lfs-transfer-lock-create** (wire): Creating a lock MUST POST `{path,ref}`
with optional ref to `<endpoint>/locks`, accepting 201 with a lock
containing string id, path, RFC 3339 locked_at and owner with name,
and retaining a conflicting lock from a 409 response as LFS lock held.

**REQ-lfs-transfer-lock-list** (wire): Listing MUST GET `<endpoint>/locks` with
optional URL-encoded path, id, cursor, limit and refspec parameters,
accepting status 200 with locks and optional next_cursor, including an
empty locks array when no lock matches.

**REQ-lfs-transfer-lock-verify** (wire): Verification MUST POST optional ref,
cursor and limit as JSON to `<endpoint>/locks/verify`, accepting status
200 with ours and theirs arrays partitioned by authenticated principal
identity and optional next_cursor, with both arrays present when empty.

**REQ-lfs-transfer-lock-unlock** (wire): Unlock MUST POST optional force boolean
and ref to `<endpoint>/locks/<escaped-id>/unlock`, accepting status
200 with the removed lock, mapping absent id to lock not found on 404,
and preserving authorization refusal on 403.

**REQ-lfs-transfer-lock-wire-server** (behavior): Lock server adapters MUST
implement these wire forms using the lock store's atomic operations
and host lock authorization, with force never substituting for host
permission, display names never determining ownership and request
denied encoded as 403 for lock authorization refusal.

**REQ-lfs-transfer-lock-pagination** (behavior): Clients MUST follow next_cursor
only within page and byte bounds, rejecting repeated nonempty cursors
as malformed protocol data and never presenting an incomplete
verification listing as proof that no conflicting lock exists.

**REQ-lfs-transfer-lock-settings** (behavior, refines REQ-config-core): Compatibility translation MUST translate `lfs.locksverify` and URL-scoped `locksverify`
into `off`, `required` or `discover`, with false skipping client verification,
true requiring it, and absent discovering support while returning
unsupported or failed discovery as explicit data for the composing
caller rather than implicitly writing configuration.

> All JSON lock calls use the LFS media type. The authenticated host
> owns stable identities; only the owner display name crosses this
> native wire format. A client-side 403 is a peer rejection, not proof
> that a particular other owner holds the lock.

## Push integration

**REQ-lfs-transfer-incomplete-push-setting** (behavior, refines REQ-config-core):
Compatibility translation MUST translate `lfs.allowincompletepush` into the
pre-push composition's permission to continue after missing or corrupt
local upload inputs, defaulting absent or invalid booleans to false.

**REQ-lfs-transfer-pre-push-missing** (behavior): Upload-before-push MUST query
batch, when using batch negotiation, for selected pointer pairs even
when their local bytes are absent, accepting an actionless
already-available response regardless of allow-incomplete-push, and
failing a requested upload whose local bytes are missing or corrupt
unless that permission was selected, including local input failures
preparing an agent upload without batch negotiation.

**REQ-lfs-transfer-incomplete-push-result** (behavior): Permitted incomplete
pre-push MUST continue past those local input failures while returning
each as a finding with its path, payload pair and cause, without
claiming those objects uploaded or remotely available, and retain
batch errors, transfer errors, lock refusals and cancellation as
failures regardless of that permission.

**REQ-lfs-transfer-pre-push-guarantee** (invariant): Upload-before-push MUST advance
in phases across payload uploads and return permission to proceed to the
separate Git push only when all remaining checks pass, with no Git
reference change or weakening of the receiving resolvable-pointer
verdict caused by allow-incomplete-push.

**REQ-lfs-transfer-verdict** (behavior, refines REQ-receive-pack-new-per-command): The
resolvable-pointer verdict MUST inspect pointer blobs in each command's
exact new-object set through the push quarantine composite reader and refuse that command
as verdict rejected when a nonzero-size referenced payload is missing
or unavailable to the receiving repository, retaining per-command
causes and retention ownership.

**REQ-lfs-transfer-baseline** (invariant, refines REQ-receive-pack-creation-baseline): The
verdict MUST use only that command's old closure or explicitly supplied
creation baseline clipped to the served view, never repository-wide
novelty or a hidden branch as evidence that the pointer was checked.

**REQ-lfs-transfer-verdict-incomplete** (behavior): A required object-set walk
that fails or reports an unavailable cut MUST fail the affected check
with its source or walk cause rather than accept an incomplete set.

**REQ-lfs-transfer-verdict-lifetime** (invariant): Acceptance MUST retain the
LFS payload retention leases in the `lfs` payload store under the
self-contained [payload retention and collection
contract](pointers.md#collection-and-reliance) until the reference update
is durably published or abandoned, with no network fetch during the check
and no coupling to `gitdir`.

**REQ-lfs-lock-verdict** (behavior): The ready-made lock verdict MUST
compare each command's old and new trees by path, treating a null side
as empty and additions, removals, mode or content changes as changes,
and reject that command as verdict rejected carrying LFS lock held
as data when any changed path is locked by another principal in the
supplied repository snapshot.

**REQ-lfs-lock-verdict-trees** (behavior): Lock checking MUST peel
annotated tags to their targets and accept tree or commit targets as
trees, treating a non-null target without a tree as a command refusal
with verdict rejected rather than silently omitting its check.

**REQ-lfs-lock-verdict-race** (invariant): A host claiming push-time
lock enforcement MUST order that snapshot's checked reservations
against lock mutations through the approved reference updates,
returning a guard owned by the push composition or using host exclusion
so a newly created conflicting lock cannot precede an unchecked update.

**REQ-lfs-transfer-verdict-compose** (behavior): LFS verdict refusals MUST
compose with receive-pack's command coalescing and atomic acceptance,
leaving reference publication and actual per-command results to receive-pack
rather than publishing objects or moving references in the verdict.

**REQ-lfs-transfer-fetch-separate** (invariant): Git client fetch completion
MUST make no claim that LFS payloads were fetched, with payload fetch
and upload-before-push exposed as separate explicit compositions.

## Endings, progress and guarantees

**REQ-lfs-transfer-success** (behavior): Successful discovery, batch, transfer,
verification or lock calls MUST return the specified endpoint, checked
actions, verified payload publication, peer acceptance or lock data,
plus per-object results and every payload, association, root or lock
change made, without claiming a Git reference moved.

**REQ-lfs-transfer-guarantees** (invariant, refines REQ-operations-guarantee-named): LFS
transfer MUST advance in phases across payloads with each local payload
publication and each server upload atomic, lock mutations atomic,
and discovery, batch, listing, download serving and verify read-only,
with basic-download incomplete files and tus partial-resource mutation
supporting continuation as specified above and remote mutation uncertainty retained
as outcome unknown, including agent side effects for which no completed
outcome was established.

**REQ-lfs-transfer-server-response-loss** (invariant): A response failure after
a successful upload or lock mutation MUST preserve the committed
change in the host result and its durability outcome rather than
roll back it or report an unchanged server.

**REQ-lfs-transfer-outcomes** (behavior): LFS calls MUST end in specified success,
LFS endpoint unavailable, LFS batch rejected, LFS agent failed,
LFS limit exceeded, program refused,
invalid LFS options, invalid pointer, payload missing, payload corrupt,
LFS lock held, lock not found, url refused, request denied,
serving function failed, verdict rejected, invalid configuration,
outcome unknown, cancelled, or a required credential, carrier,
input-stream, file-tree, payload, lock-store or walk error, with payload
unavailable confined to host-private results and every kind restricted
to its stated cause.

**REQ-lfs-transfer-error-data** (behavior): Errors MUST retain the safe endpoint,
phase, operation, payload pair or lock id, status and redacted bounded
body, parsed error, failed field or limit and established per-object results,
without exposing raw secret-bearing requests or unredacted causes.

**REQ-lfs-transfer-precedence** (behavior): Invalid local fields, options and
addresses MUST fail before already raised cancellation, followed by
cancellation before policy callbacks or contact, and destination,
credential and authorization checks before the actions they protect.

**REQ-lfs-transfer-live** (behavior): A call MUST succeed when valid inputs,
common supported protocol, admitted destinations, accepted credentials
and host policies, correct available content, nonconflicting locks,
program permission for each selected program, a well-behaved selected
LFS transfer agent completing its specified exchange, and completed
dependencies and peer replies satisfy its success rules within bounds
and cancellation remains unraised, including authentication by Basic (or
Negotiate when a Negotiate token provider is supplied) without a
caller-written HTTP authentication exchange function,
with a nonzero agent exit after terminate retained only as a finding
and explicitly permitted incomplete-pre-push findings replacing only
the local upload-input availability condition for that composition.

**REQ-lfs-transfer-release** (behavior): Every ending MUST close owned bodies,
streams, SSH connections and activity before return, retaining caller-owned
HTTP clients and stores and explicitly returned stream or retention
ownership, without retry or cleanup work continuing invisibly.

## Conformance

**REQ-lfs-transfer-native** (wire): The supplied clients and server adapters
MUST interoperate with the pinned LFS oracle for the offered forms in both
directions, preserving pointer and payload bytes, HTTP methods, action
headers, JSON field meanings and SSH framing under equivalent inputs,
apart from the explicit differences below.

> The HTTP oracle sends compact batch JSON in operation, objects,
> transfers, ref, hash_algo order, advertises lfs-standalone-file, basic
> and ssh, and sends charset=utf-8 on batch Content-Type but not verify.
> This package advertises only its supplied applicable adapters and
> uses its own User-Agent; these metadata differences do not alter
> the exchanged payload. JSON member order in replies is immaterial.
>
> Without an action Content-Type, uploads here use
> application/octet-stream; the tool sniffs the payload's content type.
> Both honor an action-supplied Content-Type. Endpoint derivation here
> changes only the path, preserving a query or fragment; the tool
> appends its suffix to the URL string, even after a query. Both remove
> only one trailing slash. SSH paths here use carrier quoting; the
> tool sends them raw, so servers parsing the raw command rather than
> shell arguments can disagree on paths containing spaces or quotes.
>
> SSH packet writers share the tool's 65520 total / 65516 data limit.
> Readers here enforce that same ceiling; the tool's pkt-line reader
> accepts through 65535 total / 65531 data bytes.
>
> The tool's lfs.gitprotocol setting changes git:// derivation, not
> the HTTPS fallback of an SSH remote. FETCH_HEAD is a discovery
> fallback, not an override of a usable origin endpoint. Autodetection
> keeps the selected remote's lfsurl despite the manual's broader
> wording. Allow-incomplete-push can proceed even when the server
> requests locally missing bytes; it does not prove server possession.
> Tus client acceptance follows the tool's leniency: an offset beyond
> size skips transfer, and a 2xx PATCH reply needs no offset echo.
> These answers record peer claims, not independent server verification.
> Agent files are confined to caller-granted filesystem authority;
> the tool instead opens the path returned by its trusted program.
> Program execution permission does not make arbitrary returned paths
> members of a confined payload store. Negotiate requests SPNEGO
> tokens from a caller-supplied provider and, like the tool, does not
> verify a server response token; TLS peer checking is independent. A nonzero agent exit after normal
> terminate leaves completed per-object results intact; the library returns
> a finding where the tool only traces the shutdown error.
>
> Differences are explicit URL consent, destination-bound secrets and
> cleartext permission, bounded reads and retries, refusal of duplicate
> known JSON members or inconsistent object answers, refusal of an
> agent item whose path is not valid UTF-8,
> no implicit configuration writes during authentication or lock
> discovery, no implicit fetching, and repository-scoped possession
> proof and durable retention. The host supplies tokens and server
> authorization; git-lfs itself is a client, not a server oracle for
> those policies. A provided server accepted by that client is the
> interoperability counterpart, not an authority to weaken isolation.
