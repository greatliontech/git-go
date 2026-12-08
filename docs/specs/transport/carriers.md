# Transport carriers

Carriers connect the [protocol](protocol.md) to a peer. Their inputs
are values, including the available carriers, an HTTP client, SSH
authentication and host verification, URL policy, limits and
cancellation. The host owns routing and authentication; adapters
dispatch only after those decisions. The protocol never opens a socket
or launches a program.

[Operations](../contracts/operations.md) govern ownership and events.
[Host environment, trust, and external program execution](../repository/host.md)
govern ambient settings and program permission. [Submodules](../worktree/submodules.md) use
the URL policy defined here. Bundle packs follow
[object packs](../object/packs.md).

## Terminology

**carrier** (term): a function that opens a conversation for a service
request, supplying a continuous stream or request and response rounds,
and owning the resources needed until the conversation closes.

**carrier set** (term): the caller's mapping from a URL scheme or
explicit helper name to a carrier, passed to client operations as a
value rather than registered process-wide.

**URL policy** (term): the caller's function of a URL and its origin,
deciding whether that destination may be used; the origin identifies
where the URL came from, including its resolution base when relative.

**url refused** (term): the error kind whose cause is that a URL or
local path taken from content, configuration or the environment, from
a remote, or reached by redirect, was not accepted by the caller's URL
policy.

**scheme allow policy** (term): a caller-supplied value deciding
whether a scheme or explicit helper name is enabled for an operation,
including whether that operation was initiated by the user; independent
of URL policy's consent to an indirect destination.

**carrier failure** (term): the error kind whose cause is failure to
parse or support a carrier address, connect, perform carrier framing,
authenticate a connection, verify its peer, transfer or close bytes;
a refused scheme or redirect mode, exhausted carrier bound, or
unsupported operation on a read-only remote, or refused adapter path,
export or service admission is also such a failure.
Its data identifies the carrier and preserves the underlying failure.

Remote-helper transfer compositions and the remote helper term are
defined in [helpers](helpers.md); this document owns their common
control codecs and their conversation handoff.

**bundle** (term): a file consisting of a Git bundle v2 or v3 header,
prerequisites, named reference tips and one pack, usable as a read-only
remote, or produced as an output stream by an explicit writing call.

**invalid bundle** (term): the error kind whose cause is a bundle
header with an unknown signature, unsupported required capability,
malformed or incomplete line, or unrepresentable supplied header value.

**bundle prerequisite missing** (term): the error kind whose cause is
that a bundle fetch needs a prerequisite commit or its required
reachable history that the supplied receiving source does not hold.

**carrier bounds** (term): explicit finite limits on address and
header bytes, response bytes, redirects and idle duration, supplied
by the caller; count and byte limits of zero admit none, and zero
idle duration permits no waiting.

## The seam

**REQ-carrier-seam** (structural): Each carrier MUST supply only a
conversation and carrier metadata to the protocol, without protocol
code depending on sockets, HTTP requests, SSH channels or processes.

**REQ-carrier-kinds** (structural): A conversation MUST identify whether
it supplies a continuous bidirectional stream or separately bounded
request and response rounds before protocol bytes are exchanged.

**REQ-carrier-ownership** (invariant): A conversation MUST own its opened
connections, bodies, channels, timers and child processes until closed
or released, without taking ownership of the caller's shared HTTP
client or repository.

**REQ-carrier-close** (behavior): Closing a conversation MUST end and join
its owned activity and release its resources, making repeated closes
successful without repeating an exchange.

**REQ-carrier-set** (structural): Client operations MUST receive their
carrier set as a value, with no global registry or import-time change.

**REQ-carrier-dependencies** (structural): The protocol and library-shipped
carriers MUST depend on no external libraries beyond Go's standard
library and `golang.org/x/crypto`; caller-supplied carriers have no such
dependency restriction.

**REQ-carrier-bound-inputs** (structural): Opening or using a carrier MUST
take a cancellation signal and carrier bounds, applied in addition to
the protocol's wire limits.

**REQ-carrier-bounds** (behavior): A carrier demand exceeding its own
bound MUST fail with carrier failure carrying the bound and observed
amount, without making the next connection, redirect or read that
the exhausted bound forbids.

**REQ-carrier-idle** (behavior): A pending carrier demand without byte
progress for its idle duration MUST end with carrier failure naming
that duration, unless its signal has already caused cancellation.

> A protocol idle timer reports protocol error; a carrier timer reports
> carrier failure. If both expire together either established cause is
> an allowed ending. Returned streams keep their cancellation signal.

## Addresses and consent

**REQ-carrier-url-forms** (wire): Address parsing MUST recognise
`ssh://[user@]host[:port]/path`, `git://host[:port]/path`,
`http://host[:port]/path`, `https://host[:port]/path`,
`ftp://[user@]host[:port]/path`, `ftps://[user@]host[:port]/path`,
local paths, `file://` addresses, and `<name>::<address>` selection.

**REQ-carrier-scp** (wire): An address without `://` or an explicit helper
prefix MUST be parsed as `[user@]host:path` SSH syntax exactly when
its first path-separating colon precedes every slash and it is not a
native drive path, excluding colons inside brackets when finding that
separator.

**REQ-carrier-scp-port** (wire): Bracketed scp forms `[host:port]:path` and
`[user@host:port]:path` MUST yield the enclosed host, optional user and
numeric port separately, with the path following the closing bracket's
colon, rather than treating the port as part of the path.

**REQ-carrier-local-colon** (wire): A path with a slash before its colon,
including `./foo:bar`, MUST remain a local path without URL decoding.

**REQ-carrier-ipv6** (wire): Bracketed IPv6 URL authorities MUST separate
their optional port only after the closing bracket, removing the
brackets for the connection's host value while retaining them in wire
URLs.

**REQ-carrier-url-path** (wire): SSH and git URLs MUST preserve the
leading slash of the decoded repository path except for `/~user/`
or `/~/`, which lose that slash, while scp-like paths preserve their
literal bytes after the separating colon without percent-decoding.

**REQ-carrier-ssh-user** (wire): The user part of an SSH URL MUST be
percent-decoded once, with scp-like user names left undecoded.

**REQ-carrier-file-path** (wire): File URLs MUST resolve to local paths
using Git's native-platform interpretation, percent-decoded once,
ignoring a hostname on platforms without network-share path syntax
and retaining it as a share root where that syntax is native.

**REQ-carrier-drive-path** (wire): A drive-letter or network-share path
MUST be treated as local only where the host platform recognises that
native path syntax, rather than reinterpreted as such on other hosts.

**REQ-carrier-address-invalid** (behavior): An empty required host or path,
embedded NUL, malformed authority or an address without an available
carrier MUST fail with carrier failure before contact.

**REQ-carrier-policy** (behavior): Before using any URL taken from content,
a peer or a carrier response, the library MUST obtain the caller's
URL-policy acceptance of the resolved destination and its origin,
including redirects, bundle and pack URIs, and indirect helper
addresses, failing with url refused when acceptance is denied.

**REQ-carrier-policy-origin** (invariant): Resolving, rewriting or passing
an indirect address through a carrier MUST preserve its provenance
rather than convert it into a caller-chosen address.

**REQ-carrier-policy-before** (invariant): An unaccepted indirect URL MUST
cause no connection, request, program invocation or local-file open
at its destination.

**REQ-carrier-url-error-data** (behavior, refines REQ-carrier-policy): A url
refused error MUST carry the refused destination and its origin as
values with secret URL components removed.

**REQ-carrier-scheme-policy** (behavior): Before any connection, request,
program invocation or local-file open, the carrier set MUST check its
scheme allow policy for the effective scheme or helper name, including
on redirects, and fail with carrier failure when it is disabled.

**REQ-carrier-scheme-settings** (behavior): Like-git translation MUST take
scheme rules from `protocol.<name>.allow`, otherwise `protocol.allow`,
otherwise always for http, https, git and ssh, never for ext, and user
for all others including file, with a present `GIT_ALLOW_PROTOCOL`
overriding these rules as a colon-separated allowlist and denying
every unlisted name, producing a typed scheme-allow policy for the core
carrier set.

**REQ-carrier-scheme-user** (behavior): Like-git translation MUST resolve
always as enabled, never as disabled, and user as enabled only when
the operation is user-initiated, taking an unspecified user-initiation
value from `GIT_PROTOCOL_FROM_USER` with unset meaning true, and
passing that resolved value to the carrier set.

> The initial literal address selected by a caller does not acquire a
> second consent check merely by parsing it. An address from a remote
> configuration or a redirect keeps its indirect origin. Credentials
> and redaction beyond these URL fields belong to credential handling.
> The submodule URL rule applies this same URL policy to declarations
> and remote URLs. Scheme permission is checked even for a literal
> caller-chosen destination; it never replaces indirect-URL consent.
> Local paths and file URLs use the policy name file, scp-like paths
> use ssh, and explicit helpers use their name. Recursive submodule
> operations are not user-initiated merely because the parent was.

