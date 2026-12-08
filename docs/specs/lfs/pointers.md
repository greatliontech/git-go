# LFS pointers, payloads and locks

LFS is independent of Git object storage. A pointer is ordinary blob
content under [object sources](../object/source.md) and
[stores](../object/store.md). Payloads travel through
[LFS transfer](transfer.md), not Git packs. The
[operations contract](../contracts/operations.md) governs every call.

## Terminology

**LFS pointer** (term): exact blob bytes accepted by the pointer grammar
below, together with their parsed version, SHA-256, byte size and
extension records; the empty sequence denotes the empty payload.

**LFS payload** (term): a finite byte sequence named by its SHA-256
digest and byte size, independently of the repository's Git hash format.

**payload store** (term): content-addressed storage offering put, get,
has and collection-controlled delete for payloads, plus repository
availability associations and retention roots.

**repository identity** (term): an opaque host-supplied identity never
reused for another repository, including after deletion or renaming.

**payload availability** (term): the association of a digest and size
with the repository identity through which its bytes were uploaded,
recording the uploader's stable host-supplied principal identity.

**LFS lock** (term): an exclusive edit reservation for one root-relative
tree path in one repository identity, with an opaque id, creation
time, stable owner identity and display name.

**lock store** (term): the seam that atomically creates and removes
locks and supplies repository-scoped lock snapshots and listings.

**lock authorization** (term): the host function deciding whether a
principal may create, list, verify, unlock or force-unlock a lock in
a repository, independently of the owner's display name.

**invalid pointer** (term): the error kind whose cause is explicit
pointer parsing or encoding receiving bytes or fields outside the
pointer grammar or its byte limit.

**payload missing** (term): the error kind whose cause is a required
payload being absent locally, or a peer reporting it unavailable
without revealing whether it exists elsewhere.

**payload unavailable** (term): the server-internal error kind whose
cause is a required payload lacking availability to this repository.

**payload corrupt** (term): the error kind whose cause is payload
content differing from its declared size or SHA-256, or inconsistent
stored payload metadata encountered by a read or write.

**LFS lock held** (term): the error kind whose cause is an existing
edit reservation preventing creation at that path, or a lock owned
by another principal preventing a checked change or ordinary unlock.

**lock not found** (term): the error kind whose cause is an unlock or
required lock lookup finding no such id in the supplied repository.

**invalid LFS options** (term): the error kind whose cause is an
invalid digest, negative or unrepresentable size, bound, priority,
time or option, duplicate extension priority, or inconsistent supplied
LFS values, excluding explicit pointer codec failures.

**LFS extension unavailable** (term): the error kind whose cause is
smudging a pointer that names an extension with no configured or
caller-supplied inverse transformation for that name, distinct from a
configured program transformation whose command fails to start.

> LFS lock held is distinct from the reference store's lock held:
> that existing kind concerns writer exclusion and timeout, not edit
> reservations. Neither display names nor repository path names are
> authority-bearing identities.

## Package boundary and inputs

**REQ-lfs-boundary** (structural): Core `lfs` (pointer codec, narrow payload
and lock store capabilities, opt-in resolvable-pointer object validator,
in-process filter pair, and reachable-pointer prune scanner) and its
symmetric protocol subpackages (`lfs/http`, `lfs/ssh`,
`lfs/agent`) MUST depend only on public library capability seams, with
concrete payload/lock stores separated into `stores/lfs/{mem,fs}`,
`.gitconfig` and `.lfsconfig` translation separated into `config/lfs`,
multi-adapter transfer workflows separated into `porcelain/lfs`, and
no core non-LFS package importing `lfs` directly or transitively.

**REQ-lfs-dependencies** (structural): LFS MUST add no dependency beyond
the existing public seams and Go's standard library, using standard
library HTTP, JSON and SHA-256 facilities.

**REQ-lfs-resolved** (structural, refines REQ-config-core): LFS operations
MUST accept narrow `lfs`, `object`, and `reference` capabilities directly
without requiring an assembled repository (whose object and
reference views satisfy narrow object and reference readers for reachability
scans), taking resolved stores, repository and principal identities, paths, rules,
plain-scalar options (REQ-architecture-plain-options, paired with explicit
default-options constructors), time, cancellation and optional event sink
rather than reading configuration or ambient host state themselves.

