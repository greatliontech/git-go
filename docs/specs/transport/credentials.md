# Credentials and server checks

Credentials are supplied values or functions. The library controls
where it sends them, independently of the source that answered.
Standard-library-only credential models, destination binding, secret-redacting
formatting, timed in-memory caching, `.git-credentials`/`netrc` byte codecs,
and `key=value` stream IPC live in Tier 1 (`credential`), while lockfile-backed
`.git-credentials` file persistence (`stores/credential/file`), subprocess
helper execution (`config/remote` over `host`), and SSH-agent signing
(`transport/ssh`) live in their respective storage, host/configuration, and SSH
carrier packages. [Carriers](carriers.md) controls connection, URL consent and redirect
framing. [Host environment, trust, and external program execution](../repository/host.md)
controls ambient inputs and permission to run programs. Server authentication remains
the host's, before either serving function is called.

## Terminology

**credential source** (term): a caller-supplied function told the
destination's scheme, host, effective port, path, optional username,
ordered authentication challenges and cancellation signal, returning
a credential, declining, or failing, with an associated outcome
function for the credential it supplies.

**credential** (term): a username with password or token, a complete
authorization scheme and value, a client certificate with its private
signing facility, or SSH signers, with optional expiry, refresh token,
ephemeral flag and multistage helper state. These are secret-bearing
values, not event or record data.

**outcome report** (term): approval or rejection reported to the
answering credential source for one authentication attempt, carrying
its destination and credential privately, not as a public event.

**server check** (term): the caller's verification of an SSH host key
for a destination, or TLS certificate verification for the destination
hostname against supplied roots and the selected verification policy.

**credential refused** (term): the error kind whose cause is a server
rejecting a credential presented for its destination, after any
permitted authentication continuation is exhausted.

**no credential** (term): the error kind whose cause is authentication
requiring a credential and all selected sources declining, or a helper
requesting quit before supplying a complete answer.

**cleartext refused** (term): the error kind whose cause is an attempt
to send a credential over an unencrypted carrier without the caller's
explicit permission for that destination.

**server unverified** (term): the error kind whose cause is an SSH
host key or TLS peer failing the supplied server check, or no required
verification being available without an explicit caller override.

**invalid credential** (term): the error kind whose cause is an
unrepresentable credential field, malformed helper input or output,
incomplete authorization pair, unknown credential kind, negative bound
or invalid credential-source option.

**credential source failed** (term): the error kind whose cause is
a source or outcome function failing to produce its declared answer,
a helper failing to start or complete, or exhaustion of a supplied
credential byte, record, retry or idle bound.

## Sources and destination binding

**REQ-credential-inputs** (structural): Credential operations MUST take the
destination, ordered sources, server check, cleartext permission,
the carrier's redirect mode (REQ-carrier-redirect-mode), finite retry, byte,
record and idle bounds, current time for expiry, cancellation and
optional event sink as values.

**REQ-credential-compose** (behavior): Source composition MUST try sources in
order until the first complete answer, stopping on a source failure
rather than treating it as a decline, with all declines yielding no
credential only when authentication is required.

**REQ-credential-origin** (invariant): Every supplied credential MUST be bound
to the destination's scheme, host and effective port as one value,
with omitted ports resolved to the scheme default and host comparison
using normalized exact host equality, never suffix or subdomain
matching, DNS aliases or a shared resolved address.

**REQ-credential-send-scope** (invariant): A credential MUST be sent only on
the binding's exact destination tuple, including authorization headers,
URL credentials, TLS client-certificate selection and SSH signers.

**REQ-credential-cleartext** (behavior): Sending a credential on an unencrypted
carrier MUST fail as cleartext refused before secret-bearing output
unless the caller explicitly allowed it for that destination, including
an HTTPS-to-HTTP redirect.

**REQ-credential-embedded** (behavior): URL user information MUST become a
credential candidate for that URL's destination under the same checks,
with user information removed from request URLs and diagnostics and
never inherited as credentials of a redirect target.

**REQ-credential-redirect** (behavior): An admitted redirect changing scheme,
host or effective port MUST discard inherited authentication material
and source continuation state before contact and consult sources anew
for any authentication at the new destination.

**REQ-credential-redirect-path** (behavior): A path-only redirect MUST retain
the destination binding while reapplying any path restriction of the
selected source, asking again when the credential is not valid for the
new path, after the carrier's URL-policy check.

**REQ-credential-http-single** (invariant, refines REQ-carrier-http-client): Each
exchange through the supplied HTTP client MUST apply destination-bound
credentials only after the library has resolved and checked that
exchange's URL.