## HTTP

**REQ-carrier-http-client** (structural): The HTTP carrier MUST use the
caller's HTTP client for single exchanges, with proxy, TLS and client
timeout settings belonging to that client and redirects controlled
by the library rather than followed invisibly underneath it.

**REQ-carrier-http-discovery** (wire): Smart HTTP discovery MUST send GET to
the repository base with a trailing slash normalised away, followed
by `/info/refs?service=git-upload-pack` or
`/info/refs?service=git-receive-pack`; a base already containing `?`
uses `&service=` after the appended `/info/refs` instead.

**REQ-carrier-http-version** (wire): HTTP requests offering version 1 or
2 MUST carry `Git-Protocol: version=1` or `Git-Protocol: version=2`
respectively on discovery and subsequent service requests, with extra
parameters colon-separated in that header.

**REQ-carrier-http-advertisement-type** (wire): A smart discovery response
MUST have the media type `application/x-git-upload-pack-advertisement`
or `application/x-git-receive-pack-advertisement` for the service
requested, with media-type parameters parsed separately.

**REQ-carrier-http-prelude** (wire): A version-0 or version-1 smart discovery
body MUST begin with `P(# service=git-upload-pack)` or
`P(# service=git-receive-pack)` as appropriate, then optional metadata
packets, flush and the protocol advertisement, with a reader ignoring
the metadata and stripping the complete prelude.

**REQ-carrier-http-v2-open** (wire): A version-2 upload-pack discovery
reader MUST accept `P(version 2)` either directly or after the matching
service prelude, optional ignored metadata packets and its flush.

**REQ-carrier-http-prelude-write** (wire): A smart discovery writer MUST omit
the service prelude for version 2 and emit the matching service packet
followed immediately by flush for versions 0 and 1.

**REQ-carrier-http-static-fallback** (behavior): A discovery reply without
the matching smart media type MUST select the
[static repository view](static.md) when the explicit static fallback
policy admits it, otherwise fail with carrier failure, with a matching
smart media type committing to smart framing and an invalid smart
opening remaining carrier failure rather than a static retry.

**REQ-carrier-http-static-selection** (behavior): Force-static selection
MUST read info/refs without a service query, with like-git fallback
admitted by default and `GIT_SMART_HTTP=0` translated by compatibility to
select force-static;
non-smart HTTP push instead composes the WebDAV push in
[static transports](static.md) under the same fallback admission.

**REQ-carrier-http-post** (wire): Each pack-service round MUST be one POST to
`<base>/git-upload-pack` or `<base>/git-receive-pack`, with request
media type `application/x-git-upload-pack-request` or
`application/x-git-receive-pack-request`, and response media type
`application/x-git-upload-pack-result` or
`application/x-git-receive-pack-result` respectively.

**REQ-carrier-http-status** (behavior): A client MUST accept service
responses only with status 200 and the matching result media type,
and discovery status 200 or a valid caller-supplied cached entity
revalidated by 304, failing otherwise with carrier failure.

**REQ-carrier-http-body** (wire): HTTP bodies MUST support content-length
and chunked transfer framing without leaking HTTP chunk bytes into
the conversation, and request bodies with `Content-Encoding: gzip`
or `Content-Encoding: x-gzip` decoded before protocol parsing.

**REQ-carrier-http-compression** (invariant): Compressed HTTP input MUST
be bounded both before and after decompression, with unsupported
content encodings or invalid gzip reported as carrier failure.

**REQ-carrier-http-gzip-write** (wire): A caller-selected compressed
request MUST contain one gzip encoding of the complete protocol body
and `Content-Encoding: gzip`, not a changed Git packet grammar.

**REQ-carrier-http-stateless** (invariant): Every HTTP service round MUST
be independently processable without server-side conversation state or
cookie affinity.

**REQ-carrier-http-v1-round** (wire): Each v0/v1 upload-pack POST MUST
repeat its want list, first-want capabilities, shallow and depth
records and their flush, followed by haves sufficient to reproduce
the negotiation state and either flush or done.

**REQ-carrier-http-v2-round** (wire): Each v2 upload-pack POST MUST carry one
complete command request, with its response body ending after the
command's terminal flush and before any other command response.

**REQ-carrier-http-response-end** (behavior): A completed v2 HTTP response
MUST be exposed as one completed conversation round, equivalent to
response-end after the terminal protocol flush, without requiring
`0002` in the HTTP body or emitting it in the server's body.

**REQ-carrier-http-cache** (invariant): Service POST results MUST NOT be
cached or revalidated as interchangeable with another round's result.

**REQ-carrier-redirect-mode** (behavior): Redirect following MUST use the
caller-selected mode never, initial or always, with initial admitting
the initial discovery chain only and compatibility translation defaulting
to initial as `http.followRedirects` does.

**REQ-carrier-redirect-policy** (behavior): Every redirect hop MUST pass
URL policy before contact, even if an earlier hop in the chain was
approved and even when only the path changes.

**REQ-carrier-redirect-base** (wire): A completed discovery redirect MUST
preserve the exact discovery suffix appended to the old base, deriving
the new base by removing that suffix from the final URL and using it
for subsequent rounds, or fail with carrier failure if it cannot.

**REQ-carrier-redirect-destination** (invariant): Redirects MUST remain
within schemes handled by the HTTP carrier, allowing scheme, host,
port and base-path changes only after policy approval.

**REQ-carrier-redirect-post** (behavior): A service POST redirect admitted
by always mode MUST replay the same POST body only for a redirect
that preserves its method and whose body can be replayed within the
supplied bounds, failing with carrier failure otherwise.

> Git's redirect suffix check permits a different authority and base
> path, not a different `info/refs?service=...` suffix. URL policy is
> an additional check here. No carrier approval transfers a credential
> to a new destination; credential handling decides that separately.
> A non-replayable streaming request has a defined failure, not an
> implicit unbounded buffer or a second push after a failed response.

## HTTP client settings

**HTTP client settings** (term): the explicit value from which the
HTTP carrier's client is built: proxy address, proxy authentication
method and proxy TLS client certificate and roots; TLS verification
choice, roots, client certificate, minimum version, cipher list and
pinned public key; HTTP version; extra headers; cookie file and cookie
saving; user agent; post buffer size; low-speed limit and time; TCP
keepalive idle, interval and count; request concurrency and kept
connections; rate-limit retry policy; host resolutions; delegation;
proactive authentication; and address family.

**URL-matched setting** (term): the value a configuration key takes
for one URL after the `http.<url>.<key>` matching rules select among
its plain and URL-specific entries.

**address family** (term): the caller's choice of all, ipv4 or ipv6
for the addresses a network carrier may resolve and connect to.

**REQ-carrier-http-settings** (structural): The HTTP carrier MUST take its
HTTP client settings as one explicit typed settings value, with every member absent
unless the caller or compatibility translation supplied it and no member
read from ambient configuration or the environment by the carrier.

**REQ-carrier-http-url-match** (behavior): Like-git translation MUST select
each `http.*` key's URL-matched setting by normalising the command's
URL and each `http.<url>.<key>` URL under RFC 3986 URL-matching rules —
requiring `<scheme>://` with an ASCII-letter-initial scheme of ASCII letters,
digits, `+`, `.` or `-` (no percent escapes) lowercased, a non-empty host
except for portless `file://` (admitting `*` in host labels only for the
configuration URL pattern, disallowing percent escapes in host and port, and
lowercasing the host), stripping leading port zeros and dropping an empty `:`
port or default port (`80` for `http`, `443` for `https`) while requiring any
remaining port to be decimal `1`–`65535`, prepending `/` when the path lacks a
leading `/`, resolving `.` and `..` path segments without ascending above `/`,
and decoding unreserved/non-delimiter percent escapes while uppercasing
required `%XX` escapes (`0x00`–`0x1F`, `0x7F`–`0xFF`, space and `<>\"%{}|\\^\``,
keeping escaped reserved delimiters escaped) — then admitting a configuration
URL whose scheme is equal, whose `.`-separated host matches label by label with
a whole `*` label matching any single label, whose port is equal, whose path is
equal or a prefix ending at a `/` boundary (treating both paths as ending with
an implicit `/`) and whose user name, when present, equals the URL's, ranking
admitted entries by longer pattern host byte length, then longer matched path
prefix length (including the trailing `/`), then a present user name, with
equal rank resolved for the later-read entry and a plain `http.<key>` ranking
below every admitted URL entry.

**REQ-carrier-http-url-match-scope** (behavior): Matching MUST use only the
URL the caller selected, never a redirect destination, ignore the
password component of either URL, skip a configuration URL that does
not normalise, and let a present overriding `GIT_*` variable named in
the rules below replace the matched value.

