# Static repository transports

Static fetch reads a repository directory through a remote
[file tree](../worktree/filesystem.md). The directory assembly supplies
a read-only view to the static transfer provider, with the
walker below obtaining its objects by path. HTTP and FTP carry file
requests, not upload-pack packets. WebDAV supplies remote file updates
for push. [Clients](clients.md), [remotes](remotes.md) and
[operations](../contracts/operations.md) govern their composition.

## Terms and inputs

**remote path tree** (term): a file tree rooted at an admitted HTTP(S)
or FTP(S) repository URL, exposing regular file bytes by relative path
without inferring directory contents from an HTML index.

**static repository view** (term): the read-only directory assembly
over a remote path tree, with references from info/refs and HEAD and
object lookup from loose paths and advertised pack indexes; it is not
an assertion that every loose object can be enumerated.

**WebDAV tree** (term): an HTTP(S) remote path tree that additionally
offers collection listing and DAV write requests, including leased
exclusive write locks, without claiming local filesystem durability.

**static fallback policy** (term): the explicit carrier input admitting
or refusing selection of the static repository view when smart HTTP
discovery is unavailable, with a separate force-static selection.

**invalid static options** (term): the error kind whose cause is an
unknown static transport selection, negative bound, invalid lease
duration or contradictory supplied static operation values.

**REQ-static-transport-inputs** (structural): Static opening and transfers MUST take
pure typed dumb-HTTP/FTP fetch and WebDAV push options specifying the
destination and origin, carrier set, HTTP client or FTP connection
options, URL and scheme policies, credentials and peer checks, static
fallback policy, hash format when known, finite file, object, index,
request, aggregate-byte and idle bounds, cancellation and optional event
sink as values.

**REQ-static-transport-bounds** (behavior): Static transfers MUST charge every
request, file, index and object to the supplied per-item and aggregate
bounds, including alternate and DAV traffic and private peeling reads,
stop before a demand exceeds a bound as carrier failure with its name
and observed amount, and retain separate compressed and decoded limits.

**REQ-static-transport-tree-capabilities** (structural): A remote path tree MUST
state read by path alone, representing regular bytes without executable
bits, symlinks, read-only marks, fingerprints or timestamps, with path
case, Unicode distinctions and reserved names explicitly supplied for
that server rather than inferred from the URL scheme.

**REQ-static-transport-paths** (invariant): File requests MUST preserve tree-path
confinement, escaping each path component once for the carrier without
letting percent escapes, query or fragment delimiters introduce a new
path or destination, and treat an alternate as a separately admitted
root rather than an escape through the original tree.

**REQ-static-transport-http** (wire): HTTP file reads MUST use GET under the
repository base, accepting 200 or 304 with a matching supplied cached
entity, mapping only 404 to no entry and other failed responses,
including 410, to carrier failure, without requiring a smart media type
for file bytes, with failed loose-object reads entering the lookup
fallback under REQ-static-transport-packs rather than necessarily ending the fetch.

**REQ-static-transport-http-composition** (behavior): Every HTTP exchange MUST use
REQ-carrier-http-client, carrier bounds, redirect mode and per-hop URL
consent, [credential handling](credentials.md), HTTP transfer decoding
and compressed-input bounds, retaining the discovery-derived base for
later file requests and revalidating mutable advertisement files.

**REQ-static-transport-ranges** (wire): A requested HTTP byte range MUST use
`Range: bytes=start-end` with identity content encoding, accept 206
only with a matching Content-Range and length, or select that range
from one complete bounded 200 response, reporting invalid range
responses as carrier failure without combining different entities.

**REQ-static-transport-receipt-stream** (behavior): Static object acquisition MUST
obtain each loose file and selected pack completely, with no implicit
cross-call resume or reuse of partial bytes, permitting explicit range
reads at the tree seam without making pack receipt a partial read.

> Git's fresh walker transfers whole files. Its HTTP layer can resume
> loose .temp and pack .temp files with ranges on a subsequent attempt;
> the library instead discards private incomplete receipt. Range support
> is not a directory-listing or fingerprint capability.

## FTP carrier

**REQ-static-transport-ftp-conversation** (wire): FTP reads MUST use a bounded
control connection, consume numeric single-line or multiline replies,
login with the supplied credentials or anonymous identity, select
binary `TYPE I`, navigate the decoded repository path and issue
`RETR` for the requested file, accepting completion only after data
EOF and a successful final transfer reply.