**REQ-lfs-ordinary-blob** (invariant): Default object reads, quarantine
publication and Git fetch MUST treat pointer content as ordinary blob
bytes, without resolving, fetching or storing its payload implicitly.

## Pointer bytes

**REQ-lfs-recognition** (wire): Pointer recognition MUST accept exactly
complete inputs of fewer than 1024 bytes satisfying the grammar below,
with other inputs classified as ordinary content without parsing a
prefix as the whole pointer.

**REQ-lfs-empty** (wire): Zero input bytes MUST decode as size zero,
the SHA-256 of empty content and no extensions.

**REQ-lfs-text** (wire): Nonempty pointer parsing MUST require UTF-8,
trim outer Unicode whitespace, split into LF lines removing a terminal
CR on each line, skip empty lines, and split other lines at their
first ASCII space into key and value.

**REQ-lfs-order** (wire): Nonempty pointers MUST contain exactly one
each of version, oid and size in that order, allowing extension lines
before any of those keys but no nonempty line after size, and rejecting
unknown ordinary keys or a missing required key.

**REQ-lfs-version** (wire): A version value MUST equal exactly
`https://git-lfs.github.com/spec/v1`,
`https://hawser.github.com/spec/v1` or `http://git-media.io/v/2`,
without URL normalization or dereferencing.

**REQ-lfs-oid** (wire): An oid value MUST be `sha256:` followed by
exactly 64 lowercase ASCII hexadecimal digits.

**REQ-lfs-size** (wire): A size value MUST be a base-ten integer in
the range zero through 9223372036854775807, accepting a leading plus,
leading zeros and negative zero, but no surrounding value whitespace
remaining after whole-input trimming.

**REQ-lfs-extension-parse** (wire): Extension keys MUST begin with
`ext-`, one decimal digit, `-` and an ASCII letter, digit or underscore,
with the rest of the nonempty name preserved and the value parsed as
an oid; repeated identical keys take their last value, and distinct
keys with the same priority fail as invalid pointer.

**REQ-lfs-extension-data** (behavior): Decoding MUST preserve every
accepted extension's name, priority and input digest, alongside the
pointer's exact original bytes and whether those bytes are canonical.

**REQ-lfs-write** (wire): Encoding a positive-size pointer MUST emit
the public version line first, extensions in increasing priority,
then oid and size, with one ASCII space between key and value,
unsigned decimal size without leading zeros, UTF-8, LF after every
line and no extra whitespace, rejecting a result of 1024 bytes or more.

**REQ-lfs-write-empty** (wire): Encoding a zero-size pointer MUST emit
zero bytes, as the tool does, without preserving textual zero-size
records in canonical output.

**REQ-lfs-codec-failure** (behavior): Explicit parsing or encoding
outside these rules MUST fail as invalid pointer with the failing
field and byte position when known, while filter classification
instead reports nonpointer content.

> Noncanonical input remains available byte for byte. The pinned tool
> accepts CRLF, blank lines, absent final LF, legacy versions and
> noncanonical size spelling, but does not accept reordered required
> keys. Its extension-name check permits punctuation after the initial
> word character; this reader preserves that accepted spelling.

## Payload storage and availability

**REQ-lfs-store-seam** (structural): A payload store MUST offer streaming
put and get, has, explicit delete, availability lookup and recording,
and durable root registration, refresh and withdrawal.

**REQ-lfs-store-forms** (structural): Storage bricks (`stores/lfs/mem`
and `stores/lfs/fs`) MUST provide in-memory and confined directory
payload stores satisfying the narrow `lfs` store capabilities and admit
caller-supplied stores under the same contract without requiring an
assembled repository.

**REQ-lfs-pointer-validator** (structural, refines REQ-lfs-ordinary-blob): Core
`lfs` MUST provide an explicit opt-in resolvable-pointer object validator
constructed over a narrow `lfs` payload
presence or repository-availability reader capability without requiring an
assembled repository or concrete `stores/object/*` backend,
composable as an object-store validation decorator on any object store or inbound
quarantine store while leaving default object admission pointer-agnostic.