**REQ-carrier-http-proxy** (behavior): Compatibility translation MUST take the proxy
address from `remote.<name>.proxy` for a configured remote, otherwise
the URL-matched `http.proxy`, otherwise for an https URL `https_proxy`
then `HTTPS_PROXY`, for another URL `http_proxy`, then `all_proxy` then
`ALL_PROXY`, the lowercase variable winning when both are set, with an
empty address disabling proxying and `no_proxy` then `NO_PROXY`
supplying the exclusion list.

**REQ-carrier-http-proxy-address** (wire): A nonempty proxy address MUST
parse as `[scheme://][user[:password]@]host[:port][/path]`, the
scheme http when absent and otherwise http, https, socks4, socks4a,
socks5 or socks5h, a path admitted only for a socks scheme with host
`localhost`, with a missing host, another scheme or an inadmissible
path failing as carrier failure before contact.

**REQ-carrier-http-proxy-credential** (behavior): A proxy address carrying
a user name without a password MUST obtain the password through the
credential sources for the proxy's scheme, host and port before the
first request through that proxy, under the credential contract's
cleartext rule.

**REQ-carrier-http-proxy-auth** (behavior): Compatibility translation MUST select the
proxy authentication method from `GIT_HTTP_PROXY_AUTHMETHOD`,
otherwise `remote.<name>.proxyAuthMethod`, otherwise the URL-matched
`http.proxyAuthMethod`, admitting anyauth, the default, basic, digest,
negotiate and ntlm and treating an unknown name as anyauth with a
notice, applying it to the proxy credential's challenge.

**REQ-carrier-http-proxy-tls** (behavior): For an https proxy, compatibility translation
MUST supply `http.proxySSLCert`, `http.proxySSLKey` and
`http.proxySSLCAInfo` as the proxy client certificate, key and roots,
each replaced by a present `GIT_PROXY_SSL_CERT`, `GIT_PROXY_SSL_KEY` or
`GIT_PROXY_SSL_CAINFO`, with `http.proxySSLCertPasswordProtected` or a
present `GIT_PROXY_SSL_CERT_PASSWORD_PROTECTED` obtaining the key's
passphrase as REQ-credential-tls-passphrase says.

**REQ-carrier-http-tls-version** (behavior): Compatibility translation MUST take the
minimum TLS version from `GIT_SSL_VERSION`, otherwise the URL-matched
`http.sslVersion`, mapping tlsv1 and tlsv1.0 to 1.0, tlsv1.1, tlsv1.2
and tlsv1.3 to those versions, an empty value to the client's default
and an unknown name to the default with a notice, with sslv2 and
sslv3 failing as carrier failure before contact.

**REQ-carrier-http-tls-ciphers** (behavior): Compatibility translation MUST take the
cipher list from `GIT_SSL_CIPHER_LIST`, otherwise the URL-matched
`http.sslCipherList`, mapping each OpenSSL cipher name the client
knows to its suite, an empty value to the client's default and a list
naming no known suite to carrier failure before contact.

**REQ-carrier-http-pinned-key** (behavior): A URL-matched `http.pinnedPubkey`
translated by compatibility MUST require the peer's leaf public key to equal the key in the named
PEM or DER file or the `sha256//` base64 SHA-256 digest given, failing
the connection as carrier failure carrying server unverified otherwise.

**REQ-carrier-http-tls-backend** (behavior): Compatibility translation MUST accept
`http.sslBackend`, `http.schannelCheckRevoke` and
`http.schannelUseSSLCAInfo` as notices naming the single TLS
implementation, with `http.sslCAInfo` applying whatever they say.

**REQ-carrier-http-protocol-version** (behavior): Compatibility translation MUST take the
HTTP version from the URL-matched `http.version`, admitting `HTTP/1.1`
and `HTTP/2`, with an unknown value selecting the client's default
with a notice and HTTP/2 used only where TLS negotiates it.

**REQ-carrier-http-extra-header** (behavior): Compatibility translation MUST send every
URL-matched `http.extraHeader` value, in configuration order, as an
additional header on every request including redirect hops, with an
empty value clearing the values read before it and a value containing
CR, LF or NUL refused as invalid configuration before any request.

**REQ-carrier-http-cookies** (wire): A URL-matched `http.cookieFile` translated by compatibility MUST be
read, after path conversion, as a cookie jar of LF-terminated records
that are either `Set-Cookie:` header lines or Netscape records of
seven TAB-separated fields domain, subdomain flag, path, secure flag,
expiry seconds, name and value, an optional `#HttpOnly_` prefix on the
domain admitted and other `#` lines and blank lines ignored, with an
empty value selecting an empty in-memory jar, cookies sent only to
matching domain and path, and `http.saveCookies` with a nonempty file
writing the jar back in Netscape form when the operation ends.

**REQ-carrier-http-user-agent** (behavior): Compatibility translation MUST send
`GIT_HTTP_USER_AGENT`, otherwise the URL-matched `http.userAgent`,
otherwise the library's own agent string as the User-Agent header,
without changing the protocol's agent capability.

**REQ-carrier-http-post-buffer** (behavior): Compatibility translation MUST take the post
buffer size from the URL-matched `http.postBuffer`, default 1048320,
raising a value below 65520 to 65520 and a negative value likewise
with a notice, sending a service request body no larger than it with
a Content-Length and a larger body with chunked transfer framing.

**REQ-carrier-http-low-speed** (behavior): When both the limit, from
`GIT_HTTP_LOW_SPEED_LIMIT` or the URL-matched `http.lowSpeedLimit`, and
the time, from `GIT_HTTP_LOW_SPEED_TIME` or `http.lowSpeedTime`, are
positive, a transfer below that many bytes per second for that many
seconds MUST end as carrier failure naming both.

**REQ-carrier-http-keepalive** (behavior): Compatibility translation MUST enable TCP
keepalive and supply `GIT_TCP_KEEPIDLE`, `GIT_TCP_KEEPINTVL` and
`GIT_TCP_KEEPCNT`, otherwise the URL-matched `http.keepAliveIdle`,
`http.keepAliveInterval` and `http.keepAliveCount`, as the idle, probe
interval and probe count in seconds and probes when nonnegative,
leaving the platform's defaults otherwise.

**REQ-carrier-http-rate-limit** (behavior): A 429 response to a GET MUST be
retried at most `GIT_HTTP_MAX_RETRIES`, otherwise `http.maxRetries`,
default 0, times after a cancellable wait of the response's positive
Retry-After seconds, otherwise `GIT_HTTP_RETRY_AFTER` or
`http.retryAfter`, default 0, failing without waiting as carrier
failure when the wait exceeds `GIT_HTTP_MAX_RETRY_TIME` or
`http.maxRetryTime`, default 300, or the retries are exhausted, and a
429 to a service POST failing at once with the status and any
Retry-After value as data.

**REQ-carrier-http-concurrency** (behavior): Compatibility translation MUST take the
request concurrency from `GIT_HTTP_MAX_REQUESTS`, otherwise the
URL-matched `http.maxRequests`, default 5 and a value below 1 as 5,
and the kept-connection count from `http.minSessions`, default 1 and a
value above 1 as 1, supplying them to the static repository walker
and the client's connection reuse respectively.

**REQ-carrier-http-proactive-auth** (behavior): Compatibility translation MUST take
proactive authentication from the URL-matched `http.proactiveAuth`,
none the default, basic asking the credential sources for a user name
and password sent as Basic, and auto letting a source choose the
scheme, an unknown value selecting none with a notice, attaching the
credential to the first request before any challenge unless
`http.emptyAuth` is true, under the credential contract's cleartext
and destination rules.

**REQ-carrier-http-delegation** (behavior): Compatibility translation MUST take the
URL-matched `http.delegation` as none, policy or always for GSSAPI
delegation during Negotiate authentication, with an unknown value
selecting the client's default with a notice.

**REQ-carrier-http-resolve** (behavior): Compatibility translation MUST apply each
URL-matched `http.curloptResolve` entry in order: `[+]host:port:addr`
with one or more comma-separated addresses pins that host and port to
those addresses, `-host:port` removes earlier pins for that pair, an
empty value removes every pin, the `+` marker is accepted without
effect, and a malformed entry is refused as invalid configuration.

**REQ-carrier-address-family** (behavior): Every network carrier MUST take
a typed address-family selection (`all` by default, `ipv4` or `ipv6`)
and resolve and connect only within it: Git TCP and in-process SSH
resolve hosts in that family alone, the HTTP and FTP clients dial only
that family, program-form SSH passes the variant's IPv4 or IPv6
subprocess argument to the `ssh`, `plink`, `putty` and `tortoiseplink`
variants and fails the `simple` variant as carrier failure before
invoking it, and a remote helper receives the `family` option as
REQ-carrier-helper-options-extended says, required under
REQ-carrier-helper-option-required when the family is not `all`.