**REQ-static-transport-ftp-passive** (wire): FTP MUST use passive data connections,
trying EPSV by default and PASV on IPv4 when EPSV is disabled or
unavailable, connecting only to the control connection's peer address
at the port in the EPSV or PASV reply, ignoring PASV's supplied address
rather than admitting it through URL policy, and never accepting
unsolicited active connections.

**REQ-static-transport-ftps** (wire): An ftps URL MUST use implicit TLS on its
control connection, default port 990 rather than FTP's 21, verify the
peer before credentials, and protect data connections with PBSZ 0 and
PROT P; http.sslTry's explicit FTP TLS attempt uses AUTH SSL first and
AUTH TLS only if that is rejected, before login, with cleartext fallback
subject to the credential contract's permission rule.

**REQ-static-transport-ftp-navigation** (wire): FTP navigation MUST start relative to
the login directory, percent-decode the whole URL path once and then
split it into segments at every slash, including a slash that decoding
produced, send one CWD per directory segment and RETR with the final
file segment; a leading empty segment selects the server root, as in
`ftp://h//abs/file` and `ftp://h/%2Fabs/file`, without treating a
decoded slash as an authority or decoding it again.

**REQ-static-transport-ftp-path** (behavior): FTP path construction MUST refuse
decoded CR, LF or NUL as carrier failure before sending commands,
map an established unavailable file to no entry and preserve ambiguous
permission, login and transfer failures as carrier failure, without
using LIST to infer repository membership, with loose-object CWD or
RETR failures entering REQ-static-transport-packs's fallback while policy refusal,
cancellation and bound exhaustion remain terminal.

**REQ-static-transport-ftp-range** (behavior): FTP ranged reads MUST deliver the
requested range from a complete bounded RETR response, with no restart
offset or persistent partial-download state required of the server.

**REQ-static-transport-ftp-push** (behavior): Push to the static FTP(S) carrier MUST
fail as carrier failure for an unsupported operation on a read-only
remote, without sending FTP write commands or attempting DAV methods.

**REQ-static-transport-settings** (behavior): Like-git translation MUST admit static
fallback by default, take force-static from false `GIT_SMART_HTTP`,
resolve the HTTP client settings of REQ-carrier-http-settings, each key
URL-matched under REQ-carrier-http-url-match, into the supplied HTTP client,
credentials, headers, compression, redirect and transfer bounds, bound
concurrent file requests by REQ-carrier-http-concurrency's request
concurrency, and translate `http.noEPSV`, `GIT_CURL_FTP_NO_EPSV` and
`http.sslTry` for FTP into pure typed options without core config reads.

> Native Git's FTP transport performs per-component `CWD` directory
> traversal after single-pass percent-decoding of the URL path, connects
> passive data transfers to the control connection's peer IP address
> (ignoring any server-supplied IPv4 address in a `PASV` reply), and
> negotiates explicit FTP TLS by sending `AUTH SSL` first and falling back
> to `AUTH TLS` when `AUTH SSL` is rejected.

## Opening the static view

**REQ-static-transport-open** (structural): Static opening
MUST compose the read-only static repository view over the
remote path tree and expose that view to the static fetch provider, as a
locally executed file-transfer composition distinct from the framed
client/server in-process carrier of REQ-carrier-in-process.

**REQ-static-transport-refs** (behavior): Opening MUST decode `info/refs` (`<id>\t<refname>\n`
and `<peeled-id>\t<refname>^{}\n` rows), using a fallback discovery body directly when
available, retain peeled ids separately, read HEAD by path and resolve
its symbolic target against the advertised values, reporting an unborn
target without inventing an id and applying client prefix selection.

**REQ-static-transport-head** (wire): Static HEAD reading MUST accept a full
same-format hexadecimal id or `ref: ` followed by a valid reference
name after trimming trailing whitespace, retain a missing HEAD as
absent metadata, and fail malformed present content as corrupt.

**REQ-static-transport-format** (behavior):
Static opening MUST use the reference decoder's supplied or inferred
hash format and format-error classification for all subsequent reads.

**REQ-static-transport-recognition** (behavior):
Static listing MUST use the reference decoder's recognition result,
with missing or inaccessible discovery retaining unknown beside its
error rather than proving repository absence.