**REQ-credential-http-owned-auth** (invariant): HTTP request construction MUST
remove inherited secret-bearing authorization and user information
before attaching the credential selected for the effective destination,
without allowing a reused request or connection's authentication state
to bypass destination binding.

> Redirect mode, discovery suffix preservation and POST replayability
> remain carrier rules. URL approval never authorizes credential
> forwarding. Program SSH receives destination-specific inputs and an
> explicit host-check policy; the invoked program's own configured
> authentication behavior is part of that caller-selected program.

## Authentication and outcome reporting

**REQ-credential-anonymous** (behavior): A service accepting an unauthenticated
request MUST complete without requiring a source to answer or reporting
no credential merely because the source list is empty.

**REQ-credential-http-challenge** (behavior): On an HTTP 401 requiring
authentication, the library MUST supply the response's ordered
WWW-Authenticate values to the selected sources and retry with a valid
answer only within the caller's retry bound and the carrier's body
replay constraints.

**REQ-credential-http-retry** (behavior): Rejection of an attempted credential
MUST report rejection to its source before a replacement attempt,
except that a declared multistage continuation receives its challenge
and state without an intervening erase, ending as credential refused
on a final rejection rather than a bound or dependency failure.

**REQ-credential-http-empty** (behavior): Explicit emptyAuth selection MUST
permit Git's unauthenticated-user negotiation attempt before helper
lookup, without representing an empty authentication attempt as a
credential approved by a source or bypassing cleartext permission for
any secret it later sends.

**REQ-credential-approve** (behavior): Successful authentication MUST report
approval once to the answering source, independently of a later Git
protocol or repository failure, while a transport error with no
authentication verdict reports neither approval nor rejection.

**REQ-credential-outcome-failure** (behavior): Failure of outcome reporting
MUST be retained as credential source failed with the established
authentication and transport outcomes, without replaying a successful
push or reclassifying accepted authentication as rejected.

**REQ-credential-expiry** (behavior): An expired password or authorization
value MUST be discarded before use, using the supplied current time
and Git's expiry comparison, with the source given the opportunity to
answer anew and an expired incomplete helper answer continuing helper
selection rather than counting as a credential.

## Git helper protocol

**REQ-credential-helper-selection** (behavior): Like-git assembly MUST select
`credential.helper` and matching `credential.<url>.helper` entries in Git's
configuration order, with an empty helper resetting the accumulated
list, applying Git's URL matching and username precedence before
`credential.useHttpPath` removes an HTTP path from helper requests,
producing typed credential-source options for the core credential engine.

**REQ-credential-helper-path** (behavior): Helper matching MUST preserve an
explicit URL username ahead of `credential.username`, include an
explicit port in host, and omit HTTP and HTTPS paths by default while
including them when `credential.useHttpPath` is true, without widening the resulting
credential's scheme, host or port binding.

**REQ-credential-helper-permission** (behavior): Every helper invocation MUST
obtain supplied program permission, failing as program refused
with the helper and credential-helper role before starting it when
permission is withheld.

**REQ-credential-helper-command** (wire): A selected helper MUST be invoked
as Git does: a leading ! supplies a shell snippet, an absolute path
is used directly, otherwise git credential- is prefixed, with get for
fill, store for approve and erase for reject appended as the operation.

**REQ-credential-helper-attributes** (wire): Helper exchange MUST use literal
key=value LF records split at the first equals, with no quoting, a
blank line or EOF ending the record set, and no NUL in key or value,
each line including LF at most 65535 bytes and within caller bounds.

**REQ-credential-helper-write** (wire): Helper input MUST match Git's emitted
order: capability[] authtype then state when enabled; authtype,
credential and ephemeral when applicable; protocol, host, path,
username, password, oauth_refresh_token, password_expiry_utc; ordered
wwwauth[]; then continue and state[] when applicable, omitting absent
fields and closing stdin after the final LF without a required blank
line.

**REQ-credential-helper-no-lines** (behavior): Before invoking a helper, every
value to be passed MUST be checked for LF and CR and refused as invalid
credential if either is present, without a configuration escape that
permits a second injected record.

**REQ-credential-helper-read** (behavior): Helper output MUST accept protocol,
host, path, username, password, url, password_expiry_utc,
oauth_refresh_token, wwwauth[], authtype, credential, ephemeral,
state[], continue, capability[] and quit, ignoring unknown attributes
and capabilities and rejecting malformed records as invalid credential.