> Native Git reads `GIT_TCP_KEEPIDLE`, `GIT_TCP_KEEPINTVL` and
> `GIT_TCP_KEEPCNT` rather than `GIT_HTTP_KEEPALIVE_IDLE`,
> `GIT_HTTP_KEEPALIVE_INTERVAL` and `GIT_HTTP_KEEPALIVE_COUNT`; the
> executable behavior of the pinned Git oracle governs here. Deliberate
> differences: an extra header with CR, LF or NUL and a malformed resolve
> entry are refused before contact rather than passed through to an
> underlying HTTP client library; `sslv2` and `sslv3` always fail before
> contact rather than varying with the HTTP client build; HTTP/2 over
> cleartext is not attempted; an encrypted key without the
> password-protected setting fails rather than prompting; a helper that
> cannot honour a requested family fails the operation where native Git
> warns and continues. The TLS backend keys produce notices because this
> library, like native Git built without runtime TLS-backend switching,
> uses a single TLS implementation.

## SSH

**REQ-carrier-ssh-forms** (structural): SSH MUST be offered both as an
in-process SSH connection using caller-supplied authentication and
host-key verification and as an explicitly selected SSH program under
supplied program permission.

**REQ-carrier-ssh-host-key** (invariant): The in-process SSH carrier MUST
obtain the caller's host-key acceptance before opening the Git
service, with no implicit accept-any-host default.

**REQ-carrier-ssh-command** (wire): An SSH service request MUST execute
the caller-selected service program followed by one single-quoted
path argument, representing each embedded single quote or exclamation
mark by closing the quote, a backslash-escaped copy of that character,
and reopening the quote, so path bytes cannot add a shell command.

**REQ-carrier-service-program** (structural): SSH carriers MUST take the
remote service program as a resolved value, defaulting to
`git-upload-pack`, `git-receive-pack` or `git-upload-archive` for the
selected service, with remote archive's service-program option governed
by [archive](archive.md).

**REQ-carrier-service-settings** (behavior): Compatibility translation MUST
resolve an explicit typed remote service-program option ahead of the
corresponding `remote.<name>.uploadpack` or `remote.<name>.receivepack`
setting, otherwise using the service's default program, and pass it as a
typed value rather than having the carrier read configuration.

**REQ-carrier-ssh-version** (wire): SSH version offers MUST travel as the
colon-separated `GIT_PROTOCOL` environment request, with a server
that declines that environment falling back to its advertised version.

**REQ-carrier-ssh-stream** (behavior): SSH MUST expose service stdin and
stdout as a continuous conversation and stderr as program-message
events, preserving an unsuccessful SSH or service exit as carrier
failure rather than interpreting stderr as protocol bytes.

**REQ-carrier-ssh-option** (behavior): The program-form SSH carrier MUST
refuse a resolved host, explicit port or repository argument beginning
with `-` as carrier failure before invoking any program, for both
URL and scp-like syntax.

**REQ-carrier-ssh-permission** (behavior): A program-form SSH selection
MUST apply the program-permission contract, failing with program
refused when permission is withheld, naming the program and SSH role.

**REQ-carrier-ssh-settings** (behavior): Like-git translation MUST choose
`GIT_SSH_COMMAND` before `core.sshCommand`, otherwise `GIT_SSH` before
`ssh`, and `GIT_SSH_VARIANT` before `ssh.variant`, passing the resolved
command, environment and variant as typed values to the carrier.

**REQ-carrier-ssh-variant** (wire): When invoking an external SSH program
from typed connection options (host, optional user, optional numeric
port, address family and protocol-version environment), subprocess
argument construction MUST follow native Git's selected `ssh`, `plink`,
`putty`, `tortoiseplink` or `simple` variant conventions — passing `-p <port>`
for `ssh` and `-P <port>` for `plink`/`putty`/`tortoiseplink`, `-batch` for
`tortoiseplink`, `-4` or `-6` for IPv4/IPv6 on all variants except `simple`,
and `-o SendEnv=GIT_PROTOCOL` for `ssh` when offering a positive protocol
version — failing with carrier failure before invocation for any typed option
the selected variant cannot carry (`port` or `-4`/`-6` on `simple`).

> In-process SSH uses an embedded SSH client implementation; program SSH permits
> the user's installed SSH configuration, jump hosts and hardware-key
> support. Neither form changes the Git protocol. Program execution is
> permission-checked even for an auto-variant detection invocation.

## Git TCP, local paths and extensions

**REQ-carrier-git-tcp** (wire): The git carrier MUST open a plain TCP
stream to the parsed host and port, defaulting to 9418, without
claiming encryption or authentication.

**REQ-carrier-git-request** (wire): The initial git TCP packet MUST contain
`git-upload-pack SP path NUL`, `git-receive-pack SP path NUL` or
`git-upload-archive SP path NUL`,
then `host=hostname[:port] NUL`, then, when extra parameters exist,
an additional NUL and one NUL-terminated `key[=value]` per parameter,
including `version=1` or `version=2` when offered for pack services,
with archive's version extras selected under REQ-remote-archive-version.

**REQ-carrier-git-service** (behavior): After sending the service request,
the git TCP carrier MUST expose the same connection as a continuous
conversation beginning with the peer's advertisement for pack services
or the argument exchange for [remote archive](archive.md).

**REQ-carrier-git-proxy** (behavior): Like-git translation for a git URL
MUST select a proxy command from `GIT_PROXY_COMMAND`, otherwise the
first `core.gitProxy` entry read whose value has no ` for ` suffix or
whose suffix after ` for ` equals the host or is a dot-bounded suffix
of it, with the command `none` and an empty command meaning no proxy,
and a selected command run under program permission with the host and
port as its two arguments, refusing a host or port beginning `-` as
carrier failure before invocation, its stdin and stdout carrying the
same service request and continuous conversation as the TCP stream.

**REQ-carrier-local** (behavior): A local-path or file-URL remote MUST be
opened with the library without running a Git service program, either
directly as a local peer over object and reference store capabilities
using in-process object-graph walks without pkt-line wire serialization,
or connected through the in-process wire carrier when wire-level protocol
serving (upload-pack, receive-pack, or upload-archive) is requested.

**REQ-carrier-local-namespace** (behavior): Like-git opening of a local
remote MUST serve it through the namespace translation of
REQ-upload-pack-namespace when the supplied host environment carries a nonempty
`GIT_NAMESPACE`, as a local upload-pack or receive-pack inherits it,
with an invalid namespace failing as invalid serving policy before the
listing.

**REQ-carrier-local-trust** (behavior): Opening a local remote MUST apply
the supplied trust rule before reading its repository
configuration, including the like-git ownership check even when the
remote's path was supplied exactly.

**REQ-carrier-local-programs** (invariant): Settings in the remote
repository's own configuration that name programs MUST NOT cause
program execution while serving that local remote.

**REQ-carrier-in-process** (structural): The in-process wire carrier MUST
connect client and server operations (upload-pack, receive-pack, and
upload-archive) with every protocol feature and
both conversation kinds available, preserving framing, bounds and
cancellation over pkt-line streams, while the local peer satisfies the
peer contract directly over object and reference store capabilities
without pkt-line wire serialization.

**REQ-carrier-extension** (behavior): A caller-supplied carrier MUST be
selectable for any scheme or explicit `<name>::<address>` form, with
the address after `::` passed intact and the result subject to the
same conversation contract.

**REQ-carrier-like-git-set** (structural): The like-git carrier set MUST
map http and https URLs to the HTTP carrier with static fallback,
ftp and ftps to the [static FTP carrier](static.md), ssh URLs and
scp-like addresses to SSH, git URLs to Git TCP, and local and file URLs
to the local peer/carrier, ext and fd to their carriers below, selecting
the program-form remote-helper carrier
for `<name>::<address>` or a scheme without a built-in carrier unless
the caller supplied a carrier for that name or scheme.

**REQ-carrier-no-helper-spawn** (invariant): Selecting a custom carrier
function MUST NOT search for or run a remote helper as an implicit
fallback when that function declines or fails.

> Local and caller-supplied carriers work without Git installed or
> permission to launch programs. The like-git set additionally offers
> installed helper programs under the same explicit permission rule as
> program SSH. Choosing an isolated host profile never grants permission.
> The in-library equivalent of remote-http and remote-https is the
> HTTP carrier with [static fallback](static.md). Static HTTP, FTP,
> FTPS and WebDAV are library compositions over remote file trees.

## Remote-helper programs

**REQ-carrier-helper-permission** (behavior): Before starting a remote
helper, the program carrier MUST apply URL policy for an indirect
address, scheme allow policy for the helper name, and program
permission, failing with their stated error kinds when refused and
identifying the program and remote-helper role for program refused.

**REQ-carrier-ext-fd-selection** (behavior): Selecting ext or fd MUST apply
scheme allow policy before opening the carrier, permitting an explicit
allow rule and retaining ext's default never rule.

**REQ-carrier-helper-invoke** (wire): Helper invocation MUST pass two
separate arguments without shell evaluation: the configured remote's
name, or the original URL when no configured name exists, followed by
the intact address after `::` for an explicit helper or the full URL
for a scheme-selected helper.