**REQ-static-transport-packs** (behavior): Static lookup MUST treat any failed loose
read or failed loose-object verification as a candidate miss, except
policy refusal, cancellation or bound exhaustion, retaining the error
as event and result data while continuing through admitted loose and
pack candidates under REQ-static-transport-alternates-order, reading
`objects/info/packs` via `transport/static` info-packs decoding and obtaining each
listed pack's `objects/pack/pack-<hex>.idx` pack index before selecting a pack
containing the wanted id, obtaining that whole .pack only when needed;
an absent advertisement supplies no packs and leaves loose lookup
available, without probing guessed pack names or requiring a MIDX.

**REQ-static-transport-pack-fallback** (behavior): A failed advertised-pack lookup,
including a missing pack, failed transfer or corrupt index or pack,
MUST retain that candidate's error and continue with the next listed
pack of the same root, then with the next admitted alternate's packs,
except for policy refusal, cancellation or exhausted
bounds, succeeding on a verified copy and reporting fetch incomplete
with the candidate failures when no candidate supplies the wanted id.

> After a failed pack transfer git moves straight to the next root's
> packs; trying the same root's remaining listed packs first never
> fails where git succeeds and is a listed difference.

**REQ-static-transport-pack-checks** (behavior): Pack acquisition MUST validate index
structure, index checksum, pack association and received pack bytes
via `object/pack` (pack verification, pack-index validation, and ingestion), classifying malformed
candidate metadata as corrupt rather than an empty pack, excluding all
failed-candidate bytes from quarantine staging publication
and store write rules, retaining receiver
storage, store-state and publication failures as terminal rather than
mistaking them for unavailable remote candidates.

**REQ-static-transport-observation** (invariant): The view MUST retain each read's
observation and report unavailable or changed required files without
claiming a cross-file snapshot, updating advertisements, repairing
remote metadata or using an advertisement to override a local object store.

## Alternate roots

**REQ-static-transport-alternates-files** (behavior): On a loose miss, the walker
MUST read objects/info/http-alternates first and fall back to
objects/info/alternates when the first is absent, empty or unavailable,
except that policy refusal, cancellation and exhausted bounds remain
terminal, with absent ordinary alternates denoting no alternate roots.

**REQ-static-transport-alternates-grammar** (wire): Alternate decoding MUST consider
only LF-terminated entries ending exactly in `objects`, without a
trailing slash, admitting `/` entries against the original authority,
`../` entries under REQ-static-transport-alternates-relative, and absolute http,
https, ftp or ftps URLs only from
http-alternates, ignoring other forms with a notice.

**REQ-static-transport-alternates-relative** (wire): Relative alternate resolution
MUST remove trailing slashes from the repository base, discard the
first leading `../` without changing that base, then remove one base
path component for each further leading `../`, retaining its preceding
slash, concatenate the remaining entry without inserting a separator,
and strip the terminal `objects` to obtain the alternate base, ignoring
an entry whose traversal would remove the authority.

**REQ-static-transport-alternates-consent** (behavior): Alternate use MUST require
redirect mode always, enabled non-user-initiated scheme and URL-policy
acceptance carrying the containing file and base as origin, with
disabled mode or scheme producing a skipped-alternate notice and
denied URL consent producing url refused before contact.

**REQ-static-transport-alternates-order** (behavior): Lookup MUST try original loose
storage then admitted alternates in file order, followed by original
then alternate advertised packs, suppress duplicate roots, and read
alternate declarations only from the original repository, bounding
every declaration and request rather than recursively expanding them.

> At base https://host/a/repo.git, ../../other.git/objects denotes
> https://host/a/other.git/objects. Git drops the first ../ without
> trimming the base or inserting a slash: ../alt/objects therefore
> yields the alternate base https://host/a/repo.gitalt/. This native
> concatenation quirk is retained, not replaced by URI resolution.
> Ordinary alternates reject absolute
> URLs, not server-root paths. HTTP-specific alternates can name another
> host; Git does not impose same-host admission. Both forms require
> http.followRedirects=true in native Git, even for relative entries.
> Local directory alternates' quoting and recursive search do not apply
> to this remote file grammar.

## Fetch and publication

**REQ-static-transport-fetch** (behavior): Fetch through the static transfer provider MUST
walk every wanted object, following commit trees and parents, tree
entries except gitlinks, and tags to their targets, deduplicating ids
and obtaining missing objects through the static view until the
required closure is held through the receiving quarantine store and main store.

**REQ-static-transport-held** (invariant): A held object MUST suppress its own
download without suppressing required missing descendants, with a
held complete closure eligible to stop traversal and no implicit
promisor fetch or timestamp heuristic establishing that completeness.