**REQ-lfs-pointer-validator-check** (behavior, refines REQ-lfs-pointer-validator): When
validating a candidate object, the resolvable-pointer validator MUST
admit non-blob objects, non-pointer blobs under REQ-lfs-recognition, and
size-zero pointers under REQ-lfs-zero-payload, while rejecting any
positive-size recognized LFS pointer blob whose referenced `(SHA-256,
size)` payload is absent from the supplied `lfs` store (or lacks
availability when scoped to a repository identity), failing with payload
missing (and keeping payload unavailable confined to host-private error
data under REQ-lfs-miss-private) without mutating `lfs` storage or
performing network fetches.

**REQ-lfs-put** (behavior): Successful put MUST consume and hash the full
input, returning its digest and size and publishing only bytes matching
any supplied expected digest and size, with a mismatch reported as
payload corrupt even when a duplicate is already stored.

**REQ-lfs-store-bounds** (behavior): Payload I/O MUST honor supplied
finite byte and idle bounds, refusing a known excess before I/O or an
observed excess before publication as LFS limit exceeded.

**REQ-lfs-hash-domain** (behavior): Payload storage and transfer MUST
refuse sizes at least 2^61 bytes as invalid LFS options before payload
I/O when known, or before publication when discovered while streaming,
without narrowing the pointer grammar's size domain.

**REQ-lfs-get** (behavior): Get MUST yield the named payload as a
stream whose successful end follows exactly the requested size and
successful SHA-256 verification, reporting payload missing for absence
and payload corrupt for inconsistent content.

**REQ-lfs-has** (behavior): Has MUST report presence for the requested
digest and size at a moment during the call, without treating presence
as availability or as a retention promise.

**REQ-lfs-put-atomic** (invariant, refines REQ-operations-guarantee-named): Put
MUST be atomic over publication of one complete payload, leaving no
readable partial payload on failure and retaining outcome unknown
after uncertain publication or durability.

**REQ-lfs-association** (invariant): Availability MUST be established
only after receiving and verifying all bytes through an authorized
upload for that repository, never by a claimed digest, pointer, copied
history, shared-store presence or verification-only request.

**REQ-lfs-uploader** (behavior): A successful upload MUST atomically
record the repository identity, digest, size and uploader identity
with publication or reuse of the verified payload, retaining the
identities of successful uploaders when there is more than one.

**REQ-lfs-identity-life** (invariant): A repository's availability MUST
remain keyed by its never-reused identity across rename, with a newly
created repository at an old path receiving none of the old identity's
associations.

**REQ-lfs-single-repository** (structural): A serving store omitting
explicit availability associations MUST carry its immutable owning
repository identity for its entire lifetime, admitting only authorized
verified uploads, retaining uploader data and accepting no local clean
or download-cache writes into that server holding.

**REQ-lfs-store-owner** (behavior): Serving functions given an
association-free store MUST compare its owning repository identity
with the request's supplied identity before lookup or mutation,
refusing a mismatch as invalid LFS options.

**REQ-lfs-view-scope** (behavior): The ready-made availability rule
MUST allow a principal authorized to read a repository to download any
payload available to it, subject to host per-payload authorization and
irrespective of which of its views reaches the pointer.

**REQ-lfs-view-isolation** (structural): Isolation between views of one
repository MUST remain the host's responsibility through per-payload
download authorization and checks on every reference update it makes
for a principal, rather than a promise of the ready-made availability
rule or evidence supplied by pointer reachability alone.

**REQ-lfs-miss-private** (invariant): A client-visible response MUST
reveal no difference between a missing payload and one unavailable to
the repository, including batch rows, download, verify and push
rejection text, with the distinct cause confined to host-private data.

**REQ-lfs-layout** (wire): Directory payload bytes MUST occupy
`objects/<oid[0:2]>/<oid[2:4]>/<oid>` beneath the resolved LFS storage
root, defaulting to `lfs` beneath the supplied Git common directory,
with the full lowercase digest as filename and the raw payload as
file content, without a header or size discriminator.

**REQ-lfs-temporary-layout** (wire): The directory form MUST use
`tmp` beneath that root for private staging and `incomplete` for
retained incomplete transfers, with basic-download progress at
`incomplete/<oid>.part` containing the raw received prefix, neither
directory counted as completed payloads.