**REQ-carrier-helper-inputs** (structural): Helper execution MUST take its
resolved executable search path, environment, remote name and optional
Git directory as values, setting GIT_DIR only to that supplied local
directory; a protocol version offer reaches git's helpers only as the
`protocol.version` configuration they read, never through GIT_PROTOCOL.

**REQ-carrier-helper-lines** (wire): Helper control records MUST consist of
LF-terminated lines without NUL, with a lone LF as the blank line,
distinct from pkt-line flush and from ordinary EOF.

**REQ-carrier-helper-capabilities** (wire): A helper exchange MUST begin by
sending `capabilities LF` and reading one capability per line through
a blank line, with an optional leading `*` marking a mandatory
capability and a space separating a capability name from its value.

**REQ-carrier-helper-capability-read** (behavior): Capability reading MUST
recognise connect, stateless-connect, fetch, push, import, export,
bidi-import, signed-tags, check-connectivity, no-private-update, get,
option, object-format, import-marks, export-marks and repeated
`refspec SP mapping` records, retaining
unknown optional records without selecting them and failing with
carrier failure for an unknown or unsupported mandatory capability.

**REQ-carrier-helper-selection** (behavior): Opening a helper conversation
MUST prefer an advertised connect, otherwise use stateless-connect for
version-2 upload-pack or [archive](archive.md) when advertised,
returning control on fallback or absent conversation support to
[helpers](helpers.md) for fetch or push transfer selection, with archive
instead failing as carrier failure when no connection is available.

**REQ-carrier-helper-connect** (wire): The connect command MUST be
`connect SP git-upload-pack LF` or
`connect SP git-receive-pack LF` or
`connect SP git-upload-archive LF`, answered by a blank line for success
or `fallback LF` for an unavailable conversation.

**REQ-carrier-helper-handoff** (invariant): After a successful connect
reply's LF, all following stdout and stdin bytes MUST belong solely
to the continuous conversation, starting with the advertisement for
pack services or [archive](archive.md)'s argument exchange,
preserving any prefetched bytes and inserting no helper control lines.

**REQ-carrier-helper-stateless** (wire): A stateless upload-pack connection
MUST begin with `stateless-connect SP git-upload-pack LF` and the same
reply forms as connect, followed on success by the v2 advertisement
ending in flush, then request/response rounds whose requests end in
flush and whose responses end in flush followed by response-end, with
the archive service handoff instead following REQ-remote-archive-helper-connect.

**REQ-carrier-helper-rounds** (invariant): A stateless helper conversation
MUST preserve each response-end as a round boundary without assuming
state survives between requests or including that boundary in pack
bytes.

**REQ-carrier-helper-list** (wire): Helper listing MUST send `list LF` for
fetch or import, or `list SP for-push LF` for push when push is
advertised, using `list LF` for export-only helpers as Git does,
reading records through a blank line.

**REQ-carrier-helper-list-records** (wire): A list reader MUST accept
`value SP name [SP attributes] LF`, where value is a full hexadecimal
id, `@target` for a symbolic reference or `?` for an unknown value,
retaining the unchanged attribute as data and ignoring unknown
attributes without treating an unknown value as an id.

**REQ-carrier-helper-format** (wire): After an advertised object-format
capability and an accepted `option SP object-format SP true LF`,
listing MUST recognise `:object-format SP sha1 LF` or
`:object-format SP sha256 LF` before interpreting the following ids,
defaulting to sha1 when absent and ignoring unknown colon-key records.

**REQ-carrier-helper-format-error** (behavior): A helper list with an
unknown format or a known format differing from the supplied receiving
format MUST fail with carrier failure for the unknown name or format
mismatch for the known difference, carrying both formats for mismatch.

**REQ-carrier-helper-refspec** (wire): Helper refspec capability records
MUST retain their ordered source-to-private-name mappings, with the
first matching mapping applying and absent mappings denoting `*:*`,
without changing any local reference merely by parsing them.

**REQ-carrier-helper-fetch** (wire): A helper fetch batch MUST encode one
or more `fetch SP oid SP name LF` records naming ids and names from
the helper's listing, using a null id for `?` and the target name for
a symbolic tip, then a blank line, only when fetch is advertised.

**REQ-carrier-helper-fetch-reply** (wire): A fetch reply MUST end with a
blank line, optionally preceded by `lock SP path LF` records naming
absolute `.keep` paths in the supplied object directory's pack/,
and `connectivity-ok LF` when check-connectivity was requested,
returned as data rather than instructions to open or delete a file.

**REQ-carrier-helper-push** (wire): A helper push batch MUST encode one or
more `push SP [+]source:destination LF` records, with `+` requesting
force and an empty source requesting deletion, then a blank line,
only when push is advertised.

**REQ-carrier-helper-push-reply** (wire): A push reply MUST contain
one or more
`ok SP destination [SP message] LF` or
`error SP destination [SP message] LF` per requested destination, each
followed by zero or more `option SP name [SP value] LF` records, the
name one of `refname`, `old-oid`, `new-oid` and `forced-update`, bound
to it as REQ-protocol-report-v2 binds them, then a blank line, decoding a
double-quoted message with Git's C-style string escapes and preserving
it as result data.

**REQ-carrier-helper-message-quoting** (wire): A quoted helper message MUST
use enclosing double quotes and escapes `\a`, `\b`, `\t`, `\n`, `\v`,
`\f`, `\r`, `\\`, `\"` or three octal digits for one byte, with a
writer quoting messages containing LF and emitting no literal LF
inside the quoted field.

**REQ-carrier-helper-options** (wire): A helper option exchange MUST send
`option SP name SP value LF` only after option was advertised, before
the command it affects, with these supported names and value forms:
- verbosity: a signed decimal integer, with 1 the ordinary level;
- progress, followtags, dry-run and atomic: `true` or `false`;
- depth: a positive decimal integer, git's unshallow being the
  infinite depth 2147483647;
- pushcert: `true`, `false` or `if-asked`;
- object-format: `true`, requesting format records, not naming a hash.

**REQ-carrier-helper-options-extended** (wire): Option codecs MUST also
support deepen-relative, check-connectivity, cloning, update-shallow,
from-promisor, no-dependents, refetch and force as `true` or `false`,
deepen-since as a decimal timestamp, repeated deepen-not as revision
strings, servpath as a path, repeated push-option as values excluding
decoded NUL and LF, cas as `ref:expected-oid`, filter as an
object-filter spelling and family as ipv4 or ipv6, enclosing every
non-boolean value (including the options in REQ-carrier-helper-options) in
double quotes with REQ-carrier-helper-message-quoting's escape sequences
whenever it contains control bytes (`0x00`–`0x1f`, `0x7f`), `"`, `\` or
non-ASCII bytes (`0x80`–`0xff`, when non-ASCII path quoting is active) and
emitting printable ASCII values without `"` or `\` unquoted.

**REQ-carrier-helper-option-reply** (wire): An option reply MUST be exactly
one `ok LF`, `unsupported LF` or `error [SP message] LF` line, returned
as accepted, unsupported or invalid-with-message data respectively,
without a following blank-line terminator.

**REQ-carrier-helper-option-required** (behavior): A command whose requested
semantics require a helper option MUST fail with carrier failure
before that command is sent if the option was not accepted, rather
than silently drop depth, dry-run, signing or atomicity requirements.

**REQ-carrier-helper-command-seam** (structural): Fetch and push helper
command encoders and reply decoders MUST be available as wire-only
operations to a composing operation, distinct from opening a carrier
conversation, without executing a transfer or changing a repository.

**REQ-carrier-helper-stream-selection** (behavior): Selecting import,
export or their fast-import modifiers MUST dispatch to
[helpers](helpers.md), leaving their object and reference effects
outside the carrier codec.

**REQ-carrier-helper-bounds** (invariant): Helper control reads MUST remain
within explicit caller-supplied line-byte, record-count, total-byte and
idle bounds, with stderr also charged to total bytes and idle demand
limits, and bound exhaustion or malformed, unexpected or prematurely
ended control input reported as carrier failure carrying the phase
and offending field or bound.

**REQ-carrier-helper-events** (behavior): Helper stderr MUST be delivered
as program-message events, with a failed start or nonzero process exit
reported as carrier failure, never inferred to be a protocol response
from its message text.

**REQ-carrier-helper-close** (behavior): Closing a helper still in control
mode MUST send a blank line when its input remains usable, then close
and join its owned process activity under cancellation and bounds,
without sending that line after a successful conversation handoff.

**REQ-carrier-helper-codec-endings** (behavior): A helper wire-only operation
MUST yield the encoded bytes or decoded records exactly when its
values and input satisfy the selected grammar and bounds, or fail
with carrier failure, format mismatch, cancelled or its supplied
stream's failure for their stated causes, with invalid supplied
records refused before cancellation or output.

> Command transfers compose these codecs in [helpers](helpers.md).
> They do not yield a protocol conversation. A well-formed helper error
> report is result data at this seam, not proof of process failure.
> Once connected, depth and atomicity use the native protocol rather
> than helper option lines.