**REQ-static-transport-id-wants** (behavior): Static fetch MUST admit a full
storage-format object id whether or not advertised, attempting its
object path and packs without requiring upload-pack want capabilities;
ordinary name selection resolves through the captured listing.

**REQ-static-transport-features** (behavior): A request requiring shallow or deepen
semantics, filtering, server options or server-time want-ref resolution
MUST fail with transport capability missing before object transfer,
without silently replacing it by a full-history or listing-time fetch.

**REQ-static-transport-quarantine** (invariant): Incoming loose objects MUST enter the
one receiving quarantine staging overlay as persisted writes with computed identity checked against
the requested path id, and incoming packs through verified pack
receipt and ingestion, with publication retaining typed link closure, equal-id
comparison and atomicity under the store and client
publication rules, obtaining any missing nonexempt link targets of
extra received pack objects through the same bounded walker before
publication rather than publishing an incomplete extra closure.

**REQ-static-transport-result** (behavior): Static fetch MUST return client fetch
data identifying static delivery, obtained and held ids, actual pack
receipts and publication state or the requested unpublished quarantine store,
leaving local reference mapping, tag backfill, application and
FETCH_HEAD data to remotes and writing no local reference itself.

## WebDAV methods and capabilities

**REQ-static-transport-dav-capabilities** (structural): A WebDAV tree MUST state read
by path and list a directory, lacking entry adding,
write, process lock, timestamp and fingerprint,
with the same representable regular-file properties as its
HTTP tree and directory kinds supplied by DAV collection metadata.

**REQ-static-transport-dav-list** (wire): DAV listing MUST use PROPFIND with
`Depth: 1`, `Content-Type: text/xml` and a DAV: allprop request,
decode 207 multistatus hrefs and successful resourcetype properties,
preserve failed response or property statuses as carrier failure when
needed to classify an entry, exclude the collection itself from its
children, and recursively visit refs/ and needed objects/ fan-out
collections through bounded listings, refusing out-of-root hrefs as
outside root rather than following them to another root.

**REQ-static-transport-dav-xml** (invariant): DAV decoding MUST bound XML bytes,
depth and response counts, disable external entity retrieval, match
DAV namespace names independently of prefixes and report malformed
or incomplete required responses as carrier failure.

**REQ-static-transport-dav-lock-support** (wire): Push MUST query supportedlock by
PROPFIND with Depth: 0 at the repository base and require an exclusive
write lock entry before mutation, reporting absent support as
transport capability missing naming DAV exclusive write locking.

**REQ-static-transport-dav-lock** (wire): Lock acquisition MUST use LOCK on the
protected file with a DAV: lockinfo body requesting exclusive write,
an XML-escaped supplied owner, `Content-Type: text/xml` and
`Timeout: Second-N`, retaining the returned token, positive granted
timeout and whether 201 created a new empty resource, with native
defaults requesting 600 seconds and refreshing below 30 seconds left.

**REQ-static-transport-dav-lock-created** (behavior): A resource created by this
call's successful LOCK MUST count as absent before that LOCK when
checking a loose-reference expectation, with packed fallback still
read, and be removed with a token-conditioned DELETE before release
while the token remains valid if no reference PUT was attempted,
reporting cleanup residue on failure or lost ownership and never
deleting an existing or possibly updated reference as lock cleanup.

**REQ-static-transport-dav-refresh** (wire): Refresh MUST send bodyless LOCK with
`If: (<token>)` and `Timeout: Second-N` before expiry, use
`If: (<token>)` for protected PUT or DELETE and
`Lock-Token: <token>` for UNLOCK, reporting lost, expired or failed
refresh as carrier failure with lock path and remaining lifetime.

**REQ-static-transport-dav-lock-lifetime** (invariant): Every modifying push MUST
retain its required locks through their protected steps, attempt
UNLOCK on every ending unless acknowledged DELETE removed the resource
and its lock, using bounded cleanup even after cancellation, report
cleanup failure and remaining lease expiry, and cease new mutations
after losing a lock without replaying uncertain requests.

**REQ-static-transport-dav-methods** (wire): Remote updates MUST support MKCOL for
missing leading collections, PUT of complete bytes, MOVE with an
admitted Destination and `Overwrite: T`, and DELETE of selected paths,
retaining method, status and unknown outcomes on transfer failure,
with MKCOL 405 accepted only for an established existing collection.

> These methods are not the file-tree write capability: WebDAV has no
> file or directory fsync, executable-bit setting or advisory process
> lock released on process death. DAV methods report the server's
> acknowledged effects; they do not permit a local directory store to
> weaken its guarantees.