**REQ-credential-helper-arrays** (behavior): Repeated helper array attributes
MUST retain their ordered values, including empty values as native Git's
reader does, with repeated scalar fields taking the last value and `url`
clearing the whole accumulated credential — including secrets, array
attributes, helper state, capabilities and helper configuration — before
parsing `<protocol>://[<username>[:<password>]@]<host>[/<path>]` (requiring a
non-empty scheme before `://`, ending the authority at the first `/`, `?` or
`#`, percent-decoding `username`, `password`, `host` and `path` once, trimming
leading and trailing `/` from `path`, and rejecting any decoded component
containing NUL or LF).

**REQ-credential-helper-answer-scope** (invariant): Helper output changing
protocol, host, port or url MUST NOT rebind the pending destination
or authorize sending its credential there; an answer for a different
destination fails as invalid credential before any secret is sent.

**REQ-credential-helper-partial** (behavior): The git-helper source MUST
accumulate partial username and password fields across its ordered
helpers until it has both or a credential field alone, stopping helper
fill at that point before testing quit, with quit on an incomplete
answer ending no credential without asking later helpers or prompting;
a credential-field answer lacking authtype fails as invalid credential
before HTTP use rather than asking another helper.

**REQ-credential-helper-capabilities** (wire): Helper writers MUST announce
capability[]=authtype before authtype, credential or ephemeral and
capability[]=state before state[] or continue, forwarding gated fields
on outcome reporting only when both the initial request and helper
negotiated the capability.

**REQ-credential-helper-authorization** (wire): An authtype and credential
answer MUST become the HTTP Authorization value authtype, one space,
credential, taking precedence over username and password and passing
header-value validation before use.

**REQ-credential-helper-state** (behavior): Helper multistage processing MUST
carry the preceding answer's state[] into the next get or outcome
request, keep state scoped to that authentication destination and
exchange, and preserve continue as a continuation indication rather
than approve a nonfinal round.

**REQ-credential-helper-expiry** (behavior): Helper expiry and refresh data
MUST follow native Git's credential reader and writer: decimal Unix
seconds for password_expiry_utc, zero or range overflow interpreted
as no expiry, expiration only when less than current time, and
oauth_refresh_token kept opaque and confidential.

**REQ-credential-helper-outcomes** (behavior): The git-helper source MUST
send store or erase to its configured helper list on approval or
rejection, including ephemeral credentials so helpers can observe the
outcome, while preserving ephemeral as an instruction not to persist
the authorization value.

**REQ-credential-helper-bounds** (behavior): Helper byte, record, retry and
idle bounds MUST stop consumption or another invocation once exhausted,
ending as credential source failed with the limit and count and
terminating and joining owned helper activity before return.

> Git's helpers can jointly produce one answer; this is distinct from
> composing complete credential sources, where the first answer wins.
> No terminal prompt is implicit. A caller supplies interactive input
> as a source if wanted. Git's credential documentation says an empty
> array value resets the array; the pinned reader appends it instead.
> This reader follows the implementation, with the discrepancy tested.

## Other supplied sources and server verification

**REQ-credential-fixed** (behavior): The fixed-token source MUST return its
supplied token with the caller's selected username or authorization
scheme only for a destination the caller assigned to that source.

**REQ-credential-netrc** (behavior): The netrc source MUST parse the supplied
file's machine, login, password, account, default and macdef forms,
including quoted and escaped tokens, selecting a matching machine and
username without using a default entry unless explicitly allowed.

**REQ-credential-netrc-read** (invariant): Netrc lookup MUST read only the
file explicitly supplied or selected by the supplied host environment,
without rewriting it or falling back to another ambient home file.

### Credential store file

**credential store file** (term): a plain-text file holding one
credential per line as a URL carrying a user name and password, the
format of git's credential-store helper.

**REQ-credential-store-format** (wire): Each credential store line MUST be
`scheme://user:password@host[/path]` followed by LF, user, password
and host percent-encoding every byte outside RFC 3986's unreserved set
with lowercase hexadecimal, the path percent-encoding bytes outside the
unreserved and reserved sets, an explicit port carried inside host as
`host:port` before encoding, with a reader skipping a line that does
not parse as such a URL with both user and password and a rewrite
preserving every skipped line's bytes.

**REQ-credential-store-files** (behavior): Without an explicit file, compatibility translation for the store source MUST resolve `~/.git-credentials` then
`$XDG_CONFIG_HOME/git/credentials`, or `~/.config/git/credentials`
when that variable is unset or empty, taking the home directory and
variable from the supplied host environment, with an explicit file replacing both.