## External commands and supplied descriptors

**REQ-carrier-ext-command** (wire): An ext address MUST split the bytes
after `ext::` at unescaped ASCII spaces into command and arguments,
decode `% ` to space, `%%` to percent, `%s` to upload-pack,
upload-archive or receive-pack and `%S` to git-upload-pack,
git-upload-archive or git-receive-pack, with
quotes and backslashes literal rather than shell syntax, and an
unknown or incomplete percent escape refused as carrier failure,
consuming one separator at a time so interior consecutive spaces yield
empty arguments but a single trailing space adds no empty argument.

**REQ-carrier-ext-request** (wire): An argument beginning `%G` MUST be
removed from the argument list and its expanded remainder used as
repository path in an initial pkt-line containing
`service SP path NUL`, with service git-upload-pack, git-upload-archive
or git-receive-pack, adding `host=vhost NUL` when an argument
beginning `%V` supplies vhost, also removed from the argument list;
without `%G` no service request is emitted, and repeated `%G` or `%V`
uses the last value as Git does, with no version parameter.

> The upload-archive `%S` service selection carries the separate
> [remote archive exchange](archive.md), not an upload-pack fetch.

**REQ-carrier-ext-position** (behavior): A `%G` or `%V` escape not at an
argument's beginning MUST fail as carrier failure before execution.

**REQ-carrier-ext-program** (behavior): Ext MUST invoke the expanded
argument vector under REQ-carrier-helper-permission, set GIT_EXT_SERVICE
to the long service name and GIT_EXT_SERVICE_NOPREFIX to the short
name, omit GIT_PROTOCOL from the child environment, and expose the
program's stdin/stdout as a continuous conversation using protocol v0
for upload-pack and receive-pack, with stderr events and exit handling
as for program SSH.

**REQ-carrier-fd-address** (wire): Like-git descriptor translation MUST
accept `fd::in[,out][/label]`, parsing each number in the C locale as a
base-10 unsigned integer (allowing leading ASCII whitespace and an optional
`+` or `-` sign) truncated to a signed 32-bit integer, requiring at least one
ASCII digit and then comma, slash or end after `in` and slash or end after
`out`, one number denoting a bidirectional descriptor and two inbound then
outbound, ignoring the slash suffix and failing unavailable descriptors as
carrier failure.

**REQ-carrier-fd-streams** (structural): The fd carrier MUST take a
caller-supplied read stream and write stream, with descriptor-number
resolution confined to compatibility translation, send no service handshake
or version offer and run no helper program, using protocol v0 for
upload-pack and receive-pack and retaining scheme and URL policy.

**REQ-carrier-fd-ownership** (behavior): Opening fd MUST own only the
conversation resources explicitly transferred or duplicated for it,
leave borrowed caller streams open on release, and preserve ordinary
carrier bounds, cancellation and half-close semantics.

## Bundles

**REQ-carrier-bundle-codec-seam** (structural, refines REQ-architecture-codecs):
Bundle header parsing and writing MUST be directly callable over byte
streams and explicit header values without requiring an open repository
or object store.

**REQ-carrier-bundle-operations** (structural): A bundle remote MUST offer
header listing and fetching its pack, plus a separate writing
operation yielding a forward-only output stream, with push to an
existing bundle refused as carrier failure.

**REQ-carrier-bundle-signature** (wire): A bundle MUST begin with exactly
`# v2 git bundle LF` or `# v3 git bundle LF`, followed by header
records and one empty LF line immediately before its pack.

**REQ-carrier-bundle-v2** (wire): Version-2 bundles MUST use sha1 and
contain no capability records.

**REQ-carrier-bundle-v3** (wire): Version-3 capability records MUST use
`@key[=value] LF`, with key made of ASCII letters, digits or hyphen,
and value excluding NUL and LF, accepted anywhere among header
records and emitted before prerequisites and references by writers.

**REQ-carrier-bundle-format** (wire): A bundle's `@object-format=sha1` or
`@object-format=sha256` MUST select the format of subsequent header
ids, starting from sha1, with the last declaration determining the
bundle's resulting format and pack hash format.

**REQ-carrier-bundle-capability** (behavior): An unknown bundle capability
or unknown object-format name MUST fail with invalid bundle before
the pack is passed to receipt.

**REQ-carrier-bundle-format-mismatch** (behavior): A bundle operation using
a store MUST fail with format mismatch when the bundle's resulting
format or any supplied or parsed header id disagrees with that store's
format, including a version-2 bundle written from a sha256 store,
before yielding its pack for receipt or writing output.

**REQ-carrier-bundle-trim** (wire): A bundle reader MUST trim trailing
space, tab, CR and LF bytes from each header record after the exact
signature, before interpreting the record, leaving the terminating
empty LF line and pack bytes outside that trimming.

**REQ-carrier-bundle-filter** (wire): `@filter=<filter-spec>` MUST preserve
the declared filter beside the pack stream as promised-object data,
without treating omitted filtered objects as complete ordinary history.

**REQ-carrier-bundle-prerequisites** (wire): Prerequisite records MUST use
`-oid [SP comment] LF`, with the optional comment ignored for identity
and no NUL or LF inside it, accepted among header records and emitted
before reference records by writers.

**REQ-carrier-bundle-refs** (wire): Reference records MUST be
`oid SP name LF`, preserving the name as a bundle head label rather
than requiring it to be a stored reference name.

**REQ-carrier-bundle-pack** (wire): A bundle MUST contain exactly one pack
after the blank line, under the header's format, admitting external
delta bases reachable from its prerequisites.

**REQ-carrier-bundle-list** (behavior): Successful bundle listing MUST
return version, format, filter, prerequisites and named heads after
reading only its complete header, without claiming to verify the pack.

**REQ-carrier-bundle-fetch** (behavior): A bundle fetch MUST establish that
its prerequisites and their required reachable history are held by the
receiver before yielding the pack for receipt, failing with bundle
prerequisite missing and the missing ids otherwise.

**REQ-carrier-bundle-no-shallow** (invariant): Bundle prerequisites MUST
NOT be interpreted as a shallow boundary that excuses missing parents.

**REQ-carrier-bundle-write** (behavior): Successful bundle writing MUST
deliver the requested version, supplied prerequisites and named heads,
any required v3 capability records and the supplied valid pack,
reporting completion only after its trailer has been delivered.

**REQ-carrier-bundle-write-format** (behavior): Writing a sha256 or filtered
bundle as version 2 MUST fail before output, with format mismatch for
sha256, otherwise invalid bundle for a filter.

**REQ-carrier-bundle-bounds** (invariant): Bundle header reads MUST remain
within caller-supplied line, record-count and total byte limits,
reporting their exhaustion as carrier failure rather than reading
unboundedly for a missing LF.

> A bundle can label a head `main` or `HEAD`; the label is not a
> request to create that stored reference. Mapping heads belongs above
> the carrier. Writers take a pack and header values; choosing their
> history, checking connectivity and publishing are separate operations.
> Publishing a bundle file is a file-tree publication, not an implicit
> effect of yielding its bytes.

## Server adapters

**REQ-carrier-host** (structural): Server adapters MUST take an already
routed and authenticated host request and selected server function, or
a host function supplying those decisions after bounded request
decoding, without listening, choosing repository authority or
authenticating the client themselves.

### Git TCP serving

**REQ-carrier-git-adapter** (structural): The Git TCP adapter MUST take an
accepted conversation, peer metadata, host routing and authorization,
resolved daemon options, service functions and serving inputs, finite
request and carrier bounds, cancellation and events, decode one service
request and dispatch only the host-selected repository and authority
to upload-pack, receive-pack or upload-archive on that same stream.

**REQ-carrier-git-adapter-request** (wire): Request decoding MUST consume
one pkt-line under REQ-protocol-packet-length and REQ-protocol-packet-invalid with
`service SP path NUL host=hostname[:port] NUL`, optionally one further
NUL followed by NUL-terminated `key[=value]` extras in order, accepting
a legacy service/path packet without the NUL suffix and an optional LF
on its service/path portion, and rejecting control packets, unknown
service or malformed fields as carrier failure before repository
access, with an empty or aliased path admitted to decoding and refused
under REQ-carrier-git-adapter-refuse,
wrapping packet decoding failures as carrier failure
with their decoder cause and without consuming following service bytes.

**REQ-carrier-git-adapter-host** (wire): Host decoding MUST accept `host=`
case-insensitively, separate a bracketed IPv6 host from an optional
port or split an unbracketed host at its last colon, sanitize both host and
port by scanning left-to-right while dropping directory separators and any `.`
occurring when the accumulated output is empty or already ends with `.` and
then stripping any remaining trailing `.` bytes, lowercase the sanitized host,
and supply empty host and port when absent, without treating the host as proof
of authentication.