**REQ-lfs-storage-setting** (behavior, refines REQ-config-core): Compatibility
translation MUST translate nonempty `lfs.storage` into the directory
payload store's root option, resolving a relative value against the Git
common directory, using an absolute value as supplied and defaulting
an absent or empty value to `lfs` there, before constructing the store
under the caller's file-tree access and confinement rules.

**REQ-lfs-storage-scope** (invariant): Changing the resolved storage
root MUST change only the selected payload holding, without migrating
bytes, changing pointer identities, granting repository availability
or weakening retention for other repositories sharing that holding.

**REQ-lfs-directory-confinement** (invariant): Directory storage MUST
use the file-tree seam's confinement and atomic publication, without
following a payload or temporary path outside its supplied root.

> The native byte layout does not encode shared-server authorization.
> A host sharing bytes supplies durable association and root storage;
> a plain native directory cache is not, by itself, an authenticated
> shared-server payload store. Local clean and download cache writes
> confer no server upload authority.

## Collection and reliance

**REQ-lfs-collection** (invariant): Local LFS media pruning (`lfs prune`)
and server payload collection MUST be a self-contained reachable-pointer
scan and unreferenced media deletion within `lfs` (independent of
`gitdir` and `object/removal.md`), retaining every payload
referenced by reachable LFS pointer blobs, recent or unpushed local
objects, active pending-upload roots, or active push-verdict leases.

**REQ-lfs-round-snapshot** (behavior): Before deleting unreferenced media,
`lfs prune` MUST capture a snapshot of the repository's reachable refs,
recent reflog/commit cutoffs, worktree/index pointers, and active
pending-upload roots so concurrent writes after the scan snapshot or
within the grace window are preserved.

**REQ-lfs-pending-roots** (invariant): Newly cleaned or uploaded local
payloads and server pending-upload roots MUST remain protected across
`lfs prune` until either referenced by a durable Git reference or
expired past the configured prune grace window.

**REQ-lfs-retention-fenced** (invariant): Deleting an unreferenced
payload from the `lfs` payload store MUST be serialized against
concurrent upload-root and verdict-lease registrations under the LFS
payload collection lock so a payload being bound to a new reference
cannot be unlinked concurrently.

**REQ-lfs-delete** (behavior): Explicit delete MUST request collection
of the named payload under the `lfs` retention rules, returning whether it
was removed, retained as protected, or already absent, with removal atomic
over that payload and its availability associations.

**REQ-lfs-upload-root** (invariant): Upload publication MUST install a
durable pending-upload root in the `lfs` payload store at the same
visibility boundary, retaining the payload until an explicit withdrawal
after a protecting Git reference is durable, or explicit expiry after the
supplied grace interval.

**REQ-lfs-expiry** (behavior): Expiring a pending-upload root MUST
withdraw it under the LFS payload collection lock only when no active
push verdict lease relies on it, with expiry never removing a separately
registered root or payload still protected by a reachable pointer or
grace age.

**REQ-lfs-observer** (behavior): During `lfs prune`, the LFS reachable-pointer
scanner MUST walk the reachable commits, trees, index entries, and
worktree pointers through the object reader and object-view decoders,
inspecting each candidate blob for an LFS pointer and marking its payload
digest and size as retained without holding an exclusive lock on the Git
object store.

**REQ-lfs-observer-complete** (invariant): An `lfs prune` deletion decision
MUST await complete scanning of all configured reachability roots for
every repository sharing the LFS payload store, treating an incomplete or
cancelled walk as no authority to delete any payload.

**REQ-lfs-verdict-retention** (invariant): A resolvable-pointer push verdict
MUST record and durably register a retention lease for each payload and
repository association it relies on under the LFS payload collection lock
before accepting the push.

**REQ-lfs-retention-release** (behavior): Completing or abandoning the
composed push MUST explicitly withdraw its LFS verdict retention leases
only after durable reference publication or established non-application,
retaining payload protection until then, including across upload-root
expiry and while a reference update outcome remains unknown.

> The verdict returns retention ownership to the host's push
> composition; returning from the verdict is not the end of reliance.
> `lfs prune` is completely self-contained in `lfs`: it walks reachable
> pointer blobs via an object reader and deletes unreferenced media in
> `.git/lfs/objects` without coupling to `gitdir`.

## The in-process filter pair