**REQ-credential-store-get** (behavior): Lookup MUST answer the first line, in
file precedence then file order, whose scheme, host, path and user
name each equal the request's where the request has that field,
returning its user name and password, and decline when no file holds
one.

**REQ-credential-store-store** (behavior): Approval MUST write a credential
only when it has a scheme, a host or a path, a user name and a
password, into the first existing file or, when none exists, by
creating the first, removing every line whose scheme, host, path and
user name match the credential's and prepending the new line ahead of
the retained lines, through publication by rename under a lock file.

**REQ-credential-store-erase** (behavior): Rejection MUST remove from every
existing file each line matching the request's scheme, host, path and
user name, and its password when the request carries one, doing
nothing when the request carries none of scheme, host, path and user
name.

**REQ-credential-store-lock** (behavior): A rewrite MUST wait for the lock
file at most the typed lock timeout (`credentialStore.lockTimeoutMS`
milliseconds in compatibility translation, default 1000, with 0 no waiting and -1 unbounded), failing as credential source
failed when the lock cannot be taken, and create the file and its lock
readable and writable by the owner alone.

### Timed memory source

**REQ-credential-cache-source** (behavior): The timed memory source MUST hold
approved credentials in process memory, each until its own expiry at
approval time plus the supplied duration, default 900 seconds,
discarding an expired entry at any later access and answering a lookup
from the first entry matching as REQ-credential-store-get matches, including
its authorization scheme and value, expiry time and refresh token.

**REQ-credential-cache-store** (behavior): Storing MUST first discard every
entry whose scheme, host, path and user name match the credential's,
then keep the credential, except that a credential lacking both a user
name with password and an authorization pair, or marked ephemeral, is
not kept and is reported as a notice.

**REQ-credential-cache-erase** (behavior): Rejection MUST discard every entry
matching the request's scheme, host, path and user name and, where the
request carries them, its password and authorization value.

**REQ-credential-cache-forget** (behavior): The source's explicit forget
operation MUST discard every entry at once, whatever its expiry.

> Git's `credential-cache` keeps the same memory in a daemon reached
> over a Unix socket and `exit` is its forget; here the memory is a
> source value in the caller's process, and the daemon form is the
> installed program invoked through REQ-credential-helper-command when
> configured, with `--timeout`, `--socket` and
> `credentialCache.ignoreSIGHUP` as that program's own arguments and
> setting. The store source's `--file` is the explicit file above.
> In the credential store file format, `h:8443` is written `h%3a8443`, a
> stored second entry precedes the first, an erase with a different password
> removes nothing, a line that is not a credential URL survives a
> rewrite, and the XDG file is written when it alone exists.

**REQ-credential-ssh-sources** (behavior): Supplied SSH-agent and key-file
sources MUST use only the caller's agent connection or selected key
files and passphrase source, yielding signers without exposing private
key bytes in results, diagnostics or events.

**REQ-credential-ssh-check** (behavior): SSH authentication MUST require the
destination's host key to pass the supplied server check before the
Git service opens, with no implicit accept-any-host function and
failure reported as server unverified.

**REQ-credential-tls-check** (behavior): TLS MUST verify the peer's chain and
destination hostname against roots explicitly supplied by the caller
or through the supplied host environment, failing as server unverified on a verification
failure unless the caller explicitly selected a verification override.

**REQ-credential-tls-client** (invariant): TLS client-certificate selection
MUST obey destination binding even on a new connection created by a
redirect, without treating a caller's shared HTTP client as permission
to present one certificate to every destination.

**REQ-credential-http-config** (behavior): Like-git translation MUST resolve
`http.followRedirects`, `emptyAuth`, `sslVerify`, `sslCAInfo`, `sslCAPath`,
`sslCert` and `sslKey`, each URL-matched under REQ-carrier-http-url-match, into
explicit typed carrier, root, verification and credential options, with
supplied `GIT_SSL_NO_VERIFY`, `GIT_SSL_CAINFO`, `GIT_SSL_CAPATH`,
`GIT_SSL_CERT` and `GIT_SSL_KEY` overriding their keys as Git does and
false verification visibly represented as a caller-selected override
rather than an implicit default.

**REQ-credential-tls-client-types** (behavior): Compatibility translation MUST take the
client certificate's encoding from `GIT_SSL_CERT_TYPE`, otherwise the
URL-matched `http.sslCertType`, admitting PEM, DER and P12, and the key's
from `GIT_SSL_KEY_TYPE`, otherwise `http.sslKeyType`, admitting PEM, DER
and ENG, carrying each as part of the certificate credential and
failing an encoding the TLS implementation cannot load as invalid
credential before contact.