**REQ-carrier-git-adapter-extras** (wire): The adapter MUST pass nonempty
NUL-separated extras after the extra separator as service parameters,
equivalent to their colon-joined GIT_PROTOCOL value, applying
REQ-protocol-version-open and REQ-protocol-extra-unknown to pack services and
accepting but ignoring them for upload-archive.

**REQ-carrier-git-adapter-path** (behavior): Like-git path translation MUST
reject a path not beginning `/` or `~`, a doubled separator or a `.` or
`..` component before repository lookup, then apply enabled user-path
translation first, otherwise interpolated-path when a host attribute
was supplied, otherwise base-path prefixing, otherwise the original
path, requiring an absolute requested path for interpolation or
base-path and retaining the caller's confined repository opener.

**REQ-carrier-git-adapter-user-path** (behavior): Daemon path options MUST
disable tilde paths by default, enable them when user-path expansion is
configured using supplied home-directory resolution outside strict-path
mode, and when a user-path subdirectory suffix is supplied insert that
suffix between the user component and remaining path, refusing missing
user resolution rather than reading an ambient account database.

**REQ-carrier-git-adapter-interpolation** (wire): Interpolated paths MUST
expand %% to percent, %H to the sanitized lowercase requested host,
%CH to its sanitized canonical hostname, %IP to its resolved IP, %P to
its sanitized requested port and %D to the original requested path,
using a supplied bounded hostname resolver with empty results on lookup
failure and no reverse lookup of the connection peer substituted for
the requested host, preserving unknown percent forms literally.

**REQ-carrier-git-adapter-path-list** (behavior): Repository selection MUST
test translated paths with Git's optional suffix order `/.git`, empty,
`.git/.git`, `.git`, permitting gitfiles and trimming trailing slashes
outside strict-path mode, with strict-path mode allowing only exact
supplied directory-allowlist matches and no suffix or tilde expansion;
nonstrict directory-allowlist entries admit themselves and
component-boundary descendants, and an absent allowlist permits all
translated paths subject to host authority, with relaxed base-path
fallback retrying the original path after failed base-path lookup and
applying the same directory-allowlist checks, comparing the selected
path spelling after suffix selection rather than canonicalizing aliases
for that allowlist comparison.

**REQ-carrier-git-adapter-export** (behavior): Service admission MUST require
`git-daemon-export-ok` in the selected repository unless the typed
export-all option is enabled, without either export-all or the marker
bypassing host authority, path admission, trust on opening or service
enablement.

**REQ-carrier-git-adapter-services** (behavior): Daemon service policy MUST
default `upload-pack` enabled, `upload-archive` and `receive-pack`
disabled, and configuration overrides allowed for all three, apply the
caller's typed per-service enablement and override-allowance settings
for those service names, then consult `daemon.uploadpack`,
`daemon.uploadarch` or `daemon.receivepack` only when overrides are
allowed for that service, refusing a disabled non-overridable service
before repository lookup and other disabled services after path, export
and permitted configuration checks.

**REQ-carrier-git-adapter-options** (behavior): Daemon adapter preflight MUST
reject unknown service names, malformed limits, negative timeouts, an
unavailable base-path directory or strict-path mode with an empty
directory allowlist as carrier failure, retain the defaults above for
omitted typed options, and take configuration, user homes, DNS, time and
program inputs only from supplied host environment or resolved host values,
with no process-wide current directory changes.

**REQ-carrier-git-adapter-hook** (behavior): A configured access-hook program
MUST run only after path, export and service admission under program
permission, through the shell with the admitted repository directory
as its working directory, receiving arguments in order: short service
name,
validated repository path, requested sanitized host, canonical host,
resolved IP and requested port, empty strings for absent fields, with
empty stdin closed at start, bounded captured stdout and no stderr
forwarded to the peer, accepting exit zero and otherwise denying with
the first stdout line after leading-whitespace removal or
`service rejected` when empty, preserving execution failures as data.

**REQ-carrier-git-adapter-connections** (behavior): Daemon connection
admission MUST apply the typed max-connections cap through caller-owned
shared admission state, defaulting to 32 when enabled and treating zero
or a negative cap as removing only this daemon connection cap, counting
accepted connections until release; at the cap it requests host
cancellation of the newest connection from the first duplicated peer-IP
group, waits at most one second within supplied bounds and rechecks,
then closes the incoming connection without ERR if still full, never
cancelling an admitted service to make room.

**REQ-carrier-git-adapter-timeouts** (behavior): Daemon timeout options MUST
use a nonzero initial-request timeout for the initial request, otherwise
the serving timeout, and pass the serving timeout to upload-pack's
serving timeout, with zero or absent values adding no daemon-specific
timeout while retaining the independently supplied finite carrier and
serving bounds for every service and reporting timeout as carrier
failure without inventing a success reply.

**REQ-carrier-git-adapter-refuse** (wire): A writable daemon admission
refusal MUST send one pkt-line `ERR SP reason: SP requested-path`
without a trailing LF or flush, defaulting reason to
`access denied or repository not exported`, with the typed
informative-errors option instead exposing `no such repository`,
`repository not exported`, `service not enabled` or the admitted
access-hook denial line, with an empty or aliased path refused with the
`no such repository` reason after the check for a disabled
non-overridable service, then close, retaining the specific cause for
the host; malformed initial requests instead close without an invented
service response.

**REQ-carrier-git-adapter-endings** (behavior): The adapter MUST return the
selected service's complete result when admission and serving succeed,
or carrier failure for request, option, path, export, service, capacity
or timeout refusal, request denied for host or hook denial, program
refused, cancelled or a required opening or serving error, retaining
request, routed path, admission checks, byte counts and partial service
result, checking local options before initial cancellation and both
before reads, releasing the connection admission and all owned activity
on every ending under the service's own change guarantee.

> Git daemon is the wire and path-translation oracle, including legacy
> requests, bracketed hosts, version extras, export markers, service
> overrides, hook argv and refusal packets. Routing, account and DNS
> lookup and connection accounting remain host-supplied here; the
> adapter never listens or forks a daemon. Explicit finite bounds and
> confined opening remain stronger than native zero-timeout defaults.

### HTTP serving

**REQ-carrier-http-adapter** (wire): The HTTP adapter MUST mount pack-service
discovery at GET `<base>/info/refs?service=<service>` and one round at
POST `<base>/<service>`, using the matching advertisement, request and
result media types and the version-dependent prelude rules above, with
archive mounting governed by REQ-remote-archive-http-adapter.

> Remote archive's POST-only service and client discovery through
> upload-pack follow [archive](archive.md). Its service payload has no
> fetch advertisement, negotiation or version-2 command grammar.

**REQ-carrier-http-adapter-headers** (wire): The HTTP adapter MUST carry
Git-Protocol parameters into the service request and prevent caching
of smart advertisements and service results with Cache-Control
including no-cache, with static headers under REQ-carrier-http-static-cache.

**REQ-carrier-http-adapter-services** (behavior): Like-git HTTP service
enablement MUST read `http.uploadpack`, `http.receivepack` and
`http.uploadarchive` from the routed repository's configuration,
enabling upload-pack unless its key is false and the other two when
their key is true, disabling each whose key is false, and otherwise
enabling receive-pack and upload-archive exactly when the host supplies
a nonempty authenticated identity, the counterpart of REMOTE_USER,
passing that identity and the peer address as typed values to the serving function.

> Git's http-backend documentation calls upload-archive disabled by
> default; its service table gives it the authenticated-user default
> that receive-pack has, and the code is the oracle, as
> REQ-remote-archive-http-adapter already states for archive.

**REQ-carrier-http-adapter-refuse** (behavior): An HTTP adapter MUST reject
an unknown or disabled queried or POST service with status 403, an
unsupported method on a known route with 405 carrying Allow:
`GET, HEAD` for a GET route or `POST` for a service route, or with
400 when the request protocol precedes HTTP/1.1, both with the no-cache
headers, and an unsupported POST
request media type with 415, without invoking the server function,
dispatching service-less GET through REQ-carrier-http-static-routes and
returning 404 for an unknown path rather than refusing static service.

**REQ-carrier-http-static-inputs** (structural): Static HTTP serving MUST
take the host-admitted directory-backed repository export, current
reference view and namespace translation, object directory and local
pack inventory, confined file tree, getanyfile choice, supplied clock
and file metadata, finite request and output bounds, cancellation and
events (reporting capability unavailable when requested over a store
that exposes no physical loose/pack file tree), with host export
authority covering every byte of exposed packs, indexes, loose objects
and alternate files rather than inferred from a filtered upload-pack
view.

**REQ-carrier-http-static-routes** (wire): The adapter MUST serve GET of
HEAD, info/refs without a service query, objects/info/alternates,
objects/info/http-alternates, objects/info/packs, loose objects at
objects/xx/remainder with 40 or 64 lowercase hex digits in total, and
objects/pack/pack-<hex>.pack or .idx with 40 or 64 lowercase hex digits,
relative to the routed repository base, accepting HTTP HEAD on these
routes with the same headers and no response body.