**REQ-lfs-driver** (structural, refines REQ-content-filter-functions): LFS MUST
provide an in-process filter driver pair usable as `filter=lfs`,
receiving the content-conversion context without invoking git-lfs or
requiring program permission for its in-process transformations,
with configured extension programs subject to their own permission.

**REQ-lfs-clean** (behavior): Cleaning nonpointer, nonempty file content
outside comparison-only mode MUST store its payload and yield its
canonical pointer only after successful payload publication, without
writing the object store, with supplied extensions determining the
stored payload before that publication.

**REQ-lfs-clean-pointer** (behavior): Cleaning an already recognized
pointer or empty content MUST return its input bytes unchanged without
requiring, uploading or storing the referenced payload.

**REQ-lfs-comparison** (invariant, refines REQ-content-filter-comparison):
Comparison-only clean MUST compute the same pointer bytes as ordinary
clean while writing no payload, root, association or other storage.

**REQ-lfs-clean-guarantee** (invariant): Clean MUST give atomic per
file over its payload publication, treating failed or incomplete output
delivery as no completed conversion while retaining any already
published payload under its collection protection.

**REQ-lfs-smudge-nonpointer** (behavior): Smudging nonpointer content
MUST pass its exact bytes through without a payload lookup or network
request.

**REQ-lfs-smudge** (behavior): Smudging a selected pointer MUST read its
verified payload and apply any named inverse extensions to produce
file content, with empty pointers producing empty bytes, and local
absence reported as payload missing unless fetch-on-demand was enabled,
subject to the explicit smudge fallback below.

**REQ-lfs-zero-payload** (behavior): A size-zero pointer MUST materialize
as empty bytes without store or network access, contributing no payload
dependency to a verdict or collection observer, as the empty-file
encoding does, regardless of its noncanonical textual oid.

**REQ-lfs-demand-fetch** (behavior): Enabled fetch-on-demand MUST use
the caller-supplied transfer client and destination, retaining its
failures, with pointer fallback only under the selected
skip-download-errors rule below.

**REQ-lfs-skip-download-setting** (behavior, refines REQ-config-core):
Compatibility translation MUST select skip-download-errors when either
`lfs.skipdownloaderrors` or `GIT_LFS_SKIP_DOWNLOAD_ERRORS` is true,
treating absent or invalid booleans as false, so a false environment
value does not cancel a true configuration value.

**REQ-lfs-skip-download-errors** (behavior): Selected smudge fallback
MUST return the canonical pointer after failure to acquire or
materialize its payload, including a missing inverse or failed
extension, discarding partial file output and recording the path,
payload pair and specific failure in the successful conversion result,
without claiming successful download or materialization.

**REQ-lfs-skip-download-boundary** (invariant): Smudge fallback MUST
leave cancellation, program refusal, URL or credential-policy refusal,
invalid local options and input or output stream failures fatal, apply
only to smudge rather than clean or explicit fetch, and preserve
required-filter semantics for failures outside the selected fallback.

**REQ-lfs-skip-download-report** (behavior): A multi-file composition
using this fallback MUST return every fallback finding at its end,
with optional per-path notice events, allowing checkout to succeed
with pointer files while preserving every failed download as data.

**REQ-lfs-filter-selection** (behavior): Smudge and explicit path-based
fetch selection MUST select paths matching any supplied include pattern
or an empty include set, and no supplied exclude pattern, with excluded
smudges returning the original pointer bytes even when cached.

**REQ-lfs-filter-config** (behavior, refines REQ-config-core): Compatibility translation MUST translate `lfs.fetchinclude` and `lfs.fetchexclude` into
comma-separated path patterns using the tool's gitignore-style matching
over root-relative slash paths, with exclude winning and absent lists
empty, without changing clean selection.

**REQ-lfs-extensions** (structural): The filter pair MUST admit explicit
in-process extension transformations with distinct configured
nonnegative integer priorities, applying clean in increasing configured
priority and smudge in reverse pointer order, independently of the
current configuration's priorities on smudge.

**REQ-lfs-extension-config** (behavior, refines REQ-config-core): Compatibility translation MUST translate `lfs.extension.<name>.clean`, `.smudge` and
`.priority` (along with `filter.lfs.*` clean/smudge/process/required
registration) into typed extension transformations only for keys with
exactly four dot-separated parts, preserving the name's case and skipping
dotted names, with priority initially zero and a nonnegative
representable decimal integer replacing it, an invalid or negative
priority leaving it unchanged, and duplicate resolved priorities
failing as invalid LFS options before conversion.