**REQ-credential-tls-passphrase** (behavior): With the URL-matched
`http.sslCertPasswordProtected` true, or `GIT_SSL_CERT_PASSWORD_PROTECTED`
present for an https URL in compatibility translation, an encrypted client key MUST obtain its
passphrase once, before the first handshake, from the credential
sources asked with scheme `cert`, empty host and user name and the
certificate's path as path, the same rule serving the proxy
certificate under its own setting, and an encrypted key without that
setting failing as invalid credential rather than prompting.

**REQ-credential-program-ssh** (behavior): Program SSH MUST receive the
caller's explicit host-verification and authentication selection under
the carrier and host program contracts, reporting its verification or
authentication failure with the specific kind when established and
otherwise preserving carrier failure without guessing from stderr.

## Redaction, guarantees and endings

**REQ-credential-redact** (invariant): Errors, events and public records MUST
NOT contain credentials, passwords, tokens, refresh tokens, private
keys, authorization values or secret helper state, including nested
errors from caller HTTP clients, helper stderr and remote-echoed
secrets.

**REQ-credential-redact-url** (behavior): Diagnostic URLs MUST remove user
information and secret query or path components, using a secret-free
destination description when those components cannot be safely
classified, without placing the original URL in an unwrap-able error.

**REQ-credential-redact-cause** (behavior): Redaction MUST preserve testable
error kinds and safe structured cause data while replacing untrusted
secret-bearing text, withholding opaque original errors when they
cannot be exposed safely.

**REQ-credential-success** (behavior): Successful credential selection MUST
return a private destination-bound credential or an explicit decline,
successful server checking its acceptance, and successful reporting
the source's completed outcome response, without repository changes.

**REQ-credential-guarantee** (invariant): Credential handling MUST leave
library-managed persistent state unchanged, writing
nothing itself, with any persistence by a source's own approval or
rejection governed and reported by that source rather than promised
atomic with a Git operation.

**REQ-credential-outcomes** (behavior): Credential operations that end MUST
end in their stated success or decline, credential refused, no
credential, cleartext refused, server unverified, invalid credential,
credential source failed, program refused, invalid configuration,
cancelled, or a required carrier or supplied file-source error, each
only for its stated cause.

**REQ-credential-carrier-kind** (behavior, refines REQ-carrier-error-data): A carrier
failure caused by credential or server-check refusal MUST retain the
specific credential kind as distinguishable structured cause, rather
than replace it with an untestable authentication message.

**REQ-credential-error-data** (behavior): Credential errors MUST carry the
safe destination tuple, phase, source identity without secrets,
challenge scheme, outcome or failed field and bound when relevant,
with every underlying cause subject to redaction.

**REQ-credential-precedence** (behavior): Invalid local credential fields and
options MUST fail before already raised cancellation, followed by
cancellation before source calls, helper execution or connections,
with cleartext, destination binding and server checks preceding the
secret-bearing action they protect.

**REQ-credential-live** (behavior): Selection, server checking and reporting
MUST succeed when valid inputs and permitted dependencies supply their
declared answers within bounds, server verification and destination
checks accept, requested authentication is accepted, outcome functions
return successfully and cancellation remains unraised.

**REQ-credential-release** (behavior): Every ending MUST release owned bodies,
helper processes, key-file streams and authentication activity before
return, without closing caller-owned shared agents or HTTP clients.

**REQ-credential-native** (wire): Helper exchanges and like-git configuration
selection MUST interoperate with native Git credential fill, approve
and reject and installed helpers, except for the explicit differences
below.

> Oracles capture exact helper stdin and stdout for partial answers,
> URL matching, path selection, expiry, capabilities, continuations
> and store/erase. Local HTTP conformance cases record initial requests, 401,
> authenticated retry and same-host redirects to a different port.
>
> Deliberate differences: cleartext credentials need explicit consent;
> Git sends Basic credentials over HTTP. A redirect to a different
> tuple asks sources anew; Git can strip authorization and then fail
> the redirected authentication without a second-destination lookup.
> Netrc default entries need explicit consent. LF and CR are always
> refused for helper values; Git permits CR with
> credential.protectProtocol=false. Helper failures are observable
> failures rather than silently skipped helpers, and no terminal
> prompt is implicit. Aggregate bounds and comprehensive diagnostic
> redaction apply independently of the source's behavior.