**REQ-carrier-http-static-admission** (behavior): Static routes MUST apply
the typed getanyfile option (`http.getanyfile`, true by default in compatibility translation), returning
403 Forbidden with no-cache headers when false before reading or
generating their content, independently of smart service enablement,
with like-git repository export requiring git-daemon-export-ok unless
GIT_HTTP_EXPORT_ALL is supplied and unexported repositories returning
404, without either export setting overriding host authorization.

**REQ-carrier-http-static-refs** (wire): Service-less info/refs MUST generate
live text/plain records from the current exported reference view as
`<id>\t<refname>\n` for each reference and `<peeled-id>\t<refname>^{}\n`
immediately after an annotated tag's direct row, with
namespace prefixes stripped, no HEAD row and each tag's peel after
its direct row, omitting a reference whose direct target object cannot be
parsed and omitting only the `<peeled-id>\t<refname>^{}\n` row when tag
dereferencing fails,
retaining those omissions as notices rather than reading or rewriting
the stored info/refs file.

**REQ-carrier-http-static-head** (wire): HEAD MUST be generated as text/plain
from the selected reference view, writing `ref: ` and the resolved
symbolic target with namespace stripped and LF, or the full direct id
and LF for a detached HEAD, with an empty body for unresolved HEAD,
without serving a repository-recognition dummy as the real value.

**REQ-carrier-http-static-packs** (wire): Objects/info/packs MUST generate
text/plain; charset=utf-8 from the current local pack inventory as
`P SP basename LF` for each local pack and one final LF, excluding
alternate packs and not reading or rewriting the stored advertisement,
without promising an ordering beyond the supplied inventory's order.

**REQ-carrier-http-static-files** (wire): Raw static responses MUST return
the selected file bytes with text/plain for either alternate file,
application/x-git-loose-object for a loose object,
application/x-git-packed-objects for a pack and
application/x-git-packed-objects-toc for its index, with Content-Length
and Last-Modified from the same selected file instance, and generated
responses carrying their generated Content-Length.

**REQ-carrier-http-static-cache** (wire): Info/refs, info/packs, alternate
files and refusal replies MUST carry Expires:
`Fri, 01 Jan 1980 00:00:00 GMT`, Pragma: no-cache and Cache-Control:
`no-cache, max-age=0, must-revalidate`; successful loose, pack and index
responses instead carry Date from the supplied clock, Expires exactly
31536000 seconds later and Cache-Control: `public, max-age=31536000`,
with generated HEAD adding no adapter cache headers, as native does.

> Native answers a missing loose object with both the cache-forever and
> the no-cache headers; the refusal here carries the no-cache set only,
> a listed difference.

**REQ-carrier-http-static-endings** (behavior): Static serving MUST succeed
with its complete response when admission passes, required finite data
reads or generation and delivery succeed, bounds hold and cancellation
stays unraised, return a completed 403 or 404 refusal as response data
for disabled export or an absent file, or fail with carrier failure,
cancelled or a required reference,
source, file-tree or output error, retaining omissions, status and
emitted bytes, sending a generic 500 before output for internal failure
and terminating partial output after headers rather than substituting
a successful body, with invalid bounds checked before cancellation,
cancellation before reads and all owned streams closed on every ending.

**REQ-carrier-http-static-readonly** (invariant): Static serving MUST change
no repository state, generate no persistent advertisement and perform
no promisor fetch, retaining per-read consistency rather than claiming
a snapshot across separate HTTP requests.

> Static route and media-type conformance uses git http-backend with
> GIT_SMART_HTTP=0 clients. Info/refs, HEAD and info/packs are generated
> live, so stale on-disk advertisements do not govern these routes.
> Native HEAD omits the cache headers used for other mutable responses.
> Raw export exposes whole files, including unreachable packed objects;
> a host offering only a restricted upload-pack view does not thereby
> authorize that export. Internal failures retain their cause for the
> host rather than exposing storage details to the HTTP client.

### SSH serving

**REQ-carrier-ssh-adapter** (wire): The SSH adapter MUST parse only
`git-upload-pack`, `git-receive-pack` or `git-upload-archive`
followed by one Git-quoted path argument, dequoting escaped single
quotes and exclamation
marks without evaluating a shell, and reject additional commands or
arguments as carrier failure.

> The built-in SSH adapter accepts the default service names; a host
> offering another service program routes that name before calling its
> selected server function. Quoting writes `'a'\!'b'` for `a!b` and
> `'a'\''b'` for `a'b`, and the adapter recovers the original path.

**REQ-carrier-ssh-adapter-env** (behavior): An SSH adapter MUST deliver
accepted GIT_PROTOCOL parameters and its byte streams to the selected
server function, leaving environment acceptance to the host.

## Endings

**REQ-carrier-success** (behavior): Successful carrier opening MUST yield
the selected service's conversation, and successful byte demands the
requested bytes or a truthful end, with no changes to repository
objects or references caused by the carrier itself.

**REQ-carrier-outcomes** (behavior): A carrier operation that ends MUST
end in success, carrier failure, url refused, program refused,
untrusted, format mismatch, cancelled, or an error of the repository
opening it composes; bundle operations additionally admit invalid
bundle, bundle prerequisite missing, and failures from their
supplied file tree, source or pack stream, only for present causes.
Server adapters additionally admit request denied and errors of their
required serving, reference, source, file-tree or output operations.

**REQ-carrier-error-data** (behavior): Carrier failure MUST carry carrier
identity, conversation kind when known, phase, destination with URL
secrets removed, and underlying error or failed framing condition,
including HTTP status, exit status or exhausted bound when relevant.

**REQ-carrier-bundle-error-data** (behavior): Bundle errors MUST carry the
input position and offending header field, or missing prerequisite
ids, with format mismatch carrying both formats.

**REQ-carrier-invalid-first** (behavior): Locally detectable malformed
addresses, SSH option-lookalikes, invalid bundle output headers and
bundle output format mismatches MUST fail before cancellation or
contact, with their stated kind, format mismatch taking precedence
over invalid bundle when both apply.

**REQ-carrier-cancel** (behavior): A carrier operation whose inputs pass
those preflight checks, begun with its signal raised, MUST fail with
cancelled before policy callbacks, file opens or connections.

**REQ-carrier-live** (behavior): A carrier operation MUST succeed when
its inputs are valid, its carrier is supplied, URL and trust checks
accept, its scheme is enabled, any required program is permitted,
peer verification and authentication succeed, carrier framing and
bounds are met, composed operations satisfy their own success
conditions and cancellation remains unraised.

**REQ-carrier-bundle-live** (behavior): Bundle listing, fetch or writing
MUST succeed when its supplied header is valid for its format, limits
are met, its format and header ids match any supplied store,
prerequisites needed for fetch are held, supplied streams and source
calls succeed, and cancellation remains unraised.

> Opening a conversation is not successful completion of a fetch or
> push. An underlying ordinary EOF is delivered as an end; the protocol
> decides whether that end was premature. A connection error remains
> carrier failure even if it occurs inside a pkt-line.

## Conformance

**REQ-carrier-native** (wire): The supplied network carriers and adapters
MUST interoperate with native Git clients and services for the forms
defined here, with bundles readable by `git bundle verify` when its
receiver holds their prerequisites and represented history, except
for the explicitly listed differences below.

> The oracle matrix is fetch and push through git daemon, an SSH
> connection and git http-backend; local upload-pack with GIT_PROTOCOL;
> and bundle create, list-heads and verify for v2/v3 and prerequisites.
> Both conversation kinds are also exercised in-process. HTTP conformance cases
> include direct CGI advertisements, chunked and gzip requests,
> missing smart preludes and redirects with changed discovery suffixes.
>
> Deliberate differences are no implicit local service process,
> URL-policy approval for every indirect destination, explicit aggregate
> and idle bounds, and
> refusal to turn a redirected POST into a GET. Static HTTP, FTP and
> WebDAV follow [static transports](static.md). Program option-lookalike
> checks apply to port as well as host and path, including malformed
> port text that Git may leave attached to its host argument.
> Service POST result media types are checked here; Git's HTTP client
> does not check them. Unsupported HTTP methods return 405 with Allow on
> HTTP/1.1 and later protocols (including HTTP/2 and HTTP/3) and 400 only
> before HTTP/1.1, where CGI `http-backend` checks literally for `HTTP/1.1`.
> Bundle readers follow Git in accepting an
> omitted prerequisite comment, interspersed v3 capability records,
> repeated object-format declarations with the last winning, and
> trailing header-record whitespace. These are accepted reader forms,
> not stricter bundle-header divergences.
>
> Remote helpers include command transfers via [helpers](helpers.md).
> Ext is disabled by default, but admitted by explicit scheme policy;
> fd takes supplied streams and the like-git layer resolves descriptors.
> Required helper options are refused if unsupported; unexpected helper
> records fail instead of Git's warning-and-continue in some phases.