**REQ-lfs-extension-program** (behavior): Each selected extension
program MUST receive the preceding stage's bytes on stdin and supply
its transformed bytes on stdout, with complete input and output and
zero exit required for success, and a failed start or exit retained
beneath filter failed with the extension name, including a configured
extension with an absent or empty command for the selected direction,
so a priority-only declaration fails clean and any smudge selecting it
rather than supplying an identity transformation.

**REQ-lfs-extension-command** (wire): Like-git extension invocation
MUST split its configured command at literal ASCII spaces, use the
first field as the executable and the remaining fields as arguments,
preserve empty argument fields and literal quotes, and replace each
`%f` in those arguments with the root-relative path after splitting,
without shell evaluation or splitting the substituted path again.

**REQ-lfs-extension-permission** (behavior,
refines REQ-host-program-refused): Starting an extension program MUST
require program permission, failing as program refused before starting
it when withheld, including comparison-only clean and smudge fallback,
while caller-supplied extension functions need no program permission.

**REQ-lfs-extension-admission** (behavior): In-tree `.lfsconfig`
extension priorities MUST be admitted without granting execution
authority, with clean and smudge command strings admitted only from
ordinary trusted configuration sources and never authorized by
pointer content or an in-tree priority declaration.

**REQ-lfs-extension-check** (behavior): Extension clean MUST record
each step whose input and output digests differ as
`ext-<order>-<name>`, where order is its zero-based index among only
those changed steps, carrying its input digest and naming the final
stored payload in oid, with smudge verifying each inverse output
against that recorded digest and failing as payload corrupt on
disagreement.

**REQ-lfs-extension-missing** (behavior): A selected smudge requiring
an unconfigured inverse MUST fail as LFS extension unavailable rather
than deliver transformed stored bytes as the original file, with an
explicit smudge fallback retaining that failure as a finding and a
configured inverse with no command following the program-failure rule.

**REQ-lfs-process** (wire): The package's stream-facing process variant
MUST implement the version-2 clean and smudge pkt-line handshake,
requests, content and final statuses of
[content conversions](../worktree/filters.md), permitting many files
per process connection with identical per-file semantics and no advertised delay
capability unless the specified delayed-result lifecycle is provided.

**REQ-lfs-filter-error** (behavior, refines REQ-content-filter-driver-failure): A
filter conversion failure MUST retain its specific LFS cause beneath
filter failed, with required-driver and explicit optional-passthrough
rules decided by the conversion contract.

> Selecting a configured external filter program still uses the
> ordinary program-permission rule, including program refused. The
> supplied pair and process-protocol handler need no git-lfs process;
> like-git extension transformations can run their configured programs.
> git-lfs is the conformance oracle, not an implementation dependency.

## Edit reservations and checkout

**REQ-lfs-lock-seam** (structural): The package MUST provide a memory
lock store and accept host stores supporting repository-scoped create,
lookup, snapshot, list, verification partition and unlock.

**REQ-lfs-lock-path** (behavior): Lock operations MUST use an admitted
root-relative tree path, refusing invalid paths as outside root without
normalizing aliases into another path or interpreting it as a host path.

**REQ-lfs-lock-create** (behavior): Authorized creation MUST create one
new lock only when the repository and path have none, otherwise fail
as LFS lock held with the existing lock, including same-owner retries.

**REQ-lfs-lock-unlock** (behavior): Authorized unlock MUST remove
exactly the named repository lock, failing as lock not found when
absent and as LFS lock held for another owner unless force is selected
and separately authorized.

**REQ-lfs-lock-policy** (behavior): Lock authorization MUST precede
existence-dependent answers, with refusal reported as request denied
and a failed host callback as serving function failed.

**REQ-lfs-lock-identity** (invariant): Lock ownership and verification's
ours/theirs partition MUST compare stable principal identities rather
than display names, with lock ids never reassigned within a repository.

**REQ-lfs-lock-scope** (invariant): Lock uniqueness MUST be by repository
identity and path, with a supplied ref used for authorization rather
than creating independent per-branch locks.