## WebDAV push

**REQ-static-transport-push-inputs** (structural): DAV push MUST take client push
and remote mapping inputs plus typed all-object-check, force, dry-run,
safe or forced deletion, force-with-lease, lock-owner and lock-duration
options and an optional event sink, computing per-reference results
without launching `git-http-push`.

**REQ-static-transport-push-list** (behavior): Push MUST read remote loose reference
files found by recursive PROPFIND, HEAD, info/refs when present,
packed-refs under the [files layout](../references/files.md) and
advertised pack indexes, merge loose-over-packed values and use the
supplied local values and remotes' refspec, force, ancestry and
expectation checks, without treating packed-only names as absent.

**REQ-static-transport-push-info-lock** (behavior): A modifying push MUST lock
existing info/refs before listing and updating references, keep that
lock through advertisement regeneration, and leave an initially absent
info/refs absent, preserving objects/info/packs unchanged.

**REQ-static-transport-push-ref-lock** (behavior): Each effective reference update
or deletion MUST lock its ref file, reread and compare the expected
value under that lock before mutation, report expectation mismatch
for a changed value, and retain force as permission to replace history
rather than permission to overwrite a failed expectation.

**REQ-static-transport-push-objects** (behavior): Push MUST walk the new targets'
required closure, excluding only confirmed held remote closures unless
all-object checking was selected, skip existing loose objects found
by PROPFIND or HEAD and objects in checked advertised indexes, and
transfer missing content in the directory's loose-object encoding.

**REQ-static-transport-push-object-wire** (wire): Each transferred object MUST be
PUT at its ordinary objects/xx/remainder path followed by `_` and
the lowercase repository-format hash of the ref lock token bytes,
then MOVE to the final object URL, creating the fan-out collection
with MKCOL when needed, before publishing a reference to that closure.

**REQ-static-transport-push-ref-wire** (wire): Reference replacement MUST PUT the
full lowercase new id and LF to the locked ref file with its token,
then regenerate a present `info/refs` from current references and peeled
tag targets as `<id>\t<refname>\n` and `<peeled-id>\t<refname>^{}\n` rows under its own lock.

**REQ-static-transport-push-advertisement** (behavior): Regeneration MUST preserve
unmodified references still present in the loose-over-packed inventory,
drop obsolete advertisement entries, obtain missing tag targets through
private verified reads when peeling needs them, and report a failed
advertisement update beside already applied reference changes rather
than silently report full success or publish those reads locally.

**REQ-static-transport-push-delete** (behavior): Deletion MUST select exactly one
remote name by Git's full-name or slash-boundary suffix matching,
require symbolic HEAD, refuse its target along the symbolic chain,
and for safe deletion require locally held commit tips and the deleted
tip to be an ancestor of remote HEAD, with forced deletion bypassing
only those presence and ancestry checks, then DELETE under the lock
and update a present advertisement.

**REQ-static-transport-push-packed-delete** (behavior): Deleting a packed reference
MUST additionally lock packed-refs after its ref lock, reread and
recheck the effective value under both locks, then rewrite that file
without the selected entry using its native encoding and a
token-conditioned PUT before deleting any overriding loose ref or
lock-created placeholder, retaining all other entries and reporting
the two steps separately.

**REQ-static-transport-push-dry** (invariant): Dry-run MUST perform listing and
classification without LOCK, MKCOL, PUT, MOVE, DELETE or local
publication, returning proposed outcomes and discovery/classification
events.

**REQ-static-transport-push-options** (behavior): Typed WebDAV push options MUST
couple all-branches selection with all-object remote closure checking
(while also admitting explicit all-object checking), grant replacement
permission from the typed force option and `+` refspec marks, run the
read-only classification above for dry-run, emit walked-object and
sent-object events to the event sink, and support typed safe or forced
reference deletions (with `:destination` deletion refspecs selecting
forced deletion checks), while compatibility translation supplies the
lock owner as `<D:href>mailto:<ident email></D:href>` inside the DAV
owner element with the resolved identity email XML-escaped.

**REQ-static-transport-push-features** (behavior): Requested atomic push, push options,
push certification or force-with-lease MUST fail as transport capability
missing before DAV mutation, while ordinary observed-value expectations
remain under REQ-static-transport-push-ref-lock, with per-ref DAV acknowledgments
replacing native report-status and no invented unpack status or protocol
capability.