**REQ-lfs-lock-snapshot** (behavior): Listing and verification MUST
return locks from one immutable snapshot with optional exact path and
id filters, opaque pagination cursors and finite supplied page limits,
with cursors bound to the repository, filters and snapshot.

**REQ-lfs-lock-atomic** (invariant, refines REQ-operations-guarantee-named): Each
lock creation or unlock MUST be atomic, including under concurrent
creations, force-unlocks and checks, preserving outcome unknown on
uncertain persistence and making reads nonmutating.

**REQ-lfs-lockable** (behavior, refines REQ-checkout-read-only): The
read-only-lockable option MUST supply checkout's read-only rule,
answering yes exactly for paths whose resolved `lockable` attribute
is set and whose lock is not owned by the caller in the supplied
ownership snapshot, preserving execute state and Git tree modes.

> The option is off unless supplied. A value-valued, unset or
> unspecified lockable attribute does not enable it. Read-only bits
> discourage edits, not authorize pushes. A lock without the server
> verdict in [LFS transfer](transfer.md) is advisory; client pre-push
> checks alone race other writers.

## Endings and guarantees

**REQ-lfs-success** (behavior): Successful pointer, payload, filter or
lock operations MUST yield exactly the bytes, presence, association,
reservation or deletion decision specified above, with outcome summaries
identifying every published payload, association, root or lock change.

**REQ-lfs-outcomes** (behavior): These operations MUST end in their
specified success, invalid pointer, invalid LFS options, payload
missing, payload unavailable, payload corrupt, LFS extension
unavailable, LFS limit exceeded, LFS lock held, lock not found,
outside root, not representable, request denied, serving function
failed, cancelled, outcome unknown, or a defined error of the
file-tree, collection, input stream, conversion or transfer operation,
only for that kind's stated cause.

**REQ-lfs-error-data** (behavior): Failures MUST carry the operation,
repository identity, safe digest and size, path, lock id, failing field
or dependency cause as applicable, with unavailable causes kept private
and all transfer secrets subject to credential redaction.

**REQ-lfs-precedence** (behavior): Locally invalid pointer fields,
options or paths MUST fail before already raised cancellation, followed
by cancellation before storage, host callbacks or network demands,
and authorization before existence-dependent lock or server answers.

**REQ-lfs-live** (behavior): An operation MUST succeed when its inputs
are valid, required bytes and inverses are available, verification and
authorization accept, required locks are absent or owned as requested,
retention rules permit its reported decision, selected extension
programs have program permission and complete their input, output and
zero exit, dependencies complete within supplied bounds, and
cancellation remains unraised, with a selected smudge fallback also
succeeding when its failure qualifies for that fallback and complete
pointer delivery succeeds.

**REQ-lfs-release** (behavior): Every ending MUST release owned streams,
temporary storage and activity, transferring only explicitly returned
stream or retention ownership, keeping only specified partial-transfer
progress records and preserving uncertain changed state under the
operations contract.

## Conformance

**REQ-lfs-native** (wire): Pointer and filter bytes and the directory
payload layout MUST interoperate with the pinned LFS oracle's pointer,
clean, smudge and ls-files commands, except for the explicit differences
below.

> Differences: recognition here, like the tool's clean and ls-files,
> requires fewer than 1024 bytes. The tool's pointer --check and smudge
> can accept larger input by inspecting a prefix; this library never
> recognizes an oversized prefix as a complete pointer. Excluded smudge
> preserves original pointer bytes here; the tool re-encodes them
> canonically. UTF-8 is required even in permissively spelled extension
> names. Comparison clean writes nothing; smudge fetches only by
> explicit choice. Skip-download-errors is a resolved fallback option;
> findings replace the tool's stderr and log files, and cancellation,
> permission and stream failures remain fatal. The tool can suppress
> even a missing-extension smudge error under that option. Canonical
> pointer fallback differs from excluded-path passthrough, which keeps
> the original bytes. Configured priorities can exceed nine; pointer
> order still counts changed steps and obeys the pointer grammar.
> Collection uses durable roots and gated reliance, not native prune
> heuristics. Host availability and lock enforcement strengthen the
> client-only tool's guarantees. Extension programs use the filter
> function seam and the same permission contract as other programs.
> Their command parsing is git-lfs's literal space split, not Git's
> shell interpretation for ordinary filter commands; substituted path
> spaces remain inside one already-split argument.