**REQ-static-transport-push-guarantee** (invariant): DAV push MUST execute in ordered phases
over acknowledged remote object, reference and advertisement requests,
retaining the remote server's single-request guarantee rather than
asserting crash durability, with applied, failed, unknown and
unattempted paths and references, no automatic rollback, and no change
to local objects, references, configuration or worktree.

**REQ-static-transport-push-result** (behavior): Push MUST return the client push
result with per-ref acceptance or rejection and reasons including
no match, up to date, non-fast forward, lock error and cannot remove,
using push rejected for completed rejections and retaining carrier
failure for a failed exchange alongside every established outcome.

## Endings and conformance

**REQ-static-transport-success** (behavior): Success MUST yield a usable read-only
view, complete requested file or listing, the fetch result after its
selected publication boundary, or the push result with all effective
changes and required advertisement updates acknowledged.

**REQ-static-transport-transfer-outcomes** (behavior): Static operations MUST end in
success, invalid static options, carrier failure, transport capability
missing, expectation mismatch, push rejected, fetch incomplete, corrupt,
format mismatch,
cancelled, or a required file-tree, URL-policy, credential, client,
source, refspec, ancestry, receipt or store error, preserving its
cause and partial result, with candidate fallback retaining failures
under REQ-static-transport-packs and REQ-static-transport-pack-fallback rather than accepting
corrupt bytes or inferring repository absence.

**REQ-static-transport-error-data** (behavior): Failure MUST carry operation, phase,
redacted destination, path or id, HTTP status or FTP reply when known,
offending record or exhausted bound, received bytes, publication state,
per-ref outcomes and cleanup residue without exposing credentials or
lock tokens through events or ordinary error text.

**REQ-static-transport-precedence** (behavior): Preflight MUST apply closed receiving
quarantine store first, known format mismatch next, invalid static options for
its defined causes or the client's invalid client request next,
missing required capabilities next, then raised cancellation before
contact, retaining file-tree outside-root precedence for path calls.

**REQ-static-transport-transfer-live** (behavior): An operation MUST finish when
finite inputs and dependencies answer within bounds, and succeed when
required files and objects are available, formats and records decode,
selected features exist, policies and expectations accept, required
locks remain valid, transfer and publication succeed and cancellation
stays down.

**REQ-static-transport-release** (behavior): Every ending MUST close owned responses,
FTP control and data connections, streams and activity, discard owned
unpublished quarantine stores except those returned to the caller, and release
DAV locks under the cleanup rule without closing the shared HTTP client
or caller-owned repository.

**REQ-static-transport-transfer-native** (wire): Static transfers MUST interoperate
with native Git for the defined URL forms, advertisements, loose
objects, packs and DAV methods, comparing ids and per-ref results with
native clone, fetch and http-push for identical admitted inputs.

> Oracles include loose and packed HTTP repositories after
> update-server-info, raw-id fetch, absent info/packs, alternate roots
> and GIT_SMART_HTTP=0. Static shallow refusal is Git's own refusal.
> DAV conformance includes lock acquisition and refresh, temporary
> object PUT/MOVE, forced and safe deletion and interrupted updates.
> Deliberate differences retain private verified receipt, URL consent,
> bounds and strict metadata checking, including closure of extra pack
> entries before publication. Failed loose reads, including 403, 410,
> FTP CWD failures and corrupt bytes, fall through to other candidates;
> only 404 is HTTP no entry, matching Git's missing-target distinction.
> Static object filters and server options are refused here; native static
> fetch can succeed unfiltered and mark the result promisor, or ignore
> server options. Malformed present HEAD is corrupt here; Git can omit
> it. The walker does not implicitly fetch from a local promisor, unlike
> Git's object-presence check. Git's DAV client lists loose
> refs only, can omit packed-only refs when regenerating info/refs,
> does not reread expectations under ref locks, deletes without a ref
> lock and skips advertisement refresh in direct deletion mode. The library
> preserves current refs and expectations and refreshes after deletion.
> Native DAV dry-run can lock info/refs and fetch objects into the local
> store; the library's dry-run is read-only.
> DAV atomic, push options, signed push and force-with-lease are refused
> here; native Git's HTTP helper DAV handoff silently ignores them. Packed
> reference deletion rewrites packed-refs here; native DAV cannot see
> packed-only references. Regenerated info/refs is sorted by name here,
> rather than following native PROPFIND traversal order. An unused
> LOCK-created placeholder is cleaned up here rather than left behind.
